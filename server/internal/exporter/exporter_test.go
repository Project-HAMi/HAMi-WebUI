package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/provider/metax"
	"vgpu/internal/resourceview"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"
)

func seedTestObservation(generator *MetricsGenerator, at time.Time, providerName, nodeName, deviceID string, usedMiB, totalMiB, utilPercent *float64) {
	generator.now = func() time.Time { return at }
	if generator.observations == nil {
		generator.observations = resourceview.DeviceObservations{}
	}
	state := func() *viewv1.FieldState {
		return &viewv1.FieldState{State: resourceview.Known, Source: "test", Scope: "device", ObservedAt: timestamppb.New(at)}
	}
	var obs resourceview.DeviceObservation
	if usedMiB != nil {
		q := resource.NewQuantity(int64(*usedMiB*bytesPerMiB), resource.BinarySI)
		obs.MemoryUsedBytes = resourceview.Quantity{Value: q, Unit: "bytes", State: state()}
	}
	if totalMiB != nil {
		q := resource.NewQuantity(int64(*totalMiB*bytesPerMiB), resource.BinarySI)
		obs.MemoryPhysicalBytes = resourceview.Quantity{Value: q, Unit: "bytes", State: state()}
	}
	if utilPercent != nil {
		q := resource.MustParse(fmt.Sprintf("%g", *utilPercent/100))
		obs.UtilizationRatio = resourceview.Quantity{Value: &q, Unit: "ratio", State: state()}
	}
	generator.observations[resourceview.DeviceIdentity{Provider: providerName, Node: nodeName, DeviceID: deviceID}] = obs
}

type testQueryRequest struct {
	query string
}

func (r *testQueryRequest) GetQuery() string { return r.query }

type testSample struct {
	Metric map[string]string
	Value  float32
}

type testInstantResponse struct {
	Data []*testSample
}

type fakeInstantQuerier struct {
	scope            prom.Scope
	responses        []*testInstantResponse
	responsesByQuery map[string]*testInstantResponse
	errorsByQuery    map[string]error
	queryErr         error
	queries          []string
	query            func(context.Context, *testQueryRequest) (*testInstantResponse, error)
}

func (f *fakeInstantQuerier) Scope() prom.Scope { return f.scope }

func (f *fakeInstantQuerier) Instant(ctx context.Context, expr prom.Expr, _ time.Time) (prom.Result, error) {
	rendered, err := expr.Render(f.scope)
	if err != nil {
		return prom.Result{}, err
	}
	f.queries = append(f.queries, rendered)
	var res *testInstantResponse
	switch {
	case f.query != nil:
		res, err = f.query(ctx, &testQueryRequest{query: rendered})
	case f.queryErr != nil:
		err = f.queryErr
	default:
		if qErr, ok := f.errorsByQuery[rendered]; ok {
			err = qErr
		} else if qRes, ok := f.responsesByQuery[rendered]; ok {
			res = qRes
		} else if len(f.responses) > 0 {
			res = f.responses[0]
			f.responses = f.responses[1:]
		}
	}
	if err != nil {
		return prom.Result{}, err
	}
	return prom.Result{Value: toModelVector(res)}, nil
}

func toModelVector(res *testInstantResponse) model.Vector {
	if res == nil || len(res.Data) == 0 {
		return model.Vector{}
	}
	vec := make(model.Vector, 0, len(res.Data))
	for _, s := range res.Data {
		if s == nil {
			continue
		}
		m := make(model.Metric, len(s.Metric))
		for k, v := range s.Metric {
			m[model.LabelName(k)] = model.LabelValue(v)
		}
		vec = append(vec, &model.Sample{Metric: m, Value: model.SampleValue(s.Value)})
	}
	return vec
}

type fakeNodeRepo struct {
	devices            []*biz.DeviceInfo
	err                error
	listAllDevicesFunc func(context.Context) ([]*biz.DeviceInfo, error)
}

func (f *fakeNodeRepo) ListAll(context.Context) ([]*biz.Node, error) {
	return nil, nil
}

func (f *fakeNodeRepo) GetNode(context.Context, string) (*biz.Node, error) {
	return nil, nil
}

func (f *fakeNodeRepo) ListAllDevices(ctx context.Context) ([]*biz.DeviceInfo, error) {
	if f.listAllDevicesFunc != nil {
		return f.listAllDevicesFunc(ctx)
	}
	return f.devices, f.err
}

func (f *fakeNodeRepo) FindDeviceByAliasId(string) (*biz.DeviceInfo, error) {
	return nil, nil
}

type fakePodRepo struct {
	biz.NodeHolderReader

	containers []*biz.Container
	err        error
	stalePod   bool
}

func (f *fakePodRepo) MatchesLiveContainer(context.Context, *biz.Container) (bool, error) {
	return !f.stalePod, nil
}

func (f *fakePodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return f.containers, f.err
}

func (f *fakePodRepo) FindOne(context.Context, string, string) (*biz.Container, error) {
	return nil, nil
}

func TestNvidiaTaskCoreUsedQueryIncludesIdleSamples(t *testing.T) {
	query, err := nvidiaTaskCoreUsedQuery("GPU-1", "research", "train", "worker", time.Minute, 0).Render(prom.Scope{})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	want := `sum(avg by (vdevice_index) (avg_over_time(hami_container_device_utilization_ratio{device_uuid="GPU-1",namespace="research",pod="train",container="worker"}[1m])))`
	if query != want {
		t.Fatalf("query mismatch\nwant: %s\n got: %s", want, query)
	}
	if strings.Contains(query, "!=") || strings.Contains(query, "count_over_time") {
		t.Fatalf("query must include valid zero samples: %s", query)
	}

	// Pod lifecycle boundary clamps rolling windows and filters pre-creation samples for reused Pod names.
	now := time.Unix(1_760_000_100, 0).UTC()
	if w, minUnix, ok := containerActivityWindow(now, now.Add(-5*time.Second)); !ok || w != 0 || minUnix != now.Add(-5*time.Second).Unix() {
		t.Fatalf("age=5s window = (%v, %d, %v), want (0, createUnix, true)", w, minUnix, ok)
	}
	if w, minUnix, ok := containerActivityWindow(now, now.Add(-30*time.Second)); !ok || w != 30*time.Second || minUnix != 0 {
		t.Fatalf("age=30s window = (%v, %d, %v), want (30s, 0, true)", w, minUnix, ok)
	}
	if w, minUnix, ok := containerActivityWindow(now, now.Add(-90*time.Second)); !ok || w != time.Minute || minUnix != 0 {
		t.Fatalf("age=90s window = (%v, %d, %v), want (1m, 0, true)", w, minUnix, ok)
	}
	if _, _, ok := containerActivityWindow(now, now.Add(time.Second)); ok {
		t.Fatal("future createTime must be rejected")
	}
	// Instant queries must keep the CreateTime lower bound even past 5 minutes
	// so Prometheus instances with longer lookback-delta never inherit old Pod samples.
	sixMinAgo := now.Add(-6 * time.Minute)
	if minUnix, ok := containerInstantMinUnix(now, sixMinAgo); !ok || minUnix != sixMinAgo.Unix() {
		t.Fatalf("age=6m instant minUnix = (%d, %v), want (%d, true)", minUnix, ok, sixMinAgo.Unix())
	}
	if _, ok := containerInstantMinUnix(now, now.Add(time.Second)); ok {
		t.Fatal("future createTime must be rejected by instant gate")
	}
	freshQuery, err := nvidiaTaskCoreUsedQuery("GPU-1", "research", "train", "worker", 0, 1_760_000_095).Render(prom.Scope{})
	if err != nil || !strings.Contains(freshQuery, "timestamp(") || !strings.Contains(freshQuery, ">= (1760000095)") {
		t.Fatalf("fresh Pod query must gate on timestamp >= createUnix: %s (err=%v)", freshQuery, err)
	}
}

func TestTaskUsageQueriesDistinguishMissingFailureAndIdle(t *testing.T) {
	readers := []struct {
		name string
		read func(*MetricsGenerator) (float32, error)
	}{
		{name: "compute", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskCoreUsed(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "GPU-1", "node-1", time.Time{}, time.Time{})
		}},
		{name: "memory", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskMemoryUsed(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "pod-uid", "GPU-1", "node-1", time.Time{}, time.Time{})
		}},
	}

	for _, reader := range readers {
		t.Run(reader.name+"/missing", func(t *testing.T) {
			generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{}}}}
			_, err := reader.read(generator)
			if !errors.Is(err, errNoMetricData) {
				t.Fatalf("expected errNoMetricData, got %v", err)
			}
		})

		t.Run(reader.name+"/query failure", func(t *testing.T) {
			queryErr := errors.New("prometheus unavailable")
			generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{queryErr: queryErr}}
			_, err := reader.read(generator)
			if !errors.Is(err, queryErr) {
				t.Fatalf("expected query error, got %v", err)
			}
		})

		t.Run(reader.name+"/idle", func(t *testing.T) {
			generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 0}}}}}}
			value, err := reader.read(generator)
			if err != nil || value != 0 {
				t.Fatalf("idle sample = (%v, %v), want (0, nil)", value, err)
			}
		})
	}
}

func TestUnattributableProviderTaskUsageIsUnsupported(t *testing.T) {
	for _, provider := range []string{biz.AscendGPUDevice, biz.CambriconGPUDevice, biz.HygonGPUDevice} {
		for _, kind := range []string{"compute", "memory"} {
			t.Run(provider+"/"+kind, func(t *testing.T) {
				querier := &fakeInstantQuerier{}
				generator := &MetricsGenerator{promQuerier: querier}
				var err error
				if kind == "compute" {
					_, err = generator.taskCoreUsed(context.Background(), provider, "research", "train", "worker", "dev-1", "node-1", time.Time{}, time.Time{})
				} else {
					_, err = generator.taskMemoryUsed(context.Background(), provider, "research", "train", "worker", "pod-uid", "dev-1", "node-1", time.Time{}, time.Time{})
				}
				if !errors.Is(err, errWorkloadTelemetryUnsupported) {
					t.Fatalf("%s/%s expected errWorkloadTelemetryUnsupported, got %v", provider, kind, err)
				}
				if len(querier.queries) != 0 {
					t.Fatalf("%s/%s unsupported telemetry made %d queries, want 0", provider, kind, len(querier.queries))
				}
			})
		}
	}
}

func TestDeviceUsageMetricsDistinguishMissingFromIdle(t *testing.T) {
	tests := []struct {
		name  string
		query func(*MetricsGenerator) (float32, error)
	}{
		{
			name: "memory",
			query: func(generator *MetricsGenerator) (float32, error) {
				return generator.deviceMemUsed(context.Background(), biz.HygonGPUDevice, "DCU-1")
			},
		},
		{
			name: "compute",
			query: func(generator *MetricsGenerator) (float32, error) {
				return generator.deviceCoreUtil(context.Background(), biz.HygonGPUDevice, "DCU-1")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+" missing", func(t *testing.T) {
			generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{}}}}
			_, err := tt.query(generator)
			if !errors.Is(err, errNoMetricData) {
				t.Fatalf("expected errNoMetricData, got %v", err)
			}
		})

		t.Run(tt.name+" idle", func(t *testing.T) {
			generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 0}}}}}}
			value, err := tt.query(generator)
			if err != nil || value != 0 {
				t.Fatalf("idle sample = (%v, %v), want (0, nil)", value, err)
			}
		})
	}
}

func TestDeviceUsageMetricsRejectNonFiniteSamples(t *testing.T) {
	queries := []struct {
		name string
		read func(*MetricsGenerator) (float32, error)
	}{
		{name: "memory used", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.deviceMemUsed(context.Background(), biz.HygonGPUDevice, "DCU-1")
		}},
		{name: "memory total", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.deviceMemTotal(context.Background(), biz.HygonGPUDevice, "DCU-1")
		}},
		{name: "compute", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.deviceCoreUtil(context.Background(), biz.HygonGPUDevice, "DCU-1")
		}},
	}
	values := []struct {
		name  string
		value float32
	}{
		{name: "NaN", value: float32(math.NaN())},
		{name: "positive infinity", value: float32(math.Inf(1))},
		{name: "negative infinity", value: float32(math.Inf(-1))},
	}

	for _, query := range queries {
		for _, value := range values {
			t.Run(query.name+"/"+value.name, func(t *testing.T) {
				generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: value.value}}}}}}
				_, err := query.read(generator)
				if !errors.Is(err, errNoMetricData) {
					t.Fatalf("expected errNoMetricData for %v, got %v", value.value, err)
				}
			})
		}
	}
}

