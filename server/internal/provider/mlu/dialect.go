package mlu

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider"
	"vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
)

const ModeSMLU = "smlu"

type inventoryDialect struct{}

// NewDialect returns the InventoryDialect for Cambricon MLU resource pools.
func NewDialect() provider.InventoryDialect {
	return inventoryDialect{}
}

// NewAllocationDialect returns the AllocationDialect for Cambricon MLU Pods.
func NewAllocationDialect() provider.AllocationDialect {
	return inventoryDialect{}
}

func (inventoryDialect) Name() string        { return CambriconMLUDevice }
func (inventoryDialect) SelectorKey() string { return CambriconMLUDevice }

func (inventoryDialect) CatalogResourceNames(catalog *devicecatalog.Snapshot) []corev1.ResourceName {
	if catalog == nil || catalog.Cambricon == nil || !catalog.Loaded() {
		return nil
	}
	var names []corev1.ResourceName
	for _, name := range []string{
		catalog.Cambricon.ResourceCountName,
		catalog.Cambricon.ResourceMemoryName,
		catalog.Cambricon.ResourceCoreName,
	} {
		if name != "" {
			names = append(names, corev1.ResourceName(name))
		}
	}
	return names
}

func (inventoryDialect) ExtractPodAllocations(ctx provider.PodAllocationContext) provider.PodAllocationResult {
	countKey := ""
	if ctx.Catalog.Loaded() && ctx.Catalog.Cambricon != nil {
		countKey = ctx.Catalog.Cambricon.ResourceCountName
	}
	key := util.SupportDevices[CambriconMLUDevice]
	if key == "" {
		key = "hami.io/cambricon-mlu-devices-allocated"
	}
	return provider.DecodeStandardPodAllocation(ctx, provider.StandardAllocationSpec{
		Kind:          CambriconMLUDevice,
		AnnotationKey: key,
		CountResource: countKey,
	})
}

func (inventoryDialect) OwnsResource(name string, catalog *devicecatalog.Snapshot) bool {
	if strings.HasPrefix(name, CambriconResourcePrefix) &&
		(strings.HasSuffix(name, CambriconCoreResource) || strings.HasSuffix(name, CambriconMemResource)) {
		return true
	}
	if catalog == nil || catalog.Cambricon == nil || !catalog.Loaded() {
		return false
	}
	return name == catalog.Cambricon.ResourceCountName ||
		name == catalog.Cambricon.ResourceCoreName ||
		name == catalog.Cambricon.ResourceMemoryName
}

func (inventoryDialect) OwnsRegistrationAnnotation(string, *devicecatalog.Snapshot) bool {
	return false
}

type smluNodePlan struct {
	coreKey     string
	memKey      string
	countKey    string
	cards       int64
	perCardMiB  int64
	memoryExact bool
	configured  bool
	invalid     bool
}

func exactPositiveInt64(list corev1.ResourceList, key string) (value int64, present bool, valid bool) {
	if key == "" {
		return 0, false, true
	}
	q, ok := list[corev1.ResourceName(key)]
	if !ok {
		return 0, false, true
	}
	if q.Sign() == 0 {
		return 0, false, true
	}
	if q.Sign() < 0 {
		return 0, true, false
	}
	v, ok := q.AsInt64()
	if !ok || v <= 0 || q.Cmp(*resource.NewQuantity(v, resource.DecimalSI)) != 0 {
		return 0, true, false
	}
	return v, true, true
}

func hasPositiveResource(node *corev1.Node, key string) bool {
	if node == nil || key == "" {
		return false
	}
	rKey := corev1.ResourceName(key)
	if q, ok := node.Status.Capacity[rKey]; ok && q.Sign() > 0 {
		return true
	}
	if q, ok := node.Status.Allocatable[rKey]; ok && q.Sign() > 0 {
		return true
	}
	return false
}

