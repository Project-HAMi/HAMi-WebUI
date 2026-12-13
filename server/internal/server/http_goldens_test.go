package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/resourceview"
	"vgpu/internal/service"
	"vgpu/internal/telemetry"
)

type goldenSnapshotSource struct{ snapshot resourceview.Snapshot }

func (s goldenSnapshotSource) Snapshot(context.Context) (resourceview.Snapshot, error) {
	return s.snapshot, nil
}

type goldenObservations struct {
	values resourceview.DeviceObservations
}

func (o goldenObservations) DeviceObservations() resourceview.DeviceObservations {
	return o.values
}

type goldenNodeRepo struct {
	nodes   []*biz.Node
	devices []*biz.DeviceInfo
}

func (r *goldenNodeRepo) ListAll(context.Context) ([]*biz.Node, error) { return r.nodes, nil }
func (r *goldenNodeRepo) GetNode(context.Context, string) (*biz.Node, error) {
	if len(r.nodes) == 0 {
		return nil, os.ErrNotExist
	}
	return r.nodes[0], nil
}
func (r *goldenNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	return r.devices, nil
}
func (r *goldenNodeRepo) FindDeviceByAliasId(aliasID string) (*biz.DeviceInfo, error) {
	for _, d := range r.devices {
		if d.AliasId == aliasID {
			return d, nil
		}
	}
	return nil, os.ErrNotExist
}

type goldenPodRepo struct{ containers []*biz.Container }

func (r *goldenPodRepo) NodeHolders(_ context.Context, node, uid string) (biz.NodeHolders, error) {
	var matched []*biz.Container
	reservations := make(map[string]biz.DeviceReservation)
	for _, c := range r.containers {
		if c.NodeName == node && c.NodeUID == uid {
			matched = append(matched, c)
			for _, cd := range c.ContainerDevices {
				if cd.UUID == "" {
					continue
				}
				entry := reservations[cd.UUID]
				entry.Slots++
				entry.Cores += cd.Usedcores
				entry.MemoryMiB += cd.Usedmem
				if cd.CoreAllocationUnknown {
					entry.CoreUnknown = true
					entry.CoreUnknownCount++
				}
				reservations[cd.UUID] = entry
			}
		}
	}
	return biz.NodeHolders{Reservations: reservations, Containers: matched}, nil
}
func (r *goldenPodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return r.containers, nil
}
func (r *goldenPodRepo) FindOne(_ context.Context, podUID, name string) (*biz.Container, error) {
	for _, c := range r.containers {
		if c.PodUID == podUID && c.Name == name {
			return c, nil
		}
	}
	return nil, os.ErrNotExist
}

type goldenSchedulingRepo struct {
	at time.Time
}

func (goldenSchedulingRepo) ListSchedulingPods(context.Context) ([]*biz.SchedulingPod, error) {
	return nil, nil
}
func (r goldenSchedulingRepo) GetSchedulingPod(_ context.Context, namespace, name, uid string) (*biz.SchedulingDetail, error) {
	if namespace == "default" && name == "train-job-0" && uid == "pod-uid-1" {
		return &biz.SchedulingDetail{
			Pod: &biz.SchedulingPod{
				Name:                "train-job-0",
				Namespace:           "default",
				UID:                 "pod-uid-1",
				CreatedAt:           r.at,
				SchedulerName:       "hami-scheduler",
				NodeName:            "node-1",
				Stage:               "bound",
				ReasonCodes:         []string{"scheduled"},
				ReasonSource:        "hami",
				Preallocated:        true,
				AllocatedContainers: []string{"trainer"},
				Condition: &biz.SchedulingCondition{
					Status:       "True",
					Reason:       "Scheduled",
					TransitionAt: r.at,
				},
				Requests: []biz.SchedulingContainerRequest{{
					Container:     "trainer",
					ContainerKind: "regular",
					Resources: []biz.SchedulingResource{{
						Name:   "nvidia.com/gpu",
						Value:  "1",
						Unit:   "count",
						Kind:   "count",
						Vendor: "NVIDIA",
					}},
				}},
			},
			Events: biz.SchedulingEvents{
				Status:    "available",
				FetchedAt: r.at,
				Items: []biz.SchedulingEvent{{
					UID:            "event-1",
					Reason:         "Scheduled",
					Type:           "Normal",
					Message:        "Successfully assigned default/train-job-0 to node-1",
					Source:         "hami-scheduler",
					LastObservedAt: r.at,
					Count:          1,
				}},
			},
		}, nil
	}
	return nil, errors.NotFound("POD_NOT_FOUND", "The selected Pod is no longer available")
}

