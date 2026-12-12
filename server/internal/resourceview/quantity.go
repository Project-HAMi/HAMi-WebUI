package resourceview

import (
	"math"
	"math/big"

	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/resource"

	viewv1 "vgpu/api/observability/v1"
)

// Quantity preserves exact source units and optional value presence. Exact
// retains full rational precision for repeating ratios (such as Ascend 910A
// 2/30 AI Core templates) until final numeric serialization.
type Quantity struct {
	Value *resource.Quantity
	Exact *big.Rat
	Unit  string
	State *viewv1.FieldState
}

// NewRatQuantity builds a known Quantity backed by an exact nonnegative rational
// alongside a decimal resource.Quantity view for callers inspecting Value.
func NewRatQuantity(r *big.Rat, unit string, state *viewv1.FieldState) Quantity {
	exact := new(big.Rat).Set(r)
	val := resource.MustParse(exact.FloatString(9))
	return Quantity{
		Value: &val,
		Exact: exact,
		Unit:  unit,
		State: state,
	}
}

func (q Quantity) DeepCopy() Quantity {
	if q.Value != nil {
		value := q.Value.DeepCopy()
		q.Value = &value
	}
	if q.Exact != nil {
		q.Exact = new(big.Rat).Set(q.Exact)
	}
	if q.State != nil {
		q.State = proto.Clone(q.State).(*viewv1.FieldState)
	}
	return q
}

// Rat returns a defensive copy of the exact nonnegative rational value when known.
func (q Quantity) Rat() (*big.Rat, bool) {
	if q.State.GetState() != Known {
		return nil, false
	}
	if q.Exact != nil {
		if q.Exact.Sign() < 0 {
			return nil, false
		}
		return new(big.Rat).Set(q.Exact), true
	}
	if q.Value == nil {
		return nil, false
	}
	copied := q.Value.DeepCopy()
	r, ok := new(big.Rat).SetString(copied.AsDec().String())
	if !ok || r.Sign() < 0 {
		return nil, false
	}
	return r, true
}

// KnownValue returns nonnegative finite measurements or allocations.
func (q Quantity) KnownValue() (float64, bool) {
	if q.State.GetState() != Known {
		return 0, false
	}
	if q.Exact != nil {
		if q.Exact.Sign() < 0 {
			return 0, false
		}
		value, _ := q.Exact.Float64()
		return value, !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
	}
	if q.Value == nil {
		return 0, false
	}
	value := q.Value.AsApproximateFloat64()
	return value, !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}
