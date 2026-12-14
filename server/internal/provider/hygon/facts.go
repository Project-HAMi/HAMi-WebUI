package hygon

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

const (
	defaultHCUSelector = "hcu=on"
	defaultDCUSelector = "dcu=on"
	ModeNativeSharing  = "native-sharing"
)

// Selectors holds the parsed Kubernetes node label selectors used to separate
// modern HCU registrations from legacy DCU registrations.
type Selectors struct {
	HCU        labels.Selector
	DCU        labels.Selector
	configured bool
}

func normalizeHCUSelector(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return defaultHCUSelector
	}
	return raw
}

// ParseSelectors resolves Hygon HCU and DCU node selectors using the exact same
// rules as the node providers: an empty HCU selector defaults to hcu=on, an
// empty DCU selector matches every node (labels.Parse("")), and an invalid
// selector disables that provider rather than falling back to defaults.
func ParseSelectors(hcuRaw, dcuRaw string) Selectors {
	hcuSel, err := labels.Parse(normalizeHCUSelector(hcuRaw))
	if err != nil {
		hcuSel = nil
	}
	dcuSel, err := labels.Parse(dcuRaw)
	if err != nil {
		dcuSel = nil
	}
	return Selectors{HCU: hcuSel, DCU: dcuSel, configured: true}
}

func (s Selectors) effective() Selectors {
	if s.configured || s.HCU != nil || s.DCU != nil {
		return s
	}
	return ParseSelectors(defaultHCUSelector, defaultDCUSelector)
}

// MatchHCU reports whether node matches the configured HCU node selector.
func (s Selectors) MatchHCU(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	eff := s.effective()
	return eff.HCU != nil && eff.HCU.Matches(labels.Set(node.Labels))
}

func dcuSelectorContends(sel labels.Selector, node *corev1.Node) bool {
	return sel != nil && !sel.Empty() && node != nil && sel.Matches(labels.Set(node.Labels))
}

func (s Selectors) dcuContends(node *corev1.Node) bool {
	eff := s.effective()
	return dcuSelectorContends(eff.DCU, node)
}

// MatchDCU reports whether node matches the configured DCU node selector.
func (s Selectors) MatchDCU(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	eff := s.effective()
	return eff.DCU != nil && eff.DCU.Matches(labels.Set(node.Labels))
}

// ConfiguredRegistrationAnnotation returns the Hygon node registration key
// derived from an explicitly configured resourcePrefix, or the default HCU key
// when no prefix is configured.
func ConfiguredRegistrationAnnotation(catalog *devicecatalog.Snapshot) string {
	annoKey, _ := configuredRegistrationAnnotation(catalog)
	return annoKey
}

// configuredRegistrationAnnotation returns the Hygon node registration key and
// uppercase ID prefix derived from an explicitly configured resourcePrefix, or
// the default HCU key when no prefix is configured.
func configuredRegistrationAnnotation(catalog *devicecatalog.Snapshot) (annoKey, idPrefix string) {
	if prefix := catalog.HygonResourcePrefix(); prefix != "" {
		return fmt.Sprintf("hami.io/node-%s-register", prefix), strings.ToUpper(prefix) + "-"
	}
	return HCURegisterAnnos, "HCU-"
}

// allocationAnnotationKey returns the HAMi Pod allocation annotation key for a
// validated Hygon resourcePrefix.
func allocationAnnotationKey(prefix string) string {
	return fmt.Sprintf("hami.io/%s-devices-allocated", prefix)
}

// resolveHCURegistration decides which registration annotation (if any) belongs
// to the HCU provider on node. On the shared hami.io/node-dcu-register key,
// either an explicit non-empty DCU selector matching node or a verified legacy
// 7-field DCU minor-slot registration retains legacy DCU ownership, while an
// omitted match-all DCU selector remains a discovery fallback for unlabeled
// legacy nodes.
func resolveHCURegistration(node *corev1.Node, catalog *devicecatalog.Snapshot, hcuSelected, dcuContends bool) (annoKey, idPrefix string, ok bool) {
	if !hcuSelected || node == nil || len(node.Annotations) == 0 {
		return "", "", false
	}
	configuredKey, configuredIDPrefix := configuredRegistrationAnnotation(catalog)
	if configuredKey == RegisterAnnos && (dcuContends || hasLegacyDCUSlotRegistration(node.Annotations[RegisterAnnos])) {
		if _, exists := node.Annotations[HCURegisterAnnos]; exists {
			return HCURegisterAnnos, "HCU-", true
		}
		return "", "", false
	}
	if _, exists := node.Annotations[configuredKey]; exists {
		return configuredKey, configuredIDPrefix, true
	}
	if configuredKey != HCURegisterAnnos {
		if _, exists := node.Annotations[HCURegisterAnnos]; exists {
			return HCURegisterAnnos, "HCU-", true
		}
	}
	return "", "", false
}