type goldenClusterRepo struct{}

func (goldenClusterRepo) ServerVersion(context.Context) (string, error) { return "v1.31.0", nil }
func (goldenClusterRepo) Components(context.Context) (biz.ClusterComponents, error) {
	return biz.ClusterComponents{
		HAMi: []*biz.HAMiComponent{{
			Name:      biz.HAMiScheduler,
			Namespace: "kube-system",
			Pods:      1,
			Ready:     1,
			Nodes:     1,
			Members: []biz.HAMiPod{{
				UID:       "sched-uid-1",
				Name:      "hami-scheduler-0",
				Namespace: "kube-system",
				IPs:       []string{"10.0.0.2"},
			}},
		}},
	}, nil
}

func newGoldenQuantity(dec string, unit, source string) resourceview.Quantity {
	q := resource.MustParse(dec)
	return resourceview.Quantity{
		Value: &q,
		Unit:  unit,
		State: &obsv1.FieldState{
			State:      resourceview.Known,
			Source:     source,
			Scope:      "device",
			ObservedAt: timestamppb.New(time.Unix(1700000000, 0).UTC()),
		},
	}
}

type goldenRangeQuerier struct {
	at          time.Time
	circuitOpen bool
}

func (q goldenRangeQuerier) Range(_ context.Context, expr prom.Expr, _ promv1.Range) (prom.Result, error) {
	if q.circuitOpen {
		return prom.Result{}, prom.ErrCircuitOpen
	}
	end := q.at.Truncate(time.Minute)
	rendered, _ := expr.Render(prom.Scope{})
	if strings.Contains(rendered, `"hami_ratio_part"`) {
		return prom.Result{Value: model.Matrix{
			&model.SampleStream{
				Metric: model.Metric{"hami_ratio_part": "num"},
				Values: []model.SamplePair{
					{Timestamp: model.Time(end.Add(-time.Minute).UnixMilli()), Value: 42.5},
					{Timestamp: model.Time(end.UnixMilli()), Value: 50},
				},
			},
			&model.SampleStream{
				Metric: model.Metric{"hami_ratio_part": "den"},
				Values: []model.SamplePair{
					{Timestamp: model.Time(end.Add(-time.Minute).UnixMilli()), Value: 100},
					{Timestamp: model.Time(end.UnixMilli()), Value: 100},
				},
			},
		}}, nil
	}
	return prom.Result{Value: model.Matrix{
		&model.SampleStream{
			Values: []model.SamplePair{
				{Timestamp: model.Time(end.Add(-time.Minute).UnixMilli()), Value: 42.5},
				{Timestamp: model.Time(end.UnixMilli()), Value: 50},
			},
		},
	}}, nil
}

