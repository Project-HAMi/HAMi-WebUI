package devicecatalog

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func parseFixture(t *testing.T, name string) Parsed {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func sharesOf(model AscendModel) map[int64]int32 {
	shares := map[int64]int32{model.MemoryAllocatable: 100}
	for _, template := range model.Templates {
		if share, ok := model.ComputeShare(template); ok {
			shares[template.Memory] = share
		}
	}
	return shares
}

// The shares WebUI hard-coded before reading HAMi's configuration.
var previousTable = map[string]map[int64]int32{
	"Ascend910A":    {2184: 7, 4369: 13, 8738: 27, 17476: 53, 32768: 100},
	"Ascend910B2":   {8192: 13, 16384: 25, 32768: 50, 65536: 100},
	"Ascend910B3":   {16384: 25, 32768: 50, 65536: 100},
	"Ascend910B4":   {8192: 25, 16384: 50, 32768: 100},
	"Ascend910B4-1": {16384: 25, 32768: 50, 65536: 100},
	"Ascend910C":    {16384: 25, 32768: 50, 65536: 100},
	"Ascend310P":    {3072: 13, 6144: 25, 12288: 50, 21527: 100},
}

func TestShippedConfigurationReproducesThePreviousTable(t *testing.T) {
	parsed := parseFixture(t, "hami-v2.10.0.yaml")
	if len(parsed.Issues) != 0 {
		t.Fatalf("issues = %v", parsed.Issues)
	}
	if len(parsed.Ascend) != len(previousTable) {
		t.Fatalf("models = %d, want %d", len(parsed.Ascend), len(previousTable))
	}
	for word, want := range previousTable {
		if got := sharesOf(parsed.Ascend[word]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s shares = %v, want %v", word, got, want)
		}
	}
}

func TestV290ConfigurationHasNoTemplatesFor910C(t *testing.T) {
	parsed := parseFixture(t, "hami-v2.9.0.yaml")
	for word, want := range previousTable {
		if word == "Ascend910C" {
			want = map[int64]int32{65536: 100}
		}
		if got := sharesOf(parsed.Ascend[word]); !reflect.DeepEqual(got, want) {
			t.Errorf("%s shares = %v, want %v", word, got, want)
		}
	}
}

func TestNodeResourceNamesFromShippedConfig(t *testing.T) {
	for _, tc := range []struct {
		file string
		keys []string
	}{
		{"hami-v2.10.0.yaml", []string{"iluvatar.ai/MR-V100-vgpu", "iluvatar.ai/BI-V100.vMem", "enflame.com/drs-gcu", "kunlunxin.com/vxpu-memory", "aws.amazon.com/neuroncore", "amd.com/gpumem", "vastaitech.com/va", "birentech.com/gpu"}},
		{"hami-v2.9.0.yaml", []string{"iluvatar.ai/MR-V100.vCore", "enflame.com/vgcu-percentage", "kunlunxin.com/xpu"}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			parsed := parseFixture(t, tc.file)
			for _, key := range tc.keys {
				if !parsed.NodeResourceNames[key] {
					t.Errorf("missing declared node resource %s", key)
				}
			}
		})
	}
	parsed, err := Parse([]byte(`
iluvatars:
- {resourceCountName: example.org/custom}
unknown: {resourceCountName: storage.example/volume}
awsneuron: {unrecognizedField: rdma/hca}
biren: {resourceMemoryName: example.org/undeclared-field}
`))
	if err != nil || !reflect.DeepEqual(parsed.NodeResourceNames, map[string]bool{"example.org/custom": true}) {
		t.Fatalf("node resources=%v, err=%v", parsed.NodeResourceNames, err)
	}
}

func TestModelFieldsFollowHAMi(t *testing.T) {
	model := parseFixture(t, "hami-v2.10.0.yaml").Ascend["Ascend310P"]
	if model.ChipName != "310P3" || model.ResourceName != "huawei.com/Ascend310P" || model.ResourceMemoryName != "huawei.com/Ascend310P-memory" ||
		model.MemoryAllocatable != 21527 || model.MemoryCapacity != 24576 || model.AICore != 8 || model.AICPU != 7 {
		t.Fatalf("310P = %+v", model)
	}
	if names := []string{model.Templates[0].Name, model.Templates[1].Name, model.Templates[2].Name}; !reflect.DeepEqual(names, []string{"vir01", "vir02", "vir04"}) {
		t.Fatalf("templates = %v", names)
	}
	if !parseFixture(t, "hami-v2.10.0.yaml").Ascend["Ascend910C"].SuperPod {
		t.Fatal("910C superPod was not read")
	}
}

