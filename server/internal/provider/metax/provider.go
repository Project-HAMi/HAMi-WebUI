// Copyright (c) 2025 MetaX Integrated Circuits (Shanghai) Co., Ltd.  All rights reserved.
package metax

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider/util"
)

type Metax struct {
	prom *prom.Client
	log  *log.Helper

	labelSelector string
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

type deviceLabels struct {
	deviceId  uint
	driver    string
	modelName string
	status    int
}

func NewMetax(prom *prom.Client, log *log.Helper, labelSelector string) *Metax {
	return &Metax{
		prom:          prom,
		log:           log,
		labelSelector: labelSelector,
	}
}

func (m *Metax) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Parse(m.labelSelector)
}

func (m *Metax) GetProvider() string {
	return biz.MetaxGPUDevice
}

func (m *Metax) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	return m.FetchDevicesContext(context.Background(), node)
}

func (m *Metax) FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error) {
	deviceCnt, _ := node.Status.Capacity.Name(corev1.ResourceName(MeteaxDevice), resource.DecimalSI).AsInt64()
	if deviceCnt == 0 {
		// sGPU registrations identify each card before mx-exporter is scraped.
		sdeviceListEncode, ok := node.Annotations[MetaxSDeviceAnno]
		if !ok {
			m.log.Warnf("%s node missing %s annotation", node.Name, MetaxSDeviceAnno)
			return nil, nil
		}

		var sDeviceList []sDeviceInfo
		err := json.Unmarshal([]byte(sdeviceListEncode), &sDeviceList)
		if err != nil {
			m.log.Warnf("%s node unmarshal sdevice info with %s failed", node.Name, MetaxSDeviceAnno)
			return nil, err
		}

		labelsByUUID, _ := m.getDeviceLabelsFromPrometheus(ctx, node)
		return m.convertSDevice2Device(sDeviceList, labelsByUUID), nil
	}

	labelsByUUID, err := m.getDeviceLabelsFromPrometheus(ctx, node)
	if err != nil {
		return nil, err
	}
	var deviceInfos []*util.DeviceInfo
	for uuid, deviceLabels := range labelsByUUID {
		memKB, err := m.getDeviceMemoryFromPrometheus(ctx, node, uuid)
		info := &util.DeviceInfo{
			ID:      uuid,
			AliasId: node.Name + "-metax-" + fmt.Sprint(deviceLabels.deviceId),
			Index:   deviceLabels.deviceId,
			Count:   1, // if sgpu is disabled, vgpu is gpu
			Devcore: 100,
			Type:    deviceLabels.modelName,
			Health:  deviceLabels.status == DeviceAvaliable,
			Driver:  deviceLabels.driver,
		}
		if err != nil {
			info.MemoryUnavailable = true
		} else {
			info.Devmem = memKB / 1024 // KB -> MB
		}
		deviceInfos = append(deviceInfos, info)
	}

	return deviceInfos, nil
}

func (m *Metax) CanReusePreviousDevices(node *corev1.Node, prev []*util.DeviceInfo) bool {
	deviceCnt, _ := node.Status.Capacity.Name(corev1.ResourceName(MeteaxDevice), resource.DecimalSI).AsInt64()
	if deviceCnt <= 0 || len(prev) == 0 {
		return false
	}
	for _, d := range prev {
		if d.Count != 1 || d.AliasId != node.Name+"-metax-"+fmt.Sprint(d.Index) {
			return false
		}
	}
	return true
}

func (m *Metax) convertSDevice2Device(sDeviceList []sDeviceInfo, labelsByUUID map[string]*deviceLabels) []*util.DeviceInfo {
	var deviceInfos []*util.DeviceInfo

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
		}

		// Some plugin versions register the sharing mode in the model field.
		if sDevice.Model != "sgpu" && sDevice.Model != "native" {
			deviceInfo.Type = sDevice.Model
		}

		if sample, ok := labelsByUUID[sDevice.Uuid]; ok {
			deviceInfo.Index = sample.deviceId
			deviceInfo.Driver = sample.driver
			if sample.modelName != "" {
				deviceInfo.Type = sample.modelName
			}
		}

		deviceInfos = append(deviceInfos, deviceInfo)
	}

	return deviceInfos
}