func newGoldenHTTPHandler(empty bool) (nethttp.Handler, func()) {
	logger := log.NewStdLogger(io.Discard)
	at := time.Unix(1700000000, 0).UTC()

	var snap resourceview.Snapshot
	var obs resourceview.ObservationReader
	nodeRepo := &goldenNodeRepo{}
	podRepo := &goldenPodRepo{}

	if empty {
		knownSrc := []*obsv1.SourceState{{Source: "shared_node_informer", State: resourceview.Known}}
		snap = resourceview.Snapshot{
			At:             at,
			Nodes:          []resourceview.Node{},
			Devices:        []resourceview.Device{},
			NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 0, Total: proto.Int32(0), Complete: true, Sources: knownSrc},
			DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 0, Total: proto.Int32(0), Complete: true, Sources: knownSrc},
		}
	} else {
		ready, schedulable, healthy, configured := true, true, true, true
		knownNodeField := &obsv1.FieldState{State: resourceview.Known, Source: "node_spec", Scope: "node"}
		knownDevField := &obsv1.FieldState{State: resourceview.Known, Source: "node_registration", Scope: "device"}
		knownSrc := []*obsv1.SourceState{{Source: "shared_node_informer", State: resourceview.Known}}
		uuid := "GPU-1"
		devID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-1", NodeUID: types.UID("node-uid-1"), DeviceID: "GPU-1"}
		snap = resourceview.Snapshot{
			At: at,
			Nodes: []resourceview.Node{{
				UID:         types.UID("node-uid-1"),
				Name:        "node-1",
				Ready:       &ready,
				Schedulable: &schedulable,
				States: map[string]*obsv1.FieldState{
					"ready":       knownNodeField,
					"schedulable": knownNodeField,
				},
				Sources:        knownSrc,
				DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
			}},
			Devices: []resourceview.Device{{
				Identity:   devID,
				Kind:       "physical",
				UUID:       &uuid,
				Vendor:     "nvidia",
				Model:      "NVIDIA A100",
				Healthy:    &healthy,
				Configured: &configured,
				States: map[string]*obsv1.FieldState{
					"kind":   knownDevField,
					"model":  knownDevField,
					"health": knownDevField,
					"uuid":   knownDevField,
				},
				Sources:             knownSrc,
				Coverage:            &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
				MemoryCapacityBytes: newGoldenQuantity("85899345920", "bytes", "node_registration"),
			}},
			NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
			DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
		}
		obs = goldenObservations{values: resourceview.DeviceObservations{
			devID: {
				UtilizationRatio:    newGoldenQuantity("0.42", "ratio", "prometheus"),
				MemoryUsedBytes:     newGoldenQuantity("21474836480", "bytes", "prometheus"),
				MemoryPhysicalBytes: newGoldenQuantity("85899345920", "bytes", "prometheus"),
				TemperatureCelsius:  newGoldenQuantity("48", "celsius", "exporter"),
				PowerWatts:          newGoldenQuantity("120", "watts", "exporter"),
			},
		}}

		dev := &biz.DeviceInfo{
			Id:       "GPU-1",
			AliasId:  "GPU-1",
			Count:    4,
			Devmem:   81920,
			Devcore:  100,
			Type:     "NVIDIA A100",
			Mode:     "hami-core",
			Health:   true,
			NodeName: "node-1",
			NodeUid:  "node-uid-1",
			Provider: biz.NvidiaGPUDevice,
		}
		nodeRepo.nodes = []*biz.Node{{Name: "node-1", Uid: "node-uid-1", IsReady: true, IsSchedulable: true, Devices: []*biz.DeviceInfo{dev}}}
		nodeRepo.devices = []*biz.DeviceInfo{dev}
		cpuLimit := 4.0
		memoryLimit := int64(8589934592)
		podRepo.containers = []*biz.Container{{
			Name:             "trainer",
			PodUID:           "pod-uid-1",
			PodName:          "train-job-0",
			Namespace:        "default",
			NodeName:         "node-1",
			NodeUID:          "node-uid-1",
			Status:           biz.ContainerStatusSuccess,
			CreateTime:       at,
			CPULimitCores:    &cpuLimit,
			MemoryLimitBytes: &memoryLimit,
			ContainerDevices: biz.ContainerDevices{{
				UUID:      "GPU-1",
				Type:      "NVIDIA A100",
				Vendor:    biz.NvidiaGPUDevice,
				Usedmem:   20480,
				Usedcores: 50,
				Shape:     biz.SplitShapeSoft,
			}},
		}}
	}

	nodeUC := biz.NewNodeUsecase(nodeRepo, logger)
	podUC := biz.NewPodUseCase(podRepo, logger)
	schedUC := biz.NewSchedulingUsecase(goldenSchedulingRepo{at: at})
	snapSource := resourceview.WithObservations(goldenSnapshotSource{snapshot: snap}, obs)
	nodeSvc := service.NewNodeService(nodeUC, podUC, snapSource)
	ctrSvc := service.NewContainerService(nodeUC, podUC)
	schedSvc := service.NewSchedulingService(schedUC)
	deviceConfigSvc := service.NewDeviceConfigService(devicecatalog.Static{
		Current: &devicecatalog.Snapshot{
			State:           devicecatalog.StateLoaded,
			Ref:             devicecatalog.Ref{Namespace: "kube-system", Name: "hami-device-config", Key: "device-config.yaml"},
			ResourceVersion: "1",
			ObservedAt:      at,
			Ascend: map[string]devicecatalog.AscendModel{
				"Ascend910": {
					CommonWord:         "Ascend910",
					ChipName:           "910",
					ResourceName:       "huawei.com/Ascend910",
					ResourceMemoryName: "huawei.com/Ascend910-memory",
					ResourceCoreName:   "huawei.com/Ascend910-core",
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
					AICore:             32,
					AICPU:              8,
					Templates: []devicecatalog.AscendTemplate{{
						Name:   "vir08",
						Memory: 8192,
						AICore: 8,
						AICPU:  2,
					}},
				},
			},
		},
	})

	promServer := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/targets":
			_, _ = io.WriteString(w, `{"status":"success","data":{"activeTargets":[]}}`)
		case "/api/v1/status/buildinfo":
			_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.55.0","revision":"rev-prom","branch":"HEAD","goVersion":"go1.23.0"}}`)
		case "/api/v1/query":
			if err := r.ParseForm(); err != nil {
				nethttp.Error(w, "bad query", nethttp.StatusBadRequest)
				return
			}
			switch r.Form.Get("query") {
			case "hami_build_info":
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"version":"v2.10.0","revision":"rev-1","build_date":"2026-11-01","job":"hami-scheduler","instance":"10.0.0.2:31993","pod":"hami-scheduler-0"},"value":[1,"1"]}]}}`)
			case "max(hami_webui_metrics_refresh_last_success_timestamp_seconds)":
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1700000000"]}]}}`)
			default:
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			}
		default:
			nethttp.Error(w, "not found", nethttp.StatusNotFound)
		}
	}))
	promClient, err := prom.NewClient(promServer.URL, time.Second, prom.HTTPConfig{}, logger)
	if err != nil {
		promServer.Close()
		panic(err)
	}
	aboutSvc := service.NewAboutService(promClient, snapSource, goldenClusterRepo{}, logger)

	telemetrySvc := service.NewTelemetryServiceWithReader(
		telemetry.NewHistoricalObservationReaderWithQuerier(goldenRangeQuerier{at: at, circuitOpen: empty}),
	)

	handler := NewAPIHandler(
		&conf.Bootstrap{Server: &conf.Server{Http: &conf.Server_HTTP{}}},
		nodeSvc,
		service.NewCardService(nodeUC, podUC, snapSource),
		ctrSvc,
		schedSvc,
		service.NewWorkloadService(ctrSvc, schedUC, nil, nil),
		deviceConfigSvc,
		service.NewOverviewService(snapSource),
		telemetrySvc,
		aboutSvc,
	)
	return handler, promServer.Close
}

