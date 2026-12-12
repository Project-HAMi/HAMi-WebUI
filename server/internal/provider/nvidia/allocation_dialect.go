package nvidia

import (
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
)

func allocationAnnotationKey() string {
	if key := util.SupportDevices[NvidiaGPUDevice]; key != "" {
		return key
	}
	return SupportDevicesAnnos
}

// AlignPodAllocation restores omitted CPU-only slots in model-specific NVIDIA
// HAMi v2.10 allocations when configured GPU requests account for every row,
// and remaps compact containerIndex values in hami.io/vgpu-mig-allocations
// using the same slot mapping. The input informer Pod object stays untouched.
func AlignPodAllocation(pod *corev1.Pod, catalog *devicecatalog.Snapshot) *corev1.Pod {
	if pod == nil {
		return nil
	}
	key := allocationAnnotationKey()
	raw := pod.Annotations[key]
	n := len(pod.Spec.InitContainers) + len(pod.Spec.Containers)
	if !catalog.Loaded() || n < 2 || raw == "" {
		return pod
	}
	raw, terminated := strings.CutSuffix(raw, ";")
	if !terminated || strings.Count(raw, ";")+1 >= n {
		return pod
	}
	rows := strings.Split(raw, ";")
	slots := provider.RequestedSlots(pod, catalog.ResourceNames[NvidiaGPUDevice].Count)
	if len(rows) != len(slots) || slices.Contains(rows, "") {
		return pod
	}
	aligned := make([]string, n)
	for i, slot := range slots {
		aligned[slot] = rows[i]
	}
	cloned := *pod
	cloned.Annotations = maps.Clone(pod.Annotations)
	cloned.Annotations[key] = strings.Join(aligned, ";") + ";"
	if rawMig := pod.Annotations[MigAllocationsAnnotation]; rawMig != "" {
		if remapped, ok := remapCompactMigAllocations(rawMig, rows, slots); ok {
			cloned.Annotations[MigAllocationsAnnotation] = remapped
		}
	}
	return &cloned
}