func TestRoundFollowsTrimMemory(t *testing.T) {
	parsed := parseFixture(t, "hami-v2.10.0.yaml")
	tests := []struct {
		model    string
		memory   int64
		rounded  int64
		template string
		ok       bool
	}{
		{"Ascend910B3", 1, 16384, "vir05_1c_16g", true},
		{"Ascend910B3", 16384, 16384, "vir05_1c_16g", true},
		{"Ascend910B3", 16385, 32768, "vir10_3c_32g", true},
		{"Ascend910B3", 65536, 65536, "", true},
		{"Ascend910B3", 65537, 0, "", false},
		{"Ascend310P", 12289, 21527, "", true},
		{"Ascend310P", 24576, 21527, "", true},
		{"Ascend310P", 24577, 0, "", false},
	}
	for _, tt := range tests {
		rounded, template, ok := parsed.Ascend[tt.model].Round(tt.memory)
		if rounded != tt.rounded || template != tt.template || ok != tt.ok {
			t.Errorf("%s Round(%d) = %d %q %v, want %d %q %v", tt.model, tt.memory, rounded, template, ok, tt.rounded, tt.template, tt.ok)
		}
	}
}

func TestParseAcceptsBothLayoutsAndReportsInvalidEntries(t *testing.T) {
	legacy, err := Parse([]byte(`
vnpus:
- commonWord: Custom910
  chipName: 910X
  memoryAllocatable: 1000
  aiCore: 10
  templates:
  - {name: big, memory: 800, aiCore: 8}
  - {name: small, memory: 200, aiCore: 2}
`))
	if err != nil || legacy.Ascend["Custom910"].Templates[0].Name != "small" {
		t.Fatalf("legacy layout = %+v, %v", legacy, err)
	}
	current, err := Parse([]byte(`
vnpus:
  hamiVnpuCore: true
  configs:
  - commonWord: A
    memoryAllocatable: 100
    templates: [{name: t, memory: 50, aiCore: 1}]
  - commonWord: A
    memoryAllocatable: 200
  - chipName: nameless
  - commonWord: B
    memoryAllocatable: 0
    aiCore: 4
    templates: [{name: "", memory: 1}]
`))
	if err != nil || current.HamiVnpuMode != "hami-core" || current.HamiVnpuModeInvalid || current.Ascend["A"].MemoryAllocatable != 100 || len(current.Ascend) != 2 {
		t.Fatalf("current layout = %+v, %v", current, err)
	}
	joined := strings.Join(current.Issues, "\n")
	for _, want := range []string{"more than once", "no commonWord", "no positive aiCore", "without a name", "no positive memoryAllocatable"} {
		if !strings.Contains(joined, want) {
			t.Errorf("issues %q lack %q", joined, want)
		}
	}
	if _, ok := current.Ascend["A"].ComputeShare(current.Ascend["A"].Templates[0]); ok {
		t.Fatal("a share was invented without aiCore")
	}
}