type workloadGoldenPodRepo struct {
	goldenPodRepo
	owners map[string]biz.PodOwnerMeta
}

func (r *workloadGoldenPodRepo) ListPodOwnerMeta(context.Context) (map[string]biz.PodOwnerMeta, error) {
	return r.owners, nil
}
func (r *workloadGoldenPodRepo) GetPodOwnerMeta(_ context.Context, podUID string) (biz.PodOwnerMeta, bool, error) {
	meta, ok := r.owners[podUID]
	return meta, ok, nil
}

type workloadGoldenSchedulingRepo struct {
	pods []*biz.SchedulingPod
}

func (r workloadGoldenSchedulingRepo) ListSchedulingPods(context.Context) ([]*biz.SchedulingPod, error) {
	return r.pods, nil
}

func (workloadGoldenSchedulingRepo) GetSchedulingPod(context.Context, string, string, string) (*biz.SchedulingDetail, error) {
	return nil, errors.NotFound("POD_NOT_FOUND", "The selected Pod is no longer available")
}

type workloadGoldenOwnerResolver struct {
	parents   map[string]service.OwnerResolution
	redirects map[string]biz.WorkloadOwnerRef
}

func (r *workloadGoldenOwnerResolver) Supports(ref biz.WorkloadOwnerRef) bool {
	switch ref.Kind {
	case "ReplicaSet", "Deployment", "StatefulSet", "Job":
		return true
	}
	return false
}

func (r *workloadGoldenOwnerResolver) ResolveParent(_ context.Context, _ string, ref biz.WorkloadOwnerRef) service.OwnerResolution {
	if res, ok := r.parents[ref.UID]; ok {
		return res
	}
	return service.OwnerResolution{}
}

func (r *workloadGoldenOwnerResolver) LookupRedirect(uid string) (biz.WorkloadOwnerRef, bool) {
	ref, ok := r.redirects[uid]
	return ref, ok
}

