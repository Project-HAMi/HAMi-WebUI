package biz

import (
	"context"

	"github.com/go-kratos/kratos/v2/log"
)

// PhysicalCoreBaselinePerDevice is the normalized physical-compute denominator
// used by WebUI allocation metrics. It represents one accelerator at 100
// percentage points; it is not a CUDA-core, AI-core, or schedulable-vCore count.
const PhysicalCoreBaselinePerDevice int32 = 100

type Node struct {
	Name                    string
	IP                      string
	IsSchedulable           bool
	IsReady                 bool
	Uid                     string
	OSImage                 string
	OperatingSystem         string
	KernelVersion           string
	ContainerRuntimeVersion string
	KubeletVersion          string
	KubeProxyVersion        string
	Architecture            string
	CreationTimestamp       string
	Devices                 []*DeviceInfo
}

// MigPlacement is where a MIG device sits in the GPU's placement space.
type MigPlacement struct{ Start, Size int32 }

type MigProfile struct {
	Name       string
	MemoryMB   int32
	SliceCount int32
	Core       int32
	Placements []MigPlacement
}

type DeviceInfo struct {
	Index                   int
	Id                      string
	AliasId                 string
	RegistrationID          string
	Count                   int32
	Devmem                  int32
	Devcore                 int32
	CoreCapacityUnavailable bool
	AscendHamiCoreEnabled   bool
	Type                    string
	Numa                    int
	Mode                    string
	Health                  bool
	NodeName                string
	NodeUid                 string
	Provider                string
	// MIG profiles the device supports, as its plugin registered them.
	MigProfiles []MigProfile
	Driver      string
	// Registered but absent from HAMi's device configuration; HAMi will not use it.
	Unconfigured bool
}

// EffectiveCoreTotal returns the device's registered schedulable compute
// denominator (devcore, which scales with HAMi's deviceCoreScaling), returning
// 0 when soft-slice capacity was explicitly marked unavailable and falling back
// to PhysicalCoreBaselinePerDevice only for unflagged legacy records.
func (d *DeviceInfo) EffectiveCoreTotal() int32 {
	if d == nil {
		return PhysicalCoreBaselinePerDevice
	}
	if d.CoreCapacityUnavailable {
		return 0
	}
	if d.Devcore > 0 {
		return d.Devcore
	}
	return PhysicalCoreBaselinePerDevice
}

type DeviceTotal struct {
	VgpuCount int32
	Cores     int32
	Memory    int32
}

type NodeRepo interface {
	ListAll(context.Context) ([]*Node, error)
	GetNode(context.Context, string) (*Node, error)
	ListAllDevices(context.Context) ([]*DeviceInfo, error)
	FindDeviceByAliasId(string) (*DeviceInfo, error)
}

type NodeUsecase struct {
	repo NodeRepo
	log  *log.Helper
}

func NewNodeUsecase(repo NodeRepo, logger log.Logger) *NodeUsecase {
	return &NodeUsecase{repo: repo, log: log.NewHelper(logger)}
}

func (uc *NodeUsecase) ListAllNodes(ctx context.Context) ([]*Node, error) {
	return uc.repo.ListAll(ctx)
}

func (uc *NodeUsecase) GetNode(ctx context.Context, nodeName string) (*Node, error) {
	return uc.repo.GetNode(ctx, nodeName)
}

func (uc *NodeUsecase) ListAllDevices(ctx context.Context) ([]*DeviceInfo, error) {
	return uc.repo.ListAllDevices(ctx)
}

func (uc *NodeUsecase) FindDeviceByAliasId(aliasId string) (*DeviceInfo, error) {
	return uc.repo.FindDeviceByAliasId(aliasId)
}