func TestOptionalDeviceTelemetryDistinguishesMissingNonFiniteAndZero(t *testing.T) {
	readers := []struct {
		name string
		read func(*MetricsGenerator, string) (float32, error)
	}{
		{name: "temperature", read: func(generator *MetricsGenerator, provider string) (float32, error) {
			return generator.gpuTemperature(context.Background(), "", provider, "GPU-1")
		}},
		{name: "memory temperature", read: func(generator *MetricsGenerator, provider string) (float32, error) {
			return generator.memoryTemperature(context.Background(), "", provider, "GPU-1")
		}},
		{name: "power", read: func(generator *MetricsGenerator, provider string) (float32, error) {
			return generator.gpuPower(context.Background(), "", provider, "GPU-1")
		}},
		{name: "fan speed", read: func(generator *MetricsGenerator, provider string) (float32, error) {
			return generator.fanSpeed(context.Background(), provider, "GPU-1")
		}},
	}
	tests := []struct {
		name        string
		response    *testInstantResponse
		wantValue   float32
		wantPresent bool
	}{
		{name: "missing", response: &testInstantResponse{}},
		{name: "zero", response: instantValue(0), wantPresent: true},
		{name: "ordinary value", response: instantValue(42.5), wantValue: 42.5, wantPresent: true},
		{name: "NaN", response: instantValue(float32(math.NaN()))},
		{name: "positive infinity", response: instantValue(float32(math.Inf(1)))},
		{name: "negative infinity", response: instantValue(float32(math.Inf(-1)))},
	}

	for _, reader := range readers {
		for _, tt := range tests {
			t.Run(reader.name+"/"+tt.name, func(t *testing.T) {
				generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{tt.response}}}
				value, err := reader.read(generator, biz.CambriconGPUDevice)
				if tt.wantPresent {
					if err != nil || value != tt.wantValue {
						t.Fatalf("optional telemetry = (%v, %v), want (%v, nil)", value, err, tt.wantValue)
					}
					return
				}
				if !errors.Is(err, errNoMetricData) {
					t.Fatalf("expected errNoMetricData, got (%v, %v)", value, err)
				}
			})
		}

		t.Run(reader.name+"/unsupported provider", func(t *testing.T) {
			querier := &fakeInstantQuerier{}
			generator := &MetricsGenerator{promQuerier: querier}
			_, err := reader.read(generator, "unsupported")
			if err == nil {
				t.Fatal("unsupported provider returned a nil error")
			}
			if len(querier.queries) != 0 {
				t.Fatalf("unsupported provider made %d queries, want 0", len(querier.queries))
			}
		})
	}
}

func TestFanSpeedAppliesProviderCapabilitiesAndSentinels(t *testing.T) {
	t.Run("Ascend is unsupported without a query", func(t *testing.T) {
		querier := &fakeInstantQuerier{}
		generator := &MetricsGenerator{promQuerier: querier}
		_, err := generator.fanSpeed(context.Background(), biz.AscendGPUDevice, "Ascend-1")
		if !errors.Is(err, errFanSpeedTelemetryUnsupported) {
			t.Fatalf("fanSpeed() error = %v, want errFanSpeedTelemetryUnsupported", err)
		}
		if len(querier.queries) != 0 {
			t.Fatalf("unsupported Ascend fan speed made queries: %v", querier.queries)
		}
	})

	tests := []struct {
		name      string
		provider  string
		deviceID  string
		query     string
		value     float32
		wantValue float32
		wantErr   error
	}{
		{
			name: "MLU no-fan sentinel is unavailable", provider: biz.CambriconGPUDevice, deviceID: "MLU-1",
			query: `avg(mlu_fan_speed{uuid="MLU-1"})`, value: -1, wantErr: errNoMetricData,
		},
		{
			name: "MLU explicit zero is preserved", provider: biz.CambriconGPUDevice, deviceID: "MLU-2",
			query: `avg(mlu_fan_speed{uuid="MLU-2"})`, value: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			querier := &fakeInstantQuerier{responsesByQuery: map[string]*testInstantResponse{tt.query: instantValue(tt.value)}}
			generator := &MetricsGenerator{promQuerier: querier}
			value, err := generator.fanSpeed(context.Background(), tt.provider, tt.deviceID)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("fanSpeed() error = %v, want %v", err, tt.wantErr)
			}
			if value != tt.wantValue {
				t.Fatalf("fanSpeed() = %v, want %v", value, tt.wantValue)
			}
			if len(querier.queries) != 1 || querier.queries[0] != tt.query {
				t.Fatalf("fanSpeed() queries = %v, want [%s]", querier.queries, tt.query)
			}
		})
	}
}

func TestLastXIDErrorMetricDescriptorNamesTheRawDiagnosticCode(t *testing.T) {
	descriptors := make(chan *prometheus.Desc, 1)
	HamiDeviceLastXIDErrorCode.Describe(descriptors)
	descriptor := (<-descriptors).String()

	for _, want := range []string{
		`fqName: "hami_device_last_xid_error_code"`,
		`help: "Last NVIDIA XID error code reported by DCGM; 0 means no error and non-zero values are diagnostic codes, not a health status"`,
	} {
		if !strings.Contains(descriptor, want) {
			t.Fatalf("metric descriptor %q does not contain %q", descriptor, want)
		}
	}
	if strings.Contains(descriptor, "hami_device_hardware_health") {
		t.Fatalf("metric descriptor still exposes the removed health name: %s", descriptor)
	}
}

func TestProviderDeviceTelemetryUsesPhysicalMetricSeries(t *testing.T) {
	tests := []struct {
		name      string
		provider  string
		wantQuery string
		read      func(*MetricsGenerator, string, string) (float32, error)
	}{
		{
			name:      "Ascend HBM temperature",
			provider:  biz.AscendGPUDevice,
			wantQuery: `avg(npu_chip_info_hbm_temperature{vdie_id="device-1"})`,
			read: func(generator *MetricsGenerator, provider, deviceUUID string) (float32, error) {
				return generator.memoryTemperature(context.Background(), "", provider, deviceUUID)
			},
		},
		{
			name:      "MetaX HBM temperature",
			provider:  biz.MetaxGPUDevice,
			wantQuery: `avg(mx_chip_hbm_temp{uuid="device-1"})`,
			read: func(generator *MetricsGenerator, provider, deviceUUID string) (float32, error) {
				return generator.memoryTemperature(context.Background(), "", provider, deviceUUID)
			},
		},
		{
			name:      "MLU physical memory temperature",
			provider:  biz.CambriconGPUDevice,
			wantQuery: `avg(mlu_memory_temperature{uuid="device-1",memory_die=""})`,
			read: func(generator *MetricsGenerator, provider, deviceUUID string) (float32, error) {
				return generator.memoryTemperature(context.Background(), "", provider, deviceUUID)
			},
		},
		{
			name:      "MLU physical power",
			provider:  biz.CambriconGPUDevice,
			wantQuery: `avg(mlu_power_usage{uuid="device-1",vf=""})`,
			read: func(generator *MetricsGenerator, provider, deviceUUID string) (float32, error) {
				return generator.gpuPower(context.Background(), "", provider, deviceUUID)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			querier := &fakeInstantQuerier{responsesByQuery: map[string]*testInstantResponse{
				tt.wantQuery: instantValue(42.5),
			}}
			generator := &MetricsGenerator{promQuerier: querier}

			value, err := tt.read(generator, tt.provider, "device-1")
			if err != nil || value != 42.5 {
				t.Fatalf("telemetry = (%v, %v), want (42.5, nil)", value, err)
			}
			if len(querier.queries) != 1 || querier.queries[0] != tt.wantQuery {
				t.Fatalf("queries = %q, want [%q]", querier.queries, tt.wantQuery)
			}
		})
	}
}

func TestMLUAdditionalInfoUsesPhysicalPowerSeries(t *testing.T) {
	const wantQuery = `mlu_power_usage{uuid="device-1",vf=""}`
	querier := &fakeInstantQuerier{responsesByQuery: map[string]*testInstantResponse{
		wantQuery: {
			Data: []*testSample{{Metric: map[string]string{
				"driver": "1.2.3",
				"sn":     "MLU-serial",
			}}},
		},
	}}
	generator := &MetricsGenerator{promQuerier: querier}

	info, err := generator.queryDeviceAdditional(context.Background(), "", biz.CambriconGPUDevice, "device-1")
	if err != nil {
		t.Fatalf("queryDeviceAdditional() error = %v", err)
	}
	if len(querier.queries) != 1 || querier.queries[0] != wantQuery {
		t.Fatalf("queries = %q, want [%q]", querier.queries, wantQuery)
	}
	if info.DriverVersion != "1.2.3" || info.DeviceNo != "MLU-serial" {
		t.Fatalf("additional info = %+v, want driver 1.2.3 and device MLU-serial", info)
	}
}

func TestDeviceMemoryQueriesConvertVendorUnitsToMiB(t *testing.T) {
	generator := &MetricsGenerator{promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 1024 * 1024 * 1024}}}}}}
	used, err := generator.deviceMemUsed(context.Background(), biz.HygonGPUDevice, "device-1")
	if err != nil || used != 1024 {
		t.Fatalf("deviceMemUsed() = (%v, %v), want (1024, nil)", used, err)
	}

	generator.promQuerier = &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 1024 * 1024 * 1024}}}}}
	total, err := generator.deviceMemTotal(context.Background(), biz.HygonGPUDevice, "device-1")
	if err != nil || total != 1024 {
		t.Fatalf("deviceMemTotal() = (%v, %v), want (1024, nil)", total, err)
	}

	for _, provider := range []string{biz.CambriconGPUDevice, biz.MetaxGPUDevice} {
		if _, err := generator.deviceMemUsed(context.Background(), provider, "device-1"); !errors.Is(err, errTelemetryUnsupported) {
			t.Fatalf("deviceMemUsed(%s) err = %v, want errTelemetryUnsupported", provider, err)
		}
		if _, err := generator.deviceMemTotal(context.Background(), provider, "device-1"); !errors.Is(err, errTelemetryUnsupported) {
			t.Fatalf("deviceMemTotal(%s) err = %v, want errTelemetryUnsupported", provider, err)
		}
		if _, err := generator.deviceCoreUtil(context.Background(), provider, "device-1"); !errors.Is(err, errTelemetryUnsupported) {
			t.Fatalf("deviceCoreUtil(%s) err = %v, want errTelemetryUnsupported", provider, err)
		}
	}
	if legacyPhysicalQueryAllowed(&biz.DeviceInfo{Provider: biz.CambriconGPUDevice, NodeName: "n", Id: "MLU-HW-0"}) {
		t.Fatal("legacyPhysicalQueryAllowed(MLU) = true, want false")
	}
	if legacyPhysicalQueryAllowed(&biz.DeviceInfo{Provider: biz.MetaxGPUDevice, NodeName: "n", Id: "GPU-MX-0", AliasId: "n-metax-0"}) {
		t.Fatal("legacyPhysicalQueryAllowed(Metax) = true, want false")
	}
	if !legacyPhysicalQueryAllowed(&biz.DeviceInfo{Provider: biz.HygonGPUDevice, NodeName: "n", Id: "serial-0", AliasId: "n-dcu-0"}) {
		t.Fatal("legacyPhysicalQueryAllowed(legacy numeric DCU) = false, want true")
	}
}

func TestDeviceAdditionalInfoKeepsUnknownDriverVersionEmpty(t *testing.T) {
	tests := []struct {
		name         string
		provider     string
		metric       map[string]string
		wantQuery    string
		wantDeviceNo string
	}{
		{
			name:         "Ascend",
			provider:     biz.AscendGPUDevice,
			metric:       map[string]string{"id": "7"},
			wantQuery:    `npu_chip_info_power{vdie_id="device-1"}`,
			wantDeviceNo: "ascend-7",
		},
		{
			name:         "Hygon",
			provider:     biz.HygonGPUDevice,
			metric:       map[string]string{"minor_number": "3"},
			wantQuery:    `dcu_power_usage{device_id="device-1"}`,
			wantDeviceNo: "dcu-3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			querier := &fakeInstantQuerier{responses: []*testInstantResponse{{
				Data: []*testSample{{Metric: tt.metric}},
			}}}
			generator := &MetricsGenerator{promQuerier: querier}

			info, err := generator.queryDeviceAdditional(context.Background(), "", tt.provider, "device-1")
			if err != nil {
				t.Fatalf("queryDeviceAdditional() error = %v", err)
			}
			if len(querier.queries) != 1 || querier.queries[0] != tt.wantQuery {
				t.Fatalf("queries = %q, want [%q]", querier.queries, tt.wantQuery)
			}
			if info.DriverVersion != "" {
				t.Fatalf("driver version = %q, want empty", info.DriverVersion)
			}
			if info.DeviceNo != tt.wantDeviceNo {
				t.Fatalf("device number = %q, want %q", info.DeviceNo, tt.wantDeviceNo)
			}
		})
	}
}