func (m *Metax) getDeviceMemoryFromPrometheus(ctx context.Context, node *corev1.Node, deviceUUID string) (int32, error) {
	if m.prom == nil {
		return 0, fmt.Errorf("%w: prometheus client is nil", util.ErrTelemetryUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%w: %v", util.ErrTelemetryUnavailable, err)
	}

	expr := prom.Series("mx_memory_total", prom.Eq("Hostname", node.Name), prom.Eq("uuid", deviceUUID), prom.Eq("type", "vram"))
	res, err := m.prom.Instant(ctx, expr, time.Now())
	if err != nil {
		m.log.Warnf("Failed to query mx_memory_total for node %s device %s: %v", node.Name, deviceUUID, err)
		return 0, fmt.Errorf("%w: %v", util.ErrTelemetryUnavailable, err)
	}
	if res.Incomplete() {
		m.log.Warnf("Incomplete mx_memory_total response for node %s device %s", node.Name, deviceUUID)
		return 0, fmt.Errorf("%w: incomplete prometheus response", util.ErrTelemetryUnavailable)
	}

	resVec, ok := res.Value.(model.Vector)
	if !ok {
		m.log.Warnf("Unexpect result type: %v", res.Value)
		return 0, fmt.Errorf("%w: unexpected prometheus result type %T", util.ErrTelemetryUnavailable, res.Value)
	}

	if len(resVec) > 0 {
		return int32(resVec[0].Value), nil
	}

	return 0, nil
}

func (m *Metax) getDeviceLabelsFromPrometheus(ctx context.Context, node *corev1.Node) (map[string]*deviceLabels, error) {
	labelsMap := make(map[string]*deviceLabels)
	if m.prom == nil {
		return nil, fmt.Errorf("%w: prometheus client is nil", util.ErrTelemetryUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", util.ErrTelemetryUnavailable, err)
	}

	expr := prom.Series("mx_gpu_state", prom.Eq("Hostname", node.Name))
	res, err := m.prom.Instant(ctx, expr, time.Now())
	if err != nil {
		m.log.Warnf("Failed to query mx_gpu_state for node %s: %v", node.Name, err)
		return nil, fmt.Errorf("%w: %v", util.ErrTelemetryUnavailable, err)
	}
	if res.Incomplete() {
		m.log.Warnf("Incomplete mx_gpu_state response for node %s", node.Name)
		return nil, fmt.Errorf("%w: incomplete prometheus response", util.ErrTelemetryUnavailable)
	}

	resVec, ok := res.Value.(model.Vector)
	if !ok {
		m.log.Warnf("Unexpect result type: %v", res.Value)
		return nil, fmt.Errorf("%w: unexpected prometheus result type %T", util.ErrTelemetryUnavailable, res.Value)
	}

	for _, sample := range resVec {
		uuid := string(sample.Metric["uuid"])
		if uuid == "" {
			continue
		}

		deviceIdStr := string(sample.Metric["deviceId"])
		deviceId, err := strconv.ParseUint(deviceIdStr, 10, strconv.IntSize)
		if err != nil {
			m.log.Warnf("Convert deviceId string %s to integer failed", deviceIdStr)
			continue
		}

		deviceStatus, _ := strconv.Atoi(sample.Value.String())

		labelsMap[uuid] = &deviceLabels{
			deviceId:  uint(deviceId),
			driver:    string(sample.Metric["driver_version"]),
			modelName: string(sample.Metric["modelName"]),
			status:    deviceStatus,
		}
	}

	return labelsMap, nil
}