func TestParseHamiVnpuModePrecedenceAndValidation(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantMode    string
		wantInvalid bool
		wantDefault string
	}{
		{
			name:        "legacy hamiVnpuCore true resolves to hami-core",
			yaml:        "vnpus:\n  hamiVnpuCore: true\n  configs: []\n",
			wantMode:    "hami-core",
			wantDefault: "hami-core",
		},
		{
			name:        "enpu mode",
			yaml:        "vnpus:\n  hamiVnpuMode: enpu\n  configs: []\n",
			wantMode:    "enpu",
			wantDefault: "enpu",
		},
		{
			name:        "hamiCore camel alias",
			yaml:        "vnpus:\n  hamiVnpuMode: hamiCore\n  configs: []\n",
			wantMode:    "hami-core",
			wantDefault: "hami-core",
		},
		{
			name:        "explicit template overrides deprecated hamiVnpuCore",
			yaml:        "vnpus:\n  hamiVnpuMode: template\n  hamiVnpuCore: true\n  configs: []\n",
			wantMode:    "template",
			wantDefault: "template",
		},
		{
			name:        "invalid mode reports issue and clears default",
			yaml:        "vnpus:\n  hamiVnpuMode: unsupported\n  hamiVnpuCore: true\n  configs: []\n",
			wantMode:    "",
			wantInvalid: true,
			wantDefault: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := Parse([]byte(tt.yaml))
			if err != nil {
				t.Fatal(err)
			}
			if parsed.HamiVnpuMode != tt.wantMode || parsed.HamiVnpuModeInvalid != tt.wantInvalid {
				t.Fatalf("parsed = (%q, invalid=%v), want (%q, invalid=%v)",
					parsed.HamiVnpuMode, parsed.HamiVnpuModeInvalid,
					tt.wantMode, tt.wantInvalid)
			}
			if tt.wantInvalid && len(parsed.Issues) == 0 {
				t.Fatal("expected parse issue for invalid hamiVnpuMode")
			}
			var snap Snapshot
			snap.LoadParsed(parsed)
			if got := snap.DefaultAscendVNPUMode(); got != tt.wantDefault {
				t.Fatalf("DefaultAscendVNPUMode() = %q, want %q", got, tt.wantDefault)
			}
		})
	}
	var unloaded Snapshot
	if got := unloaded.DefaultAscendVNPUMode(); got != "" {
		t.Fatalf("unloaded DefaultAscendVNPUMode() = %q, want empty", got)
	}
}

func TestParseIsCaseSensitiveLikeHAMiAndRejectsMalformedYAML(t *testing.T) {
	parsed, err := Parse([]byte("vnpus:\n  configs:\n  - CommonWord: Wrong\n"))
	if err != nil || len(parsed.Ascend) != 0 || len(parsed.Issues) != 1 {
		t.Fatalf("differently cased key was accepted: %+v, %v", parsed, err)
	}
	if _, err := Parse([]byte("vnpus: [")); err == nil {
		t.Fatal("malformed YAML was accepted")
	}
	empty, err := Parse([]byte("nvidia:\n  resourceCountName: nvidia.com/gpu\n"))
	if err != nil || len(empty.Ascend) != 0 {
		t.Fatalf("configuration without vnpus = %+v, %v", empty, err)
	}
}

func TestCambriconConfigPreservesExplicitAndMissingNames(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       *CambriconConfig
	}{
		{"absent", "vnpus: []", nil},
		{"empty", "cambricon: {}", &CambriconConfig{}},
		{"custom", "cambricon:\n  resourceCountName: example.com/count\n  resourceCoreName: compute.example.com/share\n  resourceMemoryName: memory.example.com/size", &CambriconConfig{ResourceCountName: "example.com/count", ResourceCoreName: "compute.example.com/share", ResourceMemoryName: "memory.example.com/size"}},
		{"partial", "cambricon:\n  resourceCoreName: example.com/core", &CambriconConfig{ResourceCoreName: "example.com/core"}},
		{"wrong case", "cambricon:\n  ResourceCoreName: example.com/core", &CambriconConfig{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := Parse([]byte(tc.yaml))
			if err != nil || !reflect.DeepEqual(parsed.Cambricon, tc.want) {
				t.Fatalf("Cambricon = %+v, %v; want %+v", parsed.Cambricon, err, tc.want)
			}
		})
	}
}

func TestExplicitProviderResourceKeysStayMissingWithoutConfiguration(t *testing.T) {
	parsed, err := Parse([]byte("nvidia:\n  resourceCountName: private.example/gpu\nmetax:\n  resourceVCountName: private.example/sgpu\n"))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ResourceNames["NVIDIA"].Count != "private.example/gpu" || parsed.ResourceNames["NVIDIA"].Memory != "" {
		t.Fatal("configured resource changed or missing memory defaulted")
	}
	if parsed.ResourceNames["Metax-SGPU"].Count != "private.example/sgpu" || parsed.ResourceNames["Metax-GPU"].Count != "" {
		t.Fatal("whole and shared MetaX resources conflated")
	}
	if _, present := parsed.ResourceNames["DCU"]; present {
		t.Fatal("absent provider configuration invented")
	}
}

