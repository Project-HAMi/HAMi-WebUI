package exporter

import (
	"context"
	"math"
	"time"

	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/types"

	"vgpu/internal/biz"
	"vgpu/internal/provider"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/resourceview"
)

type migBindingKey struct {
	nodeUID       string
	podUID        string
	containerName string
	containerID   string
	deviceUUID    string
	migUUID       string
	gi            uint32
	ci            uint32
}

type migUUIDKey struct {
	nodeKey string
	migUUID string
}

type migSlotKey struct {
	nodeUID    string
	deviceUUID string
	gi         uint32
}

type migSlotLastOwner struct {
	owners map[migBindingKey]struct{}
	at     time.Time
}

type migOwnerRef struct {
	podUID        string
	containerName string
}

type migGIKey struct {
	nodeKey    string
	deviceUUID string
	gi         uint32
}

type migCIKey struct {
	nodeKey    string
	deviceUUID string
	gi         uint32
	ci         uint32
}

type migContainerAttribution struct {
	instanceProfiling      map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling
	containerMigUUIDCounts []map[string]int
	giOwners               map[migGIKey]map[migOwnerRef]struct{}
	ciOwners               map[migCIKey]map[migOwnerRef]struct{}
	migUUIDOwners          map[migUUIDKey]map[migOwnerRef]struct{}
	bindingMinAt           map[migBindingKey]time.Time
}

func (s *MetricsGenerator) boundInstanceBindings(ctx context.Context, devices []resourceview.Device) deviceInstanceBindings {
	if s.podUsecase == nil {
		return deviceInstanceBindings{}
	}
	containers, err := s.podUsecase.ListAll(ctx)
	if err != nil {
		return deviceInstanceBindings{allIncomplete: true}
	}
	type nodeUIDDeviceKey struct {
		nodeUID  string
		deviceID string
	}
	type nodeNameDeviceKey struct {
		node     string
		deviceID string
	}
	byUID := make(map[nodeUIDDeviceKey]resourceview.DeviceIdentity)
	byName := make(map[nodeNameDeviceKey]resourceview.DeviceIdentity)
	for _, d := range devices {
		if d.Kind != "physical" || d.Identity.Provider != biz.NvidiaGPUDevice || d.Mode != nvidia.ModeMig {
			continue
		}
		if d.Identity.NodeUID != "" {
			byUID[nodeUIDDeviceKey{nodeUID: string(d.Identity.NodeUID), deviceID: d.Identity.DeviceID}] = d.Identity
		}
		if d.Identity.Node != "" {
			byName[nodeNameDeviceKey{node: d.Identity.Node, deviceID: d.Identity.DeviceID}] = d.Identity
		}
	}
	if len(byUID) == 0 && len(byName) == 0 {
		return deviceInstanceBindings{}
	}
	result := deviceInstanceBindings{
		byDevice:   map[resourceview.DeviceIdentity][]uint32{},
		incomplete: map[resourceview.DeviceIdentity]bool{},
	}
	seenGI := map[resourceview.DeviceIdentity]map[uint32]struct{}{}
	for _, c := range containers {
		if c == nil {
			continue
		}
		for _, cd := range c.ContainerDevices {
			if cd.UUID == "" {
				continue
			}
			var (
				id      resourceview.DeviceIdentity
				matched bool
			)
			if c.NodeUID != "" {
				id, matched = byUID[nodeUIDDeviceKey{nodeUID: c.NodeUID, deviceID: cd.UUID}]
			} else if c.NodeName != "" {
				id, matched = byName[nodeNameDeviceKey{node: c.NodeName, deviceID: cd.UUID}]
			}
			if !matched {
				continue
			}
			if cd.MigGPUInstanceID != nil {
				if seenGI[id] == nil {
					seenGI[id] = map[uint32]struct{}{}
				}
				gi := *cd.MigGPUInstanceID
				if _, dup := seenGI[id][gi]; !dup {
					seenGI[id][gi] = struct{}{}
					result.byDevice[id] = append(result.byDevice[id], gi)
				}
			} else if cd.Shape == biz.SplitShapeUnknown || (cd.Shape == biz.SplitShapeMig && !c.StartedAt.IsZero()) {
				result.incomplete[id] = true
			}
		}
	}
	return result
}