func TestGenerateDeviceMetricsSeparatesPhysicalAndSchedulableMemory(t *testing.T) {
	const (
		deviceID      = "GPU-physical-contract"
		nodeName      = "node-physical-contract"
		deviceType    = "A100"
		schedulableMB = 81920
	)
	physicalMB := float64(40960)
	usedMB := float64(10240)
	generator := newDeviceMetricsTestGenerator(
		&biz.DeviceInfo{
			Id:       deviceID,
			Devmem:   schedulableMB,
			Devcore:  100,
			Count:    1,
			Type:     deviceType,
			NodeName: nodeName,
			Provider: biz.NvidiaGPUDevice,
		},
		nil,
	)
	seedTestObservation(generator, time.Now(), biz.NvidiaGPUDevice, nodeName, deviceID, &usedMB, &physicalMB, nil)

	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateDeviceMetrics() error = %v", err)
	}
	labels := []string{nodeName, biz.NvidiaGPUDevice, deviceType, deviceID, "", ""}
	assertTrackedGaugeValue(t, generator, HamiVmemorySize, labels, schedulableMB)
	assertTrackedGaugeValue(t, generator, HamiMemorySize, labels, physicalMB)
	assertTrackedGaugeValue(t, generator, HamiMemoryUsed, labels, usedMB)
	assertTrackedGaugeValue(t, generator, HamiMemoryUtil, labels, 25)
	assertTrackedGaugeValue(t, generator, HamiVMemoryScaling, labels, 2)
}

func TestGenerateDeviceMetricsGivesUnconfiguredDevicesNoSchedulableCapacity(t *testing.T) {
	const deviceID, nodeName = "B3-stale", "npu-node"
	usedMB, totalMB := float64(1024), float64(65536)
	generator := newDeviceMetricsTestGenerator(&biz.DeviceInfo{
		Id: deviceID, AliasId: deviceID, Devmem: 65536, Devcore: 100, Count: 4,
		Type: "Ascend910B9", NodeName: nodeName, Provider: biz.AscendGPUDevice, Unconfigured: true,
	}, nil)
	seedTestObservation(generator, time.Now(), biz.AscendGPUDevice, nodeName, deviceID, &usedMB, &totalMB, nil)
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateDeviceMetrics(context.Background()); isFatalRefreshFailure(err) {
		t.Fatalf("GenerateDeviceMetrics() error = %v", err)
	}
	labels := []string{nodeName, biz.AscendGPUDevice, "Ascend910B9", deviceID, "", ""}
	for _, gauge := range []*prometheus.GaugeVec{HamiVgpuCount, HamiVmemorySize, HamiVcoreSize, HamiVCoreScaling, HamiCoreSize, HamiVMemoryScaling} {
		if _, tracked := generator.current[cellKey{gauge: gauge, joined: strings.Join(labels, labelSep)}]; tracked {
			t.Fatalf("an unconfigured device exported schedulable capacity")
		}
	}
	assertTrackedGaugeValue(t, generator, HamiMemoryUsed, labels, 1024)
}

func TestGenerateDeviceMetricsOmitsPhysicalUtilizationWithoutMatchingCoverage(t *testing.T) {
	ptr := func(v float64) *float64 { return &v }
	tests := []struct {
		name              string
		deviceID          string
		usedMB            *float64
		totalMB           *float64
		wantPhysicalSize  bool
		wantPhysicalUsed  bool
		wantPhysicalUtil  bool
		wantMemoryScaling bool
	}{
		{
			name:             "used without total",
			deviceID:         "GPU-used-only",
			usedMB:           ptr(512),
			wantPhysicalUsed: true,
		},
		{
			name:              "total without used",
			deviceID:          "GPU-total-only",
			totalMB:           ptr(40960),
			wantPhysicalSize:  true,
			wantMemoryScaling: true,
		},
		{
			name:     "zero total is not capacity",
			deviceID: "GPU-zero-total",
			totalMB:  ptr(0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodeName := "node-coverage-" + tt.deviceID
			generator := newDeviceMetricsTestGenerator(
				&biz.DeviceInfo{
					Id:       tt.deviceID,
					Devmem:   81920,
					Devcore:  100,
					Count:    1,
					Type:     "A100",
					NodeName: nodeName,
					Provider: biz.NvidiaGPUDevice,
				},
				nil,
			)
			seedTestObservation(generator, time.Now(), biz.NvidiaGPUDevice, nodeName, tt.deviceID, tt.usedMB, tt.totalMB, nil)

			if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateDeviceMetrics() error = %v", err)
			}
			labels := []string{"node-coverage-" + tt.deviceID, biz.NvidiaGPUDevice, "A100", tt.deviceID, "", ""}
			assertGaugeTracked(t, generator, HamiMemorySize, labels, tt.wantPhysicalSize)
			assertGaugeTracked(t, generator, HamiMemoryUsed, labels, tt.wantPhysicalUsed)
			assertGaugeTracked(t, generator, HamiMemoryUtil, labels, tt.wantPhysicalUtil)
			assertGaugeTracked(t, generator, HamiVMemoryScaling, labels, tt.wantMemoryScaling)
		})
	}
}

func TestGenerateDeviceMetricsExportsOnlyPresentFiniteOptionalTelemetry(t *testing.T) {
	tests := []struct {
		name        string
		deviceID    string
		response    *testInstantResponse
		wantTracked bool
		wantValue   float64
	}{
		{name: "missing", deviceID: "GPU-optional-missing"},
		{name: "zero", deviceID: "GPU-optional-zero", response: instantValue(0), wantTracked: true},
		{name: "ordinary value", deviceID: "GPU-optional-value", response: instantValue(42.5), wantTracked: true, wantValue: 42.5},
		{name: "NaN", deviceID: "GPU-optional-nan", response: instantValue(float32(math.NaN()))},
		{name: "positive infinity", deviceID: "GPU-optional-pos-inf", response: instantValue(float32(math.Inf(1)))},
		{name: "negative infinity", deviceID: "GPU-optional-neg-inf", response: instantValue(float32(math.Inf(-1)))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string]*testInstantResponse{}
			if tt.response != nil {
				responses[`avg(mlu_temperature{uuid="`+tt.deviceID+`"})`] = tt.response
				responses[`avg(mlu_memory_temperature{uuid="`+tt.deviceID+`",memory_die=""})`] = tt.response
				responses[`avg(mlu_power_usage{uuid="`+tt.deviceID+`",vf=""})`] = tt.response
				responses[`avg(mlu_fan_speed{uuid="`+tt.deviceID+`"})`] = tt.response
			}
			generator := newDeviceMetricsTestGenerator(
				&biz.DeviceInfo{
					Id: tt.deviceID, Devmem: 40960, Devcore: 100, Count: 1,
					Type: "MLU370", NodeName: "node-optional", Provider: biz.CambriconGPUDevice,
				},
				responses,
			)
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateDeviceMetrics() error = %v", err)
			}
			labels := []string{"node-optional", biz.CambriconGPUDevice, "MLU370", tt.deviceID, "", ""}
			for _, gauge := range []*prometheus.GaugeVec{
				HamiDeviceTemperature,
				HamiDeviceMemoryTemperature,
				HamiDevicePower,
				HamiDeviceFanSpeedR,
			} {
				assertGaugeTracked(t, generator, gauge, labels, tt.wantTracked)
				if tt.wantTracked {
					assertTrackedGaugeValue(t, generator, gauge, labels, tt.wantValue)
				}
			}
		})
	}
}

func TestGenerateDeviceMetricsAppliesFanCapabilitiesAndSentinels(t *testing.T) {
	t.Run("Ascend emits no fan query or gauge", func(t *testing.T) {
		const deviceID = "Ascend-fan-unsupported"
		generator := newDeviceMetricsTestGenerator(
			&biz.DeviceInfo{
				Id: deviceID, Devmem: 65536, Devcore: 100, Count: 1,
				Type: "Ascend910B", NodeName: "node-ascend-fan", Provider: biz.AscendGPUDevice,
			},
			map[string]*testInstantResponse{},
		)
		t.Cleanup(func() { deleteTrackedTestCells(generator) })

		if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
			t.Fatalf("GenerateDeviceMetrics() error = %v", err)
		}
		queries := generator.promQuerier.(*fakeInstantQuerier).queries
		for _, query := range queries {
			if strings.Contains(query, "npu_chip_link_speed") {
				t.Fatalf("Ascend fan capability emitted link-speed query: %s", query)
			}
		}
		labels := []string{"node-ascend-fan", biz.AscendGPUDevice, "Ascend910B", deviceID, "", ""}
		assertGaugeTracked(t, generator, HamiDeviceFanSpeedP, labels, false)
		assertGaugeTracked(t, generator, HamiDeviceFanSpeedR, labels, false)
	})

	mluTests := []struct {
		name        string
		deviceID    string
		value       float32
		wantTracked bool
	}{
		{name: "no-fan sentinel is omitted", deviceID: "MLU-fan-missing", value: -1},
		{name: "explicit zero is exported", deviceID: "MLU-fan-zero", value: 0, wantTracked: true},
	}
	for _, tt := range mluTests {
		t.Run(tt.name, func(t *testing.T) {
			query := `avg(mlu_fan_speed{uuid="` + tt.deviceID + `"})`
			generator := newDeviceMetricsTestGenerator(
				&biz.DeviceInfo{
					Id: tt.deviceID, Devmem: 32768, Devcore: 100, Count: 1,
					Type: "MLU370", NodeName: "node-mlu-fan", Provider: biz.CambriconGPUDevice,
				},
				map[string]*testInstantResponse{query: instantValue(tt.value)},
			)
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateDeviceMetrics() error = %v", err)
			}
			labels := []string{"node-mlu-fan", biz.CambriconGPUDevice, "MLU370", tt.deviceID, "", ""}
			assertGaugeTracked(t, generator, HamiDeviceFanSpeedR, labels, tt.wantTracked)
			if tt.wantTracked {
				assertTrackedGaugeValue(t, generator, HamiDeviceFanSpeedR, labels, 0)
			}
		})
	}
}

func TestGenerateDeviceMetricsExportsOnlyPresentXIDErrorCodes(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	ptr := func(v float64) *float64 { return &v }
	tests := []struct {
		name        string
		deviceID    string
		value       *float64
		wantTracked bool
		wantValue   float64
	}{
		{name: "missing", deviceID: "GPU-xid-missing"},
		{name: "no error", deviceID: "GPU-xid-zero", value: ptr(0), wantTracked: true},
		{name: "informational code", deviceID: "GPU-xid-45", value: ptr(45), wantTracked: true, wantValue: 45},
		{name: "fallen off bus code", deviceID: "GPU-xid-79", value: ptr(79), wantTracked: true, wantValue: 79},
		{name: "NaN", deviceID: "GPU-xid-nan", value: ptr(math.NaN())},
		{name: "positive infinity", deviceID: "GPU-xid-pos-inf", value: ptr(math.Inf(1))},
		{name: "negative infinity", deviceID: "GPU-xid-neg-inf", value: ptr(math.Inf(-1))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generator := newDeviceMetricsTestGenerator(
				&biz.DeviceInfo{
					Id: tt.deviceID, Devmem: 40960, Devcore: 100, Count: 1,
					Type: "A100", NodeName: "node-xid", Provider: biz.NvidiaGPUDevice,
				},
				nil,
			)
			generator.now = func() time.Time { return now }
			if tt.value != nil {
				generator.deviceExtras = map[resourceview.DeviceIdentity]deviceTelemetryExtras{
					{Provider: biz.NvidiaGPUDevice, Node: "node-xid", DeviceID: tt.deviceID}: {
						lastErrorCode: telemetryScalar{value: *tt.value, sampleAt: now, known: true},
					},
				}
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateDeviceMetrics() error = %v", err)
			}
			labels := []string{"node-xid", biz.NvidiaGPUDevice, "A100", tt.deviceID, "", ""}
			assertGaugeTracked(t, generator, HamiDeviceLastXIDErrorCode, labels, tt.wantTracked)
			if tt.wantTracked {
				assertTrackedGaugeValue(t, generator, HamiDeviceLastXIDErrorCode, labels, tt.wantValue)
			}
		})
	}
}

