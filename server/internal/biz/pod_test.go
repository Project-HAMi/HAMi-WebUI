package biz

import (
	"math/big"
	"testing"
)

func TestContainersStatisticsInfoKeepsNumberedDevicesApart(t *testing.T) {
	for _, prefix := range []string{"n-cambricon-mlu-", "n-metax-"} {
		containers := []*Container{
			{ContainerDevices: ContainerDevices{{UUID: prefix + "1", Usedcores: 30, Usedmem: 1024}}},
			{ContainerDevices: ContainerDevices{{UUID: prefix + "10", Usedcores: 100, Usedmem: 81920}}},
		}
		for _, tc := range []struct {
			device             string
			vgpu, core, memory int32
		}{
			{prefix + "1", 1, 30, 1024},
			{prefix + "10", 1, 100, 81920},
		} {
			vgpu, core, memory, _ := ContainersStatisticsInfo(containers, tc.device)
			if vgpu != tc.vgpu || core != tc.core || memory != tc.memory {
				t.Fatalf("%s: vgpu=%d core=%d memory=%d, want %d %d %d", tc.device, vgpu, core, memory, tc.vgpu, tc.core, tc.memory)
			}
		}
	}
}

func TestContainersStatisticsInfoMatchesNothingForAnEmptyID(t *testing.T) {
	containers := []*Container{
		{ContainerDevices: ContainerDevices{{UUID: "GPU-A", Usedcores: 30, Usedmem: 1024}}},
		{ContainerDevices: ContainerDevices{{UUID: "", Usedcores: 50, Usedmem: 2048}}},
	}
	if vgpu, core, memory, known := ContainersStatisticsInfo(containers, ""); vgpu != 0 || core != 0 || memory != 0 || known {
		t.Fatalf("empty ID: vgpu=%d core=%d memory=%d known=%v, want nothing", vgpu, core, memory, known)
	}
}

func TestExactRationalCoreAggregationAvoidsPrematureRounding(t *testing.T) {
	vir03 := func() ContainerDevice {
		return ContainerDevice{
			UUID: "NPU-0", Type: "Ascend910B2", Vendor: AscendGPUDevice,
			Usedmem: 8192, Usedcores: 13, UsedCoresRat: big.NewRat(25, 2),
		}
	}
	vir06 := func() ContainerDevice {
		return ContainerDevice{
			UUID: "NPU-0", Type: "Ascend910B2", Vendor: AscendGPUDevice,
			Usedmem: 16384, Usedcores: 25, UsedCoresRat: big.NewRat(25, 1),
		}
	}

	twoVir03 := []*Container{
		{PodUID: "p1", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir03()}},
		{PodUID: "p2", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir03()}},
	}
	resTwo := AggregateDeviceReservations(twoVir03)
	key := DeviceReservationKey{NodeUID: "n1", DeviceID: "NPU-0"}
	if got := resTwo[key]; got.Slots != 2 || got.Cores != 25 || got.MemoryMiB != 16384 || got.CoreUnknown {
		t.Fatalf("AggregateDeviceReservations(2x vir03) = %+v, want slots=2 cores=25 mem=16384 known", got)
	}
	_, ratsTwo := AggregateDeviceReservationsExact(twoVir03)
	if ratsTwo[key] == nil || ratsTwo[key].Cmp(big.NewRat(25, 1)) != 0 {
		t.Fatalf("AggregateDeviceReservationsExact(2x vir03) rat = %v, want 25/1", ratsTwo[key])
	}
	if vgpu, core, mem, known := ContainersStatisticsInfo(twoVir03, "NPU-0"); vgpu != 2 || core != 25 || mem != 16384 || !known {
		t.Fatalf("ContainersStatisticsInfo(2x vir03) = (%d, %d, %d, %v), want (2, 25, 16384, true)", vgpu, core, mem, known)
	}

	fullCard := []*Container{
		{PodUID: "p1", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir03()}},
		{PodUID: "p2", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir03()}},
		{PodUID: "p3", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir06()}},
		{PodUID: "p4", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir06()}},
		{PodUID: "p5", Name: "c1", NodeUID: "n1", ContainerDevices: ContainerDevices{vir06()}},
	}
	resFull := AggregateDeviceReservations(fullCard)
	if got := resFull[key]; got.Slots != 5 || got.Cores != 100 || got.MemoryMiB != 65536 || got.CoreUnknown {
		t.Fatalf("AggregateDeviceReservations(full 24/24 card) = %+v, want slots=5 cores=100 mem=65536 known", got)
	}
	if vgpu, core, mem, known := ContainersStatisticsInfo(fullCard, "NPU-0"); vgpu != 5 || core != 100 || mem != 65536 || !known {
		t.Fatalf("ContainersStatisticsInfo(full 24/24 card) = (%d, %d, %d, %v), want (5, 100, 65536, true)", vgpu, core, mem, known)
	}
}