// resolveSMLUCapacity derives physical MLU scheduling slots from Kubernetes Node
// capacity alone, matching HAMi v2.11.0 dynamic-SMLU semantics without guessing
// across ambiguous pairs, remainders, or real-mlu-counts conflicts.
func resolveSMLUCapacity(node *corev1.Node, catalog *devicecatalog.Snapshot) (smluNodePlan, bool) {
	if node == nil {
		return smluNodePlan{}, false
	}
	var (
		coreKey, memKey, countKey string
		vcore, vmem               int64
		configured                bool
	)
	if catalog != nil && catalog.Loaded() && catalog.Cambricon != nil &&
		(catalog.Cambricon.ResourceCoreName != "" || catalog.Cambricon.ResourceMemoryName != "") {
		coreKey = catalog.Cambricon.ResourceCoreName
		memKey = catalog.Cambricon.ResourceMemoryName
		countKey = catalog.Cambricon.ResourceCountName
		if !hasPositiveResource(node, coreKey) && !hasPositiveResource(node, memKey) {
			return smluNodePlan{}, false
		}
		if coreKey == "" || memKey == "" {
			return smluNodePlan{invalid: true}, true
		}
		configured = true
	} else {
		activeBase := ""
		for _, list := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
			for name, q := range list {
				if q.Sign() == 0 {
					continue
				}
				rest, ok := strings.CutPrefix(string(name), CambriconResourcePrefix)
				if !ok {
					continue
				}
				base, ok := strings.CutSuffix(rest, CambriconCoreResource)
				if !ok {
					base, ok = strings.CutSuffix(rest, CambriconMemResource)
				}
				if !ok || base == "" {
					continue
				}
				if activeBase != "" && activeBase != base {
					// Multiple active resource prefixes cannot prove a single board set
					// even when their numeric values happen to match.
					return smluNodePlan{invalid: true}, true
				}
				activeBase = base
			}
		}
		if activeBase == "" {
			return smluNodePlan{}, false
		}
		coreKey = CambriconResourcePrefix + activeBase + CambriconCoreResource
		memKey = CambriconResourcePrefix + activeBase + CambriconMemResource
	}
	var hasCore, okCore, hasMem, okMem bool
	vcore, hasCore, okCore = exactPositiveInt64(node.Status.Capacity, coreKey)
	vmem, hasMem, okMem = exactPositiveInt64(node.Status.Capacity, memKey)
	if !okCore || !okMem || !hasCore || !hasMem {
		return smluNodePlan{invalid: true}, true
	}

	if vcore <= 0 || vcore%100 != 0 {
		return smluNodePlan{invalid: true}, true
	}
	cards := vcore / 100
	realCount, hasReal, okReal := exactPositiveInt64(node.Status.Capacity, CambriconDeviceRealCount)
	if !okReal || (hasReal && realCount != cards) {
		return smluNodePlan{invalid: true}, true
	}

	var perCardMiB int64
	var memoryExact bool
	if vmem > 0 && vmem <= math.MaxInt64/CambriconMemoryFactor {
		totalMiB := vmem * CambriconMemoryFactor
		if totalMiB%cards == 0 {
			candidate := totalMiB / cards
			if candidate > 0 && candidate <= math.MaxInt32 && candidate <= math.MaxInt64/provider.BytesPerMiB {
				perCardMiB = candidate
				memoryExact = true
			}
		}
	}

	return smluNodePlan{
		coreKey:     coreKey,
		memKey:      memKey,
		countKey:    countKey,
		cards:       cards,
		perCardMiB:  perCardMiB,
		memoryExact: memoryExact,
		configured:  configured,
	}, true
}

func (inventoryDialect) ExtractNode(node *corev1.Node, catalog *devicecatalog.Snapshot, selected bool, _ *log.Helper, _ time.Time) provider.NodeInventory {
	if !selected || node == nil {
		return provider.NodeInventory{}
	}
	plan, found := resolveSMLUCapacity(node, catalog)
	if !found {
		return provider.NodeInventory{}
	}
	source := &viewv1.SourceState{Source: "hami_registration:" + CambriconMLUDevice, State: resourceview.Known}
	if plan.invalid {
		source.State, source.Reason = resourceview.Unknown, "unverified"
		return provider.NodeInventory{Sources: []*viewv1.SourceState{source}}
	}

	resourceKeys := []string{plan.coreKey, plan.memKey}
	if plan.countKey != "" && plan.countKey != plan.coreKey && plan.countKey != plan.memKey {
		resourceKeys = append(resourceKeys, plan.countKey)
	}
	devices := make([]resourceview.Device, 0, plan.cards)
	for i := int64(0); i < plan.cards; i++ {
		slotID := fmt.Sprintf("%s-cambricon-mlu-%d", node.Name, i)
		computeShare, _ := provider.ExactRatQuantity(1, 1, "share", "node_capacity", "device")
		memCap := provider.UnknownQuantity("bytes", "node_capacity", "device", "unverified")
		if plan.memoryExact {
			memCap = resourceview.Quantity{
				Value: resource.NewQuantity(plan.perCardMiB*provider.BytesPerMiB, resource.BinarySI),
				Unit:  "bytes",
				State: provider.KnownState("node_capacity", "device"),
			}
		}
		resSource := "node_capacity"
		if plan.configured {
			resSource = "device_config_and_node_status"
		}
		dev := resourceview.Device{
			Identity: resourceview.DeviceIdentity{
				NodeUID:  node.UID,
				Node:     node.Name,
				Provider: CambriconMLUDevice,
				DeviceID: slotID,
			},
			Kind:             "physical",
			Vendor:           "cambricon",
			Mode:             ModeSMLU,
			Resource:         plan.coreKey,
			AllocationSource: CambriconMLUDevice,
			ResourceKeys:     append([]string(nil), resourceKeys...),
			SlotsCapacity: resourceview.Quantity{
				Value: resource.NewQuantity(100, resource.DecimalSI),
				Unit:  "slots",
				State: provider.KnownState("node_capacity", "device"),
			},
			ComputeCapacityShare: computeShare,
			MemoryCapacityBytes:  memCap,
			MemoryPhysicalBytes:  provider.UnknownQuantity("bytes", "telemetry", "device", "unverified"),
			MemoryUsedBytes:      provider.UnknownQuantity("bytes", "telemetry", "device", "unverified"),
			UtilizationRatio:     provider.UnknownQuantity("ratio", "telemetry", "device", "unverified"),
			Sources:              []*viewv1.SourceState{{Source: "hami_registration:" + CambriconMLUDevice, State: resourceview.Known}},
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
		devices = append(devices, dev)
	}
	return provider.NodeInventory{
		Devices: devices,
		Sources: []*viewv1.SourceState{source},
	}
}