func (s *MetricsGenerator) hasMigBindingState() bool {
	s.observationsMu.RLock()
	defer s.observationsMu.RUnlock()
	return len(s.migBindingMinAt) > 0 || len(s.migContainerSeen) > 0 || len(s.migSlotLastOccupied) > 0
}

func (s *MetricsGenerator) syncMigBindingEpochs(
	activeBindings map[migBindingKey]time.Time,
	seenContainers map[migOwnerRef]struct{},
	now time.Time,
) map[migBindingKey]time.Time {
	s.observationsMu.Lock()
	defer s.observationsMu.Unlock()

	if s.migContainerSeen == nil {
		s.migContainerSeen = map[migOwnerRef]time.Time{}
	}
	for owner, seenAt := range s.migContainerSeen {
		if now.Sub(seenAt) > provider.TelemetryMaxSampleAge {
			delete(s.migContainerSeen, owner)
		}
	}
	if s.migSlotLastOccupied == nil {
		s.migSlotLastOccupied = map[migSlotKey]migSlotLastOwner{}
	}
	for slot, entry := range s.migSlotLastOccupied {
		if now.Sub(entry.at) > provider.TelemetryMaxSampleAge {
			delete(s.migSlotLastOccupied, slot)
		}
	}

	nextMinAt := make(map[migBindingKey]time.Time, len(activeBindings))
	activeSlots := make(map[migSlotKey]map[migBindingKey]struct{})

	for key, startedAt := range activeBindings {
		minAt := startedAt
		if prev, ok := s.migBindingMinAt[key]; ok {
			if prev.After(minAt) {
				minAt = prev
			}
		} else {
			owner := migOwnerRef{podUID: key.podUID, containerName: key.containerName}
			// Any previously observed container restarting with a new container ID,
			// switching MIG bindings, recovering from a conflict, or returning after
			// an incomplete-binding gap must wait for a fresh sample strictly after
			// this transition.
			if _, seenBefore := s.migContainerSeen[owner]; seenBefore && now.After(minAt) {
				minAt = now
			}
			slot := migSlotKey{nodeUID: key.nodeUID, deviceUUID: key.deviceUUID, gi: key.gi}
			if last, ok := s.migSlotLastOccupied[slot]; ok {
				for prevKey := range last.owners {
					if prevKey != key {
						if now.After(minAt) {
							minAt = now
						}
						break
					}
				}
			}
		}
		nextMinAt[key] = minAt

		slot := migSlotKey{nodeUID: key.nodeUID, deviceUUID: key.deviceUUID, gi: key.gi}
		if activeSlots[slot] == nil {
			activeSlots[slot] = map[migBindingKey]struct{}{}
		}
		activeSlots[slot][key] = struct{}{}
	}

	for owner := range seenContainers {
		s.migContainerSeen[owner] = now
	}
	for key := range activeBindings {
		s.migContainerSeen[migOwnerRef{podUID: key.podUID, containerName: key.containerName}] = now
	}
	for slot, owners := range activeSlots {
		s.migSlotLastOccupied[slot] = migSlotLastOwner{owners: owners, at: now}
	}
	s.migBindingMinAt = nextMinAt
	return nextMinAt
}

