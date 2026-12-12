package nvidia

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"vgpu/internal/provider/util"
)

func a100MigProfiles() []util.MigProfile {
	return []util.MigProfile{
		{
			Name: "1g.5gb", MemoryMB: 4864, Core: 15, SliceCount: 1,
			Placements: []util.MigPlacement{
				{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1},
				{Start: 3, Size: 1}, {Start: 4, Size: 1}, {Start: 5, Size: 1}, {Start: 6, Size: 1},
			},
		},
		{
			Name: "2g.10gb", MemoryMB: 9984, Core: 29, SliceCount: 2,
			Placements: []util.MigPlacement{{Start: 0, Size: 2}, {Start: 2, Size: 2}, {Start: 4, Size: 2}},
		},
		{
			Name: "3g.20gb", MemoryMB: 20096, Core: 43, SliceCount: 3,
			Placements: []util.MigPlacement{{Start: 0, Size: 4}, {Start: 4, Size: 4}},
		},
		{
			Name: "4g.20gb", MemoryMB: 20096, Core: 58, SliceCount: 4,
			Placements: []util.MigPlacement{{Start: 0, Size: 4}},
		},
		{
			Name: "7g.40gb", MemoryMB: 40320, Core: 100, SliceCount: 7,
			Placements: []util.MigPlacement{{Start: 0, Size: 8}},
		},
	}
}

func a30MigProfiles() []util.MigProfile {
	return []util.MigProfile{
		{
			Name: "1g.6gb", MemoryMB: 6144, Core: 25, SliceCount: 1,
			Placements: []util.MigPlacement{{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1}, {Start: 3, Size: 1}},
		},
		{
			Name: "2g.12gb", MemoryMB: 12288, Core: 50, SliceCount: 2,
			Placements: []util.MigPlacement{{Start: 0, Size: 2}, {Start: 2, Size: 2}},
		},
		{
			Name: "4g.24gb", MemoryMB: 24576, Core: 100, SliceCount: 4,
			Placements: []util.MigPlacement{{Start: 0, Size: 4}},
		},
	}
}

func TestVerifiedMigComputeSlices(t *testing.T) {
	t.Run("real A100 40GB verifies D=7", func(t *testing.T) {
		spec, ok := VerifiedMigComputeSlices(a100MigProfiles(), 7)
		if !ok || spec.TotalSlices != 7 {
			t.Fatalf("VerifiedMigComputeSlices(A100) = (%+v, %v), want D=7", spec, ok)
		}
		if n, ok := spec.SliceCount("MIG 3g.20gb"); !ok || n != 3 {
			t.Fatalf("SliceCount(MIG 3g.20gb) = (%d, %v), want (3, true)", n, ok)
		}
		if !spec.HasPlacement("3g.20gb", 4, 4) || spec.HasPlacement("3g.20gb", 2, 4) {
			t.Fatal("HasPlacement did not enforce exact registered placement")
		}
		// Never match unregistered profile aliases by numeric prefix.
		if _, ok := spec.SliceCount("7g.80gb"); ok {
			t.Fatal("unexpected prefix match for unregistered profile 7g.80gb")
		}
	})

	t.Run("A30 verifies D=4", func(t *testing.T) {
		spec, ok := VerifiedMigComputeSlices(a30MigProfiles(), 4)
		if !ok || spec.TotalSlices != 4 {
			t.Fatalf("VerifiedMigComputeSlices(A30) = (%+v, %v), want D=4", spec, ok)
		}
	})

	t.Run("trimmed allowlist without 7g is rejected", func(t *testing.T) {
		trimmed := a100MigProfiles()[1:3] // only 2g.10gb and 3g.20gb
		if _, ok := VerifiedMigComputeSlices(trimmed, 3); ok {
			t.Fatal("expected trimmed allowlist (2g/3g, count=3) to be rejected")
		}
	})

	t.Run("failed 7g probe promoting 4g core to 100 is rejected", func(t *testing.T) {
		broken := a100MigProfiles()[:4]
		broken[3].Core = 100 // 4g.20gb still only spans [0,4) while 3g spans [4,8) and 1g has 7 placements
		if _, ok := VerifiedMigComputeSlices(broken, 7); ok {
			t.Fatal("expected broken 4g=100 probe with count=7 to be rejected")
		}
		if _, ok := VerifiedMigComputeSlices(broken, 4); ok {
			t.Fatal("expected broken 4g=100 probe with 1g=7 disjoint placements to be rejected")
		}
	})

	t.Run("duplicate profile with conflicting sliceCount is rejected", func(t *testing.T) {
		dup := append(a100MigProfiles(), util.MigProfile{
			Name: "MIG 3g.20gb", MemoryMB: 20096, Core: 43, SliceCount: 4,
			Placements: []util.MigPlacement{{Start: 0, Size: 4}},
		})
		if _, ok := VerifiedMigComputeSlices(dup, 7); ok {
			t.Fatal("expected conflicting duplicate profile sliceCount to be rejected")
		}
	})
}

func TestRegisteredDeviceSpecsPreservesModeWhenMigGeometryUnverified(t *testing.T) {
	validProfiles, err := json.Marshal(a100MigProfiles())
	if err != nil {
		t.Fatal(err)
	}
	trimmedProfiles, err := json.Marshal(a100MigProfiles()[1:3])
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal([]util.NewDeviceInfo{
		{ID: "GPU-valid-mig", Count: 7, Mode: ModeMig, MIGProfiles: validProfiles},
		{ID: "GPU-bad-mig", Count: 3, Mode: ModeMig, MIGProfiles: trimmedProfiles},
		{ID: "GPU-soft", Count: 10, Mode: ModeHamiCore},
	})
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mig-node",
			Annotations: map[string]string{RegisterAnnos: string(raw)},
		},
	}
	modes, specs := RegisteredDeviceSpecs(node, log.NewHelper(log.NewStdLogger(io.Discard)))
	if modes["GPU-valid-mig"] != ModeMig || modes["GPU-bad-mig"] != ModeMig || modes["GPU-soft"] != ModeHamiCore {
		t.Fatalf("modes = %+v, want all registered modes preserved", modes)
	}
	if spec, ok := specs["GPU-valid-mig"]; !ok || spec.TotalSlices != 7 {
		t.Fatalf("specs[GPU-valid-mig] = (%+v, %v), want verified D=7", spec, ok)
	}
	if _, ok := specs["GPU-bad-mig"]; ok {
		t.Fatalf("unverified MIG GPU must be omitted from migSpecs: %+v", specs)
	}
	if _, ok := specs["GPU-soft"]; ok {
		t.Fatalf("hami-core GPU must be omitted from migSpecs: %+v", specs)
	}
}
