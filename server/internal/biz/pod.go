package biz

import (
	"context"
	"math/big"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"vgpu/internal/podfacts"
)

type Container struct {
	Name             string
	UUID             string
	ContainerIdx     int
	NodeName         string
	PodUID           string
	PodName          string
	Image            string
	ContainerDevices ContainerDevices
	Status           string
	StatusDetail     *ContainerStatusDetail
	CreateTime       time.Time
	StartedAt        time.Time // Running container State.Running.StartedAt; zero when not running
	Priority         string
	NodeUID          string
	Namespace        string
	CPULimitCores    *float64
	MemoryLimitBytes *int64
}

type ContainerStatusDetail struct {
	ContainerState         string
	Reason                 string
	Message                string
	Ready                  *bool
	RestartCount           int32
	ExitCode               *int32
	PodPhase               string
	PodReady               string
	PodReadyReason         string
	PodReadyMessage        string
	RestartPending         bool
	LastTerminationReason  string
	LastExitCode           *int32
	LastTerminationMessage string
	PodReason              string
	PodMessage             string
}

type PodInfo struct {
	AllocationRevision string // Node and catalog used to decode Devices and Ctrs.
	ResourceVersion    string
	Namespace          string
	Name               string
	UID                k8stypes.UID
	NodeID             string
	Devices            PodDevices
	CtrIDs             []string
	Ctrs               []*Container
}

type DeviceReservation struct {
	Slots, Cores, MemoryMiB, CoreUnknownCount int32
	CoreRat                                   *big.Rat
	CoreUnknown, HasInit                      bool
	MigPlacementConflict                      bool
}

// NodeHolders contains only allocations attributable to the requested Node UID.
// An ambiguous reservation prevents the affected device from reporting a total.
type NodeHolders struct {
	Reservations          map[string]DeviceReservation
	Containers            []*Container
	UncertainDeviceIDs    map[string]bool
	UnreadableAllocations []podfacts.UnreadableAllocation
}

// UnreadableDeviceIDs resolves hints against the current registration. If a
// damaged record cannot identify a card, any card of that provider on this
// node may be affected. Return public IDs so equal aliases across vendors stay separate.
func (h NodeHolders) UnreadableDeviceIDs(devices []*DeviceInfo, node, uid string) map[string]bool {
	if len(h.UnreadableAllocations) == 0 {
		return nil
	}
	byProvider := map[string]map[string]string{}
	for _, d := range devices {
		if d.NodeName != node || d.NodeUid != uid {
			continue
		}
		if byProvider[d.Provider] == nil {
			byProvider[d.Provider] = map[string]string{}
		}
		byProvider[d.Provider][d.AliasId] = d.Id
	}
	affected := map[string]bool{}
	for _, hint := range h.UnreadableAllocations {
		aliases := byProvider[hint.Provider]
		if id, ok := aliases[hint.DeviceID]; ok && hint.DeviceID != "" {
			affected[id] = true
			continue
		}
		for _, id := range aliases {
			affected[id] = true
		}
	}
	return affected
}

type NodeHolderReader interface {
	NodeHolders(ctx context.Context, name, uid string) (NodeHolders, error)
}

// WorkloadOwnerRef identifies the unique controlling ownerReference declared on a Pod.
type WorkloadOwnerRef struct {
	APIVersion string
	Kind       string
	Name       string
	UID        string
}

// PodContainerSummary holds the spec-complete identity and evaluated health of one container
// declared in pod.Spec.InitContainers or pod.Spec.Containers (both GPU and CPU containers).
type PodContainerSummary struct {
	Name         string
	Kind         string // regular, init, or sidecar
	Index        int
	Image        string
	Status       string
	StatusDetail *ContainerStatusDetail
	RequestedGPU bool
	Request      *SchedulingContainerRequest
}

// PodOwnerMeta is a per-Pod ownership, readiness, lifecycle, and spec-complete container projection
// keyed by Pod UID.
type PodOwnerMeta struct {
	PodUID                string
	Namespace             string
	Name                  string
	Owner                 *WorkloadOwnerRef
	PodReady              bool
	HasReady              bool
	PodReadyStatus        string
	PodReadyReason        string
	PodReadyMessage       string
	NodeName              string
	ConfirmedNodeUID      string
	AllocationUnconfirmed bool
	UnconfirmedDevices    map[string]bool
	Role                  string
	RoleKind              string
	CompletionIndex       string
	ReplicaIndex          string
	Phase                 string
	PodReason             string
	PodMessage            string
	Deleting              bool
	CreatedAt             time.Time
	HAMiAssigned          bool
	InitUsageReleased     bool
	// ContainerAllocations contains the decoded devices from this Pod revision, including
	// historical records on terminal Pods. A nil map means no revision-bound projection.
	ContainerAllocations map[string]ContainerDevices
	Containers           []PodContainerSummary
}

const (
	PodRoleKindRole         = "role"
	PodRoleKindReplicaGroup = "replica_group"
)

// PodOwnerReader reads controller ownership, PodReady, and spec-complete container metadata from the Pod cache.
type PodOwnerReader interface {
	ListPodOwnerMeta(ctx context.Context) (map[string]PodOwnerMeta, error)
	GetPodOwnerMeta(ctx context.Context, podUID string) (PodOwnerMeta, bool, error)
}

type PodRepo interface {
	NodeHolderReader
	ListAll(context.Context) ([]*Container, error)
	FindOne(context.Context, string, string) (*Container, error)
}

type PodUseCase struct {
	repo PodRepo
	log  *log.Helper
}

func NewPodUseCase(repo PodRepo, logger log.Logger) *PodUseCase {
	return &PodUseCase{repo: repo, log: log.NewHelper(logger)}
}