func (s *MetricsGenerator) prepareMigContainerAttribution(
	deviceInfos []*biz.DeviceInfo,
	containers []*biz.Container,
	nodeUIDByName map[string]string,
	cycleNow func() time.Time,
) migContainerAttribution {
	instanceProfiling := s.publishedInstanceProfiling()
	migDeviceKeys := make(map[string]bool)
	for _, device := range deviceInfos {
		if device.Mode == "mig" && device.NodeUid != "" {
			if device.Id != "" {
				migDeviceKeys[device.NodeUid+"|"+device.Id] = true
			}
			if device.AliasId != "" {
				migDeviceKeys[device.NodeUid+"|"+device.AliasId] = true
			}
		}
	}
	profByNodeDev := make(map[string]provider.DeviceInstanceProfiling, len(instanceProfiling))
	for id, prof := range instanceProfiling {
		if id.Provider == biz.NvidiaGPUDevice && id.NodeUID != "" && id.DeviceID != "" {
			profByNodeDev[string(id.NodeUID)+"|"+id.DeviceID] = prof
		}
	}
	containerMigUUIDCounts := make([]map[string]int, len(containers))
	giOwners := make(map[migGIKey]map[migOwnerRef]struct{})
	ciOwners := make(map[migCIKey]map[migOwnerRef]struct{})
	migUUIDOwners := make(map[migUUIDKey]map[migOwnerRef]struct{})
	seenMigContainers := make(map[migOwnerRef]struct{})
	type migBindingCandidate struct {
		containerIdx int
		key          migBindingKey
		startedAt    time.Time
	}
	var candidateBindings []migBindingCandidate
	for ci, c := range containers {
		resolvedNodeUID := c.NodeUID
		if resolvedNodeUID == "" && c.NodeName != "" {
			resolvedNodeUID = nodeUIDByName[c.NodeName]
		}
		owner := migOwnerRef{podUID: c.PodUID, containerName: c.Name}
		hasMigDevice := false
		for _, cd := range c.ContainerDevices {
			if cd.Shape == biz.SplitShapeMig || (resolvedNodeUID != "" && cd.UUID != "" && migDeviceKeys[resolvedNodeUID+"|"+cd.UUID]) {
				hasMigDevice = true
			}
			if cd.MigUUID != "" {
				if containerMigUUIDCounts[ci] == nil {
					containerMigUUIDCounts[ci] = make(map[string]int)
				}
				containerMigUUIDCounts[ci][cd.MigUUID]++
				if resolvedNodeUID != "" {
					uKey := migUUIDKey{nodeKey: resolvedNodeUID, migUUID: cd.MigUUID}
					if migUUIDOwners[uKey] == nil {
						migUUIDOwners[uKey] = map[migOwnerRef]struct{}{}
					}
					migUUIDOwners[uKey][owner] = struct{}{}
				}
			}
			if cd.MigGPUInstanceID != nil && cd.UUID != "" && resolvedNodeUID != "" {
				gi := *cd.MigGPUInstanceID
				gKey := migGIKey{nodeKey: resolvedNodeUID, deviceUUID: cd.UUID, gi: gi}
				if giOwners[gKey] == nil {
					giOwners[gKey] = map[migOwnerRef]struct{}{}
				}
				giOwners[gKey][owner] = struct{}{}
				if cd.MigComputeInstanceID != nil {
					cID := *cd.MigComputeInstanceID
					cKey := migCIKey{nodeKey: resolvedNodeUID, deviceUUID: cd.UUID, gi: gi, ci: cID}
					if ciOwners[cKey] == nil {
						ciOwners[cKey] = map[migOwnerRef]struct{}{}
					}
					ciOwners[cKey][owner] = struct{}{}
					if cd.Shape == biz.SplitShapeMig && cd.MigUUID != "" && c.UUID != "" && !c.StartedAt.IsZero() {
						candidateBindings = append(candidateBindings, migBindingCandidate{
							containerIdx: ci,
							key: migBindingKey{
								nodeUID:       resolvedNodeUID,
								podUID:        c.PodUID,
								containerName: c.Name,
								containerID:   c.UUID,
								deviceUUID:    cd.UUID,
								migUUID:       cd.MigUUID,
								gi:            gi,
								ci:            cID,
							},
							startedAt: c.StartedAt,
						})
					}
				}
			}
		}
		if hasMigDevice && !c.StartedAt.IsZero() {
			seenMigContainers[owner] = struct{}{}
		}
	}
	// Admit only uniquely owned, non-ambiguous bindings into continuous epoch
	// tracking so ownership conflicts break continuity and require a fresh sample
	// after unique ownership is restored.
	activeMigBindings := make(map[migBindingKey]time.Time, len(candidateBindings))
	for _, cand := range candidateBindings {
		bKey := cand.key
		if containerMigUUIDCounts[cand.containerIdx][bKey.migUUID] != 1 {
			continue
		}
		if len(migUUIDOwners[migUUIDKey{nodeKey: bKey.nodeUID, migUUID: bKey.migUUID}]) != 1 {
			continue
		}
		if len(ciOwners[migCIKey{nodeKey: bKey.nodeUID, deviceUUID: bKey.deviceUUID, gi: bKey.gi, ci: bKey.ci}]) != 1 {
			continue
		}
		if prof, ok := profByNodeDev[bKey.nodeUID+"|"+bKey.deviceUUID]; ok {
			if prof.AmbiguousInstances[bKey.gi] {
				continue
			}
			if hasCI, knownMode := prof.InstanceHasComputeID[bKey.gi]; knownMode && !hasCI {
				if len(giOwners[migGIKey{nodeKey: bKey.nodeUID, deviceUUID: bKey.deviceUUID, gi: bKey.gi}]) != 1 {
					continue
				}
			}
		}
		activeMigBindings[bKey] = cand.startedAt
	}
	var bindingMinAt map[migBindingKey]time.Time
	if len(activeMigBindings) > 0 || len(seenMigContainers) > 0 || s.hasMigBindingState() {
		bindingMinAt = s.syncMigBindingEpochs(activeMigBindings, seenMigContainers, cycleNow())
	}
	return migContainerAttribution{
		instanceProfiling:      instanceProfiling,
		containerMigUUIDCounts: containerMigUUIDCounts,
		giOwners:               giOwners,
		ciOwners:               ciOwners,
		migUUIDOwners:          migUUIDOwners,
		bindingMinAt:           bindingMinAt,
	}
}

