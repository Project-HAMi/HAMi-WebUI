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
}

func (f *fakePodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return f.containers, f.err
}

func (f *fakePodRepo) FindOne(context.Context, string, string) (*biz.Container, error) {
	return nil, nil
}

func TestNvidiaTaskCoreUsedQueryIncludesIdleSamples(t *testing.T) {
	query, err := nvidiaTaskCoreUsedQuery("GPU-1", "research", "train", "worker").Render(prom.Scope{})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	want := `avg(avg_over_time(hami_container_device_utilization_ratio{device_uuid="GPU-1",namespace="research",pod="train",container="worker"}[1m]))`
	if query != want {
		t.Fatalf("query mismatch\nwant: %s\n got: %s", want, query)
	}
	if strings.Contains(query, "!=") || strings.Contains(query, "count_over_time") {
		t.Fatalf("query must include valid zero samples: %s", query)
	}
}

func TestTaskUsageQueriesDistinguishMissingFailureAndIdle(t *testing.T) {
	readers := []struct {
		name string
		read func(*MetricsGenerator) (float32, error)
	}{
		{name: "compute", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskCoreUsed(context.Background(), biz.CambriconGPUDevice, "research", "train", "worker", "pod-uid", "MLU-1", "node-1")
		}},
		{name: "memory", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskMemoryUsed(context.Background(), biz.CambriconGPUDevice, "research", "train", "worker", "pod-uid", "MLU-1", "node-1")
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

func TestCambriconTaskQueriesMatchAnyModel(t *testing.T) {
	querier := &fakeInstantQuerier{responses: []*testInstantResponse{{}, {}}}
	generator := &MetricsGenerator{promQuerier: querier}
	_, _ = generator.taskCoreUsed(context.Background(), biz.CambriconGPUDevice, "research", "train", "worker", "pod-uid", "MLU-1", "node-1")
	_, _ = generator.taskMemoryUsed(context.Background(), biz.CambriconGPUDevice, "research", "train", "worker", "pod-uid", "MLU-1", "node-1")

	want := []string{
		`avg((mlu_utilization) * on (uuid) group_right () (mlu_container{namespace="research",pod="train",container="worker",type=~".+[.]smlu[.]vcore"}))`,
		`avg((mlu_memory_utilization) * on (uuid) group_right () (mlu_container{namespace="research",pod="train",container="worker",type=~".+[.]smlu[.]vmemory"}))`,
	}
	if got := strings.Join(querier.queries, "\n"); got != strings.Join(want, "\n") {
		t.Fatalf("queries:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

func TestAscendTaskUsageIsUnsupported(t *testing.T) {
	readers := []struct {
		name string
		read func(*MetricsGenerator) (float32, error)
	}{
		{name: "compute", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskCoreUsed(context.Background(), biz.AscendGPUDevice, "research", "train", "worker", "pod-uid", "ascend-1", "node-1")
		}},
		{name: "memory", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.taskMemoryUsed(context.Background(), biz.AscendGPUDevice, "research", "train", "worker", "pod-uid", "ascend-1", "node-1")
		}},
	}

	for _, reader := range readers {
		t.Run(reader.name, func(t *testing.T) {
			querier := &fakeInstantQuerier{}
			generator := &MetricsGenerator{promQuerier: querier}
			_, err := reader.read(generator)
			if !errors.Is(err, errWorkloadTelemetryUnsupported) {
				t.Fatalf("expected errWorkloadTelemetryUnsupported, got %v", err)
			}
			if len(querier.queries) != 0 {
				t.Fatalf("unsupported telemetry made %d queries, want 0", len(querier.queries))
			}
		})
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
				return generator.deviceMemUsed(context.Background(), biz.CambriconGPUDevice, "MLU-1")
			},
		},
		{
			name: "compute",
			query: func(generator *MetricsGenerator) (float32, error) {
				return generator.deviceCoreUtil(context.Background(), biz.CambriconGPUDevice, "MLU-1")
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
			return generator.deviceMemUsed(context.Background(), biz.CambriconGPUDevice, "MLU-1")
		}},
		{name: "memory total", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.deviceMemTotal(context.Background(), biz.CambriconGPUDevice, "MLU-1")
		}},
		{name: "compute", read: func(generator *MetricsGenerator) (float32, error) {
			return generator.deviceCoreUtil(context.Background(), biz.CambriconGPUDevice, "MLU-1")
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
	used, err := generator.deviceMemUsed(context.Background(), biz.CambriconGPUDevice, "device-1")
	if err != nil || used != 1024 {
		t.Fatalf("deviceMemUsed() = (%v, %v), want (1024, nil)", used, err)
	}

	generator.promQuerier = &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: 1024 * 1024 * 1024}}}}}
	total, err := generator.deviceMemTotal(context.Background(), biz.CambriconGPUDevice, "device-1")
	if err != nil || total != 1024 {
		t.Fatalf("deviceMemTotal() = (%v, %v), want (1024, nil)", total, err)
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

func TestMetaxMultiDeviceUtilizationUsesEachDeviceAllocation(t *testing.T) {
	const (
		podName    = "metax-pod"
		container  = "worker"
		namespace  = "research"
		podUID     = "pod-uid"
		nodeName   = "metax-node"
		deviceType = "C500"
	)
	devices := []struct {
		uuid      string
		allocated int32
		wantUtil  float64
	}{
		{uuid: "MX-0", allocated: 20, wantUtil: 50},
		{uuid: "MX-1", allocated: 40, wantUtil: 25},
	}

	containerDevices := make(biz.ContainerDevices, 0, len(devices))
	memoryResponse := &testInstantResponse{}
	responses := []*testInstantResponse{memoryResponse}
	for _, device := range devices {
		containerDevices = append(containerDevices, biz.ContainerDevice{
			UUID: device.uuid, Type: metax.MetaxGPUDevice, Usedmem: 1024, Usedcores: device.allocated,
		})
		memoryResponse.Data = append(memoryResponse.Data, &testSample{
			Metric: map[string]string{"uuid": device.uuid, "modelName": deviceType, "Hostname": nodeName},
			Value:  128,
		})
		responses = append(responses, instantValue(10), instantValue(50))
	}

	containers := []*biz.Container{{
		Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
		ContainerDevices: containerDevices,
	}}
	generator := &MetricsGenerator{
		promQuerier: &fakeInstantQuerier{responses: responses},
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() { deleteTrackedTestCells(generator) })

	if err := generator.generateMetricsForMetaxGPU(context.Background(), containers, nil); err != nil {
		t.Fatalf("generateMetricsForMetaxGPU() error = %v", err)
	}
	for _, device := range devices {
		labels := []string{nodeName, metax.MetaxGPUDevice, deviceType, device.uuid, podName, container, namespace}
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUtil, labels, device.wantUtil)
	}
}