func newWorkloadGoldenHTTPHandler() nethttp.Handler {
	logger := log.NewStdLogger(io.Discard)
	at := time.Unix(1700000000, 0).UTC()
	deployCreated := at.Add(-time.Hour)
	jobCreated := at.Add(-10 * time.Minute)
	podCreated := at.Add(-5 * time.Minute)

	ready, schedulable, healthy, configured := true, true, true, true
	knownNodeField := &obsv1.FieldState{State: resourceview.Known, Source: "node_spec", Scope: "node"}
	knownDevField := &obsv1.FieldState{State: resourceview.Known, Source: "node_registration", Scope: "device"}
	knownSrc := []*obsv1.SourceState{{Source: "shared_node_informer", State: resourceview.Known}}
	uuid := "GPU-1"
	devID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-1", NodeUID: types.UID("node-uid-1"), DeviceID: "GPU-1"}
	snap := resourceview.Snapshot{
		At: at,
		Nodes: []resourceview.Node{{
			UID:            types.UID("node-uid-1"),
			Name:           "node-1",
			Ready:          &ready,
			Schedulable:    &schedulable,
			States:         map[string]*obsv1.FieldState{"ready": knownNodeField, "schedulable": knownNodeField},
			Sources:        knownSrc,
			DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
		}},
		Devices: []resourceview.Device{{
			Identity:   devID,
			Kind:       "physical",
			UUID:       &uuid,
			Vendor:     "nvidia",
			Model:      "NVIDIA A100",
			Healthy:    &healthy,
			Configured: &configured,
			States: map[string]*obsv1.FieldState{
				"kind":   knownDevField,
				"model":  knownDevField,
				"health": knownDevField,
				"uuid":   knownDevField,
			},
			Sources:              knownSrc,
			Coverage:             &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
			MemoryCapacityBytes:  newGoldenQuantity("85899345920", "bytes", "node_registration"),
			ComputeCapacityShare: newGoldenQuantity("1", "share", "node_registration"),
		}},
		NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: knownSrc},
	}

	dev := &biz.DeviceInfo{
		Id:       "GPU-1",
		AliasId:  "GPU-1",
		Count:    4,
		Devmem:   81920,
		Devcore:  100,
		Type:     "NVIDIA A100",
		Mode:     "hami-core",
		Health:   true,
		NodeName: "node-1",
		NodeUid:  "node-uid-1",
		Provider: biz.NvidiaGPUDevice,
	}
	nodeRepo := &goldenNodeRepo{
		nodes:   []*biz.Node{{Name: "node-1", Uid: "node-uid-1", IsReady: true, IsSchedulable: true, Devices: []*biz.DeviceInfo{dev}}},
		devices: []*biz.DeviceInfo{dev},
	}

	deployOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "vllm", UID: "deploy-golden-vllm"}
	rsOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-7f8d9c4b6", UID: "rs-golden-vllm"}
	jobOwner := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "eval-pending", UID: "job-golden-eval"}
	gpuReq := &biz.SchedulingContainerRequest{
		Container:     "eval",
		ContainerKind: "regular",
		Resources: []biz.SchedulingResource{{
			Name: "nvidia.com/gpu", Value: "1", Unit: "count", Kind: "count", Vendor: "NVIDIA",
		}},
	}

	podRepo := &workloadGoldenPodRepo{
		goldenPodRepo: goldenPodRepo{
			containers: []*biz.Container{
				{
					Name:       "vllm",
					PodUID:     "wl-pod-uid-1",
					PodName:    "vllm-7f8d9c4b6-abcde",
					Namespace:  "default",
					NodeName:   "node-1",
					NodeUID:    "node-uid-1",
					Status:     biz.ContainerStatusSuccess,
					CreateTime: podCreated,
					ContainerDevices: biz.ContainerDevices{{
						UUID:      "GPU-1",
						Type:      "NVIDIA A100",
						Vendor:    biz.NvidiaGPUDevice,
						Usedmem:   20480,
						Usedcores: 50,
						Shape:     biz.SplitShapeSoft,
					}},
				},
				{
					Name:       "canary",
					PodUID:     "wl-pod-uid-3",
					PodName:    "canary-0",
					Namespace:  "serving",
					NodeName:   "node-1",
					NodeUID:    "node-uid-1",
					Status:     biz.ContainerStatusSuccess,
					CreateTime: podCreated,
					ContainerDevices: biz.ContainerDevices{{
						UUID:      "GPU-1",
						Type:      "NVIDIA A100",
						Vendor:    biz.NvidiaGPUDevice,
						Usedmem:   10240,
						Usedcores: 25,
						Shape:     biz.SplitShapeSoft,
					}},
				},
			},
		},
		owners: map[string]biz.PodOwnerMeta{
			"wl-pod-uid-1": {
				PodUID:           "wl-pod-uid-1",
				Namespace:        "default",
				Name:             "vllm-7f8d9c4b6-abcde",
				NodeName:         "node-1",
				ConfirmedNodeUID: "node-uid-1",
				Phase:            "Running",
				HasReady:         true,
				PodReady:         true,
				PodReadyStatus:   "True",
				HAMiAssigned:     true,
				CreatedAt:        podCreated,
				Owner:            rsOwner,
				Containers: []biz.PodContainerSummary{{
					Name:         "vllm",
					Kind:         "regular",
					Image:        "registry.example.com/vllm:v0.7.0",
					Status:       biz.ContainerStatusSuccess,
					RequestedGPU: true,
				}},
			},
			"wl-pod-uid-2": {
				PodUID:       "wl-pod-uid-2",
				Namespace:    "batch",
				Name:         "eval-pending-0",
				Phase:        "Pending",
				HAMiAssigned: true,
				CreatedAt:    at,
				Owner:        jobOwner,
				Containers: []biz.PodContainerSummary{{
					Name:         "eval",
					Kind:         "regular",
					Image:        "registry.example.com/eval:v1.0.0",
					Status:       biz.ContainerStatusWaiting,
					RequestedGPU: true,
					Request:      gpuReq,
				}},
			},
			"wl-pod-uid-3": {
				PodUID:           "wl-pod-uid-3",
				Namespace:        "serving",
				Name:             "canary-0",
				NodeName:         "node-1",
				ConfirmedNodeUID: "node-uid-1",
				Phase:            "Running",
				HasReady:         true,
				PodReady:         true,
				PodReadyStatus:   "True",
				HAMiAssigned:     true,
				CreatedAt:        podCreated,
				Containers: []biz.PodContainerSummary{{
					Name:         "canary",
					Kind:         "regular",
					Image:        "registry.example.com/canary:v1.0.0",
					Status:       biz.ContainerStatusSuccess,
					RequestedGPU: true,
				}},
			},
		},
	}

	schedRepo := workloadGoldenSchedulingRepo{
		pods: []*biz.SchedulingPod{{
			UID:           "wl-pod-uid-2",
			Name:          "eval-pending-0",
			Namespace:     "batch",
			CreatedAt:     at,
			SchedulerName: "hami-scheduler",
			Stage:         "waiting",
			ReasonCodes:   []string{"CardInsufficientMemory"},
			ReasonSource:  "hami",
			Requests:      []biz.SchedulingContainerRequest{*gpuReq},
		}},
	}

	resolver := &workloadGoldenOwnerResolver{
		parents: map[string]service.OwnerResolution{
			"rs-golden-vllm":     {Parent: deployOwner, Revision: "1"},
			"deploy-golden-vllm": {CreatedAt: deployCreated},
			"job-golden-eval":    {CreatedAt: jobCreated},
		},
		redirects: map[string]biz.WorkloadOwnerRef{
			"rs-golden-vllm-old": *deployOwner,
		},
	}

	nodeUC := biz.NewNodeUsecase(nodeRepo, logger)
	podUC := biz.NewPodUseCase(podRepo, logger)
	schedUC := biz.NewSchedulingUsecase(schedRepo)
	snapSource := resourceview.WithObservations(goldenSnapshotSource{snapshot: snap}, nil)
	ctrSvc := service.NewContainerService(nodeUC, podUC)
	schedSvc := service.NewSchedulingService(schedUC)
	workloadSvc := service.NewWorkloadService(ctrSvc, schedUC, resolver, snapSource)

	return NewAPIHandler(
		&conf.Bootstrap{Server: &conf.Server{Http: &conf.Server_HTTP{}}},
		service.NewNodeService(nodeUC, podUC, snapSource),
		service.NewCardService(nodeUC, podUC, snapSource),
		ctrSvc,
		schedSvc,
		workloadSvc,
		service.NewDeviceConfigService(devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateLoaded}}),
		service.NewOverviewService(snapSource),
		service.NewTelemetryServiceWithReader(telemetry.NewHistoricalObservationReaderWithQuerier(goldenRangeQuerier{at: at})),
		service.NewAboutService(nil, snapSource, goldenClusterRepo{}, logger),
	)
}