func (a migContainerAttribution) resolveActivity(
	device *biz.DeviceInfo,
	c *biz.Container,
	matchedDevs []biz.ContainerDevice,
	now time.Time,
) (float64, bool) {
	if device == nil || c == nil || len(matchedDevs) == 0 || device.NodeUid == "" || c.UUID == "" || c.StartedAt.IsZero() {
		return 0, false
	}
	prof, ok := a.instanceProfiling[resourceview.DeviceIdentity{
		Provider: biz.NvidiaGPUDevice,
		Node:     device.NodeName,
		NodeUID:  types.UID(device.NodeUid),
		DeviceID: device.Id,
	}]
	if !ok || len(prof.Instances) == 0 {
		return 0, false
	}
	nodeKey := device.NodeUid
	var sum float64
	for _, cd := range matchedDevs {
		if cd.Shape != biz.SplitShapeMig || cd.MigUUID == "" || cd.MigGPUInstanceID == nil || cd.MigComputeInstanceID == nil {
			return 0, false
		}
		if len(a.migUUIDOwners[migUUIDKey{nodeKey: nodeKey, migUUID: cd.MigUUID}]) != 1 {
			return 0, false
		}
		gi := *cd.MigGPUInstanceID
		ci := *cd.MigComputeInstanceID
		if prof.AmbiguousInstances[gi] {
			return 0, false
		}
		hasCI, knownMode := prof.InstanceHasComputeID[gi]
		if !knownMode {
			return 0, false
		}
		var (
			sample provider.InstanceActivitySample
			found  bool
		)
		if hasCI {
			if len(a.ciOwners[migCIKey{nodeKey: nodeKey, deviceUUID: device.Id, gi: gi, ci: ci}]) != 1 {
				return 0, false
			}
			sample, found = prof.Instances[provider.InstanceActivityKey{InstanceID: gi, ComputeID: ci, HasComputeID: true}]
		} else {
			if len(a.giOwners[migGIKey{nodeKey: nodeKey, deviceUUID: device.Id, gi: gi}]) != 1 {
				return 0, false
			}
			sample, found = prof.Instances[provider.InstanceActivityKey{InstanceID: gi, HasComputeID: false}]
		}
		if !found {
			return 0, false
		}
		if sample.WitnessComputeID != nil && *sample.WitnessComputeID != ci {
			return 0, false
		}
		if sample.Profile != "" && cd.Template != "" && sample.Profile != nvidia.NormalizeMigProfile(cd.Template) {
			return 0, false
		}
		bKey := migBindingKey{
			nodeUID:       device.NodeUid,
			podUID:        c.PodUID,
			containerName: c.Name,
			containerID:   c.UUID,
			deviceUUID:    device.Id,
			migUUID:       cd.MigUUID,
			gi:            gi,
			ci:            ci,
		}
		minAt := a.bindingMinAt[bKey]
		if minAt.IsZero() || c.StartedAt.After(minAt) {
			minAt = c.StartedAt
		}
		if sample.SampleAt.IsZero() || !sample.SampleAt.After(minAt) || sample.SampleAt.After(now) || now.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge {
			return 0, false
		}
		if math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) || sample.Value < 0 || sample.Value > 1 {
			return 0, false
		}
		sum += sample.Value
	}
	return sum / float64(len(matchedDevs)), true
}