// resolveDCURegistration reports whether node carries a DCU registration owned
// by the legacy DCU provider rather than claimed by HCU for the same key.
func resolveDCURegistration(node *corev1.Node, catalog *devicecatalog.Snapshot, dcuSelected, hcuSelected, dcuContends bool) bool {
	if !dcuSelected || node == nil || len(node.Annotations) == 0 {
		return false
	}
	if _, exists := node.Annotations[RegisterAnnos]; !exists {
		return false
	}
	if hcuKey, _, hcuOwns := resolveHCURegistration(node, catalog, hcuSelected, dcuContends); hcuOwns && hcuKey == RegisterAnnos {
		return false
	}
	return true
}

// BoardSerial extracts the hardware board serial shared by HCU/DCU registrations and exporters.
// Legacy index-only DCU registrations (all digits or "N/A") return false.
func BoardSerial(provider, deviceID string) (string, bool) {
	if provider != "HCU" && provider != "DCU" {
		return "", false
	}
	serial, ok := strings.CutPrefix(deviceID, provider+"-")
	if !ok || serial == "" || serial == "N/A" || (provider == "DCU" && strings.Trim(serial, "0123456789") == "") {
		return "", false
	}
	return serial, true
}

func hasLegacyDCUSlotRegistration(raw string) bool {
	if raw == "" {
		return false
	}
	facts, _ := util.DecodeRegistrationFacts(raw)
	for _, fact := range facts {
		if suffix, ok := strings.CutPrefix(fact.Device.ID, "DCU-"); ok && suffix != "" {
			if _, slot := isSevenFieldLegacyDCUSlot(fact, suffix); slot {
				return true
			}
		}
	}
	return false
}

// isSevenFieldLegacyDCUSlot identifies the legacy 7-field DCU minor-slot format
// (where the wire format carries no index field).
func isSevenFieldLegacyDCUSlot(fact util.RegistrationDevice, suffix string) (int, bool) {
	if fact.HasIndex || fact.Known["index"] {
		return 0, false
	}
	number, err := strconv.Atoi(suffix)
	if err != nil || number < 0 || strconv.Itoa(number) != suffix {
		return 0, false
	}
	return number, true
}

// isLegacyDCUSlot identifies legacy DCU index-derived device IDs. Seven-field
// rows without an index field are always minor slots; nine-field rows whose
// canonical numeric suffix equals the parsed device index are treated as minor
// slots only on DCU-only nodes (when allowIndexedLegacy is true) so modern
// nine-field numeric serials on HCU or dual-selected nodes are not rewritten.
func isLegacyDCUSlot(fact util.RegistrationDevice, suffix string, allowIndexedLegacy bool) (int, bool) {
	if number, ok := isSevenFieldLegacyDCUSlot(fact, suffix); ok {
		return number, true
	}
	if !allowIndexedLegacy || !fact.HasIndex || !fact.Known["index"] {
		return 0, false
	}
	number, err := strconv.Atoi(suffix)
	if err != nil || number < 0 || strconv.Itoa(number) != suffix || uint(number) != fact.Device.Index {
		return 0, false
	}
	return number, true
}

// RegistrationFacts decodes a Hygon registration annotation using the expected
// device ID prefix. Confirmed HCU devices normalize their canonical allocation
// alias to HCU-<serial> while keeping the original registration ID when the
// configured prefix differs from hcu.
func RegistrationFacts(raw, node string, hcu bool, idPrefix string) ([]util.RegistrationDevice, error) {
	return registrationFacts(raw, node, hcu, idPrefix, !hcu)
}