func TestSnapshotAllResourceNamesReturnsExactConfiguredKeys(t *testing.T) {
	parsed := parseFixture(t, "hami-v2.10.0.yaml")
	snap := &Snapshot{
		State:             StateLoaded,
		ResourceNames:     parsed.ResourceNames,
		Cambricon:         parsed.Cambricon,
		Ascend:            parsed.Ascend,
		NodeResourceNames: parsed.NodeResourceNames,
	}
	got := map[string]bool{}
	for _, name := range snap.AllResourceNames() {
		got[name] = true
	}
	for _, want := range []string{
		"nvidia.com/gpu",
		"nvidia.com/gpucores",
		"nvidia.com/gpumem",
		"nvidia.com/gpumem-percentage",
		"huawei.com/Ascend910B2",
		"huawei.com/Ascend910B2-memory",
		"huawei.com/Ascend910B2-core",
		"hygon.com/dcunum",
		"hygon.com/dcumem",
		"hygon.com/dcucores",
		"metax-tech.com/gpu",
		"metax-tech.com/sgpu",
		"metax-tech.com/vmemory",
		"metax-tech.com/vcore",
		"cambricon.com/vmlu",
		"cambricon.com/mlu.smlu.vmemory",
		"cambricon.com/mlu.smlu.vcore",
		"mthreads.com/vgpu",
		"mthreads.com/sgpu-memory",
		"mthreads.com/sgpu-core",
		"amd.com/gpu",
		"amd.com/gpumem",
		"iluvatar.ai/MR-V100-vgpu",
		"enflame.com/gcu",
		"kunlunxin.com/xpu",
		"aws.amazon.com/neuron",
		"vastaitech.com/va",
		"birentech.com/gpu",
	} {
		if !got[want] {
			t.Errorf("AllResourceNames missing %q", want)
		}
	}
	if got["nvidia.com/priority"] {
		t.Error("AllResourceNames should not include nvidia.com/priority")
	}
	if got["huawei.com/Ascend910B99"] {
		t.Error("AllResourceNames must not guess unconfigured models")
	}
	if unloaded := (&Snapshot{State: StateLoading, ResourceNames: parsed.ResourceNames}).AllResourceNames(); len(unloaded) != 0 {
		t.Fatalf("unloaded snapshot returned %v", unloaded)
	}
	if nilSnap := (*Snapshot)(nil).AllResourceNames(); len(nilSnap) != 0 {
		t.Fatalf("nil snapshot returned %v", nilSnap)
	}

	remoteParsed, err := Parse([]byte(`
remotegpu:
  resourceCountName: hami.io/remotegpu
  resourceMemoryName: hami.io/remotegpumem
  resourceCoreName: hami.io/ignored-undeclared
`))
	if err != nil {
		t.Fatal(err)
	}
	remoteSnap := &Snapshot{State: StateLoaded, ResourceNames: remoteParsed.ResourceNames}
	wantRemote := []string{"hami.io/remotegpu", "hami.io/remotegpumem"}
	if gotRemote := remoteSnap.AllResourceNames(); !reflect.DeepEqual(gotRemote, wantRemote) {
		t.Fatalf("remotegpu AllResourceNames = %v, want %v", gotRemote, wantRemote)
	}
}

