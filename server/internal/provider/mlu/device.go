package mlu

import (
	"vgpu/internal/provider/util"
)

const (
	CambriconMLUDevice     = "MLU"
	CambriconMLUCommonWord = "MLU"
	MluMemSplitLimit       = "CAMBRICON_SPLIT_MEMS"
	MluMemSplitIndex       = "CAMBRICON_SPLIT_VISIBLE_DEVICES"
	MluMemSplitEnable      = "CAMBRICON_SPLIT_ENABLE"
	MLUInUse               = "cambricon.com/use-mlutype"
	MLUNoUse               = "cambricon.com/nouse-mlutype"
	// MLUUseUUID is user can use specify MLU device for set MLU UUID.
	MLUUseUUID = "cambricon.com/use-gpuuuid"
	// MLUNoUseUUID is user can not use specify MLU device for set MLU UUID.
	MLUNoUseUUID          = "cambricon.com/nouse-gpuuuid"
	DsmluLockTime         = "cambricon.com/dsmlu.lock"
	DsmluResourceAssigned = "CAMBRICON_DSMLU_ASSIGHED"
	retry                 = 5

	CambriconDeviceAnnosOnNode = "cambricon.com/mlu"
	CambriconDeviceAnnosOnPod  = "cambricon.com/smlu"
	CambriconResourcePrefix    = "cambricon.com/"
	CambriconCoreResource      = ".smlu.vcore"
	CambriconMemResource       = ".smlu.vmemory"
	CambriconDeviceRealCount   = "cambricon.com/real-mlu-counts"
	// CambriconMemoryFactor is the MiB in one vmemory unit of node capacity, as HAMi counts it.
	CambriconMemoryFactor = 256
	// SlotMarker separates the node name from the board index in synthetic MLU slot IDs.
	SlotMarker = "-cambricon-mlu-"
)

func init() {
	util.SupportDevices[CambriconMLUDevice] = "hami.io/cambricon-mlu-devices-allocated"
}