func TestMetaxMetricsPairOnlyMetaxAllocations(t *testing.T) {
	const (
		podName    = "mixed-pod"
		container  = "worker"
		namespace  = "research"
		podUID     = "pod-uid"
		nodeName   = "mixed-node"
		deviceType = "C500"
	)
	metaxDevice := func(uuid string, cores, memory int32) biz.ContainerDevice {
		return biz.ContainerDevice{UUID: uuid, Type: metax.MetaxGPUDevice, Usedcores: cores, Usedmem: memory}
	}
	other := func(deviceType string) biz.ContainerDevice {
		return biz.ContainerDevice{UUID: deviceType + "-0", Type: deviceType, Usedcores: 70, Usedmem: 8192}
	}
	type allocation struct{ cores, memory float64 }
	tests := []struct {
		name    string
		devices biz.ContainerDevices
		want    []allocation
	}{
		{name: "MetaX only", devices: biz.ContainerDevices{metaxDevice("MX-0", 20, 1024)}, want: []allocation{{20, 1024}}},
		{name: "MetaX ahead of NVIDIA", devices: biz.ContainerDevices{metaxDevice("MX-0", 20, 1024), other("NVIDIA")}, want: []allocation{{20, 1024}}},
		{name: "Ascend ahead of MetaX", devices: biz.ContainerDevices{other("Ascend910B3"), metaxDevice("MX-0", 20, 1024)}, want: []allocation{{20, 1024}}},
		{name: "DCU ahead of MetaX", devices: biz.ContainerDevices{other("DCU"), metaxDevice("MX-0", 20, 1024)}, want: []allocation{{20, 1024}}},
		{name: "HCU ahead of MetaX", devices: biz.ContainerDevices{other("HCU-K100_AI"), metaxDevice("MX-0", 20, 1024)}, want: []allocation{{20, 1024}}},
		{name: "MLU ahead of MetaX", devices: biz.ContainerDevices{other("MLU"), metaxDevice("MX-0", 20, 1024)}, want: []allocation{{20, 1024}}},
		{
			name:    "MetaX interleaved with other vendors",
			devices: biz.ContainerDevices{other("Ascend910B3"), metaxDevice("MX-0", 20, 1024), other("HCU-K100_AI"), metaxDevice("MX-1", 40, 4096)},
			want:    []allocation{{20, 1024}, {40, 4096}},
		},
	}
	telemetryUUIDs := []string{"MX-T0", "MX-T1", "MX-T2"}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// One sample more than MetaX allocations, which another vendor's allocation must not fill.
			memoryResponse := &testInstantResponse{}
			for _, uuid := range telemetryUUIDs[:len(tt.want)+1] {
				memoryResponse.Data = append(memoryResponse.Data, &testSample{
					Metric: map[string]string{"uuid": uuid, "modelName": deviceType, "Hostname": nodeName},
					Value:  128,
				})
			}
			generator := &MetricsGenerator{
				promQuerier: &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
					if strings.HasPrefix(req.GetQuery(), "mx_memory_used") {
						return memoryResponse, nil
					}
					return instantValue(10), nil
				}},
				log: log.NewHelper(log.NewStdLogger(io.Discard)),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })
			containers := []*biz.Container{{
				Name: container, PodName: podName, PodUID: podUID, Namespace: namespace,
				ContainerDevices: tt.devices,
			}}

			if err := generator.generateMetricsForMetaxGPU(context.Background(), containers, nil); err != nil {
				t.Fatalf("generateMetricsForMetaxGPU() error = %v", err)
			}
			for i, sample := range memoryResponse.Data {
				labels := []string{nodeName, metax.MetaxGPUDevice, deviceType, sample.Metric["uuid"], podName, container, namespace, container + ":" + podUID}
				if i == len(tt.want) {
					assertGaugeTracked(t, generator, HamiContainerVcoreAllocated, labels, false)
					continue
				}
				assertTrackedGaugeValue(t, generator, HamiContainerVgpuAllocated, labels, 1)
				assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocated, labels, tt.want[i].cores)
				assertTrackedGaugeValue(t, generator, HamiContainerVmemoryAllocated, labels, tt.want[i].memory)
			}
		})
	}
}