func TestSnapshotLookupResourceCoversAllVendorsAndMemoryFactors(t *testing.T) {
	parsed := parseFixture(t, "hami-v2.10.0.yaml")
	snap := &Snapshot{}
	snap.LoadParsed(parsed)

	// Vendors with verified upstream HAMi count, percent compute, and MiB/factor memory semantics get structured metadata.
	for name, want := range map[string]ResourceMeta{
		"nvidia.com/gpu":                 {Kind: "count", Unit: "", Vendor: "NVIDIA"},
		"nvidia.com/gpumem":              {Kind: "memory", Unit: "MiB", Vendor: "NVIDIA"},
		"nvidia.com/gpucores":            {Kind: "core", Unit: "%", Vendor: "NVIDIA"},
		"nvidia.com/gpumem-percentage":   {Kind: "memory_percentage", Unit: "%", Vendor: "NVIDIA"},
		"hygon.com/dcunum":               {Kind: "count", Unit: "", Vendor: "DCU"},
		"hygon.com/dcumem":               {Kind: "memory", Unit: "MiB", Vendor: "DCU"},
		"hygon.com/dcucores":             {Kind: "core", Unit: "%", Vendor: "DCU"},
		"huawei.com/Ascend910B2":         {Kind: "count", Unit: "", Vendor: "Ascend"},
		"huawei.com/Ascend910B2-memory":  {Kind: "memory", Unit: "MiB", Vendor: "Ascend"},
		"huawei.com/Ascend910B2-core":    {Kind: "core", Unit: "%", Vendor: "Ascend"},
		"amd.com/gpu":                    {Kind: "count", Unit: "", Vendor: "AMD"},
		"amd.com/gpumem":                 {Kind: "memory", Unit: "MiB", Vendor: "AMD"},
		"amd.com/gpucores":               {Kind: "core", Unit: "%", Vendor: "AMD"},
		"metax-tech.com/gpu":             {Kind: "count", Unit: "", Vendor: "Metax"},
		"metax-tech.com/sgpu":            {Kind: "count", Unit: "", Vendor: "Metax"},
		"metax-tech.com/vcore":           {Kind: "core", Unit: "%", Vendor: "Metax"},
		"metax-tech.com/vmemory":         {Kind: "memory", Unit: "MiB", Vendor: "Metax", MemoryFactor: 1024, AllowQuantityUnit: true},
		"cambricon.com/vmlu":             {Kind: "count", Unit: "", Vendor: "MLU"},
		"cambricon.com/mlu.smlu.vcore":   {Kind: "core", Unit: "%", Vendor: "MLU"},
		"cambricon.com/mlu.smlu.vmemory": {Kind: "memory", Unit: "MiB", Vendor: "MLU", MemoryFactor: 256},
		"mthreads.com/vgpu":              {Kind: "count", Unit: "", Vendor: "Mthreads"},
		"mthreads.com/sgpu-memory":       {Kind: "memory", Unit: "MiB", Vendor: "Mthreads", MemoryFactor: 512},
		"iluvatar.ai/MR-V100-vgpu":       {Kind: "count", Unit: "", Vendor: "Iluvatar"},
		"iluvatar.ai/MR-V100.vCore":      {Kind: "core", Unit: "%", Vendor: "Iluvatar"},
		"iluvatar.ai/MR-V100.vMem":       {Kind: "memory", Unit: "MiB", Vendor: "Iluvatar", MemoryFactor: 256},
	} {
		got, ok := snap.LookupResource(name)
		if !ok || got != want {
			t.Errorf("LookupResource(%q) = %+v, %v; want %+v, true", name, got, ok, want)
		}
		if !snap.HasResource(name) {
			t.Errorf("HasResource(%q) = false, want true", name)
		}
	}

	// Vendors with non-percent core counts (Mthreads 1/16 slices, AWS Neuron cores), DRS/profile slices,
	// or non-linear memory trimming remain recognized by HasResource/VendorOfResource while staying raw.
	for name, wantVendor := range map[string]string{
		"mthreads.com/sgpu-core":    "Mthreads",
		"enflame.com/gcu":           "Enflame",
		"enflame.com/drs-gcu":       "Enflame",
		"enflame.com/gcu-memory":    "Enflame",
		"enflame.com/gcu-core":      "Enflame",
		"kunlunxin.com/vxpu":        "Kunlunxin",
		"kunlunxin.com/vxpu-memory": "Kunlunxin",
		"aws.amazon.com/neuron":     "AWS",
		"aws.amazon.com/neuroncore": "AWS",
		"vastaitech.com/va":         "Vastai",
		"birentech.com/gpu":         "Biren",
	} {
		if !snap.HasResource(name) {
			t.Errorf("HasResource(%q) = false, want true", name)
		}
		if gotVendor := snap.VendorOfResource(name); gotVendor != wantVendor {
			t.Errorf("VendorOfResource(%q) = %q, want %q", name, gotVendor, wantVendor)
		}
		if got, ok := snap.LookupResource(name); ok {
			t.Errorf("LookupResource(%q) = %+v, true; want raw (false) to preserve original quantity/semantics", name, got)
		}
	}

	// Prefix-based built-in resources (native MIG slices, AMD aliases) must stay raw in fallback lookup.
	for _, rawKey := range []string{"nvidia.com/mig-1g.5gb", "amd.com/gpu-memory", "amd.com/gpu-cores", "amd.com/gpu"} {
		if got, ok := LookupFallbackResource(rawKey); ok {
			t.Errorf("LookupFallbackResource(%q) = %+v, true; want raw (false)", rawKey, got)
		}
	}

	// Custom NVIDIA names work and preserve configured memoryFactor for exact MiB conversion,
	// while keys defined with conflicting semantics across providers remain raw with an issue.
	customParsed, err := Parse([]byte(`
nvidia:
  resourceCountName: custom.io/gpu
  resourceMemoryName: custom.io/gpumem
  resourceCoreName: custom.io/gpucores
  resourceMemoryPercentageName: custom.io/gpumem-pct
  memoryFactor: 1024
awsneuron:
  resourceCoreName: custom.io/gpu
cambricon:
  resourceMemoryName: custom.io/gpu
`))
	if err != nil {
		t.Fatal(err)
	}
	customSnap := &Snapshot{}
	customSnap.LoadParsed(customParsed)
	if !customSnap.HasResource("custom.io/gpu") {
		t.Fatal("conflicting key must remain known to HasResource")
	}
	if owner := customSnap.VendorOfResource("custom.io/gpu"); owner != "" {
		t.Fatalf("owner of conflicting cross-vendor key = %q, want empty", owner)
	}
	if got, ok := customSnap.LookupResource("custom.io/gpu"); ok {
		t.Fatalf("conflicting key LookupResource = %+v, true; want raw (false)", got)
	}
	if len(customParsed.Issues) != 1 || !strings.Contains(customParsed.Issues[0], "custom.io/gpu") {
		t.Fatalf("conflicting key issues = %v, want single conflict issue for custom.io/gpu", customParsed.Issues)
	}
	if got, ok := customSnap.LookupResource("custom.io/gpumem"); !ok || got != (ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "NVIDIA", MemoryFactor: 1024}) {
		t.Fatalf("custom memory with memoryFactor=1024 = %+v, %v", got, ok)
	}
	if !customSnap.HasResource("custom.io/gpumem-pct") {
		t.Fatal("HasResource must include MemoryPercentage")
	}

	// Conflicting memory definitions across NVIDIA and DCU must deterministically stay raw
	// across repeated parses, while identical repeated definitions keep structured metadata.
	conflictYAML := []byte(`
nvidia:
  resourceMemoryName: corp.io/mem
  memoryFactor: 1024
hygon:
  resourceMemoryName: corp.io/mem
  memoryFactor: 1
iluvatars:
  - chipName: BI-V100
    resourceCoreName: iluvatar.ai/vcuda-core
  - chipName: MR-V100
    resourceCoreName: iluvatar.ai/vcuda-core
`)
	for i := 0; i < 64; i++ {
		p, err := Parse(conflictYAML)
		if err != nil {
			t.Fatal(err)
		}
		s := &Snapshot{}
		s.LoadParsed(p)
		if !s.HasResource("corp.io/mem") {
			t.Fatalf("iter %d: corp.io/mem must remain discoverable via HasResource", i)
		}
		if got, ok := s.LookupResource("corp.io/mem"); ok {
			t.Fatalf("iter %d: conflicting corp.io/mem resolved to %+v, want raw", i, got)
		}
		if owner := s.VendorOfResource("corp.io/mem"); owner != "" {
			t.Fatalf("iter %d: conflicting corp.io/mem vendor = %q, want empty", i, owner)
		}
		if len(p.Issues) != 1 || !strings.Contains(p.Issues[0], "corp.io/mem") {
			t.Fatalf("iter %d: issues = %v, want single conflict issue for corp.io/mem", i, p.Issues)
		}
		if got, ok := s.LookupResource("iluvatar.ai/vcuda-core"); !ok || got != (ResourceMeta{Kind: "core", Unit: "%", Vendor: "Iluvatar"}) {
			t.Fatalf("iter %d: identical repeated iluvatar core = %+v, %v", i, got, ok)
		}
	}

	// Struct-constructed snapshots without Parse() still resolve via LookupResource.
	directSnap := &Snapshot{
		State: StateLoaded,
		ResourceNames: map[string]DeviceResourceNames{
			"NVIDIA": {Count: "corp.io/gpu", Memory: "corp.io/mem"},
		},
	}
	if got, ok := directSnap.LookupResource("corp.io/mem"); !ok || got != (ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "NVIDIA"}) {
		t.Fatalf("direct snapshot LookupResource = %+v, %v", got, ok)
	}
}