func TestHTTPJSONGoldens(t *testing.T) {
	goldensDir := filepath.Join("..", "..", "..", "test", "contracts", "http-goldens")
	update := os.Getenv("UPDATE_HTTP_GOLDENS") == "1"

	cases := []struct {
		name       string
		empty      bool
		workload   bool
		method     string
		target     string
		body       string
		wantStatus int
	}{
		{name: "overview-inventory.json", empty: false, method: "GET", target: "/api/v1/overview/inventory", wantStatus: 200},
		{name: "overview-inventory-empty.json", empty: true, method: "GET", target: "/api/v1/overview/inventory", wantStatus: 200},
		{name: "telemetry-trends-cluster.json", empty: false, method: "GET", target: "/api/v1/telemetry/trends?scope=cluster&start=2023-11-14T22:11:00Z&end=2023-11-14T22:13:00Z&step=60s", wantStatus: 200},
		{name: "telemetry-trends-circuit-open.json", empty: true, method: "GET", target: "/api/v1/telemetry/trends?scope=cluster&start=2023-11-14T22:11:00Z&end=2023-11-14T22:13:00Z&step=60s", wantStatus: 200},
		{name: "telemetry-trends-invalid.json", empty: false, method: "GET", target: "/api/v1/telemetry/trends?scope=invalid", wantStatus: 400},
		{name: "api-v1-nodes.json", empty: false, method: "GET", target: "/api/v1/nodes", wantStatus: 200},
		{name: "api-v1-node-detail.json", empty: false, method: "GET", target: "/api/v1/nodes/node-uid-1", wantStatus: 200},
		{name: "api-v1-node-not-found.json", empty: false, method: "GET", target: "/api/v1/nodes/node-missing", wantStatus: 404},
		{name: "api-v1-node-containers.json", empty: false, method: "GET", target: "/api/v1/nodes/node-uid-1/containers?node_name=node-1", wantStatus: 200},
		{name: "api-v1-devices.json", empty: false, method: "GET", target: "/api/v1/devices", wantStatus: 200},
		{name: "api-v1-device-detail.json", empty: false, method: "GET", target: "/api/v1/device?id=GPU-1&node_uid=node-uid-1", wantStatus: 200},
		{name: "api-v1-device-not-found.json", empty: false, method: "GET", target: "/api/v1/device?id=GPU-MISSING", wantStatus: 404},
		{name: "api-v1-containers.json", empty: false, method: "GET", target: "/api/v1/containers?page=1&page_size=20", wantStatus: 200},
		{name: "api-v1-containers-empty.json", empty: true, method: "GET", target: "/api/v1/containers?page=1&page_size=100&device_id=GPU-1", wantStatus: 200},
		{name: "api-v1-containers-rankings.json", empty: false, method: "GET", target: "/api/v1/containers/rankings", wantStatus: 200},
		{name: "api-v1-container-detail.json", empty: false, method: "GET", target: "/api/v1/containers/pod-uid-1/trainer", wantStatus: 200},
		{name: "api-v1-container-not-found.json", empty: false, method: "GET", target: "/api/v1/containers/pod-uid-1/missing", wantStatus: 404},
		{name: "api-v1-scheduling-pod.json", empty: false, method: "GET", target: "/api/v1/scheduling/pods/default/train-job-0?uid=pod-uid-1", wantStatus: 200},
		{name: "api-v1-device-config.json", empty: false, method: "GET", target: "/api/v1/device-config", wantStatus: 200},
		{name: "api-v1-about.json", empty: false, method: "GET", target: "/api/v1/about", wantStatus: 200},
		{name: "api-v1-workloads.json", workload: true, method: "GET", target: "/api/v1/workloads?page=1&pageSize=10", wantStatus: 200},
		{name: "api-v1-workload-detail.json", workload: true, method: "GET", target: "/api/v1/workloads/deploy-golden-vllm", wantStatus: 200},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var handler nethttp.Handler
			if tc.workload {
				handler = newWorkloadGoldenHTTPHandler()
			} else {
				var cleanup func()
				handler, cleanup = newGoldenHTTPHandler(tc.empty)
				defer cleanup()
			}
			var reqBody io.Reader
			if tc.body != "" {
				reqBody = bytes.NewBufferString(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.target, reqBody)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s status=%d want=%d body=%s", tc.method, tc.target, rec.Code, tc.wantStatus, rec.Body.String())
			}

			rawBody := rec.Body.Bytes()
			var gotObj any
			if err := json.Unmarshal(rawBody, &gotObj); err != nil {
				t.Fatalf("invalid JSON response %s: %v\nraw=%s", tc.name, err, rec.Body.String())
			}
			if tc.name == "api-v1-about.json" {
				aboutObj, ok := gotObj.(map[string]any)
				if !ok {
					t.Fatalf("unexpected about payload %T", gotObj)
				}
				checkedAt, _ := aboutObj["checkedAt"].(string)
				if _, err := time.Parse(time.RFC3339, checkedAt); err != nil {
					t.Fatalf("invalid checkedAt %q: %v", checkedAt, err)
				}
				aboutObj["checkedAt"] = "2023-11-14T22:13:20Z"
				normalized, err := json.Marshal(aboutObj)
				if err != nil {
					t.Fatal(err)
				}
				rawBody = normalized
			}

			var formatted bytes.Buffer
			if err := json.Indent(&formatted, rawBody, "", "  "); err != nil {
				t.Fatalf("invalid JSON response %s: %v\nraw=%s", tc.name, err, rec.Body.String())
			}
			formatted.WriteByte('\n')

			goldenPath := filepath.Join(goldensDir, tc.name)
			if update {
				if err := os.MkdirAll(goldensDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(goldenPath, formatted.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}

			want, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden %s: %v (run with UPDATE_HTTP_GOLDENS=1 to generate)", goldenPath, err)
			}
			var wantObj any
			if err := json.Unmarshal(want, &wantObj); err != nil {
				t.Fatal(err)
			}
			gotCanonical, _ := json.Marshal(gotObj)
			wantCanonical, _ := json.Marshal(wantObj)
			if !bytes.Equal(gotCanonical, wantCanonical) {
				t.Fatalf("HTTP JSON golden drift for %s:\ngot:  %s\nwant: %s", tc.name, string(rawBody), string(want))
			}
		})
	}
}

