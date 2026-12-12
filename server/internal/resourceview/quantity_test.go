package resourceview

import (
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	viewv1 "vgpu/api/observability/v1"
)

func TestQuantityRatIsRaceFreeOnSharedIntegerQuantity(t *testing.T) {
	qty := resource.NewQuantity(20, resource.DecimalSI)
	q := Quantity{Value: qty, Unit: "percent", State: &viewv1.FieldState{State: Known, Source: "hami_annotation"}}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				r, ok := q.Rat()
				if !ok || r.Cmp(r) != 0 || r.RatString() != "20" {
					t.Errorf("Rat() = (%v, %v), want (20, true)", r, ok)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestQuantityDeepCopyPreservesPresenceUnitsAndEvidence(t *testing.T) {
	zero := resource.MustParse("0")
	original := Quantity{Value: &zero, Unit: "bytes", State: &viewv1.FieldState{State: Known, Source: "registration", Params: map[string]string{"key": "capacity"}}}
	copy := original.DeepCopy()
	copy.Value.Add(resource.MustParse("1"))
	copy.State.Params["key"] = "other"
	if original.Value.Sign() != 0 || original.State.Params["key"] != "capacity" || copy.Unit != "bytes" {
		t.Fatal("copy aliases evidence or changes units")
	}
	absent := Quantity{State: &viewv1.FieldState{State: Unknown, Reason: "unverified"}}.DeepCopy()
	if absent.Value != nil || absent.State.State != Unknown {
		t.Fatal("missing quantity became zero")
	}
}