func TestParseHygonResourcePrefixDerivationAndValidation(t *testing.T) {
	t.Run("derives dcu names when omitted or carrying historical hcu defaults", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			yaml string
		}{
			{
				name: "prefix only",
				yaml: "hygon:\n  resourcePrefix: dcu\n  memoryFactor: 2\n",
			},
			{
				name: "prefix overrides legacy hcu defaults",
				yaml: "hygon:\n  resourcePrefix: dcu\n  resourceCountName: hygon.com/hcunum\n  resourceMemoryName: hygon.com/hcumem\n  resourceCoreName: hygon.com/hcucores\n  memoryFactor: 2\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				parsed, err := Parse([]byte(tc.yaml))
				if err != nil {
					t.Fatal(err)
				}
				if len(parsed.Issues) != 0 {
					t.Fatalf("issues = %v, want none", parsed.Issues)
				}
				snap := &Snapshot{}
				snap.LoadParsed(parsed)
				if got := snap.HygonResourcePrefix(); got != "dcu" {
					t.Fatalf("HygonResourcePrefix() = %q, want dcu", got)
				}
				want := DeviceResourceNames{
					Count:        "hygon.com/dcunum",
					Memory:       "hygon.com/dcumem",
					Compute:      "hygon.com/dcucores",
					MemoryFactor: 2,
				}
				if got := snap.ResourceNames["DCU"]; got != want {
					t.Fatalf("ResourceNames[DCU] = %+v, want %+v", got, want)
				}
				if got, ok := snap.LookupResource("hygon.com/dcumem"); !ok || got != (ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "DCU", MemoryFactor: 2}) {
					t.Fatalf("LookupResource(dcumem) = %+v, %v", got, ok)
				}
			})
		}
	})

	t.Run("explicit custom names override derived prefix names and valid third prefix works", func(t *testing.T) {
		parsed, err := Parse([]byte(`
hygon:
  resourcePrefix: cutest
  resourceCountName: example.com/custom-count
  memoryFactor: 1024
`))
		if err != nil {
			t.Fatal(err)
		}
		if len(parsed.Issues) != 0 {
			t.Fatalf("issues = %v, want none", parsed.Issues)
		}
		snap := &Snapshot{}
		snap.LoadParsed(parsed)
		if got := snap.HygonResourcePrefix(); got != "cutest" {
			t.Fatalf("HygonResourcePrefix() = %q, want cutest", got)
		}
		want := DeviceResourceNames{
			Count:        "example.com/custom-count",
			Memory:       "hygon.com/cutestmem",
			Compute:      "hygon.com/cutestcores",
			MemoryFactor: 1024,
		}
		if got := snap.ResourceNames["DCU"]; got != want {
			t.Fatalf("ResourceNames[DCU] = %+v, want %+v", got, want)
		}
		if got, ok := snap.LookupResource("hygon.com/cutestmem"); !ok || got != (ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "DCU", MemoryFactor: 1024}) {
			t.Fatalf("LookupResource(cutestmem) = %+v, %v", got, ok)
		}
	})

	t.Run("invalid prefix reports issue without dropping other vendors", func(t *testing.T) {
		for _, bad := range []string{"gpu", "*cu", "dcu,hcu", "HCU"} {
			parsed, err := Parse([]byte("nvidia:\n  resourceCountName: nvidia.com/gpu\nhygon:\n  resourcePrefix: \"" + bad + "\"\n"))
			if err != nil {
				t.Fatalf("prefix %q unexpected parse error: %v", bad, err)
			}
			snap := &Snapshot{}
			snap.LoadParsed(parsed)
			if got := snap.HygonResourcePrefix(); got != "" {
				t.Fatalf("prefix %q accepted as %q", bad, got)
			}
			if len(parsed.Issues) != 1 || !strings.Contains(parsed.Issues[0], "resourcePrefix") {
				t.Fatalf("prefix %q issues = %v, want resourcePrefix issue", bad, parsed.Issues)
			}
			if !snap.HasResource("nvidia.com/gpu") {
				t.Fatalf("prefix %q dropped nvidia config", bad)
			}
		}
	})

	t.Run("omitted prefix preserves legacy resource names without inventing prefix", func(t *testing.T) {
		parsed := parseFixture(t, "hami-v2.10.0.yaml")
		snap := &Snapshot{}
		snap.LoadParsed(parsed)
		if got := snap.HygonResourcePrefix(); got != "" {
			t.Fatalf("v2.10 HygonResourcePrefix() = %q, want empty", got)
		}
		if got := snap.ResourceNames["DCU"].Count; got != "hygon.com/dcunum" {
			t.Fatalf("v2.10 DCU count = %q, want hygon.com/dcunum", got)
		}
	})
}