func TestGenerateDeviceMetricsOmitsUnsupportedOptionalTelemetry(t *testing.T) {
	const deviceID = "DCU-optional-support"
	generator := newDeviceMetricsTestGenerator(
		&biz.DeviceInfo{
			Id: deviceID, Devmem: 16384, Devcore: 100, Count: 1,
			Type: "DCU", NodeName: "node-dcu", Provider: biz.HygonGPUDevice,
		},
		map[string]*testInstantResponse{
			`avg(dcu_temp{device_id="DCU-optional-support"})`:        instantValue(0),
			`avg(dcu_power_usage{device_id="DCU-optional-support"})`: instantValue(0),
		},
	)
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateDeviceMetrics() error = %v", err)
	}
	labels := []string{"node-dcu", biz.HygonGPUDevice, "DCU", deviceID, "", ""}
	assertTrackedGaugeValue(t, generator, HamiDeviceTemperature, labels, 0)
	assertTrackedGaugeValue(t, generator, HamiDevicePower, labels, 0)
	for _, gauge := range []*prometheus.GaugeVec{
		HamiDeviceMemoryTemperature,
		HamiDeviceFanSpeedP,
		HamiDeviceFanSpeedR,
		HamiDeviceLastXIDErrorCode,
	} {
		assertGaugeTracked(t, generator, gauge, labels, false)
	}
}

func TestCommitCyclePrunesPhysicalMemorySeriesWhenTelemetryDisappears(t *testing.T) {
	const (
		deviceID   = "GPU-prune-physical-contract"
		nodeName   = "node-prune-physical-contract"
		deviceType = "A100"
	)
	usedMB, totalMB := float64(10240), float64(40960)
	generator := newDeviceMetricsTestGenerator(
		&biz.DeviceInfo{
			Id:       deviceID,
			Devmem:   81920,
			Devcore:  100,
			Count:    1,
			Type:     deviceType,
			NodeName: nodeName,
			Provider: biz.NvidiaGPUDevice,
		},
		nil,
	)
	seedTestObservation(generator, time.Now(), biz.NvidiaGPUDevice, nodeName, deviceID, &usedMB, &totalMB, nil)
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("first GenerateDeviceMetrics() error = %v", err)
	}
	generator.commitCycle()
	labels := map[string]string{
		"node":           nodeName,
		"provider":       biz.NvidiaGPUDevice,
		"device_type":    deviceType,
		"device_uuid":    deviceID,
		"driver_version": "",
		"device_no":      "",
	}
	assertGaugeLabelsPresent(t, HamiMemorySize, labels, true)
	assertGaugeLabelsPresent(t, HamiMemoryUsed, labels, true)
	assertGaugeLabelsPresent(t, HamiMemoryUtil, labels, true)
	assertGaugeLabelsPresent(t, HamiVMemoryScaling, labels, true)

	// A successful cycle with no vendor memory telemetry must retain the
	// schedulable inventory while pruning physical series from the registry.
	generator.observations = nil
	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("second GenerateDeviceMetrics() error = %v", err)
	}
	generator.commitCycle()

	assertGaugeLabelsPresent(t, HamiVmemorySize, labels, true)
	assertGaugeLabelsPresent(t, HamiMemorySize, labels, false)
	assertGaugeLabelsPresent(t, HamiMemoryUsed, labels, false)
	assertGaugeLabelsPresent(t, HamiMemoryUtil, labels, false)
	assertGaugeLabelsPresent(t, HamiVMemoryScaling, labels, false)
}

func newDeviceMetricsTestGenerator(device *biz.DeviceInfo, responses map[string]*testInstantResponse) *MetricsGenerator {
	return &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(
			&fakeNodeRepo{devices: []*biz.DeviceInfo{device}},
			log.NewStdLogger(io.Discard),
		),
		promQuerier: &fakeInstantQuerier{responsesByQuery: responses},
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
}

func instantValue(value float32) *testInstantResponse {
	return &testInstantResponse{Data: []*testSample{{Value: value}}}
}

func assertTrackedGaugeValue(
	t *testing.T,
	generator *MetricsGenerator,
	gauge *prometheus.GaugeVec,
	labels []string,
	want float64,
) {
	t.Helper()
	key := cellKey{gauge: gauge, joined: strings.Join(labels, labelSep)}
	tracked, ok := generator.current[key]
	if !ok {
		t.Fatalf("gauge is not tracked")
	}
	if tracked.value != want {
		t.Fatalf("staged gauge value = %v, want %v", tracked.value, want)
	}
}

func assertGaugeTracked(
	t *testing.T,
	generator *MetricsGenerator,
	gauge *prometheus.GaugeVec,
	labels []string,
	want bool,
) {
	t.Helper()
	key := cellKey{gauge: gauge, joined: strings.Join(labels, labelSep)}
	_, got := generator.current[key]
	if got != want {
		t.Fatalf("gauge tracked = %t, want %t", got, want)
	}
}

func assertGaugeLabelsPresent(
	t *testing.T,
	gauge *prometheus.GaugeVec,
	wantLabels map[string]string,
	want bool,
) {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(gauge)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	found := false
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			matches := true
			for _, pair := range metric.GetLabel() {
				value, ok := wantLabels[pair.GetName()]
				if !ok || value != pair.GetValue() {
					matches = false
					break
				}
			}
			if matches && len(metric.GetLabel()) == len(wantLabels) {
				found = true
				break
			}
		}
	}
	if found != want {
		t.Fatalf("gauge label set present = %t, want %t; labels = %v", found, want, wantLabels)
	}
}

func deleteTrackedTestCells(generator *MetricsGenerator) {
	for _, cells := range []map[cellKey]cell{generator.current, generator.prev} {
		for _, tracked := range cells {
			tracked.gauge.DeleteLabelValues(tracked.labels...)
		}
	}
}

func TestNvidiaContainerCoreMetrics(t *testing.T) {
	tests := []struct {
		name        string
		raw         float32
		allocated   int32
		known       bool
		isMig       bool
		wantRatio   float64
		wantBasis   string
		wantUsed    float64
		wantUtil    float64
		wantHasUtil bool
	}{
		{name: "idle", raw: 0, allocated: 50, known: true, wantRatio: 0, wantBasis: computeBasisBoardProcessSM, wantUsed: 0, wantUtil: 0, wantHasUtil: true},
		{name: "quota match", raw: 20, allocated: 20, known: true, wantRatio: 0.2, wantBasis: computeBasisBoardProcessSM, wantUsed: 20, wantUtil: 100, wantHasUtil: true},
		{name: "elastic borrowing exceeds quota uncapped", raw: 35, allocated: 20, known: true, wantRatio: 0.35, wantBasis: computeBasisBoardProcessSM, wantUsed: 35, wantUtil: 175, wantHasUtil: true},
		{name: "multi-process sum above 100 remains uncapped", raw: 125, allocated: 50, known: true, wantRatio: 1.25, wantBasis: computeBasisBoardProcessSM, wantUsed: 125, wantUtil: 250, wantHasUtil: true},
		{name: "unlimited gpucores=0 publishes activity and omits quota util", raw: 73, allocated: 0, known: true, wantRatio: 0.73, wantBasis: computeBasisBoardProcessSM, wantUsed: 73, wantHasUtil: false},
		{name: "unknown quota still publishes activity and omits quota util", raw: 42, allocated: 0, known: false, wantRatio: 0.42, wantBasis: computeBasisBoardProcessSM, wantUsed: 42, wantHasUtil: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: tt.raw}}}}}
			generator := &MetricsGenerator{promQuerier: fake}

			got, err := generator.containerCoreMetrics(context.Background(), containerCoreQuery{
				provider:            biz.NvidiaGPUDevice,
				namespace:           "research",
				pod:                 "train",
				container:           "worker",
				deviceUUID:          "GPU-1",
				hostname:            "node-1",
				allocatedCore:       tt.allocated,
				coreAllocationKnown: tt.known,
				isMig:               tt.isMig,
			})
			if err != nil {
				t.Fatalf("containerCoreMetrics() error = %v", err)
			}
			if math.Abs(got.activityRatio-tt.wantRatio) > 0.001 || got.basis != tt.wantBasis {
				t.Fatalf("activity = (%v, %q), want (%v, %q)", got.activityRatio, got.basis, tt.wantRatio, tt.wantBasis)
			}
			if !got.hasUsed || math.Abs(got.used-tt.wantUsed) > 0.001 {
				t.Fatalf("used = (%v, %v), want (%v, true)", got.used, got.hasUsed, tt.wantUsed)
			}
			if got.hasUtil != tt.wantHasUtil || (tt.wantHasUtil && math.Abs(got.util-tt.wantUtil) > 0.001) {
				t.Fatalf("util = (%v, %v), want (%v, %v)", got.util, got.hasUtil, tt.wantUtil, tt.wantHasUtil)
			}
			if len(fake.queries) != 1 {
				t.Fatalf("NVIDIA metrics made %d queries, want 1 (no device-level fallback)", len(fake.queries))
			}
			if strings.Contains(fake.queries[0], "DCGM_FI_DEV_GPU_UTIL") {
				t.Fatalf("NVIDIA task metrics must not use card-level DCGM data: %s", fake.queries[0])
			}
		})
	}

	t.Run("MIG skips hami_container_device_utilization_ratio completely", func(t *testing.T) {
		fake := &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 0}}}}}
		generator := &MetricsGenerator{promQuerier: fake}
		_, err := generator.containerCoreMetrics(context.Background(), containerCoreQuery{
			provider:            biz.NvidiaGPUDevice,
			namespace:           "research",
			pod:                 "mig-worker",
			container:           "worker",
			deviceUUID:          "GPU-1",
			hostname:            "node-1",
			allocatedCore:       15,
			coreAllocationKnown: true,
			isMig:               true,
		})
		if !errors.Is(err, errNoMetricData) {
			t.Fatalf("MIG containerCoreMetrics() err = %v, want errNoMetricData", err)
		}
		if len(fake.queries) != 0 {
			t.Fatalf("MIG containerCoreMetrics() issued %d queries (%v), want 0", len(fake.queries), fake.queries)
		}
	})
}

func TestNvidiaContainerCoreMetricsRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		raw  float32
	}{
		{name: "negative", raw: -5},
		{name: "NaN", raw: float32(math.NaN())},
		{name: "positive infinity", raw: float32(math.Inf(1))},
		{name: "negative infinity", raw: float32(math.Inf(-1))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: tt.raw}}}}}
			generator := &MetricsGenerator{promQuerier: fake}

			_, err := generator.containerCoreMetrics(context.Background(), containerCoreQuery{
				provider: biz.NvidiaGPUDevice, namespace: "research", pod: "train", container: "worker",
				deviceUUID: "GPU-1", hostname: "node-1", allocatedCore: 50, coreAllocationKnown: true,
			})
			if !errors.Is(err, errNoMetricData) {
				t.Fatalf("expected errNoMetricData, got %v", err)
			}
		})
	}
}

