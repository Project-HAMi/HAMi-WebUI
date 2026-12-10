package devicecatalog

import "strings"

type builtinResourceSpec struct {
	name               string
	schedulingFallback bool
	displayMeta        *ResourceMeta
}

// Built-in scheduling fallback resource keys and verified display units used when
// HAMi device-config is absent or additive with scheduling.resource_names.
// Provider inventory ownership (provider/registry) and unloaded-catalog dialect
// matching (e.g. nvidia.com/gpu.shared) stay in their own packages by design.
var builtinResourceSpecs = []builtinResourceSpec{
	{
		name:               "nvidia.com/gpu",
		schedulingFallback: true,
		displayMeta:        &ResourceMeta{Kind: "count", Vendor: "NVIDIA"},
	},
	{
		name:               "nvidia.com/gpucores",
		schedulingFallback: true,
		displayMeta:        &ResourceMeta{Kind: "core", Unit: "%", Vendor: "NVIDIA"},
	},
	{
		name:               "nvidia.com/gpumem",
		schedulingFallback: true,
		displayMeta:        &ResourceMeta{Kind: "memory", Unit: "MiB", Vendor: "NVIDIA"},
	},
	{
		name:               "nvidia.com/gpumem-percentage",
		schedulingFallback: true,
		displayMeta:        &ResourceMeta{Kind: "memory_percentage", Unit: "%", Vendor: "NVIDIA"},
	},
	{
		name:               "amd.com/gpu",
		schedulingFallback: false,
	},
}

var (
	defaultSchedulingFallbackNames = func() []string {
		out := make([]string, 0, len(builtinResourceSpecs))
		for _, spec := range builtinResourceSpecs {
			if spec.schedulingFallback {
				out = append(out, spec.name)
			}
		}
		return out
	}()

	builtinNativeAcceleratorNames = func() []string {
		out := make([]string, 0, len(builtinResourceSpecs))
		for _, spec := range builtinResourceSpecs {
			out = append(out, spec.name)
		}
		return out
	}()

	builtinResourceByName = func() map[string]builtinResourceSpec {
		m := make(map[string]builtinResourceSpec, len(builtinResourceSpecs))
		for _, spec := range builtinResourceSpecs {
			m[spec.name] = spec
		}
		return m
	}()
)

// DefaultSchedulingFallbackNames returns the default NVIDIA HAMi extended
// resource keys retained when HAMi device-config is unavailable or additive
// with operator-configured scheduling.resource_names (matching values.yaml).
func DefaultSchedulingFallbackNames() []string {
	return append([]string(nil), defaultSchedulingFallbackNames...)
}

// BuiltinNativeAcceleratorNames returns the built-in NVIDIA/AMD scheduling and
// native device plugin resource names recognized even without HAMi device-config.
func BuiltinNativeAcceleratorNames() []string {
	return append([]string(nil), builtinNativeAcceleratorNames...)
}

// IsBuiltinDynamicAcceleratorResource reports whether name matches a standard
// prefix-based native accelerator resource (such as NVIDIA MIG profiles or
// AMD partitioned GPU resources). Used only for candidate recognition, never
// to assume whole-card or unit semantics.
func IsBuiltinDynamicAcceleratorResource(name string) bool {
	return (strings.HasPrefix(name, "nvidia.com/mig-") && len(name) > len("nvidia.com/mig-")) ||
		(strings.HasPrefix(name, "amd.com/gpu-") && len(name) > len("amd.com/gpu-"))
}

// IsBuiltinNativeAcceleratorResource reports whether name is one of the
// standard Kubernetes native accelerator resource names or dynamic prefixes.
func IsBuiltinNativeAcceleratorResource(name string) bool {
	if _, ok := builtinResourceByName[name]; ok {
		return true
	}
	return IsBuiltinDynamicAcceleratorResource(name)
}

// LookupFallbackResource resolves verified display metadata for standard
// built-in resources only when not explicitly mapped by a loaded device-config.
// Prefix-based resources (MIG profiles, AMD aliases) intentionally stay raw.
func LookupFallbackResource(name string) (ResourceMeta, bool) {
	if spec, ok := builtinResourceByName[name]; ok && spec.displayMeta != nil {
		return *spec.displayMeta, true
	}
	return ResourceMeta{}, false
}