func TestNvidiaContainerCoreMetrics(t *testing.T) {
	tests := []struct {
		name      string
		raw       float32
		allocated int32
		wantUsed  float64
		wantUtil  float64
	}{
		{name: "idle", raw: 0, allocated: 50, wantUsed: 0, wantUtil: 0},
		{name: "intermittent activity", raw: 70.93, allocated: 50, wantUsed: 35.47, wantUtil: 70.9},
		{name: "force policy full activity", raw: 100, allocated: 20, wantUsed: 20, wantUtil: 100},
		{name: "source activity is bounded", raw: 125, allocated: 50, wantUsed: 50, wantUtil: 100},
		{name: "single-card estimate is bounded", raw: 100, allocated: 200, wantUsed: 100, wantUtil: 100},
		{name: "negative source is bounded", raw: -5, allocated: 50, wantUsed: 0, wantUtil: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: tt.raw}}}}}
			generator := &MetricsGenerator{promQuerier: fake}

			used, hasUsed, util, err := generator.containerCoreMetrics(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "pod-uid", "GPU-1", "node-1", "", "", tt.allocated, nil)
			if err != nil {
				t.Fatalf("containerCoreMetrics() error = %v", err)
			}
			if !hasUsed || math.Abs(used-tt.wantUsed) > 0.001 || math.Abs(util-tt.wantUtil) > 0.001 {
				t.Fatalf("containerCoreMetrics() = (%v, %v, %v), want (%v, true, %v)", used, hasUsed, util, tt.wantUsed, tt.wantUtil)
			}
			if len(fake.queries) != 1 {
				t.Fatalf("NVIDIA metrics made %d queries, want 1 (no device-level fallback)", len(fake.queries))
			}
			if strings.Contains(fake.queries[0], "DCGM_FI_DEV_GPU_UTIL") {
				t.Fatalf("NVIDIA task metrics must not use card-level DCGM data: %s", fake.queries[0])
			}
		})
	}
}

func TestNvidiaContainerCoreMetricsRejectsNonFiniteValues(t *testing.T) {
	tests := []struct {
		name string
		raw  float32
	}{
		{name: "NaN", raw: float32(math.NaN())},
		{name: "positive infinity", raw: float32(math.Inf(1))},
		{name: "negative infinity", raw: float32(math.Inf(-1))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{{Data: []*testSample{{Value: tt.raw}}}}}
			generator := &MetricsGenerator{promQuerier: fake}

			_, _, _, err := generator.containerCoreMetrics(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "pod-uid", "GPU-1", "node-1", "", "", 50, nil)
			if !errors.Is(err, errNoMetricData) {
				t.Fatalf("expected errNoMetricData, got %v", err)
			}
		})
	}
}

