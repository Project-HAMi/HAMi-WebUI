package metax

import (
	"fmt"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
)

const (
	metaxProviderName = "Metax"
	metaxBoardDomain  = "metax-board"
	metaxVCoreKey     = "metax-tech.com/vcore"
	metaxVMemoryKey   = "metax-tech.com/vmemory"
)

type sgpuDialect struct{}

// NewSGPUDialect returns the InventoryDialect for MetaX GPU and sGPU nodes.
func NewSGPUDialect() provider.InventoryDialect {
	return sgpuDialect{}
}

// NewAllocationDialect returns the AllocationDialect for MetaX GPU and sGPU Pods.
func NewAllocationDialect() provider.AllocationDialect {
	return sgpuDialect{}
}

func (sgpuDialect) Name() string        { return metaxProviderName }
func (sgpuDialect) SelectorKey() string { return metaxProviderName }

func (sgpuDialect) CatalogResourceNames(catalog *devicecatalog.Snapshot) []corev1.ResourceName {
	if catalog == nil || !catalog.Loaded() {
		return nil
	}
	var names []corev1.ResourceName
	seen := map[string]bool{}
	for _, kind := range []string{MetaxGPUDevice, MetaxSGPUDevice} {
		entry := catalog.ResourceNames[kind]
		for _, key := range []string{entry.Count, entry.Memory, entry.Compute, entry.MemoryPercentage} {
			if key != "" && !seen[key] {
				seen[key] = true
				names = append(names, corev1.ResourceName(key))
			}
		}
	}
	return names
}

func (sgpuDialect) ExtractPodAllocations(ctx provider.PodAllocationContext) provider.PodAllocationResult {
	var merged provider.PodAllocationResult
	nativeCountKey := ""
	sgpuCountKey := ""
	if ctx.Catalog != nil && ctx.Catalog.Loaded() {
		nativeCountKey = ctx.Catalog.ResourceNames[MetaxGPUDevice].Count
		sgpuCountKey = ctx.Catalog.ResourceNames[MetaxSGPUDevice].Count
	}
	specs := []struct {
		kind          string
		fallbackKey   string
		countResource string
		clearDeviceID bool
		clearMemory   bool
	}{
		{kind: MetaxGPUDevice, fallbackKey: "hami.io/metax-gpu-devices-allocated", countResource: nativeCountKey, clearMemory: true},
		{kind: MetaxSGPUDevice, fallbackKey: "hami.io/metax-sgpu-devices-allocated", countResource: sgpuCountKey, clearDeviceID: true},
	}
	for _, spec := range specs {
		key := util.SupportDevices[spec.kind]
		if key == "" {
			key = spec.fallbackKey
		}
		clearID := spec.clearDeviceID
		clearMem := spec.clearMemory
		var enrich func(source *podfacts.AllocationSnapshot, record *podfacts.Allocation, slot, index int, device util.ContainerDevice)
		if clearID || clearMem {
			enrich = func(_ *podfacts.AllocationSnapshot, record *podfacts.Allocation, _, _ int, _ util.ContainerDevice) {
				if clearID {
					// Requires separately verified inventory association, not telemetry arithmetic.
					record.DeviceID = ""
				}
				if clearMem {
					// HAMi native MetaX hardcodes 65536 MiB as a scheduler placeholder;
					// isolate it so whole-card allocations never pollute memory ratios.
					record.Quantities["memory"] = podfacts.Quantity{
						Unit:  "bytes",
						State: provider.UnknownState("hami_annotation", "container", "placeholder_memory"),
					}
				}
			}
		}
		part := provider.DecodeStandardPodAllocation(ctx, provider.StandardAllocationSpec{
			Kind:               spec.kind,
			AnnotationKey:      key,
			CountResource:      spec.countResource,
			UnreadableProvider: metaxProviderName,
			DecodeContainer: func(rawSlot, _ string) (util.ContainerDevices, error) {
				return util.DecodeMetaxContainerDevices(rawSlot)
			},
			EnrichRecord: enrich,
		})
		merged.Allocations = append(merged.Allocations, part.Allocations...)
		merged.UnreadableAllocations = append(merged.UnreadableAllocations, part.UnreadableAllocations...)
		merged.RecognizedAnnotationKeys = append(merged.RecognizedAnnotationKeys, part.RecognizedAnnotationKeys...)
		merged.ResourceNames = append(merged.ResourceNames, part.ResourceNames...)
	}
	return merged
}

func (sgpuDialect) OwnsResource(name string, catalog *devicecatalog.Snapshot) bool {
	if name == MeteaxDevice || name == MeteaxSDevice || name == metaxVCoreKey || name == metaxVMemoryKey {
		return true
	}
	if catalog == nil || !catalog.Loaded() {
		return false
	}
	for _, kind := range []string{MetaxGPUDevice, MetaxSGPUDevice} {
		entry := catalog.ResourceNames[kind]
		if name == entry.Count || name == entry.Memory || name == entry.Compute || name == entry.MemoryPercentage {
			return true
		}
	}
	return false
}

func (sgpuDialect) OwnsRegistrationAnnotation(key string, _ *devicecatalog.Snapshot) bool {
	return key == MetaxSDeviceAnno
}

type nativeMetaXPlan struct {
	countKey   string
	count      int64
	configured bool
	invalid    bool
}

