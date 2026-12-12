package resourceview

import (
	"math/big"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

type OccupancyTotal struct {
	Sum     resource.Quantity
	Rat     *big.Rat
	Unknown int
}

func (total *OccupancyTotal) add(q Quantity) {
	if r, ok := q.Rat(); ok {
		if total.Rat == nil {
			total.Rat = new(big.Rat)
		}
		total.Rat.Add(total.Rat, r)
		if q.Value != nil {
			total.Sum.Add(q.Value.DeepCopy())
		}
	} else {
		total.Unknown++
	}
}

// RatValue returns a defensive copy of the accumulated exact rational sum (0 when empty).
func (total OccupancyTotal) RatValue() *big.Rat {
	if total.Rat != nil {
		return new(big.Rat).Set(total.Rat)
	}
	copied := total.Sum.DeepCopy()
	if r, ok := new(big.Rat).SetString(copied.AsDec().String()); ok {
		return r
	}
	return new(big.Rat)
}

// Float64 converts the accumulated total to float64 at the output boundary.
func (total OccupancyTotal) Float64() float64 {
	if total.Rat != nil {
		v, _ := total.Rat.Float64()
		return v
	}
	return total.Sum.AsApproximateFloat64()
}

type OccupancyTotals struct{ Slots, Compute, Memory OccupancyTotal }

// Occupancy sums the effective allocations of distinct Pods on one configured
// physical card. Multiple scheduling authorities cannot be combined.
func (g PhysicalGroup) Occupancy() (OccupancyTotals, bool) {
	if len(g.Members) != 1 {
		return OccupancyTotals{}, false
	}
	device := &g.Members[0]
	coverage := device.AllocationCoverage
	if device.Configured == nil || !*device.Configured || coverage == nil || !coverage.Complete || ValidateCoverage(coverage) != nil || int(coverage.Observed) != len(device.EffectiveOccupancies) {
		return OccupancyTotals{}, false
	}
	var totals OccupancyTotals
	type key struct {
		source string
		uid    types.UID
	}
	seen := make(map[key]struct{}, len(device.EffectiveOccupancies))
	var (
		usedMask          uint32
		placementConflict bool
	)
	for _, o := range device.EffectiveOccupancies {
		k := key{o.Source, o.PodUID}
		if o.Source == "" || o.PodUID == "" || o.Device != device.Identity {
			return OccupancyTotals{}, false
		}
		if _, duplicate := seen[k]; duplicate {
			return OccupancyTotals{}, false
		}
		seen[k] = struct{}{}
		if o.PlacementConflict || (o.PlacementMask != 0 && usedMask&o.PlacementMask != 0) {
			placementConflict = true
		}
		usedMask |= o.PlacementMask
		totals.Slots.add(o.SlotsAllocated)
		totals.Compute.add(o.ComputeAllocatedShare)
		totals.Memory.add(o.MemoryAllocatedBytes)
	}
	if device.ComputeSlicesTotal > 0 {
		if placementConflict || totals.Compute.RatValue().Cmp(big.NewRat(1, 1)) > 0 {
			totals.Compute.Unknown++
		}
	}
	return totals, true
}