func (uc *PodUseCase) NodeHolders(ctx context.Context, name, uid string) (NodeHolders, error) {
	return uc.repo.NodeHolders(ctx, name, uid)
}

func (uc *PodUseCase) ListPodOwnerMeta(ctx context.Context) (map[string]PodOwnerMeta, error) {
	if uc == nil || uc.repo == nil {
		return map[string]PodOwnerMeta{}, nil
	}
	if reader, ok := uc.repo.(PodOwnerReader); ok {
		return reader.ListPodOwnerMeta(ctx)
	}
	return map[string]PodOwnerMeta{}, nil
}

func (uc *PodUseCase) GetPodOwnerMeta(ctx context.Context, podUID string) (PodOwnerMeta, bool, error) {
	if uc == nil || uc.repo == nil || podUID == "" {
		return PodOwnerMeta{}, false, nil
	}
	if reader, ok := uc.repo.(PodOwnerReader); ok {
		return reader.GetPodOwnerMeta(ctx, podUID)
	}
	return PodOwnerMeta{}, false, nil
}

// MatchesLiveContainer checks a cached workload against the live Kubernetes API.
func (uc *PodUseCase) MatchesLiveContainer(ctx context.Context, container *Container) (bool, error) {
	reader, ok := uc.repo.(interface {
		MatchesLiveContainer(context.Context, *Container) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return reader.MatchesLiveContainer(ctx, container)
}

func (uc *PodUseCase) ListAllContainers(ctx context.Context) ([]*Container, error) {
	return uc.repo.ListAll(ctx)
}

func (uc *PodUseCase) FindOneContainer(ctx context.Context, podUID string, name string) (*Container, error) {
	return uc.repo.FindOne(ctx, podUID, name)
}

func (uc *PodUseCase) StatisticsByDeviceId(ctx context.Context, deviceId string) (int32, int32, int32, bool, error) {
	containers, err := uc.repo.ListAll(ctx)
	var vGPU int32 = 0
	var core int32 = 0
	var memory int32 = 0
	if err != nil {
		return vGPU, core, memory, false, err
	}
	vGPU, core, memory, coreKnown := ContainersStatisticsInfo(containers, deviceId)
	return vGPU, core, memory, coreKnown, nil
}

func (uc *PodUseCase) ListAll(ctx context.Context) ([]*Container, error) {
	return uc.repo.ListAll(ctx)
}

// DeviceReservationKey scopes reservations to a specific node incarnation and
// registered device alias so repeated aliases across nodes never bleed.
type DeviceReservationKey struct {
	NodeUID  string
	DeviceID string
}

// MigPlacementMask encodes [start, start+size) into a 32-bit slot mask.
func MigPlacementMask(start, size int32) (uint32, bool) {
	const maxSlots = 32
	if start < 0 || size <= 0 || start+size > maxSlots {
		return 0, false
	}
	if size == maxSlots {
		return ^uint32(0), true
	}
	return ((uint32(1) << uint(size)) - 1) << uint(start), true
}

// AggregateDeviceReservations totals container allocations across all device
// aliases in a single O(C) pass, retaining exact rational compute sums on each
// entry before rounding.
func AggregateDeviceReservations(containers []*Container) map[DeviceReservationKey]DeviceReservation {
	res := make(map[DeviceReservationKey]DeviceReservation)
	usedMasks := make(map[DeviceReservationKey]uint32)
	for _, ctr := range containers {
		if ctr == nil {
			continue
		}
		for _, cd := range ctr.ContainerDevices {
			if cd.UUID == "" {
				continue
			}
			key := DeviceReservationKey{NodeUID: ctr.NodeUID, DeviceID: cd.UUID}
			entry := res[key]
			entry.Slots++
			entry.MemoryMiB += cd.Usedmem
			if cd.CoreAllocationUnknown || cd.ComputeUnlimited {
				entry.CoreUnknown = true
				entry.CoreUnknownCount++
			} else {
				if entry.CoreRat == nil {
					entry.CoreRat = new(big.Rat)
				}
				entry.CoreRat.Add(entry.CoreRat, ExactDeviceCoreRat(cd))
			}
			if cd.Shape == SplitShapeMig {
				if mask, ok := MigPlacementMask(cd.MigPlacement.Start, cd.MigPlacement.Size); ok {
					if usedMasks[key]&mask != 0 {
						entry.MigPlacementConflict = true
						entry.CoreUnknown = true
					}
					usedMasks[key] |= mask
				}
			}
			res[key] = entry
		}
	}
	for key, entry := range res {
		if entry.CoreRat == nil {
			entry.CoreRat = new(big.Rat)
		}
		entry.Cores = RoundRatHalfUpInt32(entry.CoreRat)
		res[key] = entry
	}
	return res
}

// ContainersStatisticsInfo totals allocations for a registered device alias.
// NVIDIA MIG allocations already carry the parent GPU ID at this layer.
func ContainersStatisticsInfo(containers []*Container, deviceID string) (int32, int32, int32, bool) {
	if deviceID == "" {
		return 0, 0, 0, false
	}
	var vGPU, memory int32
	coreRat := new(big.Rat)
	coreKnown := true
	for _, t := range containers {
		for _, cd := range t.ContainerDevices {
			if cd.UUID != deviceID {
				continue
			}
			vGPU = vGPU + 1
			coreRat.Add(coreRat, ExactDeviceCoreRat(cd))
			memory = memory + cd.Usedmem
			if cd.CoreAllocationUnknown || cd.ComputeUnlimited {
				coreKnown = false
			}
		}
	}
	return vGPU, RoundRatHalfUpInt32(coreRat), memory, coreKnown
}