func TestContainerCoreMetricsDualViewAndProviderProtection(t *testing.T) {
	t.Run("negative allocation rejected without querying", func(t *testing.T) {
		fake := &fakeInstantQuerier{}
		generator := &MetricsGenerator{promQuerier: fake}

		_, err := generator.containerCoreMetrics(context.Background(), containerCoreQuery{
			provider: biz.NvidiaGPUDevice, namespace: "research", pod: "train", container: "worker",
			deviceUUID: "GPU-1", hostname: "node-1", allocatedCore: -1, coreAllocationKnown: true,
		})
		if !errors.Is(err, errInvalidCoreCapacity) {
			t.Fatalf("expected errInvalidCoreCapacity, got %v", err)
		}
		if len(fake.queries) != 0 {
			t.Fatalf("invalid allocation should not query Prometheus, got %d queries", len(fake.queries))
		}
	})

	t.Run("GenerateContainerMetrics publishes NVIDIA unlimited activity and omits quota gauges", func(t *testing.T) {
		logger := log.NewStdLogger(io.Discard)
		dev := &biz.DeviceInfo{
			Id: "GPU-Z", AliasId: "GPU-Z", Type: "NVIDIA-T4", Provider: biz.NvidiaGPUDevice,
			NodeName: "node-1", NodeUid: "uid-1", Devmem: 16384, Devcore: 100, Count: 4,
		}
		querier := &fakeInstantQuerier{responses: []*testInstantResponse{
			instantValue(73),
			instantValue(1024 * 1024 * 1024),
		}}
		generator := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{dev}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", PodName: "train", PodUID: "pod-uid", Namespace: "research",
				NodeName: "node-1", NodeUID: "uid-1",
				ContainerDevices: biz.ContainerDevices{{
					UUID: "GPU-Z", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 0,
				}},
			}}}, logger),
			promQuerier: querier,
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })
		if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		labels := []string{"node-1", biz.NvidiaGPUDevice, "NVIDIA-T4", "GPU-Z", "train", "worker", "research"}
		allocLabels := append(append([]string{}, labels...), "worker:pod-uid")
		canonicalID := containerCanonicalDeviceID(biz.NvidiaGPUDevice, "node-1", "GPU-Z")
		actLabels := []string{"uid-1", biz.NvidiaGPUDevice, canonicalID, "pod-uid", "worker", computeBasisBoardProcessSM, "node-1", "research", "train"}
		quotaLabels := []string{"uid-1", biz.NvidiaGPUDevice, canonicalID, "pod-uid", "worker", "node-1", "research", "train"}
		assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocated, allocLabels, 0)
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUsed, labels, 73)
		assertGaugeTracked(t, generator, HamiContainerCoreUtil, labels, false)
		assertTrackedGaugeValue(t, generator, HamiWebUIContainerComputeActivityRatio, actLabels, 0.73)
		assertGaugeTracked(t, generator, HamiWebUIContainerComputeQuotaRatio, quotaLabels, false)
	})

	t.Run("HCU and MetaX sGPU preserve virtual-device busy percent without dividing by quota or card fallback", func(t *testing.T) {
		for _, tc := range []struct {
			provider string
			raw      float32
			quota    int32
		}{
			{provider: biz.HygonHCUDevice, raw: 80, quota: 20},
			{provider: metax.MetaxSGPUDevice, raw: 60, quota: 20},
			{provider: metax.MetaxSGPUDevice, raw: 45, quota: 0},
		} {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{instantValue(tc.raw)}}
			generator := &MetricsGenerator{promQuerier: fake}
			got, err := generator.containerCoreMetrics(context.Background(), containerCoreQuery{
				provider: tc.provider, namespace: "research", pod: "train", container: "worker",
				deviceUUID: "DEV-1", hostname: "node-1", allocatedCore: tc.quota, coreAllocationKnown: true,
			})
			if err != nil {
				t.Fatalf("%s error = %v", tc.provider, err)
			}
			if got.basis != computeBasisVirtualDeviceBusy || math.Abs(got.activityRatio-float64(tc.raw)/100) > 0.001 {
				t.Fatalf("%s activity = %+v, want %v/%s", tc.provider, got, float64(tc.raw)/100, computeBasisVirtualDeviceBusy)
			}
			if got.hasUsed || !got.hasUtil || got.util != float64(tc.raw) {
				t.Fatalf("%s legacy = (hasUsed=%v, hasUtil=%v, util=%v), want (false, true, %v)", tc.provider, got.hasUsed, got.hasUtil, got.util, tc.raw)
			}
			if len(fake.queries) != 1 {
				t.Fatalf("%s made %d queries, want 1 (no physical-card saturation fallback)", tc.provider, len(fake.queries))
			}
		}
	})
}

func TestGenerateContainerMetricsPreservesMissingAndIdleUsage(t *testing.T) {
	const (
		deviceID   = "GPU-workload-presence"
		nodeName   = "node-workload-presence"
		deviceType = "A100"
		podName    = "train"
		container  = "worker"
		namespace  = "research"
		podUID     = "pod-uid"
	)

	tests := []struct {
		name         string
		response     *testInstantResponse
		wantUsageSet bool
	}{
		{name: "empty vectors omit usage", response: &testInstantResponse{}, wantUsageSet: false},
		{name: "real zero exports idle usage", response: instantValue(0), wantUsageSet: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generator := &MetricsGenerator{
				nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
					Id: deviceID, AliasId: deviceID, Type: deviceType, Provider: biz.NvidiaGPUDevice, NodeName: nodeName,
				}}}, log.NewStdLogger(io.Discard)),
				podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
					Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
					ContainerDevices: biz.ContainerDevices{{UUID: deviceID, Type: biz.NvidiaGPUDevice, Usedmem: 1024, Usedcores: 50}},
				}}}, log.NewStdLogger(io.Discard)),
				promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{tt.response, tt.response}},
				log:         log.NewHelper(log.NewStdLogger(io.Discard)),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateContainerMetrics() error = %v", err)
			}
			labels := []string{nodeName, biz.NvidiaGPUDevice, deviceType, deviceID, podName, container, namespace}
			for _, gauge := range []*prometheus.GaugeVec{HamiContainerCoreUsed, HamiContainerCoreUtil, HamiContainerMemoryUsed, HamiContainerMemoryUtil} {
				assertGaugeTracked(t, generator, gauge, labels, tt.wantUsageSet)
				if tt.wantUsageSet {
					assertTrackedGaugeValue(t, generator, gauge, labels, 0)
				}
			}
		})
	}
}

func TestAscendContainerAllocationOmitsUnknownCoreAndUnsupportedUsage(t *testing.T) {
	tests := []struct {
		name          string
		core          int32
		coreKnown     bool
		wantCoreGauge bool
		wantKnown     float64
	}{
		{name: "known template", core: 25, coreKnown: true, wantCoreGauge: true, wantKnown: 1},
		{name: "known zero", core: 0, coreKnown: true, wantCoreGauge: true, wantKnown: 1},
		{name: "unknown template", core: 0, coreKnown: false, wantCoreGauge: false, wantKnown: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const (
				aliasID   = "B4-alias"
				deviceID  = "B4-telemetry"
				nodeName  = "ascend-node"
				podName   = "ascend-pod"
				container = "worker"
				namespace = "research"
				podUID    = "pod-uid"
			)
			generator := &MetricsGenerator{
				nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
					Id: deviceID, AliasId: aliasID, Type: "Ascend910B4", Provider: biz.AscendGPUDevice, NodeName: nodeName,
				}}}, log.NewStdLogger(io.Discard)),
				podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
					Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
					ContainerDevices: biz.ContainerDevices{{UUID: aliasID, Type: "Ascend910B4", Usedmem: 8192, Usedcores: tt.core, CoreAllocationUnknown: !tt.coreKnown}},
				}}}, log.NewStdLogger(io.Discard)),
				promQuerier: &fakeInstantQuerier{},
				log:         log.NewHelper(log.NewStdLogger(io.Discard)),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
				t.Fatalf("GenerateContainerMetrics() error = %v", err)
			}
			labels := []string{nodeName, biz.AscendGPUDevice, "Ascend910B4", deviceID, podName, container, namespace, container + ":" + podUID}
			assertGaugeTracked(t, generator, HamiContainerVgpuAllocated, labels, true)
			assertGaugeTracked(t, generator, HamiContainerVmemoryAllocated, labels, true)
			assertGaugeTracked(t, generator, HamiContainerVcoreAllocated, labels, tt.wantCoreGauge)
			assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocationKnown, labels, tt.wantKnown)
			usageLabels := labels[:len(labels)-1]
			for _, gauge := range []*prometheus.GaugeVec{HamiContainerCoreUsed, HamiContainerCoreUtil, HamiContainerMemoryUsed, HamiContainerMemoryUtil} {
				assertGaugeTracked(t, generator, gauge, usageLabels, false)
			}
			if querier := generator.promQuerier.(*fakeInstantQuerier); len(querier.queries) != 0 {
				t.Fatalf("unsupported Ascend workload telemetry made %d queries, want 0", len(querier.queries))
			}
		})
	}
}

func TestNonAscendContainerAllocationIsKnown(t *testing.T) {
	const (
		deviceID  = "GPU-allocation-known"
		nodeName  = "nvidia-node"
		podName   = "nvidia-pod"
		container = "worker"
		namespace = "research"
		podUID    = "pod-uid"
	)
	generator := &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
			Id: deviceID, AliasId: deviceID, Type: "A100", Provider: biz.NvidiaGPUDevice, NodeName: nodeName,
		}}}, log.NewStdLogger(io.Discard)),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
			Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
			ContainerDevices: biz.ContainerDevices{{UUID: deviceID, Type: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 0}},
		}}}, log.NewStdLogger(io.Discard)),
		promQuerier: &fakeInstantQuerier{},
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateContainerMetrics() error = %v", err)
	}
	labels := []string{nodeName, biz.NvidiaGPUDevice, "A100", deviceID, podName, container, namespace, container + ":" + podUID}
	assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocated, labels, 0)
	assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocationKnown, labels, 1)
}

func TestGenerateContainerMetricsKeepsNumberedDevicesApart(t *testing.T) {
	const nodeName, deviceType, podName, container, namespace, podUID = "n", "MLU370", "train", "worker", "research", "pod-uid"
	device := func(index int) *biz.DeviceInfo {
		alias := fmt.Sprintf("n-cambricon-mlu-%d", index)
		return &biz.DeviceInfo{Id: "MLU-" + alias, AliasId: alias, Type: deviceType, Provider: biz.CambriconGPUDevice, NodeName: nodeName, Index: index}
	}
	generator := &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{
			device(1), device(10), {Id: "no-alias", Type: deviceType, NodeName: nodeName},
		}}, log.NewStdLogger(io.Discard)),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
			Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
			ContainerDevices: biz.ContainerDevices{{UUID: "n-cambricon-mlu-10", Vendor: biz.CambriconGPUDevice, Usedcores: 100, Usedmem: 81920}},
		}}}, log.NewStdLogger(io.Discard)),
		promQuerier: &fakeInstantQuerier{},
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateContainerMetrics() error = %v", err)
	}
	labels := func(id string) []string {
		return []string{nodeName, biz.CambriconGPUDevice, deviceType, id, podName, container, namespace, container + ":" + podUID}
	}
	assertGaugeTracked(t, generator, HamiContainerVgpuAllocated, labels("MLU-n-cambricon-mlu-1"), false)
	assertGaugeTracked(t, generator, HamiContainerVgpuAllocated, labels("no-alias"), false)
	assertTrackedGaugeValue(t, generator, HamiContainerVmemoryAllocated, labels("MLU-n-cambricon-mlu-10"), 81920)
}

func TestSGPUTaskQueriesResolvePhysicalUUID(t *testing.T) {
	queries := &fakeInstantQuerier{}
	g := &MetricsGenerator{promQuerier: queries}
	ctx := context.Background()
	if _, err := g.taskCoreUsed(ctx, metax.MetaxSGPUDevice, "ns", "pod", "worker", "GPU-B", "node", time.Time{}, time.Time{}); !errors.Is(err, errNoMetricData) {
		t.Errorf("core usage: got %v, want unavailable", err)
	}
	if _, err := g.taskMemoryUsed(ctx, metax.MetaxSGPUDevice, "ns", "pod", "worker", "pod-uid", "GPU-B", "node", time.Time{}, time.Time{}); !errors.Is(err, errNoMetricData) {
		t.Errorf("memory usage: got %v, want unavailable", err)
	}
	for i, metric := range []string{"mx_sgpu_usage", "mx_sgpu_used_memory"} {
		want := fmt.Sprintf(`avg((%s{Hostname="node",exported_namespace="ns",exported_pod="pod",exported_container="worker"}) and on (Hostname, deviceId) (mx_gpu_state{Hostname="node",uuid="GPU-B"}))`, metric)
		if queries.queries[i] != want {
			t.Errorf("query = %s, want %s", queries.queries[i], want)
		}
	}
}