func nvidiaContainerQueryUUIDs(deviceID string, matched []biz.ContainerDevice, isMig bool, containerMigCounts map[string]int) ([]string, bool) {
	if !isMig {
		return []string{deviceID}, true
	}
	var migUUIDs []string
	seen := make(map[string]struct{}, len(matched))
	for _, cd := range matched {
		if cd.Shape != biz.SplitShapeMig {
			// Device is in MIG mode but this allocation lacks a verified MIG
			// reservation (e.g. mig_reservation_missing or invalid); never
			// attribute parent-GPU samples to it.
			return nil, false
		}
		if cd.MigUUID != "" {
			if containerMigCounts[cd.MigUUID] > 1 {
				return nil, false
			}
			if _, dup := seen[cd.MigUUID]; dup {
				return nil, false
			}
			seen[cd.MigUUID] = struct{}{}
			migUUIDs = append(migUUIDs, cd.MigUUID)
		} else if cd.MigPlacement.Size > 0 {
			// Dynamic MIG reservation exists but runtime MIG UUID is not bound yet;
			// do not fall back to the parent GPU UUID.
			return nil, false
		}
	}
	if len(migUUIDs) > 0 {
		if len(migUUIDs) != len(matched) {
			return nil, false
		}
		return migUUIDs, true
	}
	return []string{deviceID}, true
}

type migSourceKey struct {
	cluster, job, instance string
}

type migMemoryAcc struct {
	hasLegacy bool
	legacyMiB float64
	hasBytes  bool
	bytesVal  int64
}

func (a migMemoryAcc) hasAny() bool {
	return a.hasBytes || a.hasLegacy
}

func (a *migMemoryAcc) record(isBytes bool, raw float64) bool {
	if isBytes {
		if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0 || raw >= 0x1p63 || math.Trunc(raw) != raw {
			return false
		}
		bytesVal := int64(raw)
		if a.hasBytes && a.bytesVal != bytesVal {
			return false
		}
		a.bytesVal = bytesVal
		a.hasBytes = true
		return true
	}
	scaled := math.Round(raw * bytesPerMiB)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled < 0 || scaled >= 0x1p63 {
		return false
	}
	if a.hasLegacy && a.legacyMiB != raw {
		return false
	}
	a.legacyMiB = raw
	a.hasLegacy = true
	return true
}

