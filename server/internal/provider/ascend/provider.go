package ascend

import (
	"context"
	"fmt"
	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"slices"
	"sort"
	"strings"
	"time"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

type Ascend struct {
	prom    *prom.Client
	log     *log.Helper
	catalog devicecatalog.Source

	nodeSelectors string
}

func NewAscend(prom *prom.Client, log *log.Helper, nodeSelectors string, catalog devicecatalog.Source) *Ascend {
	return &Ascend{
		prom:          prom,
		log:           log,
		nodeSelectors: nodeSelectors,
		catalog:       catalog,
	}
}

func (a *Ascend) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Parse(a.nodeSelectors)
}

func (a *Ascend) GetProvider() string {
	return AscendDevice
}

// SameRegistrationInputs reports whether every node field read by Ascend
// registration decoding is unchanged between prev and next. Unrelated node
// annotations (such as scheduling locks) do not invalidate cached Prometheus
// health on local-only refreshes.
func (a *Ascend) SameRegistrationInputs(prev, next *corev1.Node) bool {
	if prev == nil || next == nil || prev.UID != next.UID || prev.Name != next.Name {
		return false
	}
	sel, err := a.GetNodeDevicePluginLabels()
	if err != nil || sel.Matches(labels.Set(prev.Labels)) != sel.Matches(labels.Set(next.Labels)) {
		return false
	}
	if !sameAnnotation(prev, next, NodeHamiCoreAnnotation) || !sameAnnotation(prev, next, NodeENPUAnnotation) {
		return false
	}
	var snapshot *devicecatalog.Snapshot
	if a.catalog != nil {
		snapshot = a.catalog.Snapshot()
	}
	prevWords := ascendRegistrationWords(prev, snapshot)
	nextWords := ascendRegistrationWords(next, snapshot)
	if !slices.Equal(prevWords, nextWords) {
		return false
	}
	for _, word := range prevWords {
		if !sameAnnotation(prev, next, registerAnnotationPrefix+word) {
			return false
		}
		if len(prevWords) > 1 && !sameAnnotation(prev, next, handshakeAnnotationPrefix+word) {
			return false
		}
	}
	return true
}

func sameAnnotation(prev, next *corev1.Node, key string) bool {
	prevVal, prevOK := prev.Annotations[key]
	nextVal, nextOK := next.Annotations[key]
	return prevOK == nextOK && prevVal == nextVal
}

func ascendRegistrationWords(node *corev1.Node, snapshot *devicecatalog.Snapshot) []string {
	words := map[string]bool{}
	for _, word := range snapshot.AscendCommonWords() {
		if _, ok := node.Annotations[registerAnnotationPrefix+word]; ok {
			words[word] = true
		}
	}
	for annotationKey := range node.Annotations {
		word := strings.TrimPrefix(annotationKey, registerAnnotationPrefix)
		if strings.HasPrefix(annotationKey, registerAnnotationPrefix) && strings.HasPrefix(word, legacyCommonWordPrefix) {
			words[word] = true
		}
	}
	ordered := make([]string, 0, len(words))
	for word := range words {
		ordered = append(ordered, word)
	}
	sort.Strings(ordered)
	return ordered
}

type DeviceMeta struct {
	UUID   string
	Type   string
	Driver string
}

func (a *Ascend) GetDevicesFromPrometheus(node *corev1.Node) map[string]*util.DeviceInfo {
	return a.getDevicesFromPrometheusContext(context.Background(), node)
}

func (a *Ascend) getDevicesFromPrometheusContext(ctx context.Context, node *corev1.Node) map[string]*util.DeviceInfo {
	device := make(map[string]*util.DeviceInfo)
	if a.prom == nil || ctx.Err() != nil {
		return device
	}
	expr := prom.Series("npu_chip_info_health_status", prom.Eq("node", node.Name))
	res, err := a.prom.Instant(ctx, expr, time.Now())
	if err != nil {
		a.log.Warnf("query npu_chip_info_health_status for node %s failed: %v", node.Name, err)
	} else if res.Incomplete() {
		a.log.Warnf("query npu_chip_info_health_status for node %s returned incomplete response", node.Name)
	} else {
		ds, ok := res.Value.(model.Vector)
		if !ok {
			a.log.Warnf("vectorValue: %v, failed", res.Value)
		} else {
			for _, d := range ds {
				vdieID := string(d.Metric["vdie_id"])
				if vdieID == "" {
					continue
				}
				health := false
				if d.Value.Equal(1) {
					health = true
				}
				device[vdieID] = &util.DeviceInfo{
					ID:     vdieID,
					Type:   string(d.Metric["model_name"]),
					Driver: "-",
					Health: health,
				}
			}
		}
	}
	return device
}

func (a *Ascend) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	return a.FetchDevicesContext(context.Background(), node)
}