func TestSumMigInstanceMemoryAndDeviceSupplementalObservations(t *testing.T) {
	const uuid = "GPU-parent"
	sample := func(id, field string, value float64, extra ...map[string]string) *model.Sample {
		metric := model.Metric{
			"UUID":                model.LabelValue(uuid),
			"GPU_I_ID":            model.LabelValue(id),
			"instance":            "exporter",
			model.MetricNameLabel: model.LabelValue("DCGM_FI_DEV_FB_" + field),
		}
		for _, kv := range extra {
			for k, v := range kv {
				metric[model.LabelName(k)] = model.LabelValue(v)
			}
		}
		return &model.Sample{Metric: metric, Value: model.SampleValue(value)}
	}

	rows := model.Vector{sample("0", "USED", 10240), sample("0", "FREE", 10240)}
	for _, id := range []string{"2", "3", "4", "5", "6"} {
		rows = append(rows, sample(id, "USED", 5120), sample(id, "FREE", 5120))
	}
	rows = append(rows,
		sample("0", "USED_BYTES", 10240*1024*1024),
		sample("0", "USED", 10240),
		sample("", "USED", 35840),
		sample("0", "USED", 10240, map[string]string{"GPU_CI_ID": "1"}),
	)
	used, total, ok := sumMigInstanceMemory(rows, uuid)
	if !ok || total == nil || used != 35*1024*1024*1024 || *total != 70*1024*1024*1024 {
		t.Fatalf("sumMigInstanceMemory(rows) = (%d, %v, %v), want (35GiB, 70GiB, true)", used, total, ok)
	}
	if _, _, ok := sumMigInstanceMemory(append(rows, sample("2", "USED", 0)), uuid); ok {
		t.Fatal("expected conflicting GI reading to be rejected")
	}
	if _, _, ok := sumMigInstanceMemory(append(rows, sample("2", "USED", 5120, map[string]string{"instance": "other"})), uuid); ok {
		t.Fatal("expected mixed exporter sources to be rejected")
	}

	usedZero := sample("0", "USED", 0)
	if u, tot, ok := sumMigInstanceMemory(model.Vector{usedZero}, uuid); !ok || u != 0 || tot != nil {
		t.Fatalf("measured zero without FREE = (%d, %v, %v), want (0, nil, true)", u, tot, ok)
	}
	if u, tot, ok := sumMigInstanceMemory(model.Vector{usedZero, sample("0", "FREE", 1024)}, uuid); !ok || u != 0 || tot == nil || *tot != 1024*1024*1024 {
		t.Fatalf("measured zero with FREE = (%d, %v, %v), want (0, 1GiB, true)", u, tot, ok)
	}
	if _, _, ok := sumMigInstanceMemory(model.Vector{usedZero, sample("1", "FREE", 5120)}, uuid); ok {
		t.Fatal("expected missing GI usage on GI 1 to be rejected")
	}

	pod := map[string]string{"pod": "training", "container": "worker"}
	process := map[string]string{"pod": "training", "container": "worker", "pod_uid": "workload-uid"}
	procRows := model.Vector{
		sample("0", "USED", 10240, pod),
		sample("0", "FREE", 10240, pod),
		sample("0", "USED", 512, process),
		sample("0", "FREE", 10240, process),
		sample("0", "USED", 512, map[string]string{"exported_pod_uid": "workload-uid"}),
	}
	if u, tot, ok := sumMigInstanceMemory(procRows, uuid); !ok || tot == nil || u != 10*1024*1024*1024 || *tot != 20*1024*1024*1024 {
		t.Fatalf("Pod-labelled GI = (%d, %v, %v), want (10GiB, 20GiB, true)", u, tot, ok)
	}
	if _, _, ok := sumMigInstanceMemory(procRows[2:], uuid); ok {
		t.Fatal("expected process-only GI rows to be rejected")
	}
	if _, _, ok := sumMigInstanceMemory(model.Vector{
		usedZero,
		sample("1", "USED", 5120, map[string]string{"pod_uid": "workload-uid"}),
	}, uuid); ok {
		t.Fatal("expected missing instance-wide reading on GI 1 to withhold MIG aggregate")
	}

	// Sub-MiB bytes + floored legacy MiB on MIG instances reconcile cleanly and retain exact bytes,
	// including >70 GiB values whose exact byte count exceeds float32 mantissa precision.
	const largeUsedBytes int64 = 70<<30 - 4096 // 75,161,923,584 bytes -> floor 71,679 MiB
	const largeFreeBytes int64 = 10<<30 + 4096 // 10,737,422,336 bytes -> floor 10,240 MiB
	floorRows := model.Vector{
		sample("0", "USED", 71679),
		sample("0", "USED_BYTES", float64(largeUsedBytes)),
		sample("0", "FREE", 10240),
		sample("0", "FREE_BYTES", float64(largeFreeBytes)),
	}
	if u, tot, ok := sumMigInstanceMemory(floorRows, uuid); !ok || tot == nil || u != largeUsedBytes || *tot != largeUsedBytes+largeFreeBytes {
		t.Fatalf("large sub-MiB floor MIG reconciliation = (%d, %v, %v), want (%d, %d, true)", u, tot, ok, largeUsedBytes, largeUsedBytes+largeFreeBytes)
	}
	if _, _, ok := sumMigInstanceMemory(model.Vector{sample("0", "USED", 71680), sample("0", "USED_BYTES", float64(largeUsedBytes))}, uuid); ok {
		t.Fatal("expected mismatched floored MIG MiB vs bytes to be rejected")
	}

	// DCGM 4.8+ emits MIG FB metrics with GPU_CI_ID set (and no GI-only row).
	ci48Rows := model.Vector{
		sample("1", "USED", 10533, map[string]string{"GPU_CI_ID": "0"}),
		sample("1", "FREE", 9562, map[string]string{"GPU_CI_ID": "0"}),
		sample("11", "USED", 2681, map[string]string{"GPU_CI_ID": "0"}),
		sample("11", "FREE", 2183, map[string]string{"GPU_CI_ID": "0"}),
	}
	wantCI48Used := int64(10533+2681) * 1024 * 1024
	wantCI48Total := wantCI48Used + int64(9562+2183)*1024*1024
	if u, tot, ok := sumMigInstanceMemory(ci48Rows, uuid); !ok || tot == nil || u != wantCI48Used || *tot != wantCI48Total {
		t.Fatalf("DCGM 4.8 CI-labelled MIG = (%d, %v, %v), want (%d, %d, true)", u, tot, ok, wantCI48Used, wantCI48Total)
	}
	// DCGM 4.10+ emits *_BYTES with GPU_CI_ID="0"; multiple CIs in the same GI share
	// framebuffer memory and deduplicate when equal, or withhold when conflicting.
	const (
		ci1UsedBytes  int64 = 11044782080
		ci1FreeBytes  int64 = 10027401216
		ci11UsedBytes int64 = 2811232256
		ci11FreeBytes int64 = 2289041408
	)
	ci410Rows := model.Vector{
		sample("1", "USED_BYTES", float64(ci1UsedBytes), map[string]string{"GPU_CI_ID": "0"}),
		sample("1", "USED_BYTES", float64(ci1UsedBytes), map[string]string{"GPU_CI_ID": "1"}),
		sample("1", "FREE_BYTES", float64(ci1FreeBytes), map[string]string{"GPU_CI_ID": "0"}),
		sample("1", "FREE_BYTES", float64(ci1FreeBytes), map[string]string{"GPU_CI_ID": "1"}),
		sample("11", "USED_BYTES", float64(ci11UsedBytes), map[string]string{"GPU_CI_ID": "0"}),
		sample("11", "FREE_BYTES", float64(ci11FreeBytes), map[string]string{"GPU_CI_ID": "0"}),
	}
	wantCI410Used := ci1UsedBytes + ci11UsedBytes
	wantCI410Total := wantCI410Used + ci1FreeBytes + ci11FreeBytes
	if u, tot, ok := sumMigInstanceMemory(ci410Rows, uuid); !ok || tot == nil || u != wantCI410Used || *tot != wantCI410Total {
		t.Fatalf("DCGM 4.10 CI-labelled MIG = (%d, %v, %v), want (%d, %d, true)", u, tot, ok, wantCI410Used, wantCI410Total)
	}
	if _, _, ok := sumMigInstanceMemory(append(ci410Rows, sample("1", "USED_BYTES", float64(ci1UsedBytes+4096), map[string]string{"GPU_CI_ID": "2"})), uuid); ok {
		t.Fatal("expected conflicting CI-level MIG readings to be rejected")
	}
	// When GI-level rows exist for a GI, conflicting CI-level rows are ignored.
	mixedGICI := model.Vector{
		sample("1", "USED_BYTES", float64(ci1UsedBytes)),
		sample("1", "FREE_BYTES", float64(ci1FreeBytes)),
		sample("1", "USED_BYTES", float64(ci1UsedBytes+4096), map[string]string{"GPU_CI_ID": "0"}),
		sample("1", "USED_BYTES", float64(ci1UsedBytes+8192), map[string]string{"GPU_CI_ID": "1"}),
	}
	if u, tot, ok := sumMigInstanceMemory(mixedGICI, uuid); !ok || tot == nil || u != ci1UsedBytes || *tot != ci1UsedBytes+ci1FreeBytes {
		t.Fatalf("GI-preferred over CI = (%d, %v, %v), want (%d, %d, true)", u, tot, ok, ci1UsedBytes, ci1UsedBytes+ci1FreeBytes)
	}
	// Process-attributed CI-only rows still withhold cleanly.
	if _, _, ok := sumMigInstanceMemory(model.Vector{
		sample("1", "USED_BYTES", float64(ci1UsedBytes), map[string]string{"GPU_CI_ID": "0", "pod_uid": "workload-uid"}),
		sample("1", "FREE_BYTES", float64(ci1FreeBytes), map[string]string{"GPU_CI_ID": "0", "pod_uid": "workload-uid"}),
	}, uuid); ok {
		t.Fatal("expected process-only CI-level MIG rows to be rejected")
	}

	now := time.Unix(1760000000, 0).UTC()
	migUUID := "GPU-mig-1"
	migIdentity := resourceview.DeviceIdentity{
		Provider: biz.NvidiaGPUDevice,
		Node:     "node-1",
		NodeUID:  "node-uid-1",
		DeviceID: migUUID,
	}
	promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.FormValue("query")
		if !strings.Contains(q, "DCGM_FI_DEV_FB_(USED|FREE)") {
			t.Fatalf("unexpected MIG prom query: %s", q)
		}
		type entry struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		ts := float64(now.UnixMilli()) / 1000
		rows := []entry{
			{Metric: map[string]string{"UUID": migUUID, "GPU_I_ID": "0", "instance": "exp", "__name__": "DCGM_FI_DEV_FB_USED"}, Value: [2]any{ts, "71679"}},
			{Metric: map[string]string{"UUID": migUUID, "GPU_I_ID": "0", "instance": "exp", "__name__": "DCGM_FI_DEV_FB_USED_BYTES"}, Value: [2]any{ts, strconv.FormatInt(largeUsedBytes, 10)}},
			{Metric: map[string]string{"UUID": migUUID, "GPU_I_ID": "0", "instance": "exp", "__name__": "DCGM_FI_DEV_FB_FREE"}, Value: [2]any{ts, "10240"}},
			{Metric: map[string]string{"UUID": migUUID, "GPU_I_ID": "0", "instance": "exp", "__name__": "DCGM_FI_DEV_FB_FREE_BYTES"}, Value: [2]any{ts, strconv.FormatInt(largeFreeBytes, 10)}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": rows},
		})
	}))
	defer promServer.Close()
	promClient, err := prom.NewClient(promServer.URL, 2*time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}

	tempQty, _ := supplementalFloatQuantity(52, "celsius", now)
	powerQty, _ := supplementalFloatQuantity(135, "watts", now)
	gen := &MetricsGenerator{
		promClient: promClient,
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
			Id:       migUUID,
			AliasId:  migUUID,
			NodeName: "node-1",
			NodeUid:  "node-uid-1",
			Provider: biz.NvidiaGPUDevice,
			Type:     "NVIDIA A100",
			Mode:     "mig",
			Devmem:   81920,
		}}}, log.NewStdLogger(io.Discard)),
		observations: resourceview.DeviceObservations{
			migIdentity: {
				TemperatureCelsius: tempQty,
				PowerWatts:         powerQty,
			},
		},
		now: func() time.Time { return now },
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(gen) })
	if err := gen.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateDeviceMetrics() error = %v", err)
	}
	obs, ok := gen.DeviceObservations()[resourceview.DeviceIdentity{
		Provider: biz.NvidiaGPUDevice,
		Node:     "node-1",
		NodeUID:  "node-uid-1",
		DeviceID: migUUID,
	}]
	if !ok {
		t.Fatal("missing supplemental DeviceObservation")
	}
	if v, ok := obs.TemperatureCelsius.KnownValue(); !ok || v != 52 {
		t.Fatalf("TemperatureCelsius = (%v, %v), want (52, true)", v, ok)
	}
	if v, ok := obs.PowerWatts.KnownValue(); !ok || v != 135 {
		t.Fatalf("PowerWatts = (%v, %v), want (135, true)", v, ok)
	}
	if obs.MigMemoryUsedBytes.Value == nil || obs.MigMemoryUsedBytes.Value.Value() != largeUsedBytes {
		t.Fatalf("MigMemoryUsedBytes = %+v, want %d", obs.MigMemoryUsedBytes.Value, largeUsedBytes)
	}
	if obs.MigMemoryTotalBytes.Value == nil || obs.MigMemoryTotalBytes.Value.Value() != largeUsedBytes+largeFreeBytes {
		t.Fatalf("MigMemoryTotalBytes = %+v, want %d", obs.MigMemoryTotalBytes.Value, largeUsedBytes+largeFreeBytes)
	}
}

