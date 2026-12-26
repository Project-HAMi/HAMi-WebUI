package ascend

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"

	corev1 "k8s.io/api/core/v1"
)

const (
	VNPUModeAnnotation     = "huawei.com/vnpu-mode"
	VNPUModeHamiCore       = "hami-core"
	VNPUModeENPU           = "enpu"
	NodeHamiCoreAnnotation = "hami-vnpu-core"
	NodeENPUAnnotation     = "hami.io/enpu"

	hamiCorePercentBase = 100

	RegisterAnnotationPrefix  = "hami.io/node-register-"
	HandshakeAnnotationPrefix = "hami.io/node-handshake-"

	registerAnnotationPrefix  = RegisterAnnotationPrefix
	handshakeAnnotationPrefix = HandshakeAnnotationPrefix
	allocationKeyPrefix       = "hami.io/"
	allocationKeySuffix       = "-devices-allocated"
	templateAnnotationPrefix  = "huawei.com/"
	// Used only to recognise models the device configuration does not list.
	legacyCommonWordPrefix = "Ascend"
)

// Allocation modes, as the device plugin applies them.
const (
	ModeSoft     = "soft"
	ModeENPU     = "enpu"
	ModeTemplate = "template"
	ModeUnknown  = "unknown"
)

// Policies for annotation-less Pods on hami-vnpu-core nodes.
const (
	PolicyUnknown  = "unknown"
	PolicyNode     = "node"
	PolicyTemplate = "template"
)

// Shapes and the reasons a compute share is unknown.
const (
	ShapeWhole    = "whole"
	ShapeTemplate = "template"
	ShapeSoft     = "soft"
	ShapeENPU     = "enpu"
	ShapeUnknown  = "unknown"

	ReasonCatalogUnavailable    = "catalog_unavailable"
	ReasonModelNotConfigured    = "model_not_configured"
	ReasonTemplateNotConfigured = "template_not_configured"
	ReasonComputeNotConfigured  = "compute_not_configured"
	ReasonModeAmbiguous         = "mode_ambiguous"
	ReasonNodeModeUnknown       = "node_mode_unknown"
)

// IsENPUMode reports whether mode selects Ascend ENPU soft slicing (including
// HAMi v2.11 aliases ubs-virt and vcann-rt).
func IsENPUMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case VNPUModeENPU, "ubs-virt", "vcann-rt":
		return true
	default:
		return false
	}
}

// hamiCorePercentBudget mirrors HAMi's soft-slice percentage budget normalization:
// advertised physical AI Core counts (<= 100) normalize to 100%, while higher
// advertised values preserve explicit oversell budgets.
func hamiCorePercentBudget(advertised int64) int64 {
	if advertised > hamiCorePercentBase {
		return advertised
	}
	return hamiCorePercentBase
}

// NodeCapabilities captures effective Ascend node slicing capabilities,
// matching HAMi v2.11's nodeSupportsHamiCore / nodeSupportsENPU rules:
// explicit node capability annotations override the loaded device-config default.
type NodeCapabilities struct {
	HamiCore      bool
	HamiCoreKnown bool
	ENPU          bool
}

// SoftSlice reports whether the node enables at least one soft-slice backend
// (hami-core or ENPU), where HAMi normalizes Devcore via hamiCorePercentBudget.
func (c NodeCapabilities) SoftSlice() bool {
	return c.HamiCore || c.ENPU
}

// SplitMode returns the single deterministic node split mode, or "" when the
// mode is unknown or both hami-core and ENPU are simultaneously enabled.
func (c NodeCapabilities) SplitMode() string {
	switch {
	case c.HamiCore && c.ENPU:
		return ""
	case c.ENPU:
		return VNPUModeENPU
	case c.HamiCore:
		return VNPUModeHamiCore
	case c.HamiCoreKnown:
		return ModeTemplate
	default:
		return ""
	}
}

// ResolveNodeCapabilities evaluates node capability annotations with fallback
// to the loaded device-config default mode.
func ResolveNodeCapabilities(node *corev1.Node, snapshot *devicecatalog.Snapshot) NodeCapabilities {
	var rawCore, rawENPU string
	var hasCore, hasENPU bool
	if node != nil && node.Annotations != nil {
		rawCore, hasCore = node.Annotations[NodeHamiCoreAnnotation]
		rawENPU, hasENPU = node.Annotations[NodeENPUAnnotation]
	}
	return resolveCapabilities(rawCore, hasCore, rawENPU, hasENPU, snapshot)
}