func registrationFacts(raw, node string, hcu bool, idPrefix string, allowIndexedLegacy bool) ([]util.RegistrationDevice, error) {
	facts, err := util.DecodeRegistrationFacts(raw)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	result := []util.RegistrationDevice{}
	for _, fact := range facts {
		device := fact.Device
		if hcu {
			rawID := device.ID
			serial, ok := strings.CutPrefix(rawID, idPrefix)
			if !ok || serial == "" {
				errs = append(errs, fmt.Errorf("invalid HCU serial registration"))
				continue
			}
			device.ID = serial
			device.AliasId = "HCU-" + serial
			if rawID != device.AliasId {
				device.RegistrationID = rawID
			}
		} else {
			minor, ok := strings.CutPrefix(device.ID, "DCU-")
			if !ok || minor == "" {
				errs = append(errs, fmt.Errorf("invalid DCU registration identity"))
				continue
			}
			// Registration IDs are retained verbatim. Only verified legacy minor
			// slots map to the legacy node-dcu-N allocation alias.
			if number, ok := isLegacyDCUSlot(fact, minor, allowIndexedLegacy); ok {
				device.AliasId = fmt.Sprintf("%s-dcu-%d", node, number)
			}
		}
		// The common registration's default mode is replaced with Hygon's native sharing mode.
		device.Mode = ModeNativeSharing
		fact.Known["mode"] = true
		result = append(result, fact)
	}
	return result, errors.Join(errs...)
}

// nonSlotDCUDeviceIDs identifies DCU registration IDs on node that must keep
// their verbatim ID rather than being rewritten into legacy minor-number slots.
func nonSlotDCUDeviceIDs(node *corev1.Node, allowIndexedLegacy bool) map[string]bool {
	if node == nil || len(node.Annotations) == 0 {
		return nil
	}
	raw, ok := node.Annotations[RegisterAnnos]
	if !ok || raw == "" {
		return nil
	}
	facts, _ := util.DecodeRegistrationFacts(raw)
	var out map[string]bool
	for _, fact := range facts {
		suffix, ok := strings.CutPrefix(fact.Device.ID, "DCU-")
		if !ok || suffix == "" {
			continue
		}
		if _, slot := isLegacyDCUSlot(fact, suffix, allowIndexedLegacy); !slot {
			if out == nil {
				out = make(map[string]bool)
			}
			out[fact.Device.ID] = true
		}
	}
	return out
}

// podAllocationChoice describes the single Hygon allocation annotation selected
// for a Pod under HAMi's primary-first alias rules.
type podAllocationChoice struct {
	Found          bool
	Ambiguous      bool
	Kind           string
	AnnotationKey  string
	KeyPrefix      string
	RecognizedKeys []string
}

func hygonRecognizedAllocationKeys(catalog *devicecatalog.Snapshot) []string {
	keys := []string{
		allocationAnnotationKey("hcu"),
		allocationAnnotationKey("dcu"),
	}
	if prefix := catalog.HygonResourcePrefix(); prefix != "" && prefix != "hcu" && prefix != "dcu" {
		keys = append(keys, allocationAnnotationKey(prefix))
	}
	return keys
}

func resolvePodAllocationKind(node *corev1.Node, catalog *devicecatalog.Snapshot, sel Selectors, keyPrefix string) string {
	if node != nil {
		hcuSel := sel.MatchHCU(node)
		dcuSel := sel.MatchDCU(node)
		dcuContends := sel.dcuContends(node)
		_, _, hcuOwns := resolveHCURegistration(node, catalog, hcuSel, dcuContends)
		dcuOwns := resolveDCURegistration(node, catalog, dcuSel, hcuSel, dcuContends)
		switch {
		case hcuOwns && !dcuOwns:
			return HygonHCUDevice
		case dcuOwns && !hcuOwns:
			return HygonDCUDevice
		case hcuOwns && dcuOwns:
			if keyPrefix == "dcu" {
				return HygonDCUDevice
			}
			return HygonHCUDevice
		}
	}
	if keyPrefix == "dcu" {
		return HygonDCUDevice
	}
	return HygonHCUDevice
}