func TestContainerCoreMetricsZeroAndNegativeAllocation(t *testing.T) {
	t.Run("nvidia zero core publishes measured activity without quota used", func(t *testing.T) {
		fake := &fakeInstantQuerier{responses: []*testInstantResponse{instantValue(73)}}
		generator := &MetricsGenerator{promQuerier: fake}

		used, hasUsed, util, err := generator.containerCoreMetrics(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "pod-uid", "GPU-Z", "node-1", "", "", 0, nil)
		if err != nil {
			t.Fatalf("containerCoreMetrics() error = %v", err)
		}
		if hasUsed || used != 0 || util != 73 {
			t.Fatalf("containerCoreMetrics() = (used=%v, hasUsed=%v, util=%v), want (0, false, 73)", used, hasUsed, util)
		}
		if len(fake.queries) != 1 {
			t.Fatalf("NVIDIA zero-core should query container activity once, got %d queries", len(fake.queries))
		}
	})

	t.Run("nvidia negative allocation rejected without querying", func(t *testing.T) {
		fake := &fakeInstantQuerier{}
		generator := &MetricsGenerator{promQuerier: fake}

		_, _, _, err := generator.containerCoreMetrics(context.Background(), biz.NvidiaGPUDevice, "research", "train", "worker", "pod-uid", "GPU-1", "node-1", "", "", -1, nil)
		if !errors.Is(err, errInvalidCoreCapacity) {
			t.Fatalf("expected errInvalidCoreCapacity, got %v", err)
		}
		if len(fake.queries) != 0 {
			t.Fatalf("invalid allocation should not query Prometheus, got %d queries", len(fake.queries))
		}
	})

	t.Run("non-nvidia zero allocation rejected without querying", func(t *testing.T) {
		for _, provider := range []string{biz.HygonHCUDevice, biz.HygonGPUDevice, biz.CambriconGPUDevice, metax.MetaxSGPUDevice} {
			fake := &fakeInstantQuerier{}
			generator := &MetricsGenerator{promQuerier: fake}

			_, _, _, err := generator.containerCoreMetrics(context.Background(), provider, "research", "train", "worker", "pod-uid", "DEV-1", "node-1", "", "", 0, nil)
			if !errors.Is(err, errInvalidCoreCapacity) {
				t.Fatalf("%s expected errInvalidCoreCapacity, got %v", provider, err)
			}
			if len(fake.queries) != 0 {
				t.Fatalf("%s invalid allocation should not query Prometheus, got %d queries", provider, len(fake.queries))
			}
		}
	})

	t.Run("GenerateContainerMetrics publishes NVIDIA zero-core activity and omits core used", func(t *testing.T) {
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
		assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocated, allocLabels, 0)
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUtil, labels, 73)
		assertGaugeTracked(t, generator, HamiContainerCoreUsed, labels, false)
	})
}

