package hygon

import (
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
)

type inventoryDialect struct {
	hcu bool
}

type allocationDialect struct {
	selectors Selectors
}

// NewHCUDialect returns the InventoryDialect for Hygon HCU nodes.
func NewHCUDialect() provider.InventoryDialect {
	return inventoryDialect{hcu: true}
}

// NewDCUDialect returns the InventoryDialect for legacy Hygon DCU nodes.
func NewDCUDialect() provider.InventoryDialect {
	return inventoryDialect{hcu: false}
}

// NewAllocationDialect returns the unified AllocationDialect for Hygon Pods,
// applying primary-first prefix selection and alias fallback without double-counting.
func NewAllocationDialect(selectors Selectors) provider.AllocationDialect {
	return allocationDialect{selectors: selectors}
}

func (d inventoryDialect) Name() string {
	if d.hcu {
		return HygonHCUDevice
	}
	return HygonDCUDevice
}

func (allocationDialect) Name() string {
	return HygonHCUDevice
}

func (inventoryDialect) CatalogResourceNames(_ *devicecatalog.Snapshot) []corev1.ResourceName {
	return nil
}

func (allocationDialect) CatalogResourceNames(catalog *devicecatalog.Snapshot) []corev1.ResourceName {
	if catalog == nil || !catalog.Loaded() {
		return nil
	}
	names, ok := catalog.ResourceNames[HygonDCUDevice]
	if !ok {
		return nil
	}
	var out []corev1.ResourceName
	for _, key := range []string{names.Count, names.Memory, names.Compute} {
		if key != "" {
			out = append(out, corev1.ResourceName(key))
		}
	}
	return out
}

func (d allocationDialect) ExtractPodAllocations(ctx provider.PodAllocationContext) provider.PodAllocationResult {
	choice := selectPodAllocation(ctx.Pod, ctx.Node, ctx.Catalog, d.selectors)
	if !choice.Found {
		return provider.PodAllocationResult{RecognizedAnnotationKeys: choice.RecognizedKeys}
	}
	if choice.Ambiguous {
		allocations := make([]podfacts.AllocationSnapshot, 0, 2)
		unreadable := make([]podfacts.UnreadableAllocation, 0, 2)
		for _, kind := range []string{HygonHCUDevice, HygonDCUDevice} {
			source := provider.NewFactAllocationSnapshot(ctx.Pod, kind)
			source.Source.State, source.Source.Reason = resourceview.Unknown, "unverified"
			source.HasAllocationEvidence = true
			allocations = append(allocations, source)
			unreadable = append(unreadable, podfacts.UnreadableAllocation{Provider: kind})
		}
		return provider.PodAllocationResult{
			Allocations:              allocations,
			UnreadableAllocations:    unreadable,
			RecognizedAnnotationKeys: choice.RecognizedKeys,
		}
	}
	countResource := ""
	if ctx.Catalog != nil && ctx.Catalog.Loaded() {
		countResource = ctx.Catalog.ResourceNames[HygonDCUDevice].Count
	}
	catalogPrefix := ctx.Catalog.HygonResourcePrefix()
	spec := provider.StandardAllocationSpec{
		Kind:          choice.Kind,
		AnnotationKey: choice.AnnotationKey,
		CountResource: countResource,
	}
	if choice.Kind == HygonHCUDevice {
		hcuRawIDs := hcuRegisteredRawIDs(ctx.Node, ctx.Catalog, d.selectors)
		normalize := func(rawID string) string {
			return normalizeHCUAllocationID(rawID, catalogPrefix, choice.KeyPrefix, hcuRawIDs)
		}
		spec.NormalizeID = normalize
		spec.EnrichRecord = func(_ *podfacts.AllocationSnapshot, record *podfacts.Allocation, _, _ int, device util.ContainerDevice) {
			record.RawDeviceID = device.UUID
			record.DeviceID = normalize(device.UUID)
		}
	} else {
		nonSlotIDs := nonSlotDCUDeviceIDs(ctx.Node, !d.selectors.MatchHCU(ctx.Node))
		spec.DecodeContainer = func(rawSlot, nodeName string) (util.ContainerDevices, error) {
			return decodeDCUAllocationSlot(rawSlot, "", nodeName, nonSlotIDs)
		}
		spec.NormalizeID = normalizeDCUAllocationID
	}
	out := provider.DecodeStandardPodAllocation(ctx, spec)
	out.RecognizedAnnotationKeys = choice.RecognizedKeys
	return out
}