func (a *Ascend) FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error) {
	nodeDevices, err := decodeRegisteredDevices(node, a.catalog.Snapshot())
	if err != nil {
		return nil, err
	}
	if len(nodeDevices) == 0 {
		return []*util.DeviceInfo{}, nil
	}

	telemetryDevices := a.getDevicesFromPrometheusContext(ctx, node)
	for i, matched := range reconcileRegisteredDevices(nodeDevices, telemetryDevices) {
		if !matched {
			log.Infof("Ascend device %s (index %d) not found in Prometheus telemetry", nodeDevices[i].AliasId, nodeDevices[i].Index)
		}
	}
	return nodeDevices, nil
}

func reconcileRegisteredDevices(nodeDevices []*util.DeviceInfo, telemetryDevices map[string]*util.DeviceInfo) []bool {
	matched := make([]bool, len(nodeDevices))
	for i, nodeDevice := range nodeDevices {
		nodeDevices[i].AliasId = nodeDevice.ID
		if telemetryDevice, exists := telemetryDevices[nodeDevice.ID]; exists {
			nodeDevices[i].Health = telemetryDevice.Health
			matched[i] = true
		}
	}
	return matched
}

// Unlisted Ascend* registrations stay visible, marked unconfigured.
func decodeRegisteredDevices(node *corev1.Node, snapshot *devicecatalog.Snapshot) ([]*util.DeviceInfo, error) {
	type candidate struct {
		device    *util.DeviceInfo
		reported  time.Time
		hasReport bool
		key       string
	}
	candidates := make(map[string]candidate)
	caps := ResolveNodeCapabilities(node, snapshot)
	mode := caps.SplitMode()
	words := ascendRegistrationWords(node, snapshot)
	for _, commonWord := range words {
		annotationKey := registerAnnotationPrefix + commonWord
		_, configured := snapshot.AscendModel(commonWord)
		annotation := node.Annotations[annotationKey]
		nodeDevices, err := util.UnMarshalNodeDevices(annotation)
		if err != nil {
			return nil, fmt.Errorf("decode %s on node %s: %w", annotationKey, node.Name, err)
		}
		reported, hasReport := parseAscendReportedTime(node.Annotations[handshakeAnnotationPrefix+commonWord])
		for _, device := range nodeDevices {
			if device == nil {
				return nil, fmt.Errorf("decode %s on node %s: nil device record", annotationKey, node.Name)
			}
			if device.ID == "" || device.Type != commonWord {
				return nil, fmt.Errorf("decode %s on node %s: device id/type does not match commonWord %q", annotationKey, node.Name, commonWord)
			}
			// Soft-slice backends (hami-core and ENPU) normalize positive physical
			// AI Core counts (<= 100) to 100% while preserving oversell budgets (> 100);
			// non-positive values mark compute capacity explicitly unavailable so
			// downstream readers never backfill them to 100.
			if caps.SoftSlice() {
				if device.Devcore > 0 {
					device.Devcore = int32(hamiCorePercentBudget(int64(device.Devcore)))
					device.CoreCapacityUnavailable = false
				} else {
					device.Devcore = 0
					device.CoreCapacityUnavailable = true
				}
			} else {
				device.Devcore = hamiCorePercentBase
				device.CoreCapacityUnavailable = false
			}
			device.Mode = mode
			device.AscendHamiCoreEnabled = caps.HamiCore
			device.Unconfigured = snapshot.Loaded() && !configured
			incoming := candidate{device: device, reported: reported, hasReport: hasReport, key: annotationKey}
			existing, duplicate := candidates[device.ID]
			if !duplicate {
				candidates[device.ID] = incoming
				continue
			}
			replace := incoming.hasReport && (!existing.hasReport || incoming.reported.After(existing.reported))
			if replace {
				candidates[device.ID] = incoming
			}
			if existing.device.Type != incoming.device.Type {
				log.Warnf("conflicting Ascend registrations for device %s on node %s: %s and %s", device.ID, node.Name, existing.key, incoming.key)
			}
		}
	}
	ordered := make([]candidate, 0, len(candidates))
	for _, registered := range candidates {
		ordered = append(ordered, registered)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].device.Index != ordered[j].device.Index {
			return ordered[i].device.Index < ordered[j].device.Index
		}
		return ordered[i].device.ID < ordered[j].device.ID
	})
	devices := make([]*util.DeviceInfo, 0, len(ordered))
	for _, registered := range ordered {
		devices = append(devices, registered.device)
	}
	return devices, nil
}

func parseAscendReportedTime(value string) (time.Time, bool) {
	const prefix = "Reported_"
	if !strings.HasPrefix(value, prefix) {
		return time.Time{}, false
	}
	reported, err := time.Parse("2006.01.02 15:04:05", strings.TrimPrefix(value, prefix))
	return reported, err == nil
}