func remapCompactMigAllocations(rawMig string, compactRows []string, slots []int) (string, bool) {
	if _, err := decodeMigAllocations(rawMig); err != nil {
		return "", false
	}
	var entries []migAllocation
	if err := json.Unmarshal([]byte(rawMig), &entries); err != nil || len(entries) == 0 {
		return "", false
	}
	rowDevices := make([]util.ContainerDevices, len(compactRows))
	for i, row := range compactRows {
		devs, err := util.DecodeContainerDevices(row, "")
		if err != nil {
			return "", false
		}
		rowDevices[i] = devs
	}
	changed := false
	for i := range entries {
		entry := &entries[i]
		if entry.ContainerIndex < 0 || entry.ContainerIndex >= len(slots) {
			return "", false
		}
		devs := rowDevices[entry.ContainerIndex]
		if entry.DeviceIndex < 0 || entry.DeviceIndex >= len(devs) {
			return "", false
		}
		rowUUID := devs[entry.DeviceIndex].UUID
		if parent, legacy := LegacyMigUUID(rowUUID); legacy {
			rowUUID = parent
		}
		if rowUUID != entry.GPUUUID {
			return "", false
		}
		mapped := slots[entry.ContainerIndex]
		if mapped != entry.ContainerIndex {
			entry.ContainerIndex = mapped
			changed = true
		}
	}
	if !changed {
		return "", false
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

// NewAllocationDialect returns the AllocationDialect for NVIDIA GPU Pods.
func NewAllocationDialect() provider.AllocationDialect {
	return inventoryDialect{}
}

func (inventoryDialect) CatalogResourceNames(_ *devicecatalog.Snapshot) []corev1.ResourceName {
	return nil
}

func (inventoryDialect) ExtractPodAllocations(ctx provider.PodAllocationContext) provider.PodAllocationResult {
	if ctx.Pod == nil {
		return provider.PodAllocationResult{}
	}
	key := allocationAnnotationKey()
	if _, exists := ctx.Pod.Annotations[key]; !exists {
		return provider.PodAllocationResult{}
	}
	pod := AlignPodAllocation(ctx.Pod, ctx.Catalog)
	ctx.Pod = pod

	countKey := ""
	if ctx.Catalog.Loaded() {
		countKey = ctx.Catalog.ResourceNames[NvidiaGPUDevice].Count
	}
	modes := map[string]string{}
	migSpecs := map[string]MigComputeSpec{}
	if ctx.Node != nil {
		registrations, _ := RegistrationFacts(ctx.Node.Annotations[RegisterAnnos], ctx.Logger)
		for _, registration := range registrations {
			if registration.Known["mode"] {
				modes[registration.Device.ID] = registration.Device.Mode
				if registration.Device.Mode == ModeMig {
					if spec, ok := VerifiedMigComputeSlices(registration.Device.MigProfiles, registration.Device.Count); ok {
						migSpecs[registration.Device.ID] = spec
					}
				}
			}
		}
	}
	// A requested mode is not proof of the actual allocation mode. Keep the raw
	// value, but resolve actual mode only from registration or MIG allocation evidence.
	modeEvidence := pod.DeepCopy()
	delete(modeEvidence.Annotations, VGPUModeAnnotation)
	gpuAllocations := ReadAllocations(modeEvidence, modes)

	return provider.DecodeStandardPodAllocation(ctx, provider.StandardAllocationSpec{
		Kind:          NvidiaGPUDevice,
		AnnotationKey: key,
		CountResource: countKey,
		NormalizeID: func(id string) string {
			if parent, legacy := LegacyMigUUID(id); legacy {
				return parent
			}
			return id
		},
		EnrichRecord: func(source *podfacts.AllocationSnapshot, record *podfacts.Allocation, slot, index int, device util.ContainerDevice) {
			if device.Type != NvidiaGPUDevice {
				source.Source.State, source.Source.Reason = resourceview.Unknown, "identity_conflict"
				source.Complete = false
			}
			gpu := gpuAllocations.Device(slot, index, device.UUID)
			record.DeviceID = gpu.UUID
			record.RawMode = pod.Annotations[VGPUModeAnnotation]
			if configured := modes[gpu.UUID]; configured != "" {
				record.ConfiguredMode = provider.FactString(configured)
				record.States["configuredMode"] = provider.KnownState("node_registration", "device")
			}
			_, legacyMIG := LegacyMigUUID(device.UUID)
			// Any card registered in MIG mode or carrying MIG evidence must clear the
			// raw integer core percentage first so rounded 15%/29%/43% profile cores
			// never leak when a MIG reservation is missing, invalid, or unverified.
			if modes[gpu.UUID] == ModeMig || modes[device.UUID] == ModeMig || gpu.Mode == ModeMig || legacyMIG {
				record.Quantities["compute"] = podfacts.Quantity{
					Unit:  "percent",
					State: provider.UnknownState("hami_annotation", "container", "mig_mode"),
				}
			}
			if gpu.Mode == ModeMig && (gpu.Profile != "" || legacyMIG) {
				record.AllocationMode = provider.FactString("mig")
				record.States["allocationMode"] = provider.KnownState("hami_annotation", "container")
				if !legacyMIG && gpu.Reason == "" && gpu.Profile != "" && gpu.Size > 0 && modes[gpu.UUID] == ModeMig {
					if spec, hasSpec := migSpecs[gpu.UUID]; hasSpec {
						if sliceCount, ok := spec.SliceCount(gpu.Profile); ok && spec.HasPlacement(gpu.Profile, gpu.Start, gpu.Size) {
							if mask, maskOK := MigPlacementMask(gpu.Start, gpu.Size); maskOK {
								record.Quantities["compute"] = resourceview.NewRatQuantity(
									big.NewRat(100*int64(sliceCount), int64(spec.TotalSlices)),
									"percent",
									provider.KnownState("hami_annotation_and_node_registration", "container"),
								)
								record.PlacementMask = mask
							}
						}
					}
				}
			}
			if gpu.Mode == ModeHamiCore && modes[device.UUID] == ModeHamiCore {
				record.AllocationMode = provider.FactString("soft")
				record.States["allocationMode"] = provider.KnownState("hami_annotation_and_node_registration", "container")
				unlimited := device.Usedcores == 0
				record.ComputeUnlimited = &unlimited
				record.States["computeUnlimited"] = provider.KnownState("hami_annotation_and_node_registration", "container")
				if unlimited {
					state := provider.UnknownState("hami_annotation_and_node_registration", "container", "unverified")
					state.Params = map[string]string{"unlimited": "true"}
					record.Quantities["compute"] = podfacts.Quantity{Unit: "percent", State: state}
				}
			}
			if gpu.Profile != "" {
				record.Template = provider.FactString(gpu.Profile)
				record.States["template"] = provider.KnownState("hami_annotation", "container")
			}
		},
	})
}