func (d inventoryDialect) SelectorKey() string {
	return d.Name()
}

func (inventoryDialect) OwnsResource(_ string, _ *devicecatalog.Snapshot) bool {
	return false
}

func (d inventoryDialect) OwnsRegistrationAnnotation(key string, catalog *devicecatalog.Snapshot) bool {
	if d.hcu {
		configuredKey, _ := configuredRegistrationAnnotation(catalog)
		return key == HCURegisterAnnos || key == configuredKey
	}
	return key == RegisterAnnos
}

func selectorMatchesNode(selectors map[string]labels.Selector, key string, node *corev1.Node) bool {
	if node == nil {
		return false
	}
	selector, ok := selectors[key]
	return ok && selector != nil && selector.Matches(labels.Set(node.Labels))
}

func (d inventoryDialect) ExtractNodeWithSelectors(node *corev1.Node, catalog *devicecatalog.Snapshot, selectors map[string]labels.Selector, logger *log.Helper, at time.Time) provider.NodeInventory {
	hcuSelected := selectorMatchesNode(selectors, HygonHCUDevice, node)
	dcuSelected := selectorMatchesNode(selectors, HygonDCUDevice, node)
	dcuContends := dcuSelectorContends(selectors[HygonDCUDevice], node)
	return d.extractNode(node, catalog, hcuSelected, dcuSelected, dcuContends, logger, at)
}

func (d inventoryDialect) ExtractNode(node *corev1.Node, catalog *devicecatalog.Snapshot, selected bool, logger *log.Helper, at time.Time) provider.NodeInventory {
	if d.hcu {
		return d.extractNode(node, catalog, selected, false, false, logger, at)
	}
	return d.extractNode(node, catalog, false, selected, selected, logger, at)
}

func (d inventoryDialect) extractNode(node *corev1.Node, catalog *devicecatalog.Snapshot, hcuSelected, dcuSelected, dcuContends bool, _ *log.Helper, _ time.Time) provider.NodeInventory {
	annoKey := RegisterAnnos
	idPrefix := "DCU-"
	priority := 0
	selected := dcuSelected
	if d.hcu {
		var ok bool
		annoKey, idPrefix, ok = resolveHCURegistration(node, catalog, hcuSelected, dcuContends)
		if !ok {
			return provider.NodeInventory{}
		}
		priority = 1
		selected = true
	} else if !resolveDCURegistration(node, catalog, dcuSelected, hcuSelected, dcuContends) {
		return provider.NodeInventory{}
	}
	providerName := d.Name()
	return provider.DecodeAnnotationInventory(
		node,
		selected,
		providerName,
		annoKey,
		func(raw string) ([]util.RegistrationDevice, error) {
			return registrationFacts(raw, node.Name, d.hcu, idPrefix, !d.hcu && !hcuSelected)
		},
		func(reg util.RegistrationDevice) resourceview.Device {
			dev := provider.NewRegistrationDevice(node, catalog, providerName, "hygon", providerName, reg, HygonDCUDevice)
			provider.SetPercentCompute(&dev, reg)
			if d.hcu {
				dev.Identity.DeviceID = reg.Device.AliasId
			}
			serial, _ := BoardSerial(providerName, dev.Identity.DeviceID)
			dev.Physical = resourceview.PhysicalAssociation{
				Domain:   "hygon-board",
				BoardKey: serial,
				Priority: priority,
			}
			if d.hcu {
				if reg.Device.RegistrationID != "" && reg.Device.RegistrationID != dev.Identity.DeviceID {
					dev.BindingAliases = append(dev.BindingAliases, reg.Device.RegistrationID)
				}
			} else if reg.Device.AliasId != "" && reg.Device.AliasId != dev.Identity.DeviceID {
				dev.BindingAliases = append(dev.BindingAliases, reg.Device.AliasId)
			}
			return dev
		},
	)
}
