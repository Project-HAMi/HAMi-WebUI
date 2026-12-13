package service

import (
	"context"
	"math"
	"math/big"
	"strings"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/types"

	pb "vgpu/api/v1"
	"vgpu/internal/resourceview"
)

// Only the node pages opt in. Membership, hardware counts and allocations all
// come from one Kubernetes snapshot, including nodes without a legacy provider.
func (s *NodeService) inventoryNodeRows(ctx context.Context, uid string, filters *pb.GetAllNodesReq_Filters) (*pb.NodesReply, error) {
	snapshot, err := s.source.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	inv := makeInventory(snapshot)
	nodes, coverage := inv.nodeRows(uid, observeNodeAllocation)
	addUnresolvedDeviceMetadata(nodes, snapshot.Devices)
	reply := &pb.NodesReply{InventoryCoverage: coverage}
	filtered := filters.GetIp() != "" || filters.GetType() != "" || filters.GetIsSchedulable() != ""
	if filtered {
		reply.InventoryCoverage = newOverviewCoverage(coverage, "node", false)
	}
	for _, node := range nodes {
		n := node.fact
		row := &pb.NodeReply{
			Uid:                     string(n.UID),
			Name:                    n.Name,
			IsReady:                 node.ready,
			IsSchedulable:           node.schedulable,
			CardCnt:                 observedCount(node.deviceCoverage),
			Type:                    node.modelNames(),
			Providers:               node.providerNames(),
			InventoryCoverage:       node.deviceCoverage,
			Ip:                      n.InternalIP,
			OsImage:                 n.SystemInfo.OSImage,
			OperatingSystem:         n.SystemInfo.OperatingSystem,
			Architecture:            strings.ToUpper(n.SystemInfo.Architecture),
			KernelVersion:           n.SystemInfo.KernelVersion,
			KubeletVersion:          n.SystemInfo.KubeletVersion,
			KubeProxyVersion:        n.SystemInfo.KubeProxyVersion,
			ContainerRuntimeVersion: n.SystemInfo.ContainerRuntimeVersion,
		}
		if n.CreatedAt != nil {
			row.CreationTimestamp = n.CreatedAt.Format("2006-01-02 15:04:05")
		}
		if !matchesNodeFilters(row, filters) {
			continue
		}
		if node.allocations != nil {
			node.allocations.fill(row)
		}
		if node.usage != nil {
			node.usage.fill(row)
		}
		reply.List = append(reply.List, row)
		if filtered {
			countRow(reply.InventoryCoverage, node.states)
		}
	}
	if len(reply.List) == 0 && !reply.InventoryCoverage.Complete {
		return nil, kratoserrors.ServiceUnavailable("NODE_INVENTORY_UNAVAILABLE", "Accelerator node inventory is incomplete")
	}
	return reply, nil
}

func canonicalNodeProvider(provider string) string {
	trimmed := strings.TrimSpace(provider)
	switch strings.ToUpper(trimmed) {
	case "DCU", "HCU":
		return "Hygon"
	default:
		return trimmed
	}
}

// Surface registered model and provider metadata from unresolved devices (e.g.
// Ascend910C npu_module registrations) without altering physical card counts.
func addUnresolvedDeviceMetadata(nodes []inventoryNode, devices []resourceview.Device) {
	if len(nodes) == 0 || len(devices) == 0 {
		return
	}
	byUID := make(map[types.UID]*inventoryNode, len(nodes))
	for i := range nodes {
		byUID[nodes[i].fact.UID] = &nodes[i]
	}
	for _, d := range devices {
		if d.Kind == "physical" && d.States["kind"].GetState() == resourceview.Known {
			continue
		}
		if d.ParentIdentity != nil && d.States["parentId"].GetState() == resourceview.Known {
			continue
		}
		n := byUID[d.Identity.NodeUID]
		if n == nil || d.Identity.Node != n.fact.Name {
			continue
		}
		if d.Model != "" && d.States["model"].GetState() == resourceview.Known {
			if n.models == nil {
				n.models = make(map[string]struct{})
			}
			n.models[d.Model] = struct{}{}
		}
		if provider := canonicalNodeProvider(d.Identity.Provider); provider != "" {
			if n.providers == nil {
				n.providers = make(map[string]struct{})
			}
			n.providers[provider] = struct{}{}
		}
	}
}

func observeNodeAllocation(n *inventoryNode, group resourceview.PhysicalGroup) string {
	// No telemetry field histograms are required by the node pages.
	countRow(n.deviceCoverage, nil)
	model, _ := group.Model()
	if provider := canonicalNodeProvider(group.Members[0].Identity.Provider); provider != "" {
		if n.providers == nil {
			n.providers = make(map[string]struct{})
		}
		n.providers[provider] = struct{}{}
	}
	sample := group.Observation(deviceObservation)
	if n.usage == nil {
		n.usage = &nodeUsage{}
	}
	n.usage.add(sample)
	// Schedulable capacity belongs to a single configured registration.
	if len(group.Members) != 1 {
		return model
	}
	device := &group.Members[0]
	if device.Configured == nil || !*device.Configured {
		return model
	}
	if n.allocations == nil {
		n.allocations = &nodeAllocations{}
	}
	used, covered := group.Occupancy()
	n.allocations.slots.add(device.SlotsCapacity, used.Slots, covered)
	if device.Mode != "mig" || device.States["mode"].GetState() != resourceview.Known || device.ComputeSlicesTotal > 0 {
		n.allocations.compute.add(device.ComputeCapacityShare, used.Compute, covered)
	}
	n.allocations.memory.add(device.MemoryCapacityBytes, used.Memory, covered)
	return model
}

