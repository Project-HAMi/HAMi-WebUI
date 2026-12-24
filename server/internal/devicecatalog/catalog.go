// Package devicecatalog reads device models from HAMi's device configuration.
package devicecatalog

import (
	"math"
	"sort"
	"strings"
	"time"
)

type State string

const (
	StateDisabled  State = "disabled"
	StateLoading   State = "loading"
	StateLoaded    State = "loaded"
	StateMissing   State = "missing"
	StateForbidden State = "forbidden"
	StateInvalid   State = "invalid"
	StateError     State = "error"
)

type Ref struct {
	Namespace string
	Name      string
	Key       string
}

type AscendTemplate struct {
	Name   string
	Memory int64
	AICore int32
	AICPU  int32
}

type AscendModel struct {
	CommonWord         string
	ChipName           string
	ResourceName       string
	ResourceMemoryName string
	ResourceCoreName   string
	MemoryAllocatable  int64
	MemoryCapacity     int64
	MemoryFactor       int32
	AICore             int32
	AICPU              int32
	Templates          []AscendTemplate // ascending memory, as HAMi sorts them
	SuperPod           bool
}

// CambriconConfig contains the exact keys read by HAMi; absent fields stay absent.
type CambriconConfig struct {
	ResourceCountName  string `yaml:"resourceCountName"`
	ResourceCoreName   string `yaml:"resourceCoreName"`
	ResourceMemoryName string `yaml:"resourceMemoryName"`
}

// CambriconResources describes naming and capacity evidence, not scheduler runtime state.
// The new API will project these facts; the legacy response has no corresponding fields.
type CambriconResources struct {
	ConfigState        State
	ConfigRef          Ref
	ConfigVersion      string
	ConfigObservedAt   time.Time
	Expected           CambriconConfig
	ObservedKeys       []string
	SelectedCoreName   string
	SelectedMemoryName string
	Source             string // device_config or node_registration
	State              string // matched, mismatch, unknown or conflict
	Reason             string
	CoreKnown          bool
	MemoryKnown        bool
}

// DeviceResourceNames keeps explicitly configured scheduling keys. Missing keys
// are not filled from provider defaults: they cannot prove a node's live mapping.
type DeviceResourceNames struct {
	Count            string `yaml:"resourceCountName"`
	Memory           string `yaml:"resourceMemoryName"`
	Compute          string `yaml:"resourceCoreName"`
	MemoryPercentage string `yaml:"resourceMemoryPercentageName"`
	MemoryFactor     int32  `yaml:"memoryFactor"`
}

// ResourceMeta describes the semantic role, display unit, vendor, and optional
// MiB scaling semantics of an explicitly configured accelerator extended resource.
type ResourceMeta struct {
	Kind              string // "count", "core", "memory", "memory_percentage"
	Unit              string // "", "%", "MiB"
	Vendor            string // canonical provider/vendor label
	MemoryFactor      int32  // MiB per bare integer unit (<=1 means 1 MiB)
	AllowQuantityUnit bool   // true when suffixed K8s quantities (e.g. 16Gi, 2048Mi) convert bytes->MiB
}

// Snapshot is an immutable view of the catalog.
type Snapshot struct {
	ResourceNames       map[string]DeviceResourceNames
	ResourceMeta        map[string]ResourceMeta
	ResourceVendors     map[string]string
	State               State
	Reason              string
	Ref                 Ref
	ResourceVersion     string
	ObservedAt          time.Time
	HamiVnpuMode        string
	HamiVnpuModeInvalid bool
	HygonPrefix         string
	Cambricon           *CambriconConfig
	Ascend              map[string]AscendModel
	Issues              []string

	// NodeResourceNames contains node capacity keys for providers without a registration decoder.
	NodeResourceNames map[string]bool

	// Cached sorted slice of AllResourceNames built once per snapshot update for hot paths.
	cachedResourceNames []string
	// Parse indexes every configured key, including keys with raw display semantics.
	completeResourceIndex bool
}

// LoadParsed installs a configuration returned by Parse before publishing the snapshot.
func (s *Snapshot) LoadParsed(p Parsed) {
	s.State, s.HamiVnpuMode, s.HamiVnpuModeInvalid = StateLoaded, p.HamiVnpuMode, p.HamiVnpuModeInvalid
	s.HygonPrefix, s.Ascend, s.Issues = p.HygonPrefix, p.Ascend, p.Issues
	s.ResourceNames, s.ResourceMeta, s.ResourceVendors = p.ResourceNames, p.ResourceMeta, p.ResourceVendors
	s.Cambricon, s.NodeResourceNames = p.Cambricon, p.NodeResourceNames
	s.completeResourceIndex = true
	s.PrimeCache()
}

// DefaultAscendVNPUMode returns the configured global Ascend VNPU default
// ("template", "hami-core", or "enpu"), or "" when the snapshot is unloaded or
// carries an invalid hamiVnpuMode.
func (s *Snapshot) DefaultAscendVNPUMode() string {
	if !s.Loaded() || s.HamiVnpuModeInvalid {
		return ""
	}
	if s.HamiVnpuMode != "" {
		return s.HamiVnpuMode
	}
	return "template"
}