func (a migMemoryAcc) resolve() (int64, bool, bool) {
	if !a.hasBytes && !a.hasLegacy {
		return 0, false, true
	}
	if a.hasBytes && a.hasLegacy {
		legacyBytes := int64(math.Round(a.legacyMiB * bytesPerMiB))
		if legacyBytes != a.bytesVal && a.legacyMiB != float64(a.bytesVal/bytesPerMiB) {
			return 0, false, false
		}
		return a.bytesVal, true, true
	}
	if a.hasBytes {
		return a.bytesVal, true, true
	}
	return int64(math.Round(a.legacyMiB * bytesPerMiB)), true, true
}

type migInstanceAcc struct {
	giUsed     migMemoryAcc
	giFree     migMemoryAcc
	ciUsed     migMemoryAcc
	ciFree     migMemoryAcc
	ciConflict bool
}

func metricHasVirtualIdentityLabel(m model.Metric) bool {
	for _, key := range nvidia.VirtualIdentityLabelKeys() {
		if m[model.LabelName(key)] != "" {
			return true
		}
	}
	return false
}

func sumMigInstanceMemory(samples model.Vector, uuid string) (int64, *int64, bool) {
	instances := map[string]*migInstanceAcc{}
	var (
		hasSource bool
		source    migSourceKey
	)
	for _, sample := range samples {
		if sample == nil {
			continue
		}
		if sample.Histogram != nil {
			return 0, nil, false
		}
		m := sample.Metric
		name := string(m[model.MetricNameLabel])
		var (
			kind    string
			isBytes bool
		)
		switch name {
		case "DCGM_FI_DEV_FB_USED":
			kind, isBytes = "USED", false
		case "DCGM_FI_DEV_FB_USED_BYTES":
			kind, isBytes = "USED", true
		case "DCGM_FI_DEV_FB_FREE":
			kind, isBytes = "FREE", false
		case "DCGM_FI_DEV_FB_FREE_BYTES":
			kind, isBytes = "FREE", true
		default:
			continue
		}
		id := string(m["GPU_I_ID"])
		if id == "" || string(m["UUID"]) != uuid {
			continue
		}
		src := migSourceKey{cluster: string(m["cluster"]), job: string(m["job"]), instance: string(m["instance"])}
		if hasSource && src != source {
			return 0, nil, false
		}
		source = src
		hasSource = true

		acc := instances[id]
		if acc == nil {
			acc = &migInstanceAcc{}
			instances[id] = acc
		}
		// DCGM emits a separate FB_USED with Pod UID for each process-attributed Pod.
		// FREE stays instance-wide even when DCGM copies it onto multiple Pods.
		if kind == "USED" && metricHasVirtualIdentityLabel(m) {
			continue
		}
		val := float64(sample.Value)
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return 0, nil, false
		}
		if m["GPU_CI_ID"] == "" {
			if kind == "USED" {
				if !acc.giUsed.record(isBytes, val) {
					return 0, nil, false
				}
			} else {
				if !acc.giFree.record(isBytes, val) {
					return 0, nil, false
				}
			}
		} else {
			if kind == "USED" {
				if !acc.ciUsed.record(isBytes, val) {
					acc.ciConflict = true
				}
			} else {
				if !acc.ciFree.record(isBytes, val) {
					acc.ciConflict = true
				}
			}
		}
	}
	if len(instances) == 0 {
		return 0, nil, false
	}
	var (
		used        int64
		free        int64
		hasCapacity = true
	)
	for _, acc := range instances {
		usedAcc, freeAcc := acc.giUsed, acc.giFree
		if !acc.giUsed.hasAny() && !acc.giFree.hasAny() {
			if acc.ciConflict {
				return 0, nil, false
			}
			usedAcc, freeAcc = acc.ciUsed, acc.ciFree
		}
		usedBytes, hasUsed, ok := usedAcc.resolve()
		if !ok || !hasUsed {
			return 0, nil, false
		}
		used += usedBytes
		freeBytes, hasFree, ok := freeAcc.resolve()
		if !ok {
			return 0, nil, false
		}
		if !hasFree {
			hasCapacity = false
		} else {
			free += freeBytes
		}
	}
	if hasCapacity {
		total := used + free
		return used, &total, true
	}
	return used, nil, true
}