func resolveCapabilities(rawCore string, hasCore bool, rawENPU string, hasENPU bool, snapshot *devicecatalog.Snapshot) NodeCapabilities {
	defaultMode := snapshot.DefaultAscendVNPUMode()
	var caps NodeCapabilities
	if hasCore {
		caps.HamiCore = rawCore == "true"
		caps.HamiCoreKnown = rawCore == "true" || rawCore == "false"
	} else if defaultMode != "" {
		caps.HamiCore = defaultMode == VNPUModeHamiCore
		caps.HamiCoreKnown = true
	}
	if hasENPU {
		caps.ENPU = rawENPU == "true"
	} else if defaultMode != "" {
		caps.ENPU = defaultMode == VNPUModeENPU
	}
	return caps
}

// ResolveMode follows the device plugin; the ambiguous case is Project-HAMi/ascend-device-plugin#134.
func ResolveMode(podMode, nodeHamiCore, policy string) (mode, reason string) {
	return resolvePodMode(podMode, nodeHamiCore, nodeHamiCore != "", "", false, nil, policy)
}

func resolvePodMode(podMode, nodeHamiCore string, hasCore bool, nodeENPU string, hasENPU bool, snapshot *devicecatalog.Snapshot, policy string) (mode, reason string) {
	switch {
	case IsENPUMode(podMode):
		return ModeENPU, ""
	case podMode == VNPUModeHamiCore:
		return ModeSoft, ""
	case podMode == ModeTemplate:
		return ModeTemplate, ""
	case podMode != "":
		return ModeUnknown, ""
	}
	caps := resolveCapabilities(nodeHamiCore, hasCore, nodeENPU, hasENPU, snapshot)
	switch {
	case caps.HamiCore:
		if policy == PolicyNode {
			return ModeSoft, ""
		}
		if policy == PolicyTemplate {
			return ModeTemplate, ""
		}
		return ModeUnknown, ReasonModeAmbiguous
	case !caps.HamiCoreKnown:
		if caps.ENPU {
			return ModeUnknown, ""
		}
		return ModeUnknown, ReasonNodeModeUnknown
	case caps.ENPU:
		// Upstream HAMi rejects annotation-less Pods on pure ENPU nodes with ModeNotFit.
		return ModeUnknown, ""
	default:
		return ModeTemplate, ""
	}
}

type Facts struct {
	CommonWord    string
	Memory        int64
	AnnotatedCore int32
	Template      string
	// HAMi listed the device in huawei.com/<commonWord>, where it names a template only for template allocations.
	Recorded        bool
	CardMemory      int64
	NodeRead        bool
	NodeHamiCore    string
	NodeHamiCoreSet bool
	NodeENPU        string
	NodeENPUSet     bool
	PodMode         string
	Mode            string
	ModeReason      string

	// The monitor's legacy device column is safe only for a single allocation of this model in the Pod.
	MonitorMemoryIdentity bool
}

type Result struct {
	Shape    string
	Template string
	Cores    int32
	CoresRat *big.Rat
	Known    bool
	Reason   string
}