func resolveNativeMetaXCapacity(node *corev1.Node, catalog *devicecatalog.Snapshot) (nativeMetaXPlan, bool) {
	if node == nil {
		return nativeMetaXPlan{}, false
	}
	countKey := MeteaxDevice
	configured := false
	if catalog != nil && catalog.Loaded() {
		if names, ok := catalog.ResourceNames[MetaxGPUDevice]; ok && strings.TrimSpace(names.Count) != "" {
			countKey = strings.TrimSpace(names.Count)
			configured = true
		}
	}
	q, hasCap := node.Status.Capacity[corev1.ResourceName(countKey)]
	allocQ, hasAlloc := node.Status.Allocatable[corev1.ResourceName(countKey)]
	if (!hasCap || q.Sign() == 0) && (!hasAlloc || allocQ.Sign() == 0) {
		return nativeMetaXPlan{}, false
	}
	if !hasCap || q.Sign() <= 0 {
		return nativeMetaXPlan{countKey: countKey, configured: configured, invalid: true}, true
	}
	v, ok := q.AsInt64()
	if !ok || v <= 0 || q.Cmp(*resource.NewQuantity(v, resource.DecimalSI)) != 0 {
		return nativeMetaXPlan{countKey: countKey, configured: configured, invalid: true}, true
	}
	return nativeMetaXPlan{
		countKey:   countKey,
		count:      v,
		configured: configured,
	}, true
}

func (sgpuDialect) ExtractNode(node *corev1.Node, catalog *devicecatalog.Snapshot, selected bool, _ *log.Helper, _ time.Time) provider.NodeInventory {
	inv := provider.DecodeAnnotationInventory(
		node,
		selected,
		metaxProviderName,
		MetaxSDeviceAnno,
		SGPURegistrationFacts,
		func(reg util.RegistrationDevice) resourceview.Device {
			dev := provider.NewRegistrationDevice(node, catalog, metaxProviderName, "metax", MetaxSGPUDevice, reg)
			dev.Physical = resourceview.PhysicalAssociation{
				Domain:   metaxBoardDomain,
				BoardKey: reg.Device.ID,
				Priority: 1,
			}
			uuid := reg.Device.ID
			dev.UUID = &uuid
			dev.States["uuid"] = provider.KnownState("node_registration", "device")
			dev.AllocationSource = MetaxSGPUDevice
			dev.RequireVerifiedRawBinding = true
			provider.SetPercentCompute(&dev, reg)
			return dev
		},
	)
	if !selected || node == nil {
		return inv
	}
	plan, found := resolveNativeMetaXCapacity(node, catalog)
	if !found {
		return inv
	}
	source := &viewv1.SourceState{Source: "hami_registration:" + MetaxGPUDevice, State: resourceview.Known}
	if plan.invalid {
		source.State, source.Reason = resourceview.Unknown, "unverified"
		inv.Sources = append(inv.Sources, source)
		return inv
	}
	inv.Sources = append(inv.Sources, source)
	resSource := "node_capacity"
	if plan.configured {
		resSource = "device_config_and_node_status"
	}
	for i := int64(0); i < plan.count; i++ {
		slotID := fmt.Sprintf("%s-metax-%d", node.Name, i)
		computeShare, _ := provider.ExactRatQuantity(1, 1, "share", "node_capacity", "device")
		dev := resourceview.Device{
			Identity: resourceview.DeviceIdentity{
				NodeUID:  node.UID,
				Node:     node.Name,
				Provider: metaxProviderName,
				DeviceID: slotID,
			},
			Physical: resourceview.PhysicalAssociation{
				Domain:   metaxBoardDomain,
				BoardKey: "",
				Priority: 0,
			},
			Kind:             "physical",
			Vendor:           "metax",
			Mode:             ModeWhole,
			Resource:         plan.countKey,
			AllocationSource: MetaxGPUDevice,
			ResourceKeys:     []string{plan.countKey},
			SlotsCapacity: resourceview.Quantity{
				Value: resource.NewQuantity(1, resource.DecimalSI),
				Unit:  "slots",
				State: provider.KnownState("node_capacity", "device"),
			},
			ComputeCapacityShare: computeShare,
			// Native MetaX capacity does not publish board VRAM; never substitute HAMi's 65536 MiB placeholder.
			MemoryCapacityBytes: provider.UnknownQuantity("bytes", "node_capacity", "device", "unverified"),
			MemoryPhysicalBytes: provider.UnknownQuantity("bytes", "telemetry", "device", "unverified"),
			MemoryUsedBytes:     provider.UnknownQuantity("bytes", "telemetry", "device", "unverified"),
			UtilizationRatio:    provider.UnknownQuantity("ratio", "telemetry", "device", "unverified"),
			Sources:             []*viewv1.SourceState{{Source: "hami_registration:" + MetaxGPUDevice, State: resourceview.Known}},
			States: map[string]*viewv1.FieldState{
				"kind":       provider.KnownState("node_capacity", "device"),
				"model":      provider.UnknownState("node_capacity", "device", "unverified"),
				"mode":       provider.KnownState("node_capacity", "device"),
				"health":     provider.UnknownState("node_capacity", "device", "unverified"),
				"uuid":       provider.UnknownState("node_capacity", "device", "unverified"),
				"resource":   provider.KnownState(resSource, "device"),
				"configured": provider.UnknownState("device_config", "device", "missing_config"),
			},
		}
		if plan.configured {
			configured := true
			dev.Configured = &configured
			dev.States["configured"] = provider.KnownState("device_config", "device")
		}
		inv.Devices = append(inv.Devices, dev)
	}
	return inv
}