func TestContainerCoreMetricsKeepsLegacyProviderConversions(t *testing.T) {
	tests := []struct {
		name        string
		provider    string
		deviceID    string
		aliasID     string
		taskValue   float32
		cardValue   float64
		allocated   int32
		wantUsed    float64
		wantUtil    float64
		wantQueries int
		seedObs     bool
	}{
		{name: "Cambricon task metric", provider: biz.CambriconGPUDevice, deviceID: "device-1", taskValue: 50, cardValue: 50, allocated: 40, wantUsed: 20, wantUtil: 50, wantQueries: 2},
		{name: "Cambricon legacy card fallback", provider: biz.CambriconGPUDevice, deviceID: "device-1", taskValue: 50, cardValue: 100, allocated: 40, wantUsed: 40, wantUtil: 100, wantQueries: 2},
		{name: "Hygon board-serial observation", provider: biz.HygonGPUDevice, deviceID: "DCU-board-1", taskValue: 25, cardValue: 50, allocated: 50, wantUsed: 25, wantUtil: 50, wantQueries: 1, seedObs: true},
		{name: "Hygon numeric DCU legacy card fallback", provider: biz.HygonGPUDevice, deviceID: "legacy-serial", aliasID: "node-1-dcu-3", taskValue: 25, cardValue: 98, allocated: 50, wantUsed: 49, wantUtil: 98, wantQueries: 2},
		{name: "Hygon numeric DCU with DCU-prefixed serial", provider: biz.HygonGPUDevice, deviceID: "DCU-board-3", aliasID: "node-1-dcu-3", taskValue: 25, cardValue: 98, allocated: 50, wantUsed: 49, wantUtil: 98, wantQueries: 2},
		{name: "Hygon blank DCU serial skips legacy query", provider: biz.HygonGPUDevice, deviceID: "", aliasID: "node-1-dcu-3", taskValue: 25, cardValue: 98, allocated: 50, wantUsed: 25, wantUtil: 50, wantQueries: 1},
		{name: "Metax sGPU observation", provider: metax.MetaxSGPUDevice, deviceID: "device-1", taskValue: 25, cardValue: 50, allocated: 50, wantUsed: 25, wantUtil: 50, wantQueries: 1, seedObs: true},
		{name: "Metax sGPU saturated observation fallback", provider: metax.MetaxSGPUDevice, deviceID: "device-1", taskValue: 25, cardValue: 98, allocated: 50, wantUsed: 49, wantUtil: 98, wantQueries: 1, seedObs: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInstantQuerier{responses: []*testInstantResponse{
				{Data: []*testSample{{Value: tt.taskValue}}},
				{Data: []*testSample{{Value: float32(tt.cardValue)}}},
			}}
			generator := &MetricsGenerator{promQuerier: fake}
			var observations resourceview.DeviceObservations
			if tt.seedObs {
				seedTestObservation(generator, time.Now(), biz.MetaxGPUDevice, "node-1", tt.deviceID, nil, nil, &tt.cardValue)
				if tt.provider != metax.MetaxSGPUDevice {
					generator.observations = nil
					seedTestObservation(generator, time.Now(), tt.provider, "node-1", tt.deviceID, nil, nil, &tt.cardValue)
				}
				observations = generator.DeviceObservations()
			}

			used, hasUsed, util, err := generator.containerCoreMetrics(context.Background(), tt.provider, "research", "train", "worker", "pod-uid", tt.deviceID, "node-1", "", tt.aliasID, tt.allocated, observations)
			if err != nil {
				t.Fatalf("containerCoreMetrics() error = %v", err)
			}
			if !hasUsed || used != tt.wantUsed || util != tt.wantUtil {
				t.Fatalf("containerCoreMetrics() = (%v, %v, %v), want (%v, true, %v)", used, hasUsed, util, tt.wantUsed, tt.wantUtil)
			}
			if len(fake.queries) != tt.wantQueries {
				t.Fatalf("legacy provider made %d queries, want %d", len(fake.queries), tt.wantQueries)
			}
		})
	}
}