// validHygonResourcePrefix mirrors HAMi's hygon resourcePrefix validation:
// one lowercase alphanumeric token that must contain "cu".
func validHygonResourcePrefix(prefix string) bool {
	if prefix == "" || !strings.Contains(prefix, "cu") {
		return false
	}
	for _, r := range prefix {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// HygonResourcePrefix returns the explicitly configured and validated Hygon
// resourcePrefix from a loaded device-config snapshot, or "" when absent.
func (s *Snapshot) HygonResourcePrefix() string {
	if !s.Loaded() || !validHygonResourcePrefix(s.HygonPrefix) {
		return ""
	}
	return s.HygonPrefix
}

type Source interface {
	Snapshot() *Snapshot
	// Subscribe runs fn after every snapshot change.
	Subscribe(fn func(previous, current *Snapshot))
}

type Static struct{ Current *Snapshot }

func (s Static) Snapshot() *Snapshot                         { return s.Current }
func (s Static) Subscribe(func(previous, current *Snapshot)) {}

func (s *Snapshot) Loaded() bool {
	return s != nil && s.State == StateLoaded
}

func (s *Snapshot) AscendModel(commonWord string) (AscendModel, bool) {
	if !s.Loaded() {
		return AscendModel{}, false
	}
	model, ok := s.Ascend[commonWord]
	return model, ok
}

// AscendCommonWords lists configured commonWords in a stable order.
func (s *Snapshot) AscendCommonWords() []string {
	if !s.Loaded() {
		return nil
	}
	words := make([]string, 0, len(s.Ascend))
	for word := range s.Ascend {
		words = append(words, word)
	}
	sort.Strings(words)
	return words
}

// AllResourceNames lists every exact device resource key explicitly configured
// in a loaded catalog snapshot, in sorted order.
func (s *Snapshot) AllResourceNames() []string {
	if !s.Loaded() {
		return nil
	}
	if s.cachedResourceNames != nil {
		return s.cachedResourceNames
	}
	return s.computeAllResourceNames()
}

// PrimeCache precomputes immutable lookup caches on a loaded snapshot so hot
// informer paths avoid rebuilding and sorting resource lists on every Pod event.
func (s *Snapshot) PrimeCache() {
	if !s.Loaded() {
		return
	}
	s.cachedResourceNames = s.computeAllResourceNames()
}

func (s *Snapshot) computeAllResourceNames() []string {
	seen := make(map[string]struct{})
	add := func(name string) {
		if name != "" {
			seen[name] = struct{}{}
		}
	}
	for _, names := range s.ResourceNames {
		add(names.Count)
		add(names.Memory)
		add(names.Compute)
		add(names.MemoryPercentage)
	}
	if s.Cambricon != nil {
		add(s.Cambricon.ResourceCountName)
		add(s.Cambricon.ResourceMemoryName)
		add(s.Cambricon.ResourceCoreName)
	}
	for _, model := range s.Ascend {
		add(model.ResourceName)
		add(model.ResourceMemoryName)
		add(model.ResourceCoreName)
	}
	for name, ok := range s.NodeResourceNames {
		if ok {
			add(name)
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// VendorOfResource reports the vendor owning an explicitly configured resource key
// in a loaded catalog snapshot, regardless of whether display units are structured.
func (s *Snapshot) VendorOfResource(name string) string {
	if !s.Loaded() || name == "" {
		return ""
	}
	if vendor := s.ResourceVendors[name]; vendor != "" || s.completeResourceIndex {
		return vendor
	}
	meta, _ := s.lookupProviderFields(name, true)
	return meta.Vendor
}

// HasResource reports whether name is explicitly configured in a loaded catalog snapshot.
func (s *Snapshot) HasResource(name string) bool {
	if !s.Loaded() || name == "" {
		return false
	}
	if _, ok := s.ResourceVendors[name]; ok || s.completeResourceIndex {
		return ok
	}
	if _, ok := s.ResourceMeta[name]; ok || s.NodeResourceNames[name] {
		return true
	}
	_, ok := s.lookupProviderFields(name, true)
	return ok
}

// LookupResource resolves verified display metadata (kind, unit, vendor) for an
// extended resource explicitly configured in a loaded catalog snapshot.
// Resources whose upstream unit/factor or profile semantics differ from standard
// card count / MiB / % return false so callers preserve exact keys and Kubernetes quantities.
func (s *Snapshot) LookupResource(name string) (ResourceMeta, bool) {
	if !s.Loaded() || name == "" {
		return ResourceMeta{}, false
	}
	if meta, ok := s.ResourceMeta[name]; ok || s.completeResourceIndex {
		return meta, ok
	}
	return s.lookupProviderFields(name, false)
}

// Hand-built snapshots may have only typed provider fields. For ownership,
// the first matching field counts even when its display metadata is unknown.
func (s *Snapshot) lookupProviderFields(name string, includeRaw bool) (ResourceMeta, bool) {
	for kind, names := range s.ResourceNames {
		if includeRaw && (name == names.Count || name == names.Memory || name == names.Compute || name == names.MemoryPercentage) {
			return ResourceMeta{Vendor: canonicalCatalogVendor(kind)}, true
		}
		if meta, ok := matchDeviceResourceNames(kind, names, name); ok {
			return meta, true
		}
	}
	if meta, ok := s.Cambricon.resourceMeta(name); ok {
		return meta, true
	}
	if word, role, ok := s.AscendResource(name); ok {
		if !includeRaw && role == "memory" {
			for _, model := range s.Ascend {
				if model.ResourceMemoryName == name {
					return model.resourceMeta(role), true
				}
			}
		}
		return s.Ascend[word].resourceMeta(role), true
	}
	return ResourceMeta{}, false
}

func (c *CambriconConfig) resourceMeta(name string) (ResourceMeta, bool) {
	if c == nil || name == "" {
		return ResourceMeta{}, false
	}
	names := DeviceResourceNames{Count: c.ResourceCountName, Compute: c.ResourceCoreName, Memory: c.ResourceMemoryName, MemoryFactor: 256}
	return names.structuredMeta("MLU", name, false)
}

func (m AscendModel) resourceMeta(role string) ResourceMeta {
	meta := ResourceMeta{Kind: role, Vendor: "Ascend"}
	switch role {
	case "core":
		meta.Unit = "%"
	case "memory":
		meta.Unit = "MiB"
		meta.MemoryFactor = normalizedMemoryFactor(m.MemoryFactor)
	}
	return meta
}

func normalizedMemoryFactor(factor int32) int32 {
	if factor > 1 {
		return factor
	}
	return 0
}

func matchDeviceResourceNames(kind string, names DeviceResourceNames, target string) (ResourceMeta, bool) {
	// Select only roles backed by a known unit before matching names. Slice or
	// profile keys still contribute ownership without a card/percent interpretation.
	switch kind {
	case "NVIDIA", "DCU", "HCU":
	case "Metax-GPU":
		names = DeviceResourceNames{Count: names.Count}
	case "Metax-SGPU":
		names.MemoryPercentage = ""
		names.MemoryFactor = 1024 // Bare vmemory is GiB. Suffixed quantities are bytes.
	case "Mthreads":
		names.Compute, names.MemoryPercentage = "", "" // Devcore is 16 slices per card.
		names.MemoryFactor = 512
	default:
		return ResourceMeta{}, false
	}
	return names.structuredMeta(canonicalCatalogVendor(kind), target, kind == "Metax-SGPU")
}

func (n DeviceResourceNames) structuredMeta(vendor, target string, allowQuantityUnit bool) (ResourceMeta, bool) {
	switch target {
	case "":
		return ResourceMeta{}, false
	case n.Count:
		return ResourceMeta{Kind: "count", Vendor: vendor}, true
	case n.Compute:
		return ResourceMeta{Kind: "core", Unit: "%", Vendor: vendor}, true
	case n.MemoryPercentage:
		return ResourceMeta{Kind: "memory_percentage", Unit: "%", Vendor: vendor}, true
	case n.Memory:
		return ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: vendor, MemoryFactor: normalizedMemoryFactor(n.MemoryFactor), AllowQuantityUnit: allowQuantityUnit}, true
	}
	return ResourceMeta{}, false
}

func canonicalCatalogVendor(kind string) string {
	switch kind {
	case "Metax-GPU", "Metax-SGPU":
		return "Metax"
	default:
		return kind
	}
}

func (m AscendModel) Template(name string) (AscendTemplate, bool) {
	for _, template := range m.Templates {
		if template.Name == name {
			return template, true
		}
	}
	return AscendTemplate{}, false
}

// AscendResource reports the model and role (count, memory or core) of an extended resource name.
func (s *Snapshot) AscendResource(name string) (commonWord, role string, ok bool) {
	if !s.Loaded() || name == "" {
		return "", "", false
	}
	for word, model := range s.Ascend {
		switch name {
		case model.ResourceName:
			return word, "count", true
		case model.ResourceMemoryName:
			return word, "memory", true
		case model.ResourceCoreName:
			return word, "core", true
		}
	}
	return "", "", false
}

// PairsModules reports whether HAMi allocates modules of two NPUs, which it does only for a superPod Ascend910C.
func (m AscendModel) PairsModules() bool {
	return m.SuperPod && m.CommonWord == "Ascend910C"
}

// Round mirrors HAMi's trimMemory; ok is false where HAMi rejects the request.
func (m AscendModel) Round(memory int64) (rounded int64, template string, ok bool) {
	for _, candidate := range m.Templates {
		if memory <= candidate.Memory {
			return candidate.Memory, candidate.Name, true
		}
	}
	if memory <= m.MemoryCapacity {
		return m.MemoryAllocatable, "", true
	}
	return 0, "", false
}

// ComputeShare is the template's AI Core share in percent, rounded half up.
func (m AscendModel) ComputeShare(template AscendTemplate) (int32, bool) {
	if m.AICore <= 0 || template.AICore <= 0 {
		return 0, false
	}
	total := int64(m.AICore)
	percent := (int64(template.AICore)*100 + total/2) / total
	if percent > math.MaxInt32 {
		return 0, false
	}
	return int32(percent), true
}