func TestLegacyVendorMetricsSurviveSecondRefreshWithSupplementalSensorsAndHCUKey(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	dcuDev := &biz.DeviceInfo{
		Id:       "DCU-0",
		AliasId:  "node-1-dcu-0",
		NodeName: "node-1",
		NodeUid:  "node-uid-1",
		Provider: biz.HygonGPUDevice,
		Type:     "DCU",
		Devmem:   24576,
	}
	hcuDev := &biz.DeviceInfo{
		Id:       "serial-01",
		AliasId:  "HCU-serial-01",
		NodeName: "node-1",
		NodeUid:  "node-uid-1",
		Provider: biz.HygonHCUDevice,
		Type:     "HCU",
		Devmem:   32768,
	}
	gen := &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{dcuDev, hcuDev}}, log.NewStdLogger(io.Discard)),
		promQuerier: &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
			q := req.GetQuery()
			switch {
			case strings.Contains(q, "dcu_usedmemory_bytes"):
				return instantValue(4096 * bytesPerMiB), nil
			case strings.Contains(q, "dcu_memorycap_bytes"):
				return instantValue(24576 * bytesPerMiB), nil
			case strings.Contains(q, "dcu_utilizationrate"):
				return instantValue(37), nil
			case strings.Contains(q, "dcu_temp"):
				return instantValue(49), nil
			case strings.Contains(q, "dcu_power_usage"):
				return &testInstantResponse{Data: []*testSample{{Metric: map[string]string{"minor_number": "0"}, Value: 95}}}, nil
			case strings.Contains(q, "hcu_temp{"):
				return instantValue(58), nil
			case strings.Contains(q, "hcu_power_usage"):
				return instantValue(160), nil
			default:
				return &testInstantResponse{}, nil
			}
		}},
		now: func() time.Time { return now },
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(gen) })

	for cycle := 1; cycle <= 2; cycle++ {
		if err := gen.GenerateDeviceMetrics(context.Background()); err != nil {
			t.Fatalf("cycle %d GenerateDeviceMetrics() error = %v", cycle, err)
		}
	}
	dcuLabels := []string{"node-1", biz.HygonGPUDevice, "DCU", "DCU-0", "", "dcu-0"}
	assertTrackedGaugeValue(t, gen, HamiMemoryUsed, dcuLabels, 4096)
	assertTrackedGaugeValue(t, gen, HamiMemorySize, dcuLabels, 24576)
	assertTrackedGaugeValue(t, gen, HamiCoreUtil, dcuLabels, 37)

	hcuObs, ok := gen.DeviceObservations()[resourceview.DeviceIdentity{
		Provider: biz.HygonHCUDevice,
		Node:     "node-1",
		NodeUID:  "node-uid-1",
		DeviceID: "HCU-serial-01",
	}]
	if !ok {
		t.Fatal("missing supplemental observation keyed by HCU alias ID")
	}
	if v, ok := hcuObs.TemperatureCelsius.KnownValue(); !ok || v != 58 {
		t.Fatalf("HCU temperature = (%v, %v), want (58, true)", v, ok)
	}
	if v, ok := hcuObs.PowerWatts.KnownValue(); !ok || v != 160 {
		t.Fatalf("HCU power = (%v, %v), want (160, true)", v, ok)
	}

	dcuObs, ok := gen.DeviceObservations()[resourceview.DeviceIdentity{
		Provider: biz.HygonGPUDevice,
		Node:     "node-1",
		NodeUID:  "node-uid-1",
		DeviceID: "DCU-0",
	}]
	if !ok {
		t.Fatal("missing DCU supplemental physical observations")
	}
	if v, ok := dcuObs.UtilizationRatio.KnownValue(); !ok || v != 0.37 {
		t.Fatalf("DCU UtilizationRatio = (%v, %v), want (0.37, true)", v, ok)
	}
	if dcuObs.MemoryUsedBytes.Value == nil || dcuObs.MemoryUsedBytes.Value.Value() != 4096*bytesPerMiB {
		t.Fatalf("DCU MemoryUsedBytes = %+v, want 4GiB", dcuObs.MemoryUsedBytes.Value)
	}
}

func TestAscendSensorQueriesAndContainerMetricsScopeByNode(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	npuA := &biz.DeviceInfo{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: "node-a", NodeUid: "uid-a",
		Provider: biz.AscendGPUDevice, Type: "Ascend910", Devmem: 32768,
	}
	npuB := &biz.DeviceInfo{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: "node-b", NodeUid: "uid-b",
		Provider: biz.AscendGPUDevice, Type: "Ascend910", Devmem: 32768,
	}
	ctrA := &biz.Container{
		Name: "ctr", PodName: "pod-a", PodUID: "p-a", Namespace: "ml", NodeName: "node-a", NodeUID: "uid-a",
		ContainerDevices: biz.ContainerDevices{{UUID: "NPU-0", Vendor: biz.AscendGPUDevice, Usedmem: 4096, Usedcores: 50}},
	}
	ctrUnbound := &biz.Container{
		Name: "ctr-unbound", PodName: "pod-unbound", PodUID: "p-u", Namespace: "ml",
		ContainerDevices: biz.ContainerDevices{{UUID: "NPU-0", Vendor: biz.AscendGPUDevice, Usedmem: 4096, Usedcores: 50}},
	}
	var seen []string
	gen := &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{npuA, npuB}}, log.NewStdLogger(io.Discard)),
		podUsecase:  biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{ctrA, ctrUnbound}}, log.NewStdLogger(io.Discard)),
		promQuerier: &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
			seen = append(seen, req.GetQuery())
			return instantValue(50), nil
		}},
		now: func() time.Time { return now },
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(gen) })
	if err := gen.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateDeviceMetrics() error = %v", err)
	}
	if !slices.Contains(seen, `avg(npu_chip_info_temperature{node="node-a",vdie_id="NPU-0"})`) ||
		!slices.Contains(seen, `avg(npu_chip_info_power{node="node-b",vdie_id="NPU-0"})`) {
		t.Fatalf("expected node-scoped Ascend sensor queries, got %v", seen)
	}
	if err := gen.GenerateContainerMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateContainerMetrics() error = %v", err)
	}
	labelsNodeB := map[string]string{
		"node": "node-b", "provider": biz.AscendGPUDevice, "device_type": "Ascend910",
		"device_uuid": "NPU-0", "pod_name": "pod-a", "container_name": "ctr",
		"pod_namespace": "ml", "container_pod_uuid": "ctr:p-a",
	}
	assertGaugeLabelsPresent(t, HamiContainerVgpuAllocated, labelsNodeB, false)
	labelsUnboundOnA := map[string]string{
		"node": "node-a", "provider": biz.AscendGPUDevice, "device_type": "Ascend910",
		"device_uuid": "NPU-0", "pod_name": "pod-unbound", "container_name": "ctr-unbound",
		"pod_namespace": "ml", "container_pod_uuid": "ctr-unbound:p-u",
	}
	assertGaugeLabelsPresent(t, HamiContainerVgpuAllocated, labelsUnboundOnA, false)
}

func TestGenerateContainerMetricsRetainsUnregisteredAllocatedSlots(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	gpuA := &biz.DeviceInfo{
		Id: "GPU-A", AliasId: "GPU-A", Type: "NVIDIA-A100", Provider: biz.NvidiaGPUDevice,
		NodeName: "node-1", NodeUid: "uid-1", Devmem: 40960, Devcore: 100, Count: 4,
	}
	querier := &fakeInstantQuerier{responses: []*testInstantResponse{
		instantValue(20),
		instantValue(2048 * 1024 * 1024),
	}}
	generator := &MetricsGenerator{
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuA}}, logger),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
			Name: "worker", PodName: "train", PodUID: "pod-uid", Namespace: "research",
			NodeName: "node-1", NodeUID: "uid-1",
			ContainerDevices: biz.ContainerDevices{
				{UUID: "GPU-A", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 25},
				{UUID: "GPU-B", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 75},
			},
		}}}, logger),
		promQuerier: querier,
		log:         log.NewHelper(logger),
	}
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
		t.Fatalf("GenerateContainerMetrics() error = %v", err)
	}
	canonA := containerCanonicalDeviceID(biz.NvidiaGPUDevice, "node-1", "GPU-A")
	canonB := containerCanonicalDeviceID(biz.NvidiaGPUDevice, "node-1", "GPU-B")
	slotsA := []string{"uid-1", biz.NvidiaGPUDevice, canonA, "pod-uid", "worker", "node-1", "research", "train"}
	slotsB := []string{"uid-1", biz.NvidiaGPUDevice, canonB, "pod-uid", "worker", "node-1", "research", "train"}
	actB := []string{"uid-1", biz.NvidiaGPUDevice, canonB, "pod-uid", "worker", computeBasisBoardProcessSM, "node-1", "research", "train"}
	quotaB := []string{"uid-1", biz.NvidiaGPUDevice, canonB, "pod-uid", "worker", "node-1", "research", "train"}

	assertTrackedGaugeValue(t, generator, HamiWebUIContainerAllocatedSlots, slotsA, 1)
	assertTrackedGaugeValue(t, generator, HamiWebUIContainerAllocatedSlots, slotsB, 1)
	assertGaugeTracked(t, generator, HamiWebUIContainerComputeActivityRatio, actB, false)
	assertGaugeTracked(t, generator, HamiWebUIContainerComputeQuotaRatio, quotaB, false)
	assertTrackedGaugeValue(t, generator, HamiContainerVgpuAllocated, []string{"node-1", biz.NvidiaGPUDevice, "NVIDIA", "GPU-B", "train", "worker", "research", "worker:pod-uid"}, 1)
}

func TestGenerateContainerMetricsQueriesDynamicMIGRuntimeUUIDs(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	gpuM := &biz.DeviceInfo{
		Id: "GPU-M", AliasId: "GPU-M", Type: "NVIDIA-A100", Provider: biz.NvidiaGPUDevice,
		NodeName: "node-1", NodeUid: "uid-1", Mode: "mig", Devmem: 40960, Devcore: 100, Count: 7,
	}

	t.Run("runtime MIG UUIDs query memory per instance and read compute activity from DCGM profiling", func(t *testing.T) {
		now := time.Unix(1_760_000_000, 0).UTC()
		startedAt := now.Add(-2 * time.Minute)
		sampledAt := now.Add(-15 * time.Second)
		gi1, gi2, ci0 := uint32(11), uint32(12), uint32(0)

		var seen []string
		querier := &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
			q := req.GetQuery()
			seen = append(seen, q)
			switch {
			case strings.Contains(q, "hami_container_device_utilization_ratio"):
				t.Fatalf("MIG container must never query hami_container_device_utilization_ratio: %s", q)
				return nil, nil
			case strings.Contains(q, `device_uuid="MIG-1"`) && strings.Contains(q, "hami_vgpu_memory_used_bytes"):
				return instantValue(1024 * 1024 * 1024), nil
			case strings.Contains(q, `device_uuid="MIG-2"`) && strings.Contains(q, "hami_vgpu_memory_used_bytes"):
				return instantValue(2048 * 1024 * 1024), nil
			default:
				return nil, nil
			}
		}}
		devID := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "node-1", NodeUID: "uid-1", DeviceID: "GPU-M"}
		generator := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", UUID: "containerd://mig-worker-1", PodName: "mig-pod", PodUID: "mig-uid", Namespace: "ml",
				NodeName: "node-1", NodeUID: "uid-1", StartedAt: startedAt,
				ContainerDevices: biz.ContainerDevices{
					{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb", MigPlacement: biz.MigPlacement{Start: 0, Size: 1}, MigUUID: "MIG-1", MigGPUInstanceID: &gi1, MigComputeInstanceID: &ci0, Usedmem: 5120},
					{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb", MigPlacement: biz.MigPlacement{Start: 1, Size: 1}, MigUUID: "MIG-2", MigGPUInstanceID: &gi2, MigComputeInstanceID: &ci0, Usedmem: 5120},
				},
			}}}, logger),
			promQuerier: querier,
			now:         func() time.Time { return now },
			instanceProfiling: map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{
				devID: {
					Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
						{InstanceID: 11, ComputeID: 0, HasComputeID: true}: {Value: 0.60, SampleAt: sampledAt, Profile: "1g.5gb", InstanceID: 11, ComputeID: 0, HasComputeID: true},
						{InstanceID: 12, ComputeID: 0, HasComputeID: true}: {Value: 0.80, SampleAt: sampledAt, Profile: "1g.5gb", InstanceID: 12, ComputeID: 0, HasComputeID: true},
					},
					InstanceHasComputeID: map[uint32]bool{11: true, 12: true},
				},
			},
			log: log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })

		if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatalf("GenerateContainerMetrics() error = %v", err)
		}
		for _, q := range seen {
			if strings.Contains(q, `device_uuid="GPU-M"`) {
				t.Fatalf("dynamic MIG query must use runtime MIG UUID, not parent GPU UUID: %s", q)
			}
		}
		canon := containerCanonicalDeviceID(biz.NvidiaGPUDevice, "node-1", "GPU-M")
		actLabels := []string{"uid-1", biz.NvidiaGPUDevice, canon, "mig-uid", "worker", computeBasisMigInstanceDCGM, "node-1", "ml", "mig-pod"}
		quotaLabels := []string{"uid-1", biz.NvidiaGPUDevice, canon, "mig-uid", "worker", "node-1", "ml", "mig-pod"}
		memLabels := []string{"node-1", biz.NvidiaGPUDevice, "NVIDIA-A100", "GPU-M", "mig-pod", "worker", "ml"}
		assertTrackedGaugeValue(t, generator, HamiWebUIContainerComputeActivityRatio, actLabels, 0.70)
		assertGaugeTracked(t, generator, HamiWebUIContainerComputeQuotaRatio, quotaLabels, false)
		assertTrackedGaugeValue(t, generator, HamiContainerMemoryUsed, memLabels, 3072)
	})

	t.Run("pending dynamic MIG reservation without runtime MIG UUID omits telemetry", func(t *testing.T) {
		querier := &fakeInstantQuerier{}
		generator := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", PodName: "mig-pending", PodUID: "mig-uid-2", Namespace: "ml",
				NodeName: "node-1", NodeUID: "uid-1",
				ContainerDevices: biz.ContainerDevices{
					{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, MigPlacement: biz.MigPlacement{Start: 0, Size: 2}, Usedmem: 10240},
				},
			}}}, logger),
			promQuerier: querier,
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })

		if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatalf("GenerateContainerMetrics() error = %v", err)
		}
		if len(querier.queries) != 0 {
			t.Fatalf("dynamic MIG without runtime MigUUID must not fall back to parent GPU query, got %v", querier.queries)
		}
	})

	t.Run("missing MIG reservation on MIG GPU omits telemetry without parent fallback", func(t *testing.T) {
		querier := &fakeInstantQuerier{}
		generator := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", PodName: "mig-missing-res", PodUID: "mig-uid-3", Namespace: "ml",
				NodeName: "node-1", NodeUID: "uid-1",
				ContainerDevices: biz.ContainerDevices{
					{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeUnknown, ShapeReason: "mig_reservation_missing", Usedmem: 10240},
				},
			}}}, logger),
			promQuerier: querier,
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })

		if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatalf("GenerateContainerMetrics() error = %v", err)
		}
		if len(querier.queries) != 0 {
			t.Fatalf("missing MIG reservation must not query parent GPU UUID, got %v", querier.queries)
		}
	})

	t.Run("duplicate runtime MIG UUID across two parent GPUs in one container omits telemetry on both", func(t *testing.T) {
		gpuN := &biz.DeviceInfo{
			Id: "GPU-N", AliasId: "GPU-N", Type: "NVIDIA-A100", Provider: biz.NvidiaGPUDevice,
			NodeName: "node-1", NodeUid: "uid-1", Mode: "mig", Devmem: 40960, Devcore: 100, Count: 7,
		}
		querier := &fakeInstantQuerier{}
		generator := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM, gpuN}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", PodName: "mig-dup", PodUID: "mig-uid-4", Namespace: "ml",
				NodeName: "node-1", NodeUID: "uid-1",
				ContainerDevices: biz.ContainerDevices{
					{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, MigPlacement: biz.MigPlacement{Start: 0, Size: 2}, MigUUID: "MIG-1", Usedmem: 10240},
					{UUID: "GPU-N", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, MigPlacement: biz.MigPlacement{Start: 0, Size: 2}, MigUUID: "MIG-1", Usedmem: 10240},
				},
			}}}, logger),
			promQuerier: querier,
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })

		if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatalf("GenerateContainerMetrics() error = %v", err)
		}
		if len(querier.queries) != 0 {
			t.Fatalf("duplicate runtime MIG UUID across parents must not emit telemetry on either parent, got %v", querier.queries)
		}
	})
}