func TestMetaxNativeContainerCoreMetricsUsesCardSaturationFallback(t *testing.T) {
	t.Run("queries legacy card utilization when unobserved", func(t *testing.T) {
		generator := &MetricsGenerator{
			promQuerier: &fakeInstantQuerier{responses: []*testInstantResponse{
				{Data: []*testSample{{Metric: map[string]string{"uuid": "MX-0", "modelName": "C500", "Hostname": "metax-node"}, Value: 128}}},
				instantValue(10),
				instantValue(98),
			}},
			log: log.NewHelper(log.NewStdLogger(io.Discard)),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })
		containers := []*biz.Container{{
			Name: "worker", PodName: "metax-pod", PodUID: "pod-uid", Namespace: "research",
			ContainerDevices: biz.ContainerDevices{{UUID: "MX-0", Type: metax.MetaxGPUDevice, Usedmem: 1024, Usedcores: 50}},
		}}
		if err := generator.generateMetricsForMetaxGPU(context.Background(), containers, nil); err != nil {
			t.Fatalf("generateMetricsForMetaxGPU() error = %v", err)
		}
		labels := []string{"metax-node", metax.MetaxGPUDevice, "C500", "MX-0", "metax-pod", "worker", "research"}
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUsed, labels, 49)
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUtil, labels, 98)
	})

	t.Run("prefers existing observation without re-querying mx_gpu_usage", func(t *testing.T) {
		querier := &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
			q := req.GetQuery()
			switch {
			case strings.HasPrefix(q, "mx_memory_used"):
				return &testInstantResponse{Data: []*testSample{{Metric: map[string]string{"uuid": "MX-0", "modelName": "C500", "Hostname": "metax-node"}, Value: 128}}}, nil
			case strings.Contains(q, `exported_pod="metax-pod"`):
				return instantValue(20), nil
			default:
				t.Fatalf("unexpected query when observation already exists: %s", q)
				return nil, nil
			}
		}}
		generator := &MetricsGenerator{
			promQuerier: querier,
			log:         log.NewHelper(log.NewStdLogger(io.Discard)),
		}
		t.Cleanup(func() { deleteTrackedTestCells(generator) })
		cardUtil := float64(98)
		seedTestObservation(generator, time.Now(), biz.MetaxGPUDevice, "metax-node", "MX-0", nil, nil, &cardUtil)
		oldID := resourceview.DeviceIdentity{Provider: biz.MetaxGPUDevice, Node: "metax-node", DeviceID: "MX-0"}
		newID := oldID
		newID.NodeUID = "metax-node-uid"
		generator.observations[newID] = generator.observations[oldID]
		delete(generator.observations, oldID)
		containers := []*biz.Container{{
			Name: "worker", PodName: "metax-pod", PodUID: "pod-uid", NodeUID: "metax-node-uid", Namespace: "research",
			ContainerDevices: biz.ContainerDevices{{UUID: "MX-0", Type: metax.MetaxGPUDevice, Usedmem: 1024, Usedcores: 50}},
		}}
		if err := generator.generateMetricsForMetaxGPU(context.Background(), containers, generator.DeviceObservations()); err != nil {
			t.Fatalf("generateMetricsForMetaxGPU() error = %v", err)
		}
		labels := []string{"metax-node", metax.MetaxGPUDevice, "C500", "MX-0", "metax-pod", "worker", "research"}
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUsed, labels, 49)
		assertTrackedGaugeValue(t, generator, HamiContainerCoreUtil, labels, 98)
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
	if _, err := g.taskCoreUsed(ctx, metax.MetaxSGPUDevice, "ns", "pod", "worker", "pod-uid", "GPU-B", "node"); !errors.Is(err, errNoMetricData) {
		t.Errorf("core usage: got %v, want unavailable", err)
	}
	if _, err := g.taskMemoryUsed(ctx, metax.MetaxSGPUDevice, "ns", "pod", "worker", "pod-uid", "GPU-B", "node"); !errors.Is(err, errNoMetricData) {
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
	mluDev := &biz.DeviceInfo{
		Id:       "MLU-0",
		AliasId:  "MLU-0",
		NodeName: "node-1",
		NodeUid:  "node-uid-1",
		Provider: biz.CambriconGPUDevice,
		Type:     "MLU370",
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
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{mluDev, hcuDev}}, log.NewStdLogger(io.Discard)),
		promQuerier: &fakeInstantQuerier{query: func(_ context.Context, req *testQueryRequest) (*testInstantResponse, error) {
			q := req.GetQuery()
			switch {
			case strings.Contains(q, "mlu_memory_used"):
				return instantValue(4096 * bytesPerMiB), nil
			case strings.Contains(q, "mlu_memory_total"):
				return instantValue(24576 * bytesPerMiB), nil
			case strings.Contains(q, "mlu_utilization"):
				return instantValue(37), nil
			case strings.Contains(q, "mlu_temperature"):
				return instantValue(49), nil
			case strings.Contains(q, "mlu_power_usage"):
				return instantValue(95), nil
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
	mluLabels := []string{"node-1", biz.CambriconGPUDevice, "MLU370", "MLU-0", "", ""}
	assertTrackedGaugeValue(t, gen, HamiMemoryUsed, mluLabels, 4096)
	assertTrackedGaugeValue(t, gen, HamiMemorySize, mluLabels, 24576)
	assertTrackedGaugeValue(t, gen, HamiCoreUtil, mluLabels, 37)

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

	mluObs, ok := gen.DeviceObservations()[resourceview.DeviceIdentity{
		Provider: biz.CambriconGPUDevice,
		Node:     "node-1",
		NodeUID:  "node-uid-1",
		DeviceID: "MLU-0",
	}]
	if !ok {
		t.Fatal("missing MLU supplemental physical observations")
	}
	if v, ok := mluObs.UtilizationRatio.KnownValue(); !ok || v != 0.37 {
		t.Fatalf("MLU UtilizationRatio = (%v, %v), want (0.37, true)", v, ok)
	}
	if mluObs.MemoryUsedBytes.Value == nil || mluObs.MemoryUsedBytes.Value.Value() != 4096*bytesPerMiB {
		t.Fatalf("MLU MemoryUsedBytes = %+v, want 4GiB", mluObs.MemoryUsedBytes.Value)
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