// selectPodAllocation chooses at most one Hygon allocation annotation for pod,
// matching HAMi's primary-first alias contract:
//   - When device-config specifies resourcePrefix, its primary key wins whenever
//     present (even if empty or malformed); known hcu/dcu aliases are consulted
//     only when the primary key is absent.
//   - When resourcePrefix is absent/unknown, a single present hcu or dcu key is
//     decoded normally, while conflicting hcu and dcu keys are marked ambiguous.
func selectPodAllocation(pod *corev1.Pod, node *corev1.Node, catalog *devicecatalog.Snapshot, sel Selectors) podAllocationChoice {
	recognized := hygonRecognizedAllocationKeys(catalog)
	if pod == nil || len(pod.Annotations) == 0 {
		return podAllocationChoice{RecognizedKeys: recognized}
	}
	primaryPrefix := catalog.HygonResourcePrefix()
	if primaryPrefix != "" {
		primaryKey := allocationAnnotationKey(primaryPrefix)
		if _, exists := pod.Annotations[primaryKey]; exists {
			return podAllocationChoice{
				Found:          true,
				Kind:           resolvePodAllocationKind(node, catalog, sel, primaryPrefix),
				AnnotationKey:  primaryKey,
				KeyPrefix:      primaryPrefix,
				RecognizedKeys: recognized,
			}
		}
		for _, candidate := range []string{"hcu", "dcu"} {
			if candidate == primaryPrefix {
				continue
			}
			if _, exists := pod.Annotations[allocationAnnotationKey(candidate)]; exists {
				return podAllocationChoice{
					Found:          true,
					Kind:           resolvePodAllocationKind(node, catalog, sel, candidate),
					AnnotationKey:  allocationAnnotationKey(candidate),
					KeyPrefix:      candidate,
					RecognizedKeys: recognized,
				}
			}
		}
		return podAllocationChoice{RecognizedKeys: recognized}
	}

	hcuKey := allocationAnnotationKey("hcu")
	dcuKey := allocationAnnotationKey("dcu")
	_, hasHCU := pod.Annotations[hcuKey]
	_, hasDCU := pod.Annotations[dcuKey]
	switch {
	case !hasHCU && !hasDCU:
		return podAllocationChoice{RecognizedKeys: recognized}
	case hasHCU && hasDCU:
		return podAllocationChoice{
			Found:          true,
			Ambiguous:      true,
			Kind:           resolvePodAllocationKind(node, catalog, sel, "hcu"),
			RecognizedKeys: recognized,
		}
	case hasHCU:
		return podAllocationChoice{
			Found:          true,
			Kind:           resolvePodAllocationKind(node, catalog, sel, "hcu"),
			AnnotationKey:  hcuKey,
			KeyPrefix:      "hcu",
			RecognizedKeys: recognized,
		}
	default:
		return podAllocationChoice{
			Found:          true,
			Kind:           resolvePodAllocationKind(node, catalog, sel, "dcu"),
			AnnotationKey:  dcuKey,
			KeyPrefix:      "dcu",
			RecognizedKeys: recognized,
		}
	}
}

// hcuRegisteredRawIDs returns the set of raw registration IDs currently
// advertised by the HCU-owned registration annotation on node.
func hcuRegisteredRawIDs(node *corev1.Node, catalog *devicecatalog.Snapshot, sel Selectors) map[string]bool {
	if node == nil {
		return nil
	}
	annoKey, _, ok := resolveHCURegistration(node, catalog, sel.MatchHCU(node), sel.dcuContends(node))
	if !ok {
		return nil
	}
	facts, _ := util.DecodeRegistrationFacts(node.Annotations[annoKey])
	if len(facts) == 0 {
		return nil
	}
	out := make(map[string]bool, len(facts))
	for _, fact := range facts {
		if fact.Device.ID != "" {
			out[fact.Device.ID] = true
		}
	}
	return out
}

// normalizeHCUAllocationID converts a Hygon serial allocation ID into the
// canonical HCU-<serial> form. Numeric DCU slot IDs (e.g. DCU-3) are rewritten
// only when DCU-3 is an exact raw registration ID on the node's HCU-owned
// registration; cross-prefix alias fallback requires a proven board serial so a
// legacy DCU minor slot never binds onto a numeric HCU serial on the same node.
func normalizeHCUAllocationID(rawID, catalogPrefix, keyPrefix string, registeredRawIDs map[string]bool) string {
	if rawID == "" || strings.HasPrefix(rawID, "HCU-") {
		return rawID
	}
	if registeredRawIDs[rawID] {
		for _, prefix := range []string{catalogPrefix, keyPrefix, "dcu"} {
			if prefix == "" || prefix == "hcu" {
				continue
			}
			if serial, ok := strings.CutPrefix(rawID, strings.ToUpper(prefix)+"-"); ok && serial != "" {
				return "HCU-" + serial
			}
		}
	}
	if len(registeredRawIDs) == 0 && catalogPrefix != "" && catalogPrefix != "hcu" && catalogPrefix != "dcu" && keyPrefix == catalogPrefix {
		if serial, ok := strings.CutPrefix(rawID, strings.ToUpper(catalogPrefix)+"-"); ok && serial != "" {
			return "HCU-" + serial
		}
	}
	if serial, ok := BoardSerial(HygonDCUDevice, rawID); ok {
		return "HCU-" + serial
	}
	return rawID
}