type nodeUsage struct {
	utilSum, memUsedSum, memPhysSum float64
	utilCount, memCount             int
}

func (u *nodeUsage) add(sample resourceview.DeviceObservation) {
	if ratio, ok := sample.UtilizationRatio.KnownValue(); ok && validFiniteNonNeg(ratio) {
		u.utilSum += ratio
		u.utilCount++
	}
	used, total := sample.MemoryUsedBytes.Value, sample.MemoryPhysicalBytes.Value
	if used != nil && total != nil && total.Sign() > 0 && used.Sign() >= 0 && used.Cmp(*total) <= 0 {
		usedVal, totalVal := float64(used.Value()), float64(total.Value())
		if validFiniteNonNeg(usedVal) && validFiniteNonNeg(totalVal) && totalVal > 0 {
			u.memUsedSum += usedVal
			u.memPhysSum += totalVal
			u.memCount++
		}
	}
}

func (u *nodeUsage) fill(row *pb.NodeReply) {
	if u.utilCount > 0 {
		row.ComputeUtilizationPercent = proto.Float64(100 * u.utilSum / float64(u.utilCount))
	}
	if u.memCount > 0 && u.memPhysSum > 0 {
		row.MemoryUsagePercent = proto.Float64(100 * u.memUsedSum / u.memPhysSum)
	}
}

type nodeAllocations struct{ slots, compute, memory nodeAllocation }
type nodeAllocation struct {
	totalCapacity, pairedCapacity, used *big.Rat
}

func (p *nodeAllocation) add(capacity resourceview.Quantity, used resourceview.OccupancyTotal, covered bool) {
	capRat, known := capacity.Rat()
	if !known {
		return
	}
	if p.totalCapacity == nil {
		p.totalCapacity = new(big.Rat)
	}
	p.totalCapacity.Add(p.totalCapacity, capRat)
	// The allocation percentage uses the same positive, paired capacities as the overview.
	if covered && used.Unknown == 0 && capRat.Sign() > 0 {
		if p.used == nil {
			p.used = new(big.Rat)
		}
		if p.pairedCapacity == nil {
			p.pairedCapacity = new(big.Rat)
		}
		p.used.Add(p.used, used.RatValue())
		p.pairedCapacity.Add(p.pairedCapacity, capRat)
	}
}

// Legacy callers express compute in integer percentage points and memory in
// MiB. A fractional or overflowing result cannot be represented in those fields.
func wholeInt32Rat(value *big.Rat, multiply, divide int64) *int32 {
	if value == nil || divide <= 0 || value.Sign() < 0 {
		return nil
	}
	scaled := new(big.Rat).Mul(value, big.NewRat(multiply, divide))
	if !scaled.IsInt() {
		return nil
	}
	num := scaled.Num()
	if !num.IsInt64() {
		return nil
	}
	n := num.Int64()
	if n < 0 || n > math.MaxInt32 {
		return nil
	}
	return proto.Int32(int32(n))
}

func (p nodeAllocation) amounts(multiply, divide int64) (*int32, *int32) {
	if p.totalCapacity == nil {
		return nil, nil
	}
	total := wholeInt32Rat(p.totalCapacity, multiply, divide)
	if p.pairedCapacity == nil || p.pairedCapacity.Sign() == 0 {
		return nil, total
	}
	return wholeInt32Rat(p.used, multiply, divide), total
}

func (p nodeAllocation) percent() *float64 {
	if p.pairedCapacity == nil || p.pairedCapacity.Sign() <= 0 {
		return nil
	}
	// Keep the two accumulated rational quantities exact through division.
	// Converting them separately can push 92 GiB / 640 GiB below 14.375%.
	used := new(big.Rat).Mul(p.used, big.NewRat(100, 1))
	percent, _ := used.Quo(used, p.pairedCapacity).Float64()
	return &percent
}

func (p nodeAllocation) pairedFloats() (*float64, *float64) {
	if p.pairedCapacity == nil || p.pairedCapacity.Sign() <= 0 {
		return nil, nil
	}
	usedVal, _ := p.used.Float64()
	capVal, _ := p.pairedCapacity.Float64()
	if !validFiniteNonNeg(usedVal) || !validFiniteNonNeg(capVal) || capVal <= 0 {
		return nil, nil
	}
	return proto.Float64(usedVal), proto.Float64(capVal)
}

func (p nodeAllocation) pairedInt64() (*int64, *int64) {
	if p.pairedCapacity == nil || p.pairedCapacity.Sign() <= 0 {
		return nil, nil
	}
	usedRat, capRat := p.used, p.pairedCapacity
	if usedRat.Sign() < 0 || !usedRat.IsInt() || !capRat.IsInt() || !usedRat.Num().IsInt64() || !capRat.Num().IsInt64() {
		return nil, nil
	}
	u, c := usedRat.Num().Int64(), capRat.Num().Int64()
	if u < 0 || c <= 0 {
		return nil, nil
	}
	return proto.Int64(u), proto.Int64(c)
}

func (a *nodeAllocations) fill(row *pb.NodeReply) {
	row.VgpuUsed, row.VgpuTotal = a.slots.amounts(1, 1)
	row.CoreUsed, row.CoreTotal = a.compute.amounts(100, 1)
	row.MemoryUsed, row.MemoryTotal = a.memory.amounts(1, 1024*1024)
	row.CoreAllocationPercent, row.MemoryAllocationPercent = a.compute.percent(), a.memory.percent()
	row.CoreAllocatedShare, row.CoreCapacityShare = a.compute.pairedFloats()
	row.MemoryAllocatedBytes, row.MemoryCapacityBytes = a.memory.pairedInt64()
	if row.CoreUsed != nil {
		row.CoreUsedKnown = proto.Bool(true)
	}
}
