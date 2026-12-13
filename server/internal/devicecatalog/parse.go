package devicecatalog

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v2"
)

// yaml.v2 and HAMi's tags match keys exactly as the scheduler does (pkg/device/ascend/vnpu.go).
type rawTemplate struct {
	Name   string `yaml:"name"`
	Memory int64  `yaml:"memory"`
	AICore int32  `yaml:"aiCore,omitempty"`
	AICPU  int32  `yaml:"aiCPU,omitempty"`
}

type rawVNPUConfig struct {
	CommonWord         string        `yaml:"commonWord"`
	ChipName           string        `yaml:"chipName"`
	ResourceName       string        `yaml:"resourceName"`
	ResourceMemoryName string        `yaml:"resourceMemoryName"`
	ResourceCoreName   string        `yaml:"resourceCoreName"`
	MemoryAllocatable  int64         `yaml:"memoryAllocatable"`
	MemoryCapacity     int64         `yaml:"memoryCapacity"`
	MemoryFactor       int32         `yaml:"memoryFactor"`
	AICore             int32         `yaml:"aiCore"`
	AICPU              int32         `yaml:"aiCPU"`
	Templates          []rawTemplate `yaml:"templates"`
	SuperPod           bool          `yaml:"superPod"`
}

type rawVNPUs struct {
	HamiVnpuMode string
	HamiVnpuCore bool
	Configs      []rawVNPUConfig
}

// HAMi v2.9 moved vnpus from a list to {hamiVnpuCore, configs}; v2.11 added hamiVnpuMode.
func (v *rawVNPUs) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var list []rawVNPUConfig
	if err := unmarshal(&list); err == nil {
		v.Configs = list
		return nil
	}
	var current struct {
		HamiVnpuMode string          `yaml:"hamiVnpuMode"`
		HamiVnpuCore bool            `yaml:"hamiVnpuCore"`
		Configs      []rawVNPUConfig `yaml:"configs"`
	}
	if err := unmarshal(&current); err != nil {
		return err
	}
	v.HamiVnpuMode, v.HamiVnpuCore, v.Configs = current.HamiVnpuMode, current.HamiVnpuCore, current.Configs
	return nil
}

func resolveHamiVnpuMode(rawMode string, legacyCore bool) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(rawMode)); mode {
	case "":
		if legacyCore {
			return "hami-core", nil
		}
		return "template", nil
	case "hamicore", "hami-core":
		return "hami-core", nil
	case "template", "enpu":
		return mode, nil
	default:
		return "", fmt.Errorf("vnpus.hamiVnpuMode must be template, hami-core (or hamiCore), or enpu, got %q", rawMode)
	}
}

type Parsed struct {
	ResourceNames       map[string]DeviceResourceNames
	ResourceMeta        map[string]ResourceMeta
	ResourceVendors     map[string]string
	HamiVnpuMode        string
	HamiVnpuModeInvalid bool
	HygonPrefix         string
	Cambricon           *CambriconConfig
	Ascend              map[string]AscendModel
	Issues              []string

	NodeResourceNames map[string]bool
}

