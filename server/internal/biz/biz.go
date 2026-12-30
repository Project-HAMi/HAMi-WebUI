package biz

import (
	"math/big"

	"github.com/google/wire"
	corev1 "k8s.io/api/core/v1"
)

var ProviderSet = wire.NewSet(
	NewNodeUsecase,
	NewPodUseCase,
	NewSchedulingUsecase,
)

const (
	NvidiaGPUDevice = "NVIDIA"
	HygonGPUDevice  = "DCU"
	HygonHCUDevice  = "HCU"
	AscendGPUDevice = "Ascend"
	MetaxGPUDevice  = "Metax"

	CambriconGPUDevice = "MLU"

	ContainerStatusSuccess     = "success"
	ContainerStatusFailed      = "failed"
	ContainerStatusClosed      = "closed"
	ContainerStatusUnknown     = "unknown"
	ContainerStatusWaiting     = "waiting"
	ContainerStatusNotReady    = "not_ready"
	ContainerStatusError       = "error"
	ContainerStatusTerminating = "terminating"
)

type ContainerDevice struct {
	Idx          int
	UUID         string
	Type         string
	Usedmem      int32
	Usedcores    int32
	UsedCoresRat *big.Rat
	Priority     string

	// Set by providers that interpret allocations against HAMi's device configuration.
	Vendor string
	Shape  string
	// Why Shape is unknown, when the provider can tell.
	ShapeReason string
	Template    string
	// Where a MIG device sits in the GPU's placement space; Size 0 when absent.
	MigPlacement          MigPlacement
	MigComputeSlices      int32 // verified hardware compute slice count n for MIG, 0 when absent/unverified
	MigTotalComputeSlices int32 // verified card compute slice denominator D for MIG, 0 when absent/unverified
	MigUUID               string
	MigGPUInstanceID      *uint32
	MigComputeInstanceID  *uint32
	ComputeUnlimited      bool
	CoreAllocationUnknown bool
	CoreReason            string
	Ascend                *AscendFacts
}

// How HAMi divided a device for one container.
const (
	SplitShapeWhole    = "whole"
	SplitShapeTemplate = "template"
	// HAMi-core, whether on NVIDIA or Ascend.
	SplitShapeSoft    = "soft"
	SplitShapeENPU    = "enpu"
	SplitShapeMig     = "mig"
	SplitShapeUnknown = "unknown"
)

type AscendFacts struct {
	AnnotatedCore   int32
	Template        string
	Recorded        bool
	CardMemory      int64
	NodeRead        bool
	NodeHamiCore    string
	NodeHamiCoreSet bool
	NodeENPU        string
	NodeENPUSet     bool
	Mode            string
	ModeReason      string
	RawMode         string

	MonitorMemoryIdentity bool
}

// ExactDeviceCoreRat returns the exact rational core percentage for d, falling
// back to integer Usedcores when UsedCoresRat is unset.
func ExactDeviceCoreRat(d ContainerDevice) *big.Rat {
	if d.UsedCoresRat != nil {
		return d.UsedCoresRat
	}
	return big.NewRat(int64(d.Usedcores), 1)
}

// RoundRatHalfUpInt32 rounds a rational core percentage half-up once to int32.
func RoundRatHalfUpInt32(r *big.Rat) int32 {
	if r == nil || r.Sign() == 0 {
		return 0
	}
	if r.Sign() < 0 {
		return -RoundRatHalfUpInt32(new(big.Rat).Neg(r))
	}
	num := r.Num()
	den := r.Denom()
	twoNumPlusDen := new(big.Int).Add(new(big.Int).Lsh(num, 1), den)
	twoDen := new(big.Int).Lsh(den, 1)
	return int32(new(big.Int).Quo(twoNumPlusDen, twoDen).Int64())
}

type ContainerDeviceRequest struct {
	Nums             int32
	Type             string
	Memreq           int32
	MemPercentagereq int32
	Coresreq         int32
}

type ContainerDevices []ContainerDevice
type ContainerDeviceRequests map[string]ContainerDeviceRequest

type PodSingleDevice []ContainerDevices

type PodDeviceRequests []ContainerDeviceRequests
type PodDevices map[string]PodSingleDevice

func IsPodInTerminatedState(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}
