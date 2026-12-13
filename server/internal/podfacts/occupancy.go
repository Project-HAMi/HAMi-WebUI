package podfacts

import (
	"math/big"
	"sort"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	"vgpu/internal/resourceview"
)

type Occupancy struct {
	NodeUID                          types.UID
	PodUID                           types.UID
	Source, Node, Resource, DeviceID string
	Quantities                       map[string]Quantity
	PlacementMask                    uint32
	PlacementConflict                bool
	Complete                         bool
}
type occupancyKey struct {
	source, node, resource, device string
	nodeUID                        types.UID
}

// EffectiveOccupancies computes only explicitly selected Pod-lifetime sources.
// It never calculates DRA persistent-claim occupancy by summing Pod consumers.
func EffectiveOccupancies(f *Facts) []Occupancy {
	result := []Occupancy{}
	if f == nil || f.Terminal {
		return result
	}
	groups := map[occupancyKey]map[string]bool{}
	containers := make([]Container, 0, len(f.Containers))
	for _, c := range f.Containers {
		if c.Kind == Ephemeral || (c.Kind == Init && f.InitUsageReleased) {
			continue
		}
		containers = append(containers, c)
		for _, set := range c.Allocations {
			for _, r := range set.Records {
				k := occupancyKey{set.Source.Source, r.Node, r.Resource, r.DeviceID, r.NodeUID}
				if groups[k] == nil {
					groups[k] = map[string]bool{}
				}
				for field := range r.Quantities {
					groups[k][field] = true
				}
			}
		}
	}
	keys := make([]occupancyKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.source != b.source {
			return a.source < b.source
		}
		if a.node != b.node {
			return a.node < b.node
		}
		if a.resource != b.resource {
			return a.resource < b.resource
		}
		if a.device != b.device {
			return a.device < b.device
		}
		return a.nodeUID < b.nodeUID
	})
	for _, key := range keys {
		row := Occupancy{PodUID: f.Metadata.UID, Source: key.source, Node: key.node, NodeUID: key.nodeUID, Resource: key.resource, DeviceID: key.device, Quantities: map[string]Quantity{}, Complete: len(groups[key]) > 0}
		for field := range groups[key] {
			values := map[string]resource.Quantity{}
			ratValues := map[string]*big.Rat{}
			useRat := false
			unit := ""
			valid := key.nodeUID != "" && key.node != "" && key.device != "" && key.resource != ""
			for _, c := range containers {
				sum := resource.MustParse("0")
				ratSum := new(big.Rat)
				found := false
				for _, set := range c.Allocations {
					if set.Source.Source != key.source {
						continue
					}
					found = true
					if !set.Complete || set.Source.State != resourceview.Known || set.Accounting != AccountingPodPeak {
						valid = false
					}
					for _, r := range set.Records {
						if r.NodeUID != key.nodeUID || r.Node != key.node || r.Resource != key.resource || r.DeviceID != key.device {
							continue
						}
						q, exists := r.Quantities[field]
						if !exists || q.Value == nil || q.State == nil || q.State.State != resourceview.Known || q.Unit == "" {
							valid = false
							continue
						}
						if unit != "" && unit != q.Unit {
							valid = false
						}
						unit = q.Unit
						if q.Exact != nil {
							useRat = true
						}
						if rVal, ok := q.Rat(); ok {
							ratSum.Add(ratSum, rVal)
						} else {
							valid = false
						}
						sum.Add(*q.Value)
					}
				}
				if !found {
					valid = false
				}
				values[c.Key.Name] = sum
				ratValues[c.Key.Name] = ratSum
			}
			state := unknown(key.source, "pod")
			if !valid {
				row.Complete = false
				row.Quantities[field] = Quantity{Unit: unit, State: state}
				continue
			}
			// Running native sidecars accumulate in original init order. Each normal
			// init overlaps preceding sidecars, then application containers overlap all.
			init := []Container{}
			if useRat {
				sidecars, peak, apps := new(big.Rat), new(big.Rat), new(big.Rat)
				for _, c := range containers {
					switch c.Kind {
					case Init, NativeSidecar:
						init = append(init, c)
					case Regular:
						apps.Add(apps, ratValues[c.Key.Name])
					}
				}
				sort.Slice(init, func(i, j int) bool { return init[i].Index < init[j].Index })
				for _, c := range init {
					q := ratValues[c.Key.Name]
					if c.Kind == NativeSidecar {
						sidecars.Add(sidecars, q)
						if sidecars.Cmp(peak) > 0 {
							peak.Set(sidecars)
						}
					} else {
						phase := new(big.Rat).Add(sidecars, q)
						if phase.Cmp(peak) > 0 {
							peak.Set(phase)
						}
					}
				}
				apps.Add(apps, sidecars)
				if apps.Cmp(peak) > 0 {
					peak.Set(apps)
				}
				row.Quantities[field] = resourceview.NewRatQuantity(peak, unit, known(key.source, "pod"))
				continue
			}
			sidecars, peak, apps := resource.MustParse("0"), resource.MustParse("0"), resource.MustParse("0")
			for _, c := range containers {
				switch c.Kind {
				case Init, NativeSidecar:
					init = append(init, c)
				case Regular:
					apps.Add(values[c.Key.Name])
				}
			}
			sort.Slice(init, func(i, j int) bool { return init[i].Index < init[j].Index })
			for _, c := range init {
				q := values[c.Key.Name]
				if c.Kind == NativeSidecar {
					sidecars.Add(q)
					if sidecars.Cmp(peak) > 0 {
						peak = sidecars.DeepCopy()
					}
				} else {
					phase := sidecars.DeepCopy()
					phase.Add(q)
					if phase.Cmp(peak) > 0 {
						peak = phase
					}
				}
			}
			apps.Add(sidecars)
			if apps.Cmp(peak) > 0 {
				peak = apps
			}
			row.Quantities[field] = Quantity{Value: &peak, Unit: unit, State: known(key.source, "pod")}
		}
		// Track concurrent hardware placement masks (e.g. MIG) per active Pod phase
		// so overlapping placements invalidate discrete-slice totals while sequential
		// init-to-app reuse does not create false conflicts.
		cMasks := make(map[string]uint32, len(containers))
		var initPhase []Container
		var sidecarMask, appMask, unionMask uint32
		for _, c := range containers {
			var cm uint32
			for _, set := range c.Allocations {
				if set.Source.Source != key.source {
					continue
				}
				for _, r := range set.Records {
					if r.NodeUID != key.nodeUID || r.Node != key.node || r.Resource != key.resource || r.DeviceID != key.device || r.PlacementMask == 0 {
						continue
					}
					if cm&r.PlacementMask != 0 {
						row.PlacementConflict = true
					}
					cm |= r.PlacementMask
				}
			}
			cMasks[c.Key.Name] = cm
			unionMask |= cm
			switch c.Kind {
			case Init, NativeSidecar:
				initPhase = append(initPhase, c)
			case Regular:
				if appMask&cm != 0 {
					row.PlacementConflict = true
				}
				appMask |= cm
			}
		}
		sort.Slice(initPhase, func(i, j int) bool { return initPhase[i].Index < initPhase[j].Index })
		for _, c := range initPhase {
			cm := cMasks[c.Key.Name]
			if c.Kind == NativeSidecar {
				if sidecarMask&cm != 0 {
					row.PlacementConflict = true
				}
				sidecarMask |= cm
			} else if sidecarMask&cm != 0 {
				row.PlacementConflict = true
			}
		}
		if sidecarMask&appMask != 0 {
			row.PlacementConflict = true
		}
		row.PlacementMask = unionMask
		result = append(result, row)
	}
	return result
}
