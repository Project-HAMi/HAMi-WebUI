package exporter

import (
	"errors"
	"math"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func NewObservedSnapshotSource(base resourceview.SnapshotSource, generator *MetricsGenerator) *resourceview.ObservedSnapshotSource {
	return resourceview.WithObservations(base, generator)
}

// Each refresh replaces the entire map. Once published, its entries are immutable.
func (s *MetricsGenerator) publishedObservations() resourceview.DeviceObservations {
	s.observationsMu.RLock()
	defer s.observationsMu.RUnlock()
	return s.observations
}

func (s *MetricsGenerator) snapshotObservations() (resourceview.DeviceObservations, resourceview.DeviceObservations) {
	s.observationsMu.RLock()
	defer s.observationsMu.RUnlock()
	return s.observations, s.supplementalObservations
}

type telemetryScalar struct {
	value    float64
	sampleAt time.Time
	known    bool
}

func (s telemetryScalar) knownAt(now time.Time) (float64, bool) {
	if !s.known || !provider.TelemetryFinite(s.value) || s.value < 0 || s.sampleAt.IsZero() {
		return 0, false
	}
	if s.sampleAt.After(now) || now.Sub(s.sampleAt) > provider.TelemetryMaxSampleAge {
		return 0, false
	}
	return s.value, true
}

func scalarReading(reading provider.TelemetryReading) telemetryScalar {
	if reading.Err != nil || reading.Selection.SampleAt.IsZero() || !provider.TelemetryFinite(reading.Selection.Value) || reading.Selection.Value < 0 {
		return telemetryScalar{}
	}
	return telemetryScalar{
		value:    reading.Selection.Value,
		sampleAt: reading.Selection.SampleAt,
		known:    true,
	}
}

type deviceTelemetryExtras struct {
	memoryTemp    telemetryScalar
	fanSpeedP     telemetryScalar
	lastErrorCode telemetryScalar
	driverVersion string
	deviceNo      string
}

func (s *MetricsGenerator) publishedDeviceTelemetry() (resourceview.DeviceObservations, map[resourceview.DeviceIdentity]deviceTelemetryExtras) {
	s.observationsMu.RLock()
	published := s.observations
	extras := s.deviceExtras
	s.observationsMu.RUnlock()
	if len(published) == 0 {
		return resourceview.DeviceObservations{}, extras
	}
	result := make(resourceview.DeviceObservations, len(published))
	now := s.clockNow()
	for identity, observation := range published {
		result[identity] = resourceview.AgeObservation(observation, now, provider.TelemetryMaxSampleAge)
	}
	return result, extras
}

// DeviceObservations never queries upstream. Both API source wrapping and the
// new metric collector consume this detached view of the same published round.
func (s *MetricsGenerator) DeviceObservations() resourceview.DeviceObservations {
	published, supplemental := s.snapshotObservations()
	if len(published) == 0 && len(supplemental) == 0 {
		return resourceview.DeviceObservations{}
	}
	result := make(resourceview.DeviceObservations, len(published)+len(supplemental))
	now := s.clockNow()
	for identity, observation := range published {
		merged := observation
		if extra, ok := supplemental[identity]; ok {
			merged = mergeSupplementalObservation(merged, extra)
		}
		result[identity] = resourceview.AgeObservation(merged, now, provider.TelemetryMaxSampleAge)
	}
	for identity, extra := range supplemental {
		if _, exists := result[identity]; exists {
			continue
		}
		result[identity] = resourceview.AgeObservation(extra, now, provider.TelemetryMaxSampleAge)
	}
	return result
}

func mergeSupplementalObservation(base, extra resourceview.DeviceObservation) resourceview.DeviceObservation {
	if base.UtilizationRatio.State == nil && extra.UtilizationRatio.State != nil {
		base.UtilizationRatio = extra.UtilizationRatio
	}
	if base.MemoryUsedBytes.State == nil && extra.MemoryUsedBytes.State != nil {
		base.MemoryUsedBytes = extra.MemoryUsedBytes
	}
	if base.MemoryPhysicalBytes.State == nil && extra.MemoryPhysicalBytes.State != nil {
		base.MemoryPhysicalBytes = extra.MemoryPhysicalBytes
	}
	if extra.TemperatureCelsius.State != nil {
		base.TemperatureCelsius = extra.TemperatureCelsius
	}
	if extra.PowerWatts.State != nil {
		base.PowerWatts = extra.PowerWatts
	}
	if extra.MigMemoryUsedBytes.State != nil {
		base.MigMemoryUsedBytes = extra.MigMemoryUsedBytes
		base.MigMemoryTotalBytes = extra.MigMemoryTotalBytes
	}
	return base
}

func unknownObservation(unit, source, reason string) resourceview.Quantity {
	return resourceview.Quantity{Unit: unit, State: &viewv1.FieldState{State: resourceview.Unknown, Reason: reason, Source: source, Scope: "device"}}
}

func observationQuantity(reading provider.TelemetryReading, scale float64, unit, source string, previous resourceview.Quantity, now time.Time) resourceview.Quantity {
	if reading.Err != nil {
		if errors.Is(reading.Err, errTelemetryQuery) && previous.Value != nil && previous.State != nil && previous.State.ObservedAt != nil {
			at := previous.State.ObservedAt.AsTime()
			if !at.After(now) && now.Sub(at) <= provider.TelemetryMaxSampleAge {
				stale := previous.DeepCopy()
				stale.State.State, stale.State.Reason = resourceview.Stale, "query_failed"
				return stale
			}
		}
		result := unknownObservation(unit, source, "sample_missing")
		switch {
		case errors.Is(reading.Err, errTelemetryQuery):
			result.State.Reason = "query_failed"
		case errors.Is(reading.Err, provider.ErrTelemetryTargetDown):
			result.State.Reason = "target_down"
		case errors.Is(reading.Err, provider.ErrTelemetryStale):
			result.State.Reason = "sample_expired"
		case errors.Is(reading.Err, provider.ErrTelemetryInvalid):
			result.State.Reason = "invalid_sample"
		case errors.Is(reading.Err, provider.ErrTelemetryAmbiguous):
			result.State.State, result.State.Reason = resourceview.Conflict, "ambiguous_source_or_identity"
		}
		return result
	}

	value := reading.Selection.Value * scale
	if !provider.TelemetryFinite(value) || value < 0 || reading.Selection.SampleAt.IsZero() {
		return unknownObservation(unit, source, "invalid_sample")
	}
	// The resource API represents bytes as int64. A malformed fractional or
	// out-of-range source sample must not break the entire device inventory,
	// and rounding it would silently change the observation's value.
	if unit == "bytes" && (math.Trunc(value) != value || value >= 0x1p63) {
		result := unknownObservation(unit, source, "invalid_sample")
		result.State.ObservedAt = timestamppb.New(reading.Selection.SampleAt)
		result.State.Params = map[string]string{"expected": "nonnegative_int64_bytes", "rawName": reading.Selection.RawName}
		return result
	}
	quantity, err := resource.ParseQuantity(strconv.FormatFloat(value, 'f', -1, 64))
	if err != nil {
		return unknownObservation(unit, source, "invalid_sample")
	}
	return resourceview.Quantity{Value: &quantity, Unit: unit, State: &viewv1.FieldState{State: resourceview.Known, Source: source, Scope: "device", ObservedAt: timestamppb.New(reading.Selection.SampleAt), Params: map[string]string{"job": reading.Selection.Source.Job, "instance": reading.Selection.Source.Instance, "rawName": reading.Selection.RawName}}}
}

func fieldStateForError(err error, source string) *viewv1.FieldState {
	state := &viewv1.FieldState{State: resourceview.Unknown, Reason: "sample_missing", Source: source, Scope: "device"}
	switch {
	case errors.Is(err, errTelemetryQuery):
		state.Reason = "query_failed"
	case errors.Is(err, provider.ErrTelemetryTargetDown):
		state.Reason = "target_down"
	case errors.Is(err, provider.ErrTelemetryStale):
		state.Reason = "sample_expired"
	case errors.Is(err, provider.ErrTelemetryInvalid):
		state.Reason = "invalid_sample"
	case errors.Is(err, provider.ErrTelemetryAmbiguous):
		state.State, state.Reason = resourceview.Conflict, "ambiguous_source_or_identity"
	}
	return state
}

func observationHealth(reading provider.TelemetryReading, source string, prevVal *bool, prevState *viewv1.FieldState, now time.Time) (*bool, *viewv1.FieldState) {
	if reading.Err != nil {
		if errors.Is(reading.Err, errTelemetryQuery) && prevVal != nil && prevState != nil && prevState.ObservedAt != nil {
			at := prevState.ObservedAt.AsTime()
			if !at.After(now) && now.Sub(at) <= provider.TelemetryMaxSampleAge {
				stale := proto.Clone(prevState).(*viewv1.FieldState)
				stale.State, stale.Reason = resourceview.Stale, "query_failed"
				v := *prevVal
				return &v, stale
			}
		}
		return nil, fieldStateForError(reading.Err, source)
	}
	if reading.Selection.SampleAt.IsZero() || (reading.Selection.Value != 0 && reading.Selection.Value != 1) {
		return nil, &viewv1.FieldState{State: resourceview.Unknown, Reason: "invalid_sample", Source: source, Scope: "device"}
	}
	healthy := reading.Selection.Value == 1
	return &healthy, &viewv1.FieldState{
		State:      resourceview.Known,
		Source:     source,
		Scope:      "device",
		ObservedAt: timestamppb.New(reading.Selection.SampleAt),
		Params: map[string]string{
			"job":      reading.Selection.Source.Job,
			"instance": reading.Selection.Source.Instance,
			"rawName":  reading.Selection.RawName,
		},
	}
}

func observationText(value, source string, sampleAt time.Time) (string, *viewv1.FieldState) {
	if value == "" || sampleAt.IsZero() {
		return "", nil
	}
	return value, &viewv1.FieldState{
		State:      resourceview.Known,
		Source:     source,
		Scope:      "device",
		ObservedAt: timestamppb.New(sampleAt),
	}
}

func staleObservationText(prevVal string, prevState *viewv1.FieldState, err error, source string, now time.Time) (string, *viewv1.FieldState) {
	if errors.Is(err, errTelemetryQuery) && prevVal != "" && prevState != nil && prevState.ObservedAt != nil {
		at := prevState.ObservedAt.AsTime()
		if !at.After(now) && now.Sub(at) <= provider.TelemetryMaxSampleAge {
			stale := proto.Clone(prevState).(*viewv1.FieldState)
			stale.State, stale.Reason = resourceview.Stale, "query_failed"
			return prevVal, stale
		}
	}
	return "", fieldStateForError(err, source)
}