// Interpret never guesses: without the configuration, template shares stay unknown.
func Interpret(snapshot *devicecatalog.Snapshot, facts Facts, policy string) Result {
	mode, reason := facts.Mode, facts.ModeReason
	if facts.PodMode != "" || facts.NodeRead {
		mode, reason = resolvePodMode(facts.PodMode, facts.NodeHamiCore, facts.NodeHamiCoreSet, facts.NodeENPU, facts.NodeENPUSet, snapshot, policy)
	}
	switch mode {
	case ModeSoft:
		if facts.Template != "" {
			return Result{Shape: ShapeUnknown, Template: facts.Template}
		}
		return Result{Shape: ShapeSoft, Cores: facts.AnnotatedCore, CoresRat: big.NewRat(int64(facts.AnnotatedCore), 1), Known: true}
	case ModeENPU:
		if facts.Template != "" {
			return Result{Shape: ShapeUnknown, Template: facts.Template}
		}
		return Result{Shape: ShapeENPU, Cores: facts.AnnotatedCore, CoresRat: big.NewRat(int64(facts.AnnotatedCore), 1), Known: true}
	case ModeTemplate:
	default:
		return Result{Shape: ShapeUnknown, Template: facts.Template, Reason: reason}
	}
	model, configured := snapshot.AscendModel(facts.CommonWord)
	if facts.Recorded && facts.Template == "" {
		return Result{Shape: ShapeWhole, Cores: 100, CoresRat: big.NewRat(100, 1), Known: true}
	}
	if !facts.Recorded && facts.Memory > 0 && (configured && facts.Memory == model.MemoryAllocatable || facts.Memory == facts.CardMemory) {
		return Result{Shape: ShapeWhole, Cores: 100, CoresRat: big.NewRat(100, 1), Known: true}
	}
	result := Result{Shape: ShapeTemplate, Template: facts.Template}
	switch {
	case !snapshot.Loaded():
		result.Reason = ReasonCatalogUnavailable
		return result
	case !configured:
		result.Reason = ReasonModelNotConfigured
		return result
	}
	if result.Template == "" {
		for _, template := range model.Templates {
			if template.Memory == facts.Memory {
				result.Template = template.Name
				break
			}
		}
	}
	template, ok := model.Template(result.Template)
	if !ok {
		result.Reason = ReasonTemplateNotConfigured
		return result
	}
	if result.Cores, ok = model.ComputeShare(template); !ok {
		result.Reason = ReasonComputeNotConfigured
		return result
	}
	result.CoresRat = big.NewRat(int64(template.AICore)*100, int64(model.AICore))
	result.Known = true
	return result
}

type Device struct {
	Index int
	UUID  string
	Facts Facts
}

type Decoder struct {
	Catalog devicecatalog.Source
	Policy  string
}

// Snapshot is nil, meaning not loaded, when no catalog is wired.
func (d Decoder) Snapshot() *devicecatalog.Snapshot {
	if d.Catalog == nil {
		return nil
	}
	return d.Catalog.Snapshot()
}

// CommonWords includes unlisted Ascend* words so stale allocations stay visible.
func (d Decoder) CommonWords(annotations map[string]string) []string {
	seen := map[string]bool{}
	for _, word := range d.Snapshot().AscendCommonWords() {
		if _, ok := annotations[allocationKey(word)]; ok {
			seen[word] = true
		}
	}
	for key := range annotations {
		if word, ok := allocationWord(key); ok && strings.HasPrefix(word, legacyCommonWordPrefix) {
			seen[word] = true
		}
	}
	words := make([]string, 0, len(seen))
	for word := range seen {
		words = append(words, word)
	}
	sort.Strings(words)
	return words
}

// Decode returns container slots, init containers first; node may be nil. A
// malformed annotation drops only its own model and is reported in the error.
func (d Decoder) Decode(pod *corev1.Pod, node *corev1.Node) (map[string][][]Device, error) {
	words := d.CommonWords(pod.Annotations)
	if len(words) == 0 {
		return nil, nil
	}
	podMode := pod.Annotations[VNPUModeAnnotation]
	var nodeHamiCore, nodeENPU string
	var hasCore, hasENPU bool
	if node != nil && node.Annotations != nil {
		nodeHamiCore, hasCore = node.Annotations[NodeHamiCoreAnnotation]
		nodeENPU, hasENPU = node.Annotations[NodeENPUAnnotation]
	}
	var snap *devicecatalog.Snapshot
	if node != nil {
		snap = d.Snapshot()
	}
	mode, modeReason := resolvePodMode(podMode, nodeHamiCore, hasCore, nodeENPU, hasENPU, snap, d.Policy)
	slotCount := len(pod.Spec.InitContainers) + len(pod.Spec.Containers)
	result := make(map[string][][]Device, len(words))
	var errs []error
	for _, word := range words {
		cardMemory := registeredMemory(node, word)
		templates := allocatedTemplates(pod.Annotations[templateAnnotationPrefix+word])
		slots, err := d.decodeWord(pod, word, slotCount)
		if err != nil {
			errs = append(errs, fmt.Errorf("decode %s: %w", allocationKey(word), err))
			continue
		}
		var deviceCount int
		for _, devices := range slots {
			deviceCount += len(devices)
		}
		for _, devices := range slots {
			for j := range devices {
				facts := &devices[j].Facts
				facts.MonitorMemoryIdentity = deviceCount == 1 && slotsHaveSingleMonitorUUID(templates, devices[j].UUID)
				facts.CardMemory = cardMemory[devices[j].UUID]
				facts.Template, facts.Recorded = templates.lookup(devices[j].UUID, facts.Memory)
				facts.NodeRead = node != nil
				facts.NodeHamiCore, facts.NodeHamiCoreSet = nodeHamiCore, hasCore
				facts.NodeENPU, facts.NodeENPUSet = nodeENPU, hasENPU
				facts.PodMode = podMode
				facts.Mode, facts.ModeReason = mode, modeReason
			}
		}
		result[word] = slots
	}
	return result, errors.Join(errs...)
}

