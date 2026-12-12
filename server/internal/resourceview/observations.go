package resourceview

import (
	"context"
	"maps"
	"time"

	"google.golang.org/protobuf/proto"

	viewv1 "vgpu/api/observability/v1"
)

// DeviceObservations is keyed by the exact source identity, including NodeUID.
// Public names alone cannot carry observations across a recreated Node.
type DeviceObservations map[DeviceIdentity]DeviceObservation
type DeviceObservation struct {
	MemoryPhysicalBytes, MemoryUsedBytes, UtilizationRatio Quantity
	TemperatureCelsius, PowerWatts                         Quantity
	MigMemoryUsedBytes, MigMemoryTotalBytes                Quantity
	Healthy                                                *bool
	HealthState                                            *viewv1.FieldState
	ObservedModel                                          string
	ModelState                                             *viewv1.FieldState
	ObservedUUID                                           string
	UUIDState                                              *viewv1.FieldState
}

// ObservationReader returns detached readings owned by the caller.
type ObservationReader interface{ DeviceObservations() DeviceObservations }

func cloneFieldState(s *viewv1.FieldState) *viewv1.FieldState {
	if s == nil {
		return nil
	}
	return proto.Clone(s).(*viewv1.FieldState)
}

func (d DeviceObservation) DeepCopy() DeviceObservation {
	out := DeviceObservation{
		MemoryPhysicalBytes: d.MemoryPhysicalBytes.DeepCopy(),
		MemoryUsedBytes:     d.MemoryUsedBytes.DeepCopy(),
		UtilizationRatio:    d.UtilizationRatio.DeepCopy(),
		TemperatureCelsius:  d.TemperatureCelsius.DeepCopy(),
		PowerWatts:          d.PowerWatts.DeepCopy(),
		MigMemoryUsedBytes:  d.MigMemoryUsedBytes.DeepCopy(),
		MigMemoryTotalBytes: d.MigMemoryTotalBytes.DeepCopy(),
		HealthState:         cloneFieldState(d.HealthState),
		ObservedModel:       d.ObservedModel,
		ModelState:          cloneFieldState(d.ModelState),
		ObservedUUID:        d.ObservedUUID,
		UUIDState:           cloneFieldState(d.UUIDState),
	}
	if d.Healthy != nil {
		v := *d.Healthy
		out.Healthy = &v
	}
	return out
}

func ageFieldState(state *viewv1.FieldState, now time.Time, maxAge time.Duration, clear func()) {
	if state == nil || state.State != Known {
		return
	}
	if state.ObservedAt == nil {
		clear()
		state.State, state.Reason = Unknown, "sample_time_unknown"
		return
	}
	at := state.ObservedAt.AsTime()
	if at.After(now) {
		clear()
		state.State, state.Reason = Unknown, "sample_time_in_future"
	} else if maxAge <= 0 || now.Sub(at) > maxAge {
		state.State, state.Reason = Stale, "sample_expired"
	}
}

// AgeObservation changes known to stale at read time as well as at refresh time.
// A stopped/failed producer can never leave its last snapshot known forever.
func AgeObservation(observation DeviceObservation, now time.Time, maxAge time.Duration) DeviceObservation {
	result := observation.DeepCopy()
	for _, field := range []*Quantity{
		&result.MemoryPhysicalBytes,
		&result.MemoryUsedBytes,
		&result.UtilizationRatio,
		&result.TemperatureCelsius,
		&result.PowerWatts,
		&result.MigMemoryUsedBytes,
		&result.MigMemoryTotalBytes,
	} {
		ageFieldState(field.State, now, maxAge, func() {
			field.Value = nil
			field.Exact = nil
		})
	}
	ageFieldState(result.HealthState, now, maxAge, func() {
		result.Healthy = nil
	})
	ageFieldState(result.ModelState, now, maxAge, func() {
		result.ObservedModel = ""
	})
	ageFieldState(result.UUIDState, now, maxAge, func() {
		result.ObservedUUID = ""
	})
	return result
}

// ApplyObservations returns a shallow-cloned snapshot whose devices have fresh
// observations merged in. Registration-provided health, model, and UUID are
// never overwritten; observed values only fill fields absent from K8s state.
func ApplyObservations(snapshot Snapshot, observations DeviceObservations) Snapshot {
	if len(observations) == 0 || len(snapshot.Devices) == 0 {
		return snapshot
	}
	devices := make([]Device, len(snapshot.Devices))
	copy(devices, snapshot.Devices)
	for i := range devices {
		device := &devices[i]
		// Empty UID cannot prove that two snapshots refer to the same Node.
		if device.Identity.NodeUID == "" {
			continue
		}
		observation, exists := observations[device.Identity]
		if !exists {
			continue
		}
		device.MemoryPhysicalBytes = observation.MemoryPhysicalBytes
		device.MemoryUsedBytes = observation.MemoryUsedBytes
		device.UtilizationRatio = observation.UtilizationRatio
		device.TemperatureCelsius = observation.TemperatureCelsius
		device.PowerWatts = observation.PowerWatts
		device.MigMemoryUsedBytes = observation.MigMemoryUsedBytes
		device.MigMemoryTotalBytes = observation.MigMemoryTotalBytes

		statesCloned := false
		ensureStates := func() {
			if statesCloned {
				return
			}
			cloned := make(map[string]*viewv1.FieldState, len(device.States)+3)
			maps.Copy(cloned, device.States)
			device.States = cloned
			statesCloned = true
		}

		if device.States["health"].GetState() != Known && observation.HealthState != nil {
			ensureStates()
			if observation.HealthState.State == Known && observation.Healthy != nil {
				h := *observation.Healthy
				device.Healthy = &h
			} else {
				device.Healthy = nil
			}
			device.States["health"] = cloneFieldState(observation.HealthState)
		}
		if (device.Model == "" || device.States["model"].GetState() != Known) &&
			observation.ModelState.GetState() == Known && observation.ObservedModel != "" {
			ensureStates()
			device.Model = observation.ObservedModel
			device.States["model"] = cloneFieldState(observation.ModelState)
		}
		if (device.UUID == nil || *device.UUID == "" || device.States["uuid"].GetState() != Known) &&
			observation.UUIDState.GetState() == Known && observation.ObservedUUID != "" {
			ensureStates()
			u := observation.ObservedUUID
			device.UUID = &u
			device.States["uuid"] = cloneFieldState(observation.UUIDState)
		}
	}
	snapshot.Devices = devices
	return snapshot
}

// ObservedSnapshotSource is a distinct DI type from the base ledger source.
// Snapshot only joins detached local snapshots; it performs no Prometheus I/O.
type ObservedSnapshotSource struct {
	Base   SnapshotSource
	Reader ObservationReader
}

func WithObservations(base SnapshotSource, reader ObservationReader) *ObservedSnapshotSource {
	return &ObservedSnapshotSource{Base: base, Reader: reader}
}

func (s *ObservedSnapshotSource) Snapshot(ctx context.Context) (Snapshot, error) {
	snapshot, err := s.Base.Snapshot(ctx)
	if err != nil {
		return snapshot, err
	}
	if s.Reader == nil {
		return snapshot, nil
	}
	return ApplyObservations(snapshot, s.Reader.DeviceObservations()), nil
}