func TestHTTPDeviceRouteAcceptsEncodedSlash(t *testing.T) {
	handler, cleanup := newGoldenHTTPHandler(false)
	defer cleanup()

	req := httptest.NewRequest(nethttp.MethodGet, "/api/v1/device?id=GPU%2Fwith+space", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != nethttp.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	var errBody struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Reason != "RESOURCE_GPU_NOT_FOUND" {
		t.Fatalf("reason = %q, want RESOURCE_GPU_NOT_FOUND (route must dispatch encoded slash id cleanly)", errBody.Reason)
	}
}

func TestAPIHandlerRejectsLegacyAndPrivateRoutes(t *testing.T) {
	handler, cleanup := newGoldenHTTPHandler(false)
	defer cleanup()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{nethttp.MethodPost, "/v1/nodes"},
		{nethttp.MethodGet, "/v1/gpu?uid=GPU-1"},
		{nethttp.MethodPost, "/v1/workloads"},
		{nethttp.MethodPost, "/v1/monitor/query/range-vector"},
		{nethttp.MethodGet, "/v1/about"},
		{nethttp.MethodGet, "/q/openapi.yaml"},
		{nethttp.MethodGet, "/metrics"},
		{nethttp.MethodGet, "/readyz"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != nethttp.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestWorkloadGoldenRedirectUID(t *testing.T) {
	handler := newWorkloadGoldenHTTPHandler()
	for _, legacyUID := range []string{"rs-golden-vllm", "rs-golden-vllm-old"} {
		req := httptest.NewRequest(nethttp.MethodGet, "/api/v1/workloads/"+legacyUID, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != nethttp.StatusOK {
			t.Fatalf("GET /api/v1/workloads/%s status = %d, want 200 (body=%s)", legacyUID, rec.Code, rec.Body.String())
		}
		var body struct {
			RedirectUid string `json:"redirectUid"`
			Summary     struct {
				Owner struct {
					Uid string `json:"uid"`
				} `json:"owner"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal %s: %v", legacyUID, err)
		}
		if body.RedirectUid != "deploy-golden-vllm" || body.Summary.Owner.Uid != "deploy-golden-vllm" {
			t.Fatalf("GET /api/v1/workloads/%s = %+v, want redirectUid=deploy-golden-vllm", legacyUID, body)
		}
	}
}