func TestAscendSoftSliceExportsOnlyMeasuredContainerMemory(t *testing.T) {
	const (
		node       = "ascend-node"
		deviceID   = "device-0"
		deviceType = "Ascend910B"
	)
	for _, tc := range []struct {
		name, shape, deviceMode                   string
		hamiCore, stalePod                        bool
		unproven, waiting, mixedModels, restarted bool
		response                                  *testInstantResponse
		wantQuery, wantUsage                      bool
		wantMiB                                   float64
	}{
		{name: "measured memory", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, response: instantValue(1024 * 1024 * 512), wantQuery: true, wantUsage: true, wantMiB: 512},
		{name: "cached predecessor", shape: biz.SplitShapeSoft, hamiCore: true, stalePod: true, response: instantValue(1024 * 1024 * 512), wantQuery: true},
		{name: "real zero", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, response: instantValue(0), wantQuery: true, wantUsage: true},
		{name: "missing", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, wantQuery: true},
		{name: "duplicate series", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, response: &testInstantResponse{Data: []*testSample{{Value: 0}, {Value: 0}}}, wantQuery: true},
		{name: "invalid negative sample", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, response: instantValue(-1), wantQuery: true},
		{name: "mixed Ascend models", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, mixedModels: true},
		{name: "ambiguous identity", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, unproven: true},
		{name: "restarted container", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, restarted: true},
		{name: "unstarted container", shape: biz.SplitShapeSoft, deviceMode: "hami-core", hamiCore: true, waiting: true},
		{name: "dual-capability node with HAMi-core workload", shape: biz.SplitShapeSoft, hamiCore: true, response: instantValue(1024 * 1024 * 512), wantQuery: true, wantUsage: true, wantMiB: 512},
		{name: "dual-capability node with ENPU workload", shape: biz.SplitShapeENPU, hamiCore: true},
		{name: "ENPU-only node with soft allocation", shape: biz.SplitShapeSoft, deviceMode: "enpu"},
		{name: "node capability unknown", shape: biz.SplitShapeSoft},
		{name: "whole card", shape: biz.SplitShapeWhole, deviceMode: "hami-core", hamiCore: true},
		{name: "template", shape: biz.SplitShapeTemplate, deviceMode: "hami-core", hamiCore: true},
		{name: "enpu", shape: biz.SplitShapeENPU, deviceMode: "hami-core", hamiCore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(1200, 0)
			container := &biz.Container{
				Namespace: "research", PodName: "train", Name: "worker", PodUID: "uid", NodeName: node,
				CreateTime: time.Unix(1000, 0), StartedAt: start,
				Status: biz.ContainerStatusSuccess, StatusDetail: &biz.ContainerStatusDetail{},
				ContainerDevices: biz.ContainerDevices{{
					UUID: deviceID, Type: deviceType, Vendor: biz.AscendGPUDevice, Shape: tc.shape,
					Usedmem: 4096, Ascend: &biz.AscendFacts{MonitorMemoryIdentity: !tc.unproven},
				}},
			}
			if tc.mixedModels {
				container.ContainerDevices = append(container.ContainerDevices, biz.ContainerDevice{
					UUID: "device-1", Type: "Ascend310P", Vendor: biz.AscendGPUDevice, Shape: biz.SplitShapeSoft,
					Ascend: &biz.AscendFacts{MonitorMemoryIdentity: true},
				})
			}
			if tc.restarted {
				container.StatusDetail.RestartCount = 1
			}
			if tc.waiting {
				container.StartedAt = time.Time{}
			}
			querier := &fakeInstantQuerier{responses: []*testInstantResponse{tc.response}}
			generator := &MetricsGenerator{
				nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
					Id: deviceID, AliasId: deviceID, NodeName: node, Type: deviceType, Provider: biz.AscendGPUDevice, Mode: tc.deviceMode, AscendHamiCoreEnabled: tc.hamiCore,
				}}}, log.NewStdLogger(io.Discard)),
				podUsecase:  biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{container}, stalePod: tc.stalePod}, log.NewStdLogger(io.Discard)),
				promQuerier: querier,
				now:         func() time.Time { return start.Add(time.Minute) },
				log:         log.NewHelper(log.NewStdLogger(io.Discard)),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })
			if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
				t.Fatal(err)
			}
			labels := []string{node, biz.AscendGPUDevice, deviceType, deviceID, "train", "worker", "research"}
			assertGaugeTracked(t, generator, HamiContainerVmemoryAllocated, append(slices.Clone(labels), "worker:uid"), true)
			assertGaugeTracked(t, generator, HamiContainerMemoryUsed, labels, tc.wantUsage)
			assertGaugeTracked(t, generator, HamiContainerMemoryUtil, labels, tc.wantUsage)
			assertGaugeTracked(t, generator, HamiContainerCoreUsed, labels, false)
			assertGaugeTracked(t, generator, HamiContainerCoreUtil, labels, false)
			if tc.wantUsage {
				assertTrackedGaugeValue(t, generator, HamiContainerMemoryUsed, labels, tc.wantMiB)
				assertTrackedGaugeValue(t, generator, HamiContainerMemoryUtil, labels, 100*tc.wantMiB/4096)
			}
			if len(querier.queries) > 1 || (len(querier.queries) == 1) != tc.wantQuery {
				t.Fatalf("unexpected queries: %v", querier.queries)
			}
			if tc.wantQuery {
				t.Logf("Ascend memory query: %s", querier.queries[0])
				for _, term := range []string{"hami_vgpu_memory_used_bytes", "hami_vgpu_memory_limit_bytes", "> (0)", `namespace="research"`, `pod="train"`, `container="worker"`, `device_uuid="device-0"`, `node="ascend-node"`, "timestamp(", ">= (1201)", "=="} {
					if !strings.Contains(querier.queries[0], term) {
						t.Errorf("query lacks %q: %s", term, querier.queries[0])
					}
				}
			}
		})
	}
}

func TestAscendContainerMemoryBudgetPreservesOtherProviderUsage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		batchTimeout    time.Duration
		wantAscendQuery bool
	}{
		{name: "slow query", batchTimeout: 200 * time.Millisecond, wantAscendQuery: true},
		{name: "budget exhausted before query", batchTimeout: 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const node = "mixed-node"
			start := time.Unix(1200, 0)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			querier := &fakeInstantQuerier{
				query: func(queryCtx context.Context, req *testQueryRequest) (*testInstantResponse, error) {
					if !strings.Contains(req.query, "hami_vgpu_memory_limit_bytes") {
						return instantValue(1024 * 1024), nil
					}
					deadline, ok := queryCtx.Deadline()
					if !ok || time.Until(deadline) > tc.batchTimeout {
						t.Fatal("Ascend query did not inherit its shorter budget")
					}
					<-queryCtx.Done()
					return nil, queryCtx.Err()
				},
			}
			logger := log.NewStdLogger(io.Discard)
			generator := &MetricsGenerator{
				nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{
					{Id: "npu", AliasId: "npu", NodeName: node, Type: "Ascend910B", Provider: biz.AscendGPUDevice, AscendHamiCoreEnabled: true},
					{Id: "gpu", AliasId: "gpu", NodeName: node, Type: "A100", Provider: biz.NvidiaGPUDevice},
				}}, logger),
				podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{
					{
						Namespace: "research", PodName: "ascend-pod", Name: "worker", PodUID: "ascend-uid", NodeName: node,
						StartedAt: start, Status: biz.ContainerStatusSuccess, StatusDetail: &biz.ContainerStatusDetail{},
						ContainerDevices: biz.ContainerDevices{{
							UUID: "npu", Type: "Ascend910B", Vendor: biz.AscendGPUDevice, Shape: biz.SplitShapeSoft,
							Usedmem: 4096, Ascend: &biz.AscendFacts{MonitorMemoryIdentity: true},
						}},
					},
					{
						Namespace: "research", PodName: "nvidia-pod", Name: "worker", PodUID: "nvidia-uid", NodeName: node,
						ContainerDevices: biz.ContainerDevices{{UUID: "gpu", Type: "A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096}},
					},
				}}, logger),
				promQuerier:  querier,
				batchTimeout: tc.batchTimeout,
				now:          func() time.Time { return start.Add(time.Minute) },
				log:          log.NewHelper(logger),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })

			err := generator.GenerateContainerMetrics(ctx)
			if err == nil || isFatalRefreshFailure(err) || ctx.Err() != nil {
				t.Fatalf("Ascend timeout should only degrade the refresh, got %v (cycle context: %v)", err, ctx.Err())
			}
			if len(querier.queries) == 0 || strings.Contains(querier.queries[0], "hami_vgpu_memory_limit_bytes") {
				t.Fatalf("existing providers should be queried first, got %v", querier.queries)
			}
			lastQueryIsAscend := strings.Contains(querier.queries[len(querier.queries)-1], "hami_vgpu_memory_limit_bytes")
			if lastQueryIsAscend != tc.wantAscendQuery {
				t.Fatalf("expected Ascend query: %v, got %v", tc.wantAscendQuery, querier.queries)
			}
			assertTrackedGaugeValue(t, generator, HamiContainerMemoryUsed, []string{node, biz.NvidiaGPUDevice, "A100", "gpu", "nvidia-pod", "worker", "research"}, 1)
			assertGaugeTracked(t, generator, HamiContainerMemoryUsed, []string{node, biz.AscendGPUDevice, "Ascend910B", "npu", "ascend-pod", "worker", "research"}, false)
		})
	}
}