func (d Decoder) decodeWord(pod *corev1.Pod, word string, slotCount int) ([][]Device, error) {
	slots := make([][]Device, 0, slotCount)
	for i, value := range strings.Split(pod.Annotations[allocationKey(word)], util.OnePodMultiContainerSplitSymbol) {
		if i >= slotCount {
			break
		}
		devices, err := decodeSlot(value, word)
		if err != nil {
			return nil, err
		}
		slots = append(slots, devices)
	}
	return slots, nil
}

func allocationKey(word string) string {
	return allocationKeyPrefix + word + allocationKeySuffix
}

func allocationWord(key string) (string, bool) {
	if !strings.HasPrefix(key, allocationKeyPrefix) || !strings.HasSuffix(key, allocationKeySuffix) {
		return "", false
	}
	word := strings.TrimSuffix(strings.TrimPrefix(key, allocationKeyPrefix), allocationKeySuffix)
	return word, word != ""
}

func decodeSlot(value, word string) ([]Device, error) {
	devices := []Device{}
	for i, entry := range strings.Split(value, util.OneContainerMultiDeviceSplitSymbol) {
		if !strings.Contains(entry, ",") {
			continue
		}
		fields := strings.Split(entry, ",")
		if len(fields) < 4 {
			return nil, fmt.Errorf("device %q has fewer than four fields", entry)
		}
		if fields[1] != word {
			return nil, fmt.Errorf("device type %q, want %q", fields[1], word)
		}
		memory, err := strconv.ParseInt(fields[2], 10, 32)
		if err != nil || memory < 0 {
			return nil, fmt.Errorf("invalid memory field %q", fields[2])
		}
		core, err := strconv.ParseInt(fields[3], 10, 32)
		if err != nil || core < 0 {
			return nil, fmt.Errorf("invalid core field %q", fields[3])
		}
		devices = append(devices, Device{Index: i, UUID: fields[0], Facts: Facts{CommonWord: word, Memory: memory, AnnotatedCore: int32(core)}})
	}
	return devices, nil
}

func registeredMemory(node *corev1.Node, word string) map[string]int64 {
	memory := map[string]int64{}
	if node == nil {
		return memory
	}
	devices, err := util.UnMarshalNodeDevices(node.Annotations[registerAnnotationPrefix+word])
	if err != nil {
		return memory
	}
	for _, device := range devices {
		if device != nil && device.Devmem > 0 {
			memory[device.ID] = int64(device.Devmem)
		}
	}
	return memory
}

// huawei.com/<commonWord> is one list per Pod, so entries are matched by UUID and memory.
type templateIndex map[string][]allocatedTemplate

type allocatedTemplate struct {
	UUID   string `json:"UUID"`
	Temp   string `json:"temp"`
	Memory int64  `json:"memory"`
}

func allocatedTemplates(value string) templateIndex {
	var entries []allocatedTemplate
	if value == "" || json.Unmarshal([]byte(value), &entries) != nil {
		return nil
	}
	index := templateIndex{}
	for _, entry := range entries {
		index[entry.UUID] = append(index[entry.UUID], entry)
	}
	return index
}

func slotsHaveSingleMonitorUUID(index templateIndex, uuid string) bool {
	return uuid != "" && len(index) == 1 && len(index[uuid]) == 1
}

func (index templateIndex) lookup(uuid string, memory int64) (template string, recorded bool) {
	for _, entry := range index[uuid] {
		if entry.Memory == memory {
			return entry.Temp, true
		}
	}
	return "", false
}