// normalizeDCUAllocationID aligns an HCU-prefixed migration allocation ID onto
// the DCU-<serial> namespace when landing on a DCU-owned node. Only proven
// non-numeric board serials are rewritten across prefixes.
func normalizeDCUAllocationID(rawID string) string {
	if serial, ok := BoardSerial(HygonHCUDevice, rawID); ok && strings.Trim(serial, "0123456789") != "" {
		return "DCU-" + serial
	}
	return rawID
}

func decodeDCUAllocationSlot(rawSlot, priority, nodeName string, nonSlotIDs map[string]bool) (util.ContainerDevices, error) {
	decoded, err := util.DecodeContainerDevices(rawSlot, priority)
	if err != nil {
		return nil, err
	}
	for i := range decoded {
		rawID := normalizeDCUAllocationID(decoded[i].UUID)
		parts := strings.Split(rawID, "-")
		if len(parts) < 2 || parts[1] == "" {
			return nil, fmt.Errorf("invalid DCU device id %q", decoded[i].UUID)
		}
		uuid := rawID
		if !nonSlotIDs[rawID] && len(parts) == 2 && parts[0] == "DCU" {
			if minor, err := strconv.Atoi(parts[1]); err == nil && minor >= 0 {
				uuid = fmt.Sprintf("%s-dcu-%d", nodeName, minor)
			}
		}
		decoded[i].UUID = uuid
	}
	return decoded, nil
}

// HasAnyAllocationAnnotation reports whether pod carries any Hygon allocation
// annotation for hcu, dcu, or the given additional resource prefixes.
func HasAnyAllocationAnnotation(pod *corev1.Pod, extraPrefixes ...string) bool {
	if pod == nil || len(pod.Annotations) == 0 {
		return false
	}
	if _, ok := pod.Annotations[allocationAnnotationKey("hcu")]; ok {
		return true
	}
	if _, ok := pod.Annotations[allocationAnnotationKey("dcu")]; ok {
		return true
	}
	for _, prefix := range extraPrefixes {
		if prefix == "" {
			continue
		}
		if _, ok := pod.Annotations[allocationAnnotationKey(prefix)]; ok {
			return true
		}
	}
	return false
}

// DecodePodAllocation decodes the single winning Hygon allocation annotation for
// pod using the shared primary-first selection and identity normalization rules.
func DecodePodAllocation(pod *corev1.Pod, node *corev1.Node, catalog *devicecatalog.Snapshot, sel Selectors) (kind string, slots util.PodSingleDevice, err error) {
	choice := selectPodAllocation(pod, node, catalog, sel)
	if !choice.Found {
		return "", nil, nil
	}
	if choice.Ambiguous {
		return choice.Kind, nil, fmt.Errorf("ambiguous Hygon allocation annotations without configured resourcePrefix")
	}
	raw := pod.Annotations[choice.AnnotationKey]
	nodeName := pod.Annotations[util.AssignedNodeAnnotations]
	priorities := util.GetContainerPriorities(pod)
	limit := len(pod.Spec.InitContainers) + len(pod.Spec.Containers)
	catalogPrefix := catalog.HygonResourcePrefix()
	var (
		nonSlotIDs map[string]bool
		hcuRawIDs  map[string]bool
	)
	if choice.Kind == HygonDCUDevice {
		nonSlotIDs = nonSlotDCUDeviceIDs(node, !sel.MatchHCU(node))
	} else {
		hcuRawIDs = hcuRegisteredRawIDs(node, catalog, sel)
	}
	result := make(util.PodSingleDevice, 0)
	for i, slot := range strings.Split(raw, util.OnePodMultiContainerSplitSymbol) {
		if i >= limit {
			break
		}
		if slot == "" {
			result = append(result, util.ContainerDevices{})
			continue
		}
		priority := ""
		if i < len(priorities) {
			priority = priorities[i]
		}
		var cd util.ContainerDevices
		if choice.Kind == HygonHCUDevice {
			cd, err = util.DecodeContainerDevices(slot, priority)
			if err != nil {
				return choice.Kind, nil, err
			}
			for j := range cd {
				cd[j].UUID = normalizeHCUAllocationID(cd[j].UUID, catalogPrefix, choice.KeyPrefix, hcuRawIDs)
			}
		} else {
			cd, err = decodeDCUAllocationSlot(slot, priority, nodeName, nonSlotIDs)
			if err != nil {
				return choice.Kind, nil, err
			}
		}
		result = append(result, cd)
	}
	return choice.Kind, result, nil
}