// Parse skips invalid entries and reports them as issues; only malformed YAML is an error.
func Parse(data []byte) (Parsed, error) {
	var document struct {
		Mthreads *DeviceResourceNames `yaml:"mthreads"`
		Nvidia   *DeviceResourceNames `yaml:"nvidia"`
		Hygon    *struct {
			ResourcePrefix   string `yaml:"resourcePrefix"`
			Count            string `yaml:"resourceCountName"`
			Memory           string `yaml:"resourceMemoryName"`
			Compute          string `yaml:"resourceCoreName"`
			MemoryPercentage string `yaml:"resourceMemoryPercentageName"`
			MemoryFactor     int32  `yaml:"memoryFactor"`
		} `yaml:"hygon"`
		HCU   *DeviceResourceNames `yaml:"hcu"`
		Metax *struct {
			Count    string `yaml:"resourceCountName"`
			VCount   string `yaml:"resourceVCountName"`
			VMemory  string `yaml:"resourceVMemoryName"`
			VCompute string `yaml:"resourceVCoreName"`
		} `yaml:"metax"`
		RemoteGPU *struct {
			Count  string `yaml:"resourceCountName"`
			Memory string `yaml:"resourceMemoryName"`
		} `yaml:"remotegpu"`
		VNPUs     rawVNPUs         `yaml:"vnpus"`
		Cambricon *CambriconConfig `yaml:"cambricon"`
		Other     map[string]any   `yaml:",inline"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return Parsed{}, fmt.Errorf("parse device-config.yaml: %w", err)
	}
	vnpuMode, vnpuModeErr := resolveHamiVnpuMode(document.VNPUs.HamiVnpuMode, document.VNPUs.HamiVnpuCore)
	parsed := Parsed{
		ResourceNames:       map[string]DeviceResourceNames{},
		Cambricon:           document.Cambricon,
		HamiVnpuMode:        vnpuMode,
		HamiVnpuModeInvalid: vnpuModeErr != nil,
		Ascend:              map[string]AscendModel{},
		ResourceMeta:        map[string]ResourceMeta{},
		ResourceVendors:     map[string]string{},
	}
	if vnpuModeErr != nil {
		parsed.Issues = append(parsed.Issues, vnpuModeErr.Error())
	}
	seenMeta := map[string]ResourceMeta{}
	conflicted := map[string]bool{}
	addResource := func(name string, meta ResourceMeta) {
		if name == "" {
			return
		}
		if conflicted[name] {
			if prev := seenMeta[name]; prev.Vendor != meta.Vendor {
				parsed.ResourceVendors[name] = ""
			}
			return
		}
		if prev, exists := seenMeta[name]; exists {
			if prev != meta {
				conflicted[name] = true
				delete(parsed.ResourceMeta, name)
				if prev.Vendor != meta.Vendor {
					parsed.ResourceVendors[name] = ""
				}
				parsed.Issues = append(parsed.Issues, fmt.Sprintf("resource %q has conflicting definitions; keeping raw representation", name))
			}
			return
		}
		seenMeta[name] = meta
		parsed.ResourceVendors[name] = meta.Vendor
		if meta.Kind != "" {
			parsed.ResourceMeta[name] = meta
		}
	}
	addProvider := func(kind string, names DeviceResourceNames) {
		parsed.ResourceNames[kind] = names
		vendor := canonicalCatalogVendor(kind)
		for _, field := range []struct {
			name   string
			subset DeviceResourceNames
		}{
			{names.Count, DeviceResourceNames{Count: names.Count}},
			{names.Memory, DeviceResourceNames{Memory: names.Memory, MemoryFactor: names.MemoryFactor}},
			{names.Compute, DeviceResourceNames{Compute: names.Compute}},
			{names.MemoryPercentage, DeviceResourceNames{MemoryPercentage: names.MemoryPercentage}},
		} {
			if field.name == "" {
				continue
			}
			meta, ok := matchDeviceResourceNames(kind, field.subset, field.name)
			if !ok {
				meta.Vendor = vendor
			}
			addResource(field.name, meta)
		}
	}

	parsed.NodeResourceNames = nodeResourceNames(document.Other, addResource)
	for _, provider := range []struct {
		kind  string
		names *DeviceResourceNames
	}{
		{"NVIDIA", document.Nvidia},
		{"HCU", document.HCU},
		{"Mthreads", document.Mthreads},
	} {
		if provider.names != nil {
			addProvider(provider.kind, *provider.names)
		}
	}
	if h := document.Hygon; h != nil {
		names := DeviceResourceNames{
			Count:            h.Count,
			Memory:           h.Memory,
			Compute:          h.Compute,
			MemoryPercentage: h.MemoryPercentage,
			MemoryFactor:     h.MemoryFactor,
		}
		if prefix := strings.TrimSpace(h.ResourcePrefix); prefix != "" {
			if !validHygonResourcePrefix(prefix) {
				parsed.Issues = append(parsed.Issues, fmt.Sprintf("hygon resourcePrefix %q must match ^[a-z0-9]+$ and contain \"cu\"", prefix))
			} else {
				parsed.HygonPrefix = prefix
				names.Count = resolveHygonResourceName(names.Count, "hygon.com/"+prefix+"num", "hygon.com/hcunum")
				names.Memory = resolveHygonResourceName(names.Memory, "hygon.com/"+prefix+"mem", "hygon.com/hcumem")
				names.Compute = resolveHygonResourceName(names.Compute, "hygon.com/"+prefix+"cores", "hygon.com/hcucores")
			}
		}
		addProvider("DCU", names)
	}
	if document.Metax != nil {
		for _, provider := range []struct {
			kind  string
			names DeviceResourceNames
		}{
			{"Metax-GPU", DeviceResourceNames{Count: document.Metax.Count}},
			{"Metax-SGPU", DeviceResourceNames{Count: document.Metax.VCount, Memory: document.Metax.VMemory, Compute: document.Metax.VCompute}},
		} {
			addProvider(provider.kind, provider.names)
		}
	}
	if document.RemoteGPU != nil {
		addProvider("RemoteGPU", DeviceResourceNames{Count: document.RemoteGPU.Count, Memory: document.RemoteGPU.Memory})
	}
	if c := document.Cambricon; c != nil {
		for _, item := range []struct {
			name string
			meta ResourceMeta
		}{
			{c.ResourceCountName, ResourceMeta{Kind: "count", Vendor: "MLU"}},
			{c.ResourceCoreName, ResourceMeta{Kind: "core", Unit: "%", Vendor: "MLU"}},
			{c.ResourceMemoryName, ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "MLU", MemoryFactor: 256}},
		} {
			addResource(item.name, item.meta)
		}
	}
	for i, raw := range document.VNPUs.Configs {
		if raw.CommonWord == "" {
			parsed.Issues = append(parsed.Issues, fmt.Sprintf("vnpus entry %d has no commonWord", i))
			continue
		}
		if _, duplicate := parsed.Ascend[raw.CommonWord]; duplicate {
			parsed.Issues = append(parsed.Issues, fmt.Sprintf("vnpus commonWord %q is defined more than once; the first entry is used", raw.CommonWord))
			continue
		}
		model := AscendModel{
			CommonWord:         raw.CommonWord,
			ChipName:           raw.ChipName,
			ResourceName:       raw.ResourceName,
			ResourceMemoryName: raw.ResourceMemoryName,
			ResourceCoreName:   raw.ResourceCoreName,
			MemoryAllocatable:  raw.MemoryAllocatable,
			MemoryCapacity:     raw.MemoryCapacity,
			MemoryFactor:       raw.MemoryFactor,
			AICore:             raw.AICore,
			AICPU:              raw.AICPU,
			SuperPod:           raw.SuperPod,
		}
		for _, template := range raw.Templates {
			if template.Name == "" || template.Memory <= 0 {
				parsed.Issues = append(parsed.Issues, fmt.Sprintf("vnpus %q has a template without a name or positive memory", raw.CommonWord))
				continue
			}
			model.Templates = append(model.Templates, AscendTemplate(template))
		}
		sort.SliceStable(model.Templates, func(a, b int) bool { return model.Templates[a].Memory < model.Templates[b].Memory })
		if model.MemoryAllocatable <= 0 {
			parsed.Issues = append(parsed.Issues, fmt.Sprintf("vnpus %q has no positive memoryAllocatable", raw.CommonWord))
		}
		if model.AICore <= 0 && len(model.Templates) > 0 {
			parsed.Issues = append(parsed.Issues, fmt.Sprintf("vnpus %q has no positive aiCore, so template compute shares are unknown", raw.CommonWord))
		}
		parsed.Ascend[raw.CommonWord] = model
		addResource(model.ResourceName, model.resourceMeta("count"))
		addResource(model.ResourceCoreName, model.resourceMeta("core"))
		addResource(model.ResourceMemoryName, model.resourceMeta("memory"))
	}
	return parsed, nil
}

func resolveHygonResourceName(configured, derived, legacyDefault string) string {
	name := strings.TrimSpace(configured)
	if name == "" || (name == legacyDefault && derived != legacyDefault) {
		return derived
	}
	return name
}

// These HAMi config fields name accelerator resources but do not identify
// devices. Keep them separate from the provider mappings used for Pod accounting.
// Only resources with verified upstream HAMi unit/factor semantics receive
// structured ResourceMeta; profile, non-linear, or non-percent core resources stay raw.
func nodeResourceNames(sections map[string]any, addResource func(string, ResourceMeta)) map[string]bool {
	names := map[string]bool{}
	add := func(section any, meta ResourceMeta, fields ...string) {
		config, _ := section.(map[any]any)
		for _, field := range fields {
			if name, ok := config[field].(string); ok && name != "" {
				names[name] = true
				addResource(name, meta)
			}
		}
	}
	chips, _ := sections["iluvatars"].([]any)
	for _, chip := range chips {
		add(chip, ResourceMeta{Kind: "count", Vendor: "Iluvatar"}, "resourceCountName")
		add(chip, ResourceMeta{Kind: "core", Unit: "%", Vendor: "Iluvatar"}, "resourceCoreName")
		add(chip, ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "Iluvatar", MemoryFactor: 256}, "resourceMemoryName")
	}
	add(sections["enflame"], ResourceMeta{Vendor: "Enflame"}, "resourceNameGCU", "resourceNameDRSGCU", "resourceNameGCUMemory", "resourceNameGCUCore", "resourceNameVGCU", "resourceNameVGCUPercentage")
	add(sections["kunlun"], ResourceMeta{Vendor: "Kunlunxin"}, "resourceCountName", "resourceVCountName", "resourceVMemoryName")
	add(sections["awsneuron"], ResourceMeta{Vendor: "AWS"}, "resourceCountName", "resourceCoreName")
	add(sections["amd"], ResourceMeta{Kind: "count", Vendor: "AMD"}, "resourceCountName")
	add(sections["amd"], ResourceMeta{Kind: "core", Unit: "%", Vendor: "AMD"}, "resourceCoreName")
	add(sections["amd"], ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "AMD"}, "resourceMemoryName")
	add(sections["amd"], ResourceMeta{Kind: "memory_percentage", Unit: "%", Vendor: "AMD"}, "resourceMemoryPercentageName")
	add(sections["vastai"], ResourceMeta{Vendor: "Vastai"}, "resourceCountName")
	add(sections["biren"], ResourceMeta{Vendor: "Biren"}, "resourceCountName")
	return names
}
