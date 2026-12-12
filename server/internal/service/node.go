package service

import (
	"context"
	"math/big"
	"sort"
	"strconv"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/gookit/goutil/arrutil"
	"google.golang.org/protobuf/proto"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/resourceview"
)

type NodeService struct {
	uc     *biz.NodeUsecase
	pod    *biz.PodUseCase
	source resourceview.SnapshotSource
}

func NewNodeService(uc *biz.NodeUsecase, pod *biz.PodUseCase, source *resourceview.ObservedSnapshotSource) *NodeService {
	var snapSource resourceview.SnapshotSource
	if source != nil {
		snapSource = source
	}
	return &NodeService{uc: uc, pod: pod, source: snapSource}
}

func (s *NodeService) GetAllNodes(ctx context.Context, req *pb.GetAllNodesReq) (*pb.NodesReply, error) {
	if req.GetUseResourceInventory() {
		return s.inventoryNodeRows(ctx, "", req.GetFilters())
	}
	filters := req.GetFilters()
	nodes, err := s.uc.ListAllNodes(ctx)
	if err != nil {
		return nil, err
	}

	// Fetch containers once (StatisticsByDeviceId used to re-list per device).
	// Memory capacity comes from DeviceInfo.Devmem, and compute capacity uses
	// each device's registered budget when present (falling back to the physical
	// baseline for legacy records without a registered budget).
	containers, err := s.pod.ListAllContainers(ctx)
	if err != nil {
		return nil, err
	}
	reservations := biz.AggregateDeviceReservations(containers)

	var res = &pb.NodesReply{List: []*pb.NodeReply{}}
	for _, node := range nodes {
		nodeReply := s.buildNodeReply(node, reservations)

		if !matchesNodeFilters(nodeReply, filters) {
			continue
		}
		res.List = append(res.List, nodeReply)
	}

	sort.SliceStable(res.List, func(i, j int) bool {
		return res.List[i].Name < res.List[j].Name
	})

	return res, nil
}

func matchesNodeFilters(node *pb.NodeReply, filters *pb.GetAllNodesReq_Filters) bool {
	if ip := filters.GetIp(); ip != "" && ip != node.Ip {
		return false
	}
	if model := filters.GetType(); model != "" && !arrutil.InStrings(model, node.Type) {
		return false
	}
	schedulable, err := strconv.ParseBool(filters.GetIsSchedulable())
	return err != nil || (node.IsSchedulable != nil && *node.IsSchedulable == schedulable)
}

func (s *NodeService) GetNode(ctx context.Context, req *pb.GetNodeReq) (*pb.NodeReply, error) {
	if req.GetUseResourceInventory() {
		if req.GetUid() == "" {
			return nil, kratoserrors.BadRequest("INVALID_ARGUMENT", "Missing node UID").WithMetadata(map[string]string{"param": "uid"})
		}
		nodes, err := s.inventoryNodeRows(ctx, req.GetUid(), nil)
		if err != nil {
			return nil, err
		}
		if len(nodes.List) == 0 {
			return nil, kratoserrors.NotFound("RESOURCE_NODE_NOT_FOUND", "Accelerator node was not found")
		}
		return nodes.List[0], nil
	}
	node, err := s.uc.GetNode(ctx, req.Uid)
	if err != nil {
		return nil, err
	}

	containers, err := s.pod.ListAllContainers(ctx)
	if err != nil {
		return nil, err
	}

	reservations := biz.AggregateDeviceReservations(containers)
	return s.buildNodeReply(node, reservations), nil
}

// buildNodeReply assembles a node reply from in-memory state only. The caller
// passes pre-aggregated per-device reservations so per-device lookups stay O(1)
// rather than rescanning all containers for every device.
func (s *NodeService) buildNodeReply(node *biz.Node, reservations map[biz.DeviceReservationKey]biz.DeviceReservation) *pb.NodeReply {
	coreUsedKnown := true
	nodeReply := &pb.NodeReply{
		Name:                    node.Name,
		Uid:                     node.Uid,
		Ip:                      node.IP,
		IsSchedulable:           proto.Bool(node.IsSchedulable),
		IsReady:                 proto.Bool(node.IsReady),
		OsImage:                 node.OSImage,
		OperatingSystem:         node.OperatingSystem,
		KernelVersion:           node.KernelVersion,
		ContainerRuntimeVersion: node.ContainerRuntimeVersion,
		KubeletVersion:          node.KubeletVersion,
		KubeProxyVersion:        node.KubeProxyVersion,
		Architecture:            node.Architecture,
		CreationTimestamp:       node.CreationTimestamp,
	}

	var vgpuTotal, coreTotal, memoryTotal, vgpuUsed, memoryUsed int32
	coreRat := new(big.Rat)
	for _, device := range node.Devices {
		nodeReply.Type = append(nodeReply.Type, device.Type)
		isMIG := device.Mode == "mig"
		migComputeVerified := false
		if isMIG {
			_, migComputeVerified = nvidia.VerifiedBizMigComputeSlices(device.MigProfiles, device.Count)
		}
		includeCompute := (!isMIG || migComputeVerified) && !device.CoreCapacityUnavailable
		if !device.Unconfigured {
			vgpuTotal += device.Count
			if includeCompute {
				coreTotal += device.EffectiveCoreTotal()
			}
			memoryTotal += device.Devmem
		}
		key := biz.DeviceReservationKey{NodeUID: device.NodeUid, DeviceID: device.AliasId}
		reservation := reservations[key]
		vgpuUsed += reservation.Slots
		if includeCompute {
			if reservation.CoreRat != nil {
				coreRat.Add(coreRat, reservation.CoreRat)
			} else {
				coreRat.Add(coreRat, big.NewRat(int64(reservation.Cores), 1))
			}
			if reservation.CoreUnknown || reservation.MigPlacementConflict {
				coreUsedKnown = false
			}
		}
		memoryUsed += reservation.MemoryMiB
	}
	coreUsed := biz.RoundRatHalfUpInt32(coreRat)
	nodeReply.CoreUsedKnown = &coreUsedKnown

	nodeReply.Type = arrutil.Unique(nodeReply.Type)
	nodeReply.CardCnt = proto.Int32(int32(len(node.Devices)))
	nodeReply.VgpuTotal, nodeReply.CoreTotal, nodeReply.MemoryTotal = &vgpuTotal, &coreTotal, &memoryTotal
	nodeReply.VgpuUsed, nodeReply.CoreUsed, nodeReply.MemoryUsed = &vgpuUsed, &coreUsed, &memoryUsed

	return nodeReply
}
