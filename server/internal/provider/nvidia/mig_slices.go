package nvidia

import (
	"math"
	"sort"
	"strings"

	"vgpu/internal/biz"
	"vgpu/internal/provider/util"
)

const maxMigPlacementSlots = 32

// MigComputeSpec holds verified hardware compute slice geometry derived solely
// from HAMi's registered migProfiles for one physical MIG GPU.
type MigComputeSpec struct {
	TotalSlices int32
	ByProfile   map[string]int32
	Placements  map[string][]util.MigPlacement
}

// NormalizeMigProfile removes an optional leading "MIG " prefix emitted by DCGM 4.x
// without guessing or rewriting profile names.
func NormalizeMigProfile(name string) string {
	trimmed := strings.TrimSpace(name)
	if len(trimmed) >= 4 && strings.EqualFold(trimmed[:4], "MIG ") {
		trimmed = strings.TrimSpace(trimmed[4:])
	}
	return trimmed
}

// HasPlacement reports whether (start, size) is an exact registered placement
// for the named MIG profile.
func (s MigComputeSpec) HasPlacement(profile string, start, size int32) bool {
	if start < 0 || size <= 0 {
		return false
	}
	norm := NormalizeMigProfile(profile)
	for _, p := range s.Placements[norm] {
		if int32(p.Start) == start && int32(p.Size) == size {
			return true
		}
	}
	return false
}

// SliceCount returns the verified compute slice count for a MIG profile name.
func (s MigComputeSpec) SliceCount(profile string) (int32, bool) {
	n, ok := s.ByProfile[NormalizeMigProfile(profile)]
	return n, ok && n > 0
}

// MigPlacementMask encodes [start, start+size) into a 32-bit slot mask.
func MigPlacementMask(start, size int32) (uint32, bool) {
	return biz.MigPlacementMask(start, size)
}

// VerifiedMigComputeSlices derives the whole-card compute slice denominator D
// and per-profile slice counts strictly from registered migProfiles.
//
// It requires conservative mutual corroboration so a truncated allowlist or
// partial NVML probe never produces a shrunk denominator:
//   - every registered profile has positive sliceCount and valid placements;
//   - a maximum profile with sliceCount == D has core == 100 and a placement
//     starting at 0 spanning the full registered placement extent [0, maxEnd);
//   - at least one 1-slice profile has exactly D mutually-disjoint placements,
//     no 1-slice profile exceeds D disjoint placements, and deviceCount == D.
func VerifiedMigComputeSlices(profiles []util.MigProfile, deviceCount int32) (MigComputeSpec, bool) {
	if len(profiles) == 0 || deviceCount <= 0 {
		return MigComputeSpec{}, false
	}
	byProfile := make(map[string]int32, len(profiles))
	placements := make(map[string][]util.MigPlacement, len(profiles))
	var (
		maxSlice int32
		maxEnd   uint32
	)
	for _, p := range profiles {
		norm := NormalizeMigProfile(p.Name)
		if norm == "" || p.SliceCount == 0 || p.SliceCount > math.MaxInt32 || len(p.Placements) == 0 {
			return MigComputeSpec{}, false
		}
		sc := int32(p.SliceCount)
		if prev, exists := byProfile[norm]; exists && prev != sc {
			return MigComputeSpec{}, false
		}
		byProfile[norm] = sc
		if sc > maxSlice {
			maxSlice = sc
		}
		for _, pl := range p.Placements {
			if pl.Size == 0 || pl.Start > maxMigPlacementSlots || pl.Size > maxMigPlacementSlots || pl.Start+pl.Size > maxMigPlacementSlots {
				return MigComputeSpec{}, false
			}
			if end := pl.Start + pl.Size; end > maxEnd {
				maxEnd = end
			}
		}
		placements[norm] = append(placements[norm], p.Placements...)
	}
	if maxSlice <= 0 || maxEnd == 0 || deviceCount != maxSlice {
		return MigComputeSpec{}, false
	}

	hasFullAnchor := false
	hasMatchingOneSlice := false
	for _, p := range profiles {
		sc := int32(p.SliceCount)
		if sc == maxSlice {
			if p.Core != 100 {
				return MigComputeSpec{}, false
			}
			for _, pl := range p.Placements {
				if pl.Start == 0 && pl.Size == maxEnd {
					hasFullAnchor = true
					break
				}
			}
		}
		if sc == 1 {
			disjoint := maxDisjointPlacements(p.Placements)
			if disjoint > maxSlice {
				return MigComputeSpec{}, false
			}
			if disjoint == maxSlice {
				hasMatchingOneSlice = true
			}
		}
	}
	if !hasFullAnchor || !hasMatchingOneSlice {
		return MigComputeSpec{}, false
	}
	return MigComputeSpec{
		TotalSlices: maxSlice,
		ByProfile:   byProfile,
		Placements:  placements,
	}, true
}

// VerifiedBizMigComputeSlices adapts biz.MigProfile slices to VerifiedMigComputeSlices.
func VerifiedBizMigComputeSlices(profiles []biz.MigProfile, deviceCount int32) (MigComputeSpec, bool) {
	if len(profiles) == 0 || deviceCount <= 0 {
		return MigComputeSpec{}, false
	}
	converted := make([]util.MigProfile, 0, len(profiles))
	for _, p := range profiles {
		if p.SliceCount < 0 {
			return MigComputeSpec{}, false
		}
		up := util.MigProfile{
			Name:       p.Name,
			MemoryMB:   p.MemoryMB,
			SliceCount: uint32(p.SliceCount),
			Core:       p.Core,
			Placements: make([]util.MigPlacement, 0, len(p.Placements)),
		}
		for _, pl := range p.Placements {
			if pl.Start < 0 || pl.Size <= 0 {
				return MigComputeSpec{}, false
			}
			up.Placements = append(up.Placements, util.MigPlacement{
				Start: uint32(pl.Start),
				Size:  uint32(pl.Size),
			})
		}
		converted = append(converted, up)
	}
	return VerifiedMigComputeSlices(converted, deviceCount)
}

func maxDisjointPlacements(placements []util.MigPlacement) int32 {
	if len(placements) == 0 {
		return 0
	}
	sorted := make([]util.MigPlacement, len(placements))
	copy(sorted, placements)
	sort.Slice(sorted, func(i, j int) bool {
		ei := sorted[i].Start + sorted[i].Size
		ej := sorted[j].Start + sorted[j].Size
		if ei != ej {
			return ei < ej
		}
		return sorted[i].Start < sorted[j].Start
	})
	var (
		count int32
		end   uint32
	)
	for _, p := range sorted {
		if p.Start >= end {
			count++
			end = p.Start + p.Size
		}
	}
	return count
}
