package hygon

import (
	"context"
	"errors"
	"fmt"
	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"strconv"
	"strings"
	"time"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

type Hygon struct {
	prom *prom.Client
	log  *log.Helper

	nodeSelectors string
	hcuSelector   labels.Selector
	catalog       devicecatalog.Source
}

func NewHygon(prom *prom.Client, log *log.Helper, nodeSelectors string) *Hygon {
	return NewHygonWithConfig(prom, log, nodeSelectors, nil, nil)
}

func NewHygonWithConfig(prom *prom.Client, log *log.Helper, nodeSelectors string, hcuSelector labels.Selector, catalog devicecatalog.Source) *Hygon {
	return &Hygon{
		prom:          prom,
		log:           log,
		nodeSelectors: nodeSelectors,
		hcuSelector:   hcuSelector,
		catalog:       catalog,
	}
}

func (h *Hygon) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Parse(h.nodeSelectors)
}

func (h *Hygon) GetProvider() string {
	return HygonDCUDevice
}

// SameRegistrationInputs reports whether every node field read by legacy DCU
// registration decoding is unchanged between prev and next. Unrelated node
// annotations (such as scheduling locks or handshakes) do not invalidate
// cached Prometheus serial mappings on local-only refreshes.
func (h *Hygon) SameRegistrationInputs(prev, next *corev1.Node) bool {
	if prev == nil || next == nil || prev.UID != next.UID || prev.Name != next.Name {
		return false
	}
	dcuSel, err := h.GetNodeDevicePluginLabels()
	if err != nil {
		return false
	}
	if dcuSel.Matches(labels.Set(prev.Labels)) != dcuSel.Matches(labels.Set(next.Labels)) ||
		dcuSelectorContends(dcuSel, prev) != dcuSelectorContends(dcuSel, next) {
		return false
	}
	prevHCU := h.hcuSelector != nil && h.hcuSelector.Matches(labels.Set(prev.Labels))
	nextHCU := h.hcuSelector != nil && h.hcuSelector.Matches(labels.Set(next.Labels))
	if prevHCU != nextHCU {
		return false
	}
	var snapshot *devicecatalog.Snapshot
	if h.catalog != nil {
		snapshot = h.catalog.Snapshot()
	}
	configuredKey, _ := configuredRegistrationAnnotation(snapshot)
	return sameAnnotation(prev, next, RegisterAnnos) &&
		sameAnnotation(prev, next, HCURegisterAnnos) &&
		sameAnnotation(prev, next, configuredKey)
}

func sameAnnotation(prev, next *corev1.Node, key string) bool {
	prevVal, prevOK := prev.Annotations[key]
	nextVal, nextOK := next.Annotations[key]
	return prevOK == nextOK && prevVal == nextVal
}

type DeviceMeta struct {
	UUID   string
	Type   string
	Driver string
}

func (h *Hygon) GetDevicesFromPrometheus(node *corev1.Node) map[string]*util.DeviceInfo {
	return h.getDevicesFromPrometheusContext(context.Background(), node)
}

func (h *Hygon) getDevicesFromPrometheusContext(ctx context.Context, node *corev1.Node) map[string]*util.DeviceInfo {
	deviceMap := make(map[string]*util.DeviceInfo)
	if h.prom == nil || ctx.Err() != nil {
		return deviceMap
	}
	expr := prom.Series("dcu_temp", prom.Eq("node", node.Name))

	res, err := h.prom.Instant(ctx, expr, time.Now())
	if err != nil {
		h.log.Warnf("Failed to query dcu_temp for node %s: %v", node.Name, err)
		return deviceMap
	}
	if res.Incomplete() {
		h.log.Warnf("Incomplete dcu_temp response for node %s", node.Name)
		return deviceMap
	}

	vector, ok := res.Value.(model.Vector)
	if !ok {
		h.log.Warnf("Unexpected result type: %v", res.Value)
		return deviceMap
	}

	for _, sample := range vector {
		minorNumber := string(sample.Metric["minor_number"])
		index, _ := strconv.Atoi(minorNumber)
		deviceMap[minorNumber] = &util.DeviceInfo{
			ID:    string(sample.Metric["device_id"]),
			Index: uint(index),
		}
	}

	return deviceMap
}

func (h *Hygon) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	return h.FetchDevicesContext(context.Background(), node)
}

func (h *Hygon) FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error) {
	devEncoded, ok := node.Annotations[RegisterAnnos]
	if !ok {
		return []*util.DeviceInfo{}, errors.New("annos not found " + RegisterAnnos)
	}
	var snapshot *devicecatalog.Snapshot
	if h.catalog != nil {
		snapshot = h.catalog.Snapshot()
	}
	dcuSel, _ := h.GetNodeDevicePluginLabels()
	hcuSelected := h.hcuSelector != nil && h.hcuSelector.Matches(labels.Set(node.Labels))
	if !resolveDCURegistration(node, snapshot, true, hcuSelected, dcuSelectorContends(dcuSel, node)) {
		return []*util.DeviceInfo{}, nil
	}
	nodedevices, err := util.DecodeNodeDevices(devEncoded, h.log)
	if err != nil {
		h.log.Errorw("failed to decode node devices", err, "node", node.Name, "device annotation", devEncoded)
		return []*util.DeviceInfo{}, err
	}
	if len(nodedevices) == 0 {
		h.log.Infow("event", "no gpu device found", "node", node.Name, "device annotation", devEncoded)
		return []*util.DeviceInfo{}, errors.New("no gpu found on node")
	}
	devDecoded := util.EncodeNodeDevices(nodedevices, h.log)
	h.log.Infow("event", "nodes device information", "node", node.Name, "nodedevices", devDecoded)
	nonSlotIDs := nonSlotDCUDeviceIDs(node, !hcuSelected)
	devDetail := h.getDevicesFromPrometheusContext(ctx, node)
	for _, nodedevice := range nodedevices {
		// The registration format carries a default mode value, whereas Hygon
		// cards share via the vendor's native sharing plugin rather than HAMi-core.
		nodedevice.Mode = ModeNativeSharing
		if nonSlotIDs[nodedevice.ID] {
			continue
		}
		idParts := strings.Split(nodedevice.ID, "-")
		if len(idParts) < 2 {
			h.log.Warnf("Invalid nodedevice.ID format: %s", nodedevice.ID)
			continue
		}

		devDetailID := idParts[1]
		if len(idParts) == 2 && idParts[0] == "DCU" {
			if minor, err := strconv.Atoi(devDetailID); err == nil && minor >= 0 {
				nodedevice.AliasId = fmt.Sprintf("%s-dcu-%d", node.Name, minor)
			}
		}
		devInfo, exists := devDetail[devDetailID]
		if !exists {
			h.log.Warnf("Device ID %s not found in devDetail", devDetailID)
			continue
		}

		if devInfo.ID != "" && devInfo.ID != nodedevice.ID {
			nodedevice.RegistrationID = nodedevice.ID
		}
		nodedevice.ID = devInfo.ID
		nodedevice.AliasId = fmt.Sprintf("%s-dcu-%d", node.Name, devInfo.Index)
	}
	return nodedevices, nil
}
