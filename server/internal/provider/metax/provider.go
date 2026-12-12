// Copyright (c) 2025 MetaX Integrated Circuits (Shanghai) Co., Ltd.  All rights reserved.
package metax

import (
	"encoding/json"
	"fmt"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

type Metax struct {
	log           *log.Helper
	labelSelector string
	catalog       devicecatalog.Source
}

type sDeviceInfo struct {
	Uuid          string `json:"uuid"`
	Bdf           string `json:"bdf"`
	Model         string `json:"model"`
	TotalDevCount int32  `json:"totalDevCount"`
	TotalCompute  int32  `json:"totalCompute"`
	TotalVRam     int32  `json:"totalVRam"`
	Numa          int    `json:"numa"`
	Healthy       bool   `json:"healthy"`
}

func NewMetax(log *log.Helper, labelSelector string, catalog devicecatalog.Source) *Metax {
	return &Metax{
		log:           log,
		labelSelector: labelSelector,
		catalog:       catalog,
	}
}

func (m *Metax) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Parse(m.labelSelector)
}

func (m *Metax) GetProvider() string {
	return biz.MetaxGPUDevice
}

func (m *Metax) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	// sGPU registrations identify each card directly and take precedence when present.
	if sdeviceListEncode, ok := node.Annotations[MetaxSDeviceAnno]; ok {
		var sDeviceList []sDeviceInfo
		if err := json.Unmarshal([]byte(sdeviceListEncode), &sDeviceList); err != nil {
			m.log.Warnf("%s node unmarshal sdevice info with %s failed", node.Name, MetaxSDeviceAnno)
			return nil, err
		}
		return convertSDevice2Device(sDeviceList), nil
	}

	var catalog *devicecatalog.Snapshot
	if m.catalog != nil {
		catalog = m.catalog.Snapshot()
	}
	plan, found := resolveNativeMetaXCapacity(node, catalog)
	if !found {
		return nil, nil
	}
	if plan.invalid {
		return nil, fmt.Errorf("node %s has invalid native MetaX capacity for %s", node.Name, plan.countKey)
	}
	unconfigured := catalog != nil && catalog.Loaded() && !plan.configured
	deviceInfos := make([]*util.DeviceInfo, 0, plan.count)
	for i := int64(0); i < plan.count; i++ {
		slotID := fmt.Sprintf("%s-metax-%d", node.Name, i)
		deviceInfos = append(deviceInfos, &util.DeviceInfo{
			ID:           slotID,
			AliasId:      slotID,
			Index:        uint(i),
			Count:        1, // whole-card native MetaX mode
			Devmem:       0, // isolate HAMi's 65536 MiB placeholder; physical VRAM comes from verified telemetry
			Devcore:      100,
			Mode:         ModeWhole,
			Unconfigured: unconfigured,
		})
	}
	return deviceInfos, nil
}

func convertSDevice2Device(sDeviceList []sDeviceInfo) []*util.DeviceInfo {
	deviceInfos := make([]*util.DeviceInfo, 0, len(sDeviceList))
	for _, sDevice := range sDeviceList {
		if sDevice.Uuid == "" {
			continue
		}
		deviceInfo := &util.DeviceInfo{
			ID:      sDevice.Uuid,
			AliasId: sDevice.Uuid,
			Count:   sDevice.TotalDevCount,
			Devmem:  sDevice.TotalVRam, // MB
			Devcore: sDevice.TotalCompute,
			Numa:    sDevice.Numa,
			Health:  sDevice.Healthy,
			Mode:    ModeSGPU,
		}
		// Some plugin versions register the sharing mode in the model field;
		// leave Type empty so verified telemetry observations populate the hardware model.
		if !isPlaceholderSGPUMode(sDevice.Model) {
			deviceInfo.Type = sDevice.Model
		}
		deviceInfos = append(deviceInfos, deviceInfo)
	}
	return deviceInfos
}
