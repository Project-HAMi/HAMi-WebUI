package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/util"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func schedulingTestPod(name, uid string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: name, UID: types.UID(uid), CreationTimestamp: metav1.NewTime(time.Unix(100, 0))},
		Spec: corev1.PodSpec{SchedulerName: "hami-scheduler", Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpucores": resource.MustParse("5"), "nvidia.com/gpumem": resource.MustParse("256"),
		}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
}

func schedulingTestRepo(t *testing.T, client *fake.Clientset, pods ...*corev1.Pod) *podRepo {
	t.Helper()
	resources, err := schedulingResources(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &podRepo{data: &Data{k8sCl: client}, pods: map[types.UID]*biz.PodInfo{}, schedulingResourceNames: resources, schedulingEvents: newSchedulingEventReader(client)}
	r.schedulingEvents.limiter = rate.NewLimiter(rate.Inf, 1)
	r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc, schedulingGPUIndex: r.schedulingIndex})
	r.podLister = listers.NewPodLister(r.podIndexer)
	for _, pod := range pods {
		if err := r.podIndexer.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestSchedulingStageUsesAssignmentAndGatesNotPhaseAlone(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*corev1.Pod)
	}{
		{"pending", "waiting", func(*corev1.Pod) {}},
		{"no status yet", "waiting", func(p *corev1.Pod) { p.Status.Phase = "" }},
		{"gate without condition", "gated", func(p *corev1.Pod) { p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "test.io/hold"}} }},
		{"bound image pull failure", "bound", func(p *corev1.Pod) {
			p.Spec.NodeName = "node-a"
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse}}
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
		}},
		{"preallocation is not binding", "waiting", func(p *corev1.Pod) { p.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a"} }},
		{"condition alone incomplete", "unknown", func(p *corev1.Pod) {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
		}},
		{"deleting", "terminating", func(p *corev1.Pod) { v := metav1.Now(); p.DeletionTimestamp = &v }},
		{"finished", "finished", func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }},
		{"unbound unknown phase", "unknown", func(p *corev1.Pod) { p.Status.Phase = corev1.PodUnknown }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := schedulingTestPod("p", "u")
			tc.change(pod)
			if got := schedulingStage(pod); got != tc.want {
				t.Fatalf("stage = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSchedulingIndexAndStablePendingListMakeNoAPIRequests(t *testing.T) {
	client := fake.NewSimpleClientset()
	one, two := schedulingTestPod("b", "2"), schedulingTestPod("a", "1")
	r := schedulingTestRepo(t, client, one, two)
	for i := 0; i < 5000; i++ {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cpu-%d", i), Namespace: "dev"}}
		if err := r.podIndexer.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	candidates, _ := r.podIndexer.ByIndex(schedulingGPUIndex, "nvidia.com/gpu")
	if len(candidates) != 2 {
		t.Fatalf("candidate index contains %d, want 2", len(candidates))
	}
	if keys := r.podIndexer.ListIndexFuncValues(schedulingGPUIndex); len(keys) != 3 {
		t.Fatalf("CPU pods entered extended-resource index: keys=%v", keys)
	}
	items, err := r.ListSchedulingPods(context.Background())
	if err != nil || len(items) != 2 || items[0].UID != "1" || items[1].UID != "2" {
		t.Fatalf("list = %#v, %v", items, err)
	}
	bound := two.DeepCopy()
	bound.Spec.NodeName = "node-a"
	if err := r.podIndexer.Update(bound); err != nil {
		t.Fatal(err)
	}
	items, _ = r.ListSchedulingPods(context.Background())
	if len(items) != 2 || items[0].UID != "1" || items[0].Stage != "bound" {
		t.Fatalf("binding removed GPU request from discovery: %#v", items)
	}
	removed := one.DeepCopy()
	removed.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	if err := r.podIndexer.Update(removed); err != nil {
		t.Fatal(err)
	}
	candidates, _ = r.podIndexer.ByIndex(schedulingGPUIndex, "nvidia.com/gpu")
	if len(candidates) != 1 {
		t.Fatalf("index did not update resource removal: %d", len(candidates))
	}
	if len(client.Actions()) != 0 {
		t.Fatalf("list queried Kubernetes: %#v", client.Actions())
	}
}

func TestSchedulingResourcesRetainPerContainerSemanticsAndAliases(t *testing.T) {
	r := schedulingTestRepo(t, fake.NewSimpleClientset())
	pod := schedulingTestPod("p", "u")
	always := corev1.ContainerRestartPolicyAlways
	pod.Spec.InitContainers = []corev1.Container{{Name: "setup", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"nvidia.com/gpumem": resource.MustParse("512")}}},
		{Name: "side", RestartPolicy: &always, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}
	got := r.schedulingPod(pod)
	if len(got.Requests) != 3 || got.Requests[1].ContainerKind != "init" || got.Requests[2].ContainerKind != "sidecar" {
		t.Fatalf("requests lost container identity: %#v", got.Requests)
	}
	if got.Requests[1].Resources[0].Unit != "MiB" || got.Requests[1].Resources[0].Value != "512" {
		t.Fatalf("wrong memory units: %#v", got.Requests[1])
	}
	resources, err := schedulingResources(&conf.Scheduling{ResourceNames: []string{"custom.io/accelerator"}})
	if err != nil {
		t.Fatal(err)
	}
	r.schedulingResourceNames = resources
	pod.Spec.Containers[0].Resources.Limits["custom.io/accelerator"] = resource.MustParse("2")
	got = r.schedulingPod(pod)
	// Additive resourceNames keeps the default NVIDIA requests and adds custom keys as raw.
	if len(got.Requests) != 3 || len(got.Requests[0].Resources) != 4 || got.Requests[0].Resources[0].Name != "custom.io/accelerator" || got.Requests[0].Resources[0].Kind != "raw" || got.Requests[0].Resources[0].Unit != "" {
		t.Fatalf("additive alias should keep NVIDIA defaults and stay raw: %#v", got.Requests)
	}
	for _, bad := range []string{"cpu", "memory", "not valid/key", "example.io/"} {
		if _, err := schedulingResources(&conf.Scheduling{ResourceNames: []string{bad}}); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestSchedulingAscendTemplateMatchesExactHardSplitLimit(t *testing.T) {
	const countName = "example.com/custom-npu"
	const memoryName = "example.com/custom-memory"
	model := devicecatalog.AscendModel{
		CommonWord: "CustomNPU", ResourceName: countName, ResourceMemoryName: memoryName,
		MemoryAllocatable: 32, MemoryCapacity: 32, MemoryFactor: 1, AICore: 20,
		Templates: []devicecatalog.AscendTemplate{{Name: "small", Memory: 8, AICore: 5}},
	}
	percent, largePercent := int32(25), int32(50)
	repo := schedulingTestRepo(t, fake.NewSimpleClientset())
	for _, tc := range []struct {
		name, mode, memory string
		adjust             func(*devicecatalog.Snapshot, *corev1.ResourceRequirements)
		wantTemplate       bool
		wantScaledMemory   string
		wantPercent        *int32
	}{
		{name: "unique custom template", mode: ascend.ModeTemplate, memory: "8", wantTemplate: true, wantPercent: &percent},
		{name: "scaled target differs from raw match", mode: ascend.ModeTemplate, memory: "8", wantTemplate: true, wantPercent: &percent, wantScaledMemory: "16", adjust: func(s *devicecatalog.Snapshot, _ *corev1.ResourceRequirements) {
			m := s.Ascend[model.CommonWord]
			m.MemoryFactor = 2
			m.Templates = []devicecatalog.AscendTemplate{{Name: "raw-match", Memory: 8, AICore: 4}, {Name: "small", Memory: 16, AICore: 5}}
			s.Ascend[model.CommonWord] = m
		}},
		{name: "large configured core totals", mode: ascend.ModeTemplate, memory: "8", wantTemplate: true, wantPercent: &largePercent, adjust: func(s *devicecatalog.Snapshot, _ *corev1.ResourceRequirements) {
			m := s.Ascend[model.CommonWord]
			m.AICore = 100_000_000
			m.Templates = []devicecatalog.AscendTemplate{{Name: "small", Memory: 8, AICore: 50_000_000}}
			s.Ascend[model.CommonWord] = m
		}},
		{name: "compute unavailable", mode: ascend.ModeTemplate, memory: "8", wantTemplate: true, adjust: func(s *devicecatalog.Snapshot, _ *corev1.ResourceRequirements) {
			m := s.Ascend[model.CommonWord]
			m.AICore = 0
			s.Ascend[model.CommonWord] = m
		}},
		{name: "ambiguous mode", memory: "8"},
		{name: "soft mode", mode: ascend.VNPUModeHamiCore, memory: "8"},
		{name: "enpu mode", mode: ascend.VNPUModeENPU, memory: "8"},
		{name: "unrounded request", mode: ascend.ModeTemplate, memory: "7"},
		{name: "whole card", mode: ascend.ModeTemplate, memory: "32"},
		{name: "requests only", mode: ascend.ModeTemplate, memory: "8", adjust: func(_ *devicecatalog.Snapshot, r *corev1.ResourceRequirements) {
			r.Requests = r.Limits
			r.Limits = nil
		}},
		{name: "zero count", mode: ascend.ModeTemplate, memory: "8", adjust: func(_ *devicecatalog.Snapshot, r *corev1.ResourceRequirements) {
			r.Limits[countName] = resource.MustParse("0")
		}},
		{name: "multiple devices", mode: ascend.ModeTemplate, memory: "8", adjust: func(_ *devicecatalog.Snapshot, r *corev1.ResourceRequirements) {
			r.Limits[countName] = resource.MustParse("2")
		}},
		{name: "910C module pair", mode: ascend.ModeTemplate, memory: "8", wantTemplate: true, wantPercent: &percent, adjust: func(s *devicecatalog.Snapshot, r *corev1.ResourceRequirements) {
			delete(s.Ascend, model.CommonWord)
			pair := model
			pair.CommonWord, pair.SuperPod = "Ascend910C", true
			s.Ascend[pair.CommonWord] = pair
			r.Limits[countName] = resource.MustParse("2")
		}},
		{name: "duplicate sizes", mode: ascend.ModeTemplate, memory: "8", adjust: func(s *devicecatalog.Snapshot, _ *corev1.ResourceRequirements) {
			m := s.Ascend[model.CommonWord]
			m.Templates = []devicecatalog.AscendTemplate{m.Templates[0], {Name: "other", Memory: 8, AICore: 4}}
			s.Ascend[model.CommonWord] = m
		}},
		{name: "shared resource key with two matching models", mode: ascend.ModeTemplate, memory: "8", adjust: func(s *devicecatalog.Snapshot, r *corev1.ResourceRequirements) {
			other := model
			other.CommonWord, other.ResourceName = "Other", "example.com/other-npu"
			s.Ascend[other.CommonWord] = other
			r.Limits[corev1.ResourceName(other.ResourceName)] = resource.MustParse("1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := schedulingTestPod("p", "u")
			pod.Annotations = map[string]string{ascend.VNPUModeAnnotation: tc.mode}
			pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: corev1.ResourceList{
				countName: resource.MustParse("1"), memoryName: resource.MustParse(tc.memory),
			}}
			snapshot := &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, Ascend: map[string]devicecatalog.AscendModel{model.CommonWord: model}}
			if tc.adjust != nil {
				tc.adjust(snapshot, &pod.Spec.Containers[0].Resources)
			}
			resources := mergeSchedulingResources(defaultSchedulingResourceMap, snapshot)
			result := repo.schedulingPodViewWith(pod, true, snapshot, resources)
			for _, item := range result.Requests[0].Resources {
				if item.Name != memoryName {
					continue
				}
				var want *biz.SchedulingAscendTemplate
				if tc.wantTemplate {
					want = &biz.SchedulingAscendTemplate{Name: "small", AICorePercent: tc.wantPercent}
				}
				wantValue := tc.memory
				if tc.wantScaledMemory != "" {
					wantValue = tc.wantScaledMemory
				}
				if !reflect.DeepEqual(item.AscendTemplate, want) || item.Value != wantValue || item.Unit != "MiB" {
					t.Fatalf("memory resource = %#v, want template %#v and scaled MiB", item, want)
				}
				return
			}
			t.Fatalf("memory resource missing: %#v", result.Requests)
		})
	}
}

func TestSchedulingReasonsAreKnownTokensAndKeepConditionTime(t *testing.T) {
	resources, _ := schedulingResources(nil)
	for _, tc := range []struct{ message, codes, source string }{
		{"0/2 nodes: 1 1/1 CardInsufficientMemory, 1 NodeInsufficientDevice", "CardInsufficientMemory,NodeInsufficientDevice", "hami"},
		{"1 CardInsufficientCore, 1 Insufficient cpu", "CardInsufficientCore,InsufficientCPU", "mixed"},
		{"node had untolerated taint; Insufficient memory", "InsufficientHostMemory,UntoleratedTaint", "kubernetes"},
		{"prefixCardInsufficientMemorySuffix", "UnknownSchedulingReason", "unknown"},
		{"", "", "unknown"},
	} {
		codes, source := schedulingReasons(tc.message, resources)
		if strings.Join(codes, ",") != tc.codes || source != tc.source {
			t.Errorf("%q: %v/%s", tc.message, codes, source)
		}
	}
	r := schedulingTestRepo(t, fake.NewSimpleClientset())
	p := schedulingTestPod("p", "u")
	transition := metav1.NewTime(time.Unix(10, 0))
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "CardInsufficientMemory", LastTransitionTime: transition}}
	one := r.schedulingPod(p)
	p.Status.Conditions[0].Message = "CardTypeMismatch"
	two := r.schedulingPod(p)
	if !two.Condition.TransitionAt.Equal(one.Condition.TransitionAt) || two.ReasonCodes[0] != "CardTypeMismatch" {
		t.Fatalf("message/time semantics changed: %#v", two)
	}
}

func TestSchedulingDetailValidatesIdentityBeforeEventsAndRefreshesAfter(t *testing.T) {
	client := fake.NewSimpleClientset()
	p := schedulingTestPod("p", "u")
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "CardInsufficientMemory"}}
	r := schedulingTestRepo(t, client, p)
	for _, tc := range []struct {
		name, uid string
		code      int32
	}{{"p", "old", 409}, {"missing", "u", 404}} {
		_, err := r.GetSchedulingPod(context.Background(), "dev", tc.name, tc.uid)
		if kratoserrors.FromError(err).Code != tc.code {
			t.Fatalf("identity error = %v", err)
		}
	}
	if len(client.Actions()) != 0 {
		t.Fatal("invalid identity queried events")
	}
	client.PrependReactor("list", "events", func(action ktesting.Action) (bool, runtime.Object, error) {
		selector := action.(ktesting.ListAction).GetListRestrictions().Fields.String()
		if action.GetNamespace() != "dev" || selector != "involvedObject.uid=u" {
			t.Errorf("unscoped events query: %s %s", action.GetNamespace(), selector)
		}
		bound := p.DeepCopy()
		bound.Spec.NodeName = "node-a"
		if err := r.podIndexer.Update(bound); err != nil {
			t.Error(err)
		}
		return true, &corev1.EventList{}, nil
	})
	got, err := r.GetSchedulingPod(context.Background(), "dev", "p", "u")
	if err != nil || got.Pod.Stage != "bound" || len(got.Pod.ReasonCodes) > 0 || got.Events.Status != "empty" {
		t.Fatalf("stale detail: %#v %v", got, err)
	}
}

func TestSchedulingEventSingleflightAndCanceledCallerIsolation(t *testing.T) {
	client := fake.NewSimpleClientset()
	reader := newSchedulingEventReader(client)
	reader.limiter = rate.NewLimiter(rate.Inf, 1)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return true, &corev1.EventList{}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := reader.get(ctx, "dev", "u"); first <- err }()
	<-started
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := reader.get(context.Background(), "dev", "u")
			if err != nil || result.Status != "empty" {
				t.Errorf("shared read: %#v %v", result, err)
			}
		}()
	}
	cancel()
	if err := <-first; err != context.Canceled {
		t.Fatalf("canceled caller: %v", err)
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("100 readers caused %d queries", calls.Load())
	}
	if _, err := reader.get(context.Background(), "dev", "u"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("empty result was not cached")
	}
}

func TestSchedulingEventPagingNormalizationAndBoundedRetention(t *testing.T) {
	var pages int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		pages++
		query := request.URL.Query()
		if query.Get("limit") != "200" || (pages > 1 && query.Get("continue") == "") || query.Get("fieldSelector") != "involvedObject.uid=u" {
			t.Errorf("bad pagination: %#v", query)
		}
		list := &corev1.EventList{TypeMeta: metav1.TypeMeta{Kind: "EventList", APIVersion: "v1"}, ListMeta: metav1.ListMeta{Continue: "next"}}
		for i := 0; i < 200; i++ {
			list.Items = append(list.Items, corev1.Event{ObjectMeta: metav1.ObjectMeta{UID: types.UID(fmt.Sprintf("%d-%d", pages, i)), Namespace: "dev"},
				InvolvedObject: corev1.ObjectReference{UID: "u"}, Message: strings.Repeat("显", 1500), ReportingController: "hami-scheduler",
				Series: &corev1.EventSeries{Count: 5, LastObservedTime: metav1.NewMicroTime(time.Unix(int64(pages*200+i), 0))}})
		}
		list.Items = append(list.Items, corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "dev"}, InvolvedObject: corev1.ObjectReference{UID: "wrong"}})
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(list); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := newBoundedSchedulingEventClient(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	reader := newSchedulingEventReader(client)
	reader.limiter = rate.NewLimiter(rate.Inf, 1)
	got, err := reader.get(context.Background(), "dev", "u")
	if err != nil || pages != 3 || !got.Incomplete || len(got.Items) != 50 {
		t.Fatalf("paging: %d %#v %v", pages, got, err)
	}
	first := got.Items[0]
	if first.UID != "3-199" || first.Source != "hami-scheduler" || first.Count != 5 || !first.MessageTruncated || len(first.Message) > 4096 || !utf8.ValidString(first.Message) {
		t.Fatalf("normalization: %#v", first)
	}
	if cap(got.Items) > 64 {
		t.Fatalf("retained the full backing array: cap=%d", cap(got.Items))
	}
}

func TestSchedulingEventResponseStopsBeforeUnboundedDecode(t *testing.T) {
	body := &schedulingEventBody{ReadCloser: io.NopCloser(strings.NewReader(strings.Repeat("x", schedulingEventPageBytes+100))), remaining: schedulingEventPageBytes}
	data, err := io.ReadAll(body)
	if len(data) != schedulingEventPageBytes || !errors.Is(err, errSchedulingEventPageTooLarge) {
		t.Fatalf("body bound: %d %v", len(data), err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"EventList","apiVersion":"v1","items":[{"message":"`+strings.Repeat("x", schedulingEventPageBytes)+`"}]}`)
	}))
	defer server.Close()
	client, err := newBoundedSchedulingEventClient(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	reader := newSchedulingEventReader(client)
	result, err := reader.get(context.Background(), "dev", "u")
	if err != nil || result.Status != "error" || !result.Incomplete || len(result.Items) > 0 {
		t.Fatalf("oversized page: %#v %v", result, err)
	}
}

func TestSchedulingEventFailuresExpireAndCachePayloadIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
	}{
		{"forbidden", "forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", fmt.Errorf("denied"))},
		{"timeout", "timeout", context.DeadlineExceeded},
		{"limited", "limited", apierrors.NewTooManyRequests("busy", 1)},
		{"error", "error", fmt.Errorf("connection failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			reader := newSchedulingEventReader(client)
			reader.limiter = rate.NewLimiter(rate.Inf, 1)
			now := time.Unix(10, 0)
			reader.now = func() time.Time { return now }
			client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
			got, err := reader.get(context.Background(), "dev", "u")
			if err != nil || got.Status != tc.want || !got.Incomplete {
				t.Fatalf("error status: %#v %v", got, err)
			}
			if _, ok := reader.cached("dev/u"); !ok {
				t.Fatal("negative cache missing")
			}
			now = now.Add(3 * time.Second)
			if _, ok := reader.cached("dev/u"); ok {
				t.Fatal("error cache did not expire promptly")
			}
		})
	}
	reader := newSchedulingEventReader(fake.NewSimpleClientset())
	reader.maxBytes = 2048
	for i := 0; i < 1000; i++ {
		reader.remember(fmt.Sprint(i), biz.SchedulingEvents{Status: "available", Items: []biz.SchedulingEvent{{Message: strings.Repeat("x", 100)}}})
	}
	if reader.bytes > reader.maxBytes || len(reader.entries) > schedulingEventCacheItems || len(reader.order) != len(reader.entries) {
		t.Fatalf("unbounded cache: %d %d %d", reader.bytes, len(reader.entries), len(reader.order))
	}
}

func TestSchedulingEventConcurrentDifferentPodsHaveNoUnboundedQueue(t *testing.T) {
	reader := newSchedulingEventReader(fake.NewSimpleClientset())
	reader.slots <- struct{}{}
	reader.slots <- struct{}{}
	got, err := reader.get(context.Background(), "dev", "u")
	if err != nil || got.Status != "limited" || !got.Incomplete {
		t.Fatalf("overload: %#v %v", got, err)
	}
	<-reader.slots
	<-reader.slots
}

func TestSchedulingEventPageRateBudgetRespectsDeadline(t *testing.T) {
	reader := newSchedulingEventReader(fake.NewSimpleClientset())
	reader.limiter = rate.NewLimiter(1, 1)
	if !reader.limiter.Allow() {
		t.Fatal("expected initial token")
	}
	reader.timeout = 10 * time.Millisecond
	started := time.Now()
	result, err := reader.get(context.Background(), "dev", "u")
	if err != nil || result.Status != "timeout" || !result.Incomplete {
		t.Fatalf("rate budget: %#v %v", result, err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("rate limit created an unbounded wait")
	}
	if len(reader.client.(*fake.Clientset).Actions()) != 0 {
		t.Fatal("exhausted budget still queried API")
	}
}

func TestSchedulingReasonsMatchExactExtendedResourcesAndMissingPVC(t *testing.T) {
	defaults, _ := schedulingResources(nil)
	aliases, _ := schedulingResources(&conf.Scheduling{ResourceNames: []string{"custom.io/gpu", "memory.example/gpu", "custom.io/CardInsufficientCore"}})
	for _, tc := range []struct {
		message       string
		resources     map[corev1.ResourceName]struct{}
		codes, source string
	}{
		{"0/1 nodes: Insufficient nvidia.com/gpu, Insufficient nvidia.com/gpucores", defaults, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient nvidia.com/gpumem.", defaults, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient nvidia.com/gpu-extra", defaults, "UnknownSchedulingReason", "unknown"},
		{"Insufficient custom.io/gpu", aliases, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient nvidia.com/gpu", aliases, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient unconfigured.io/gpu", aliases, "UnknownSchedulingReason", "unknown"},
		{"Insufficient memory.example/gpu", defaults, "UnknownSchedulingReason", "unknown"},
		{"Insufficient memory.example/gpu", aliases, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient custom.io/CardInsufficientCore", aliases, "ExtendedResourceUnavailable", "kubernetes"},
		{"Insufficient cpu.example/gpu; Insufficient memory-other", defaults, "UnknownSchedulingReason", "unknown"},
		{"Insufficient cpu, Insufficient memory. preemption: no victims", defaults, "InsufficientCPU,InsufficientHostMemory", "kubernetes"},
		{"CardInsufficientMemory; Insufficient nvidia.com/gpu", defaults, "CardInsufficientMemory,ExtendedResourceUnavailable", "mixed"},
		{`0/1 nodes are available: persistentvolumeclaim "webui-demo-intentionally-missing-pvc" not found. not found`, defaults, "PVCNotFound", "kubernetes"},
		{`persistentvolumeclaims "cache" not found`, defaults, "PVCNotFound", "kubernetes"},
		{`persistentvolumeclaim "cache" is not bound; node "worker" not found`, defaults, "UnknownSchedulingReason", "unknown"},
		{`configmap "cache" not found`, defaults, "UnknownSchedulingReason", "unknown"},
	} {
		got, source := schedulingReasons(tc.message, tc.resources)
		if strings.Join(got, ",") != tc.codes || source != tc.source {
			t.Errorf("%q = %v/%s, want %s/%s", tc.message, got, source, tc.codes, tc.source)
		}
	}
}

func TestSchedulingDiscoveryKeepsBoundGPUWithoutHAMiAnnotationsAndObservedStatuses(t *testing.T) {
	pod := schedulingTestPod("default-scheduler-work", "bound-without-hami")
	pod.Spec.NodeName = "node-a"
	pod.Spec.SchedulerName = "default-scheduler"
	pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	always := corev1.ContainerRestartPolicyAlways
	pod.Spec.InitContainers = []corev1.Container{
		{Name: "prepare", Resources: pod.Spec.Containers[0].Resources},
		{Name: "side", RestartPolicy: &always, Resources: pod.Spec.Containers[0].Resources},
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
		Reason: "CreateContainerError", Message: "no binding pod found on node node-a",
	}}}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "prepare", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
		{Name: "side", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}
	unobserved := schedulingTestPod("unobserved", "unobserved")
	unobserved.Spec.NodeName = "node-a"
	unobserved.Status.Phase = corev1.PodRunning
	client := fake.NewSimpleClientset()
	r := schedulingTestRepo(t, client, pod, unobserved)
	items, err := r.ListSchedulingPods(context.Background())
	if err != nil || len(items) != 2 || items[0].UID != "bound-without-hami" || items[0].Stage != "bound" || items[0].Preallocated {
		t.Fatalf("bound requests disappeared or fabricated allocation: %#v, %v", items, err)
	}
	requests := items[0].Requests
	if len(requests) != 3 || requests[0].Status != biz.ContainerStatusError || requests[0].StatusDetail.Reason != "CreateContainerError" || requests[1].Status != biz.ContainerStatusClosed || requests[2].Status != biz.ContainerStatusSuccess {
		t.Fatalf("regular/init/sidecar observations incorrect: %#v", requests)
	}
	if items[1].Requests[0].Status != biz.ContainerStatusUnknown {
		t.Fatal("Pod Running phase alone incorrectly became container Running")
	}
	if len(r.pods) != 0 || len(client.Actions()) != 0 || pod.Spec.RestartPolicy != corev1.RestartPolicyAlways {
		t.Fatal("read-only discovery changed inventory, Pod or queried Kubernetes")
	}
}

func TestSchedulingOrdinaryInitRunningDoesNotRequireReadiness(t *testing.T) {
	pod := schedulingTestPod("init", "init")
	pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	ctr := corev1.Container{Name: "prepare"}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "prepare", Ready: false, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	status, detail := schedulingContainerStatus(pod, ctr, "init")
	if status != biz.ContainerStatusSuccess || detail.ContainerState != "Running" || detail.Ready != nil {
		t.Fatalf("ordinary init readiness incorrectly treated as failure: %s/%#v", status, detail)
	}
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	status, _ = schedulingContainerStatus(pod, ctr, "init")
	if status != biz.ContainerStatusTerminating {
		t.Fatalf("init running overrode deletion: %s", status)
	}
}

func TestSchedulingListOmitsFinishedPodsAndKeepsTerminatingOnes(t *testing.T) {
	now := metav1.Now()
	pod := func(name string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
		p := schedulingTestPod(name, name+"-uid")
		p.Spec.NodeName = "node-a"
		p.Status.Phase = phase
		if deleting {
			p.DeletionTimestamp = &now
		}
		return p
	}
	repo := schedulingTestRepo(t, fake.NewSimpleClientset(),
		pod("succeeded", corev1.PodSucceeded, false),
		pod("failed", corev1.PodFailed, false),
		pod("succeeded-deleting", corev1.PodSucceeded, true),
		pod("stopping", corev1.PodRunning, true),
		pod("running", corev1.PodRunning, false),
	)
	listed, err := repo.ListSchedulingPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stages := map[string]string{}
	for _, p := range listed {
		stages[p.Name] = p.Stage
	}
	if want := map[string]string{"stopping": "terminating", "running": "bound"}; !reflect.DeepEqual(stages, want) {
		t.Fatalf("listed stages = %v, want %v", stages, want)
	}
	if _, err := repo.GetSchedulingPod(context.Background(), "dev", "failed", "failed-uid"); err != nil {
		t.Fatalf("a finished Pod remains inspectable: %v", err)
	}
}

func TestSchedulingReasonsRecognizeCommonNodeAndHAMiFeedback(t *testing.T) {
	resources, err := schedulingResources(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		message, source string
		want            []string
	}{
		{"0/3 nodes are available: 3 node(s) were unschedulable. preemption: 0/3 nodes are available: 3 Preemption is not helpful for scheduling.", "kubernetes", []string{"NodeUnschedulable"}},
		{"0/4 nodes are available: 2 node(s) didn't match pod anti-affinity rules, 2 node(s) didn't satisfy existing pods anti-affinity rules.", "kubernetes", []string{"PodAffinity"}},
		{"0/2 nodes are available: 1 Too many pods, 1 node(s) didn't have free ports for the requested pod ports.", "kubernetes", []string{"TooManyPods", "HostPortConflict"}},
		{"0/1 nodes are available: 1 1/8 CardNotFoundCustomFilterRule.", "hami", []string{"CardNotFoundCustomFilterRule"}},
		{"0/2 nodes are available: 1 1/4 ModeNotFit, 1 node(s) were unschedulable.", "mixed", []string{"ModeNotFit", "NodeUnschedulable"}},
		{"0/2 nodes are available: 2 1/2 GPULinkNotFit.", "hami", []string{"GPULinkNotFit"}},
		{"0/2 nodes are available: 1 AllocatedCardsInsufficientRequest, 1 1/2 GPULinkNotFit.", "hami", []string{"AllocatedCardsInsufficientRequest", "GPULinkNotFit"}},
		{"0/1 nodes are available: 1 1/2 GPULinkNotFit; AllocatedCardsInsufficientRequest.", "hami", []string{"AllocatedCardsInsufficientRequest", "GPULinkNotFit"}},
		{"0/2 nodes are available: 1 GPULinkNotFit, 1 node(s) were unschedulable.", "mixed", []string{"GPULinkNotFit", "NodeUnschedulable"}},
		{"0/1 nodes are available: 1 prefixGPULinkNotFitSuffix.", "unknown", []string{"UnknownSchedulingReason"}},
	} {
		codes, source := schedulingReasons(tc.message, resources)
		if source != tc.source || !reflect.DeepEqual(codes, tc.want) {
			t.Errorf("schedulingReasons(%q) = %v, %q; want %v, %q", tc.message, codes, source, tc.want, tc.source)
		}
	}
}

func fullTestCatalogSnapshot(t *testing.T) *devicecatalog.Snapshot {
	t.Helper()
	content, err := os.ReadFile("../devicecatalog/testdata/hami-v2.10.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := devicecatalog.Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	return &devicecatalog.Snapshot{
		State:             devicecatalog.StateLoaded,
		ResourceNames:     parsed.ResourceNames,
		Cambricon:         parsed.Cambricon,
		Ascend:            parsed.Ascend,
		NodeResourceNames: parsed.NodeResourceNames,
	}
}

func pendingVendorPod(name, uid, message string, limits corev1.ResourceList) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "ml",
			Name:              name,
			UID:               types.UID(uid),
			CreationTimestamp: metav1.NewTime(time.Unix(200, 0)),
		},
		Spec: corev1.PodSpec{
			SchedulerName: "hami-scheduler",
			Containers: []corev1.Container{{
				Name:      "worker",
				Resources: corev1.ResourceRequirements{Limits: limits},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	if message != "" {
		pod.Status.Conditions = []corev1.PodCondition{{
			Type:    corev1.PodScheduled,
			Status:  corev1.ConditionFalse,
			Reason:  corev1.PodReasonUnschedulable,
			Message: message,
		}}
	}
	return pod
}

func schedulingCatalogTestRepo(t *testing.T, client *fake.Clientset, cfg *conf.Scheduling, catalog devicecatalog.Source, pods ...*corev1.Pod) *podRepo {
	t.Helper()
	resources, err := schedulingResources(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &podRepo{
		data:                    &Data{k8sCl: client},
		factsCatalog:            catalog,
		pods:                    map[types.UID]*biz.PodInfo{},
		log:                     log.NewHelper(log.NewStdLogger(io.Discard)),
		schedulingResourceNames: resources,
		schedulingEvents:        newSchedulingEventReader(client),
		ascend:                  ascend.Decoder{Catalog: catalog},
	}
	r.schedulingEvents.limiter = rate.NewLimiter(rate.Inf, 1)
	r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
		schedulingGPUIndex:   r.schedulingIndex,
	})
	r.podLister = listers.NewPodLister(r.podIndexer)
	r.refreshSchedulingResources()
	if catalog != nil {
		catalog.Subscribe(r.onCatalogChange)
	}
	for _, pod := range pods {
		if err := r.podIndexer.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestSchedulingCatalogAllVendorDiscoveryExactKeysOnly(t *testing.T) {
	client := fake.NewSimpleClientset()
	catalog := &mutableCatalog{current: fullTestCatalogSnapshot(t)}

	ascendPod := pendingVendorPod("ascend-job", "uid-ascend", "0/2 nodes are available: 2 Insufficient huawei.com/Ascend910B2.", corev1.ResourceList{
		"huawei.com/Ascend910B2":        resource.MustParse("1"),
		"huawei.com/Ascend910B2-memory": resource.MustParse("16384"),
	})
	hygonPod := pendingVendorPod("hygon-job", "uid-hygon", "0/2 nodes are available: 2 Insufficient hygon.com/dcunum.", corev1.ResourceList{
		"hygon.com/dcunum": resource.MustParse("1"),
		"hygon.com/dcumem": resource.MustParse("8192"),
	})
	metaxPod := pendingVendorPod("metax-job", "uid-metax", "0/2 nodes are available: 2 Insufficient metax-tech.com/sgpu.", corev1.ResourceList{
		"metax-tech.com/sgpu":    resource.MustParse("1"),
		"metax-tech.com/vmemory": resource.MustParse("4096"),
	})
	cambriconPod := pendingVendorPod("mlu-job", "uid-mlu", "0/1 nodes are available: 1 Insufficient cambricon.com/vmlu.", corev1.ResourceList{
		"cambricon.com/vmlu": resource.MustParse("1"),
	})
	mthreadsPod := pendingVendorPod("mt-job", "uid-mt", "0/1 nodes are available: 1 Insufficient mthreads.com/vgpu.", corev1.ResourceList{
		"mthreads.com/vgpu": resource.MustParse("1"),
	})
	amdPod := pendingVendorPod("amd-job", "uid-amd", "0/2 nodes are available: 1 AllocatedCardsInsufficientRequest, 1 1/2 GPULinkNotFit.", corev1.ResourceList{
		"amd.com/gpu": resource.MustParse("2"),
	})
	// Unconfigured keys sharing vendor prefixes must NOT be guessed.
	unconfiguredAscend := pendingVendorPod("ascend-unknown", "uid-ascend-unknown", "0/1 nodes: 1 Insufficient huawei.com/Ascend910B99.", corev1.ResourceList{
		"huawei.com/Ascend910B99": resource.MustParse("1"),
	})
	unconfiguredHygon := pendingVendorPod("hygon-unknown", "uid-hygon-unknown", "0/1 nodes: 1 Insufficient hygon.com/dcu-unknown.", corev1.ResourceList{
		"hygon.com/dcu-unknown": resource.MustParse("1"),
	})
	unconfiguredMetax := pendingVendorPod("metax-unknown", "uid-metax-unknown", "0/1 nodes: 1 Insufficient metax-tech.com/unknown.", corev1.ResourceList{
		"metax-tech.com/unknown": resource.MustParse("1"),
	})
	cpuOnly := pendingVendorPod("cpu-only", "uid-cpu", "0/1 nodes: 1 Insufficient cpu.", corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("2"),
	})

	repo := schedulingCatalogTestRepo(t, client, nil, catalog,
		ascendPod, hygonPod, metaxPod, cambriconPod, mthreadsPod, amdPod,
		unconfiguredAscend, unconfiguredHygon, unconfiguredMetax, cpuOnly,
	)

	listed, err := repo.ListSchedulingPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byUID := make(map[string]*biz.SchedulingPod, len(listed))
	for _, item := range listed {
		byUID[item.UID] = item
	}
	wantUIDs := []string{"uid-ascend", "uid-hygon", "uid-metax", "uid-mlu", "uid-mt", "uid-amd"}
	if len(byUID) != len(wantUIDs) {
		t.Fatalf("discovered %d pods (%v), want %d (%v)", len(byUID), listed, len(wantUIDs), wantUIDs)
	}
	for _, uid := range wantUIDs {
		if _, ok := byUID[uid]; !ok {
			t.Fatalf("missing expected vendor pod %s", uid)
		}
	}

	// Verify catalog-configured vendors (Ascend, Hygon, etc.) resolve exact roles and verified units.
	ascendView := byUID["uid-ascend"]
	if !reflect.DeepEqual(ascendView.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || ascendView.ReasonSource != "kubernetes" {
		t.Fatalf("ascend reasons = %v/%s", ascendView.ReasonCodes, ascendView.ReasonSource)
	}
	if len(ascendView.Requests) != 1 || len(ascendView.Requests[0].Resources) != 2 ||
		ascendView.Requests[0].Resources[0].Kind != "count" || ascendView.Requests[0].Resources[0].Vendor != biz.AscendGPUDevice ||
		ascendView.Requests[0].Resources[1].Kind != "memory" || ascendView.Requests[0].Resources[1].Unit != "MiB" {
		t.Fatalf("ascend requests = %#v", ascendView.Requests)
	}

	hygonView := byUID["uid-hygon"]
	if !reflect.DeepEqual(hygonView.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || hygonView.ReasonSource != "kubernetes" {
		t.Fatalf("hygon reasons = %v/%s", hygonView.ReasonCodes, hygonView.ReasonSource)
	}
	if len(hygonView.Requests) != 1 || len(hygonView.Requests[0].Resources) != 2 ||
		hygonView.Requests[0].Resources[0].Kind != "memory" || hygonView.Requests[0].Resources[0].Unit != "MiB" || hygonView.Requests[0].Resources[0].Vendor != "DCU" ||
		hygonView.Requests[0].Resources[1].Kind != "count" || hygonView.Requests[0].Resources[1].Vendor != "DCU" {
		t.Fatalf("hygon requests = %#v", hygonView.Requests)
	}

	metaxView := byUID["uid-metax"]
	if !reflect.DeepEqual(metaxView.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || metaxView.ReasonSource != "kubernetes" {
		t.Fatalf("metax reasons = %v/%s", metaxView.ReasonCodes, metaxView.ReasonSource)
	}

	amdView := byUID["uid-amd"]
	if !reflect.DeepEqual(amdView.ReasonCodes, []string{"AllocatedCardsInsufficientRequest", "GPULinkNotFit"}) || amdView.ReasonSource != "hami" {
		t.Fatalf("amd reasons = %v/%s", amdView.ReasonCodes, amdView.ReasonSource)
	}

	// Unconfigured vendor keys must remain excluded from both list and detail lookup.
	for _, excluded := range []*corev1.Pod{unconfiguredAscend, unconfiguredHygon, unconfiguredMetax, cpuOnly} {
		if _, err := repo.GetSchedulingPod(context.Background(), excluded.Namespace, excluded.Name, string(excluded.UID)); kratoserrors.FromError(err).Code != 404 {
			t.Fatalf("unconfigured pod %s should return 404, got %v", excluded.Name, err)
		}
	}
}

func TestSchedulingAdditiveResourceNamesPreservesDefaultsAndCapsCustomKeys(t *testing.T) {
	client := fake.NewSimpleClientset()
	catalog := &mutableCatalog{current: fullTestCatalogSnapshot(t)}
	cfg := &conf.Scheduling{ResourceNames: []string{"custom.io/accelerator"}}

	nvidiaPod := schedulingTestPod("nv-pod", "uid-nv")
	ascendPod := pendingVendorPod("ascend-pod", "uid-ascend", "Insufficient huawei.com/Ascend910B2", corev1.ResourceList{
		"huawei.com/Ascend910B2": resource.MustParse("1"),
	})
	customPod := pendingVendorPod("custom-pod", "uid-custom", "Insufficient custom.io/accelerator", corev1.ResourceList{
		"custom.io/accelerator": resource.MustParse("1"),
	})

	repo := schedulingCatalogTestRepo(t, client, cfg, catalog, nvidiaPod, ascendPod, customPod)
	listed, err := repo.ListSchedulingPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 3 {
		t.Fatalf("additive config should retain NVIDIA defaults + catalog + custom: got %d (%#v)", len(listed), listed)
	}

	// Verify 64-key validation cap applies to operator-configured entries while still retaining defaults.
	sixtyFour := make([]string, 64)
	for i := range sixtyFour {
		sixtyFour[i] = fmt.Sprintf("custom.io/dev-%d", i)
	}
	accepted, err := schedulingResources(&conf.Scheduling{ResourceNames: sixtyFour})
	if err != nil {
		t.Fatalf("64 valid custom keys should be accepted: %v", err)
	}
	if len(accepted) != 64+len(devicecatalog.DefaultSchedulingFallbackNames()) {
		t.Fatalf("expected 64 custom + %d default keys, got %d", len(devicecatalog.DefaultSchedulingFallbackNames()), len(accepted))
	}
	sixtyFive := append(append([]string{}, sixtyFour...), "custom.io/dev-64")
	if _, err := schedulingResources(&conf.Scheduling{ResourceNames: sixtyFive}); err == nil {
		t.Fatal("65 custom keys should be rejected by the 64-key cap")
	}
}

func TestSchedulingCatalogUnavailableFallsBackToNVIDIADefaults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog devicecatalog.Source
	}{
		{"nil source", nil},
		{"loading", devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateLoading}}},
		{"missing", devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateMissing}}},
		{"forbidden", devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateForbidden}}},
		{"invalid", devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateInvalid}}},
		{"disabled", devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateDisabled}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			nvPod := schedulingTestPod("nv", "uid-nv")
			ascendPod := pendingVendorPod("ascend", "uid-ascend", "Insufficient huawei.com/Ascend910B2", corev1.ResourceList{
				"huawei.com/Ascend910B2": resource.MustParse("1"),
			})
			customPod := pendingVendorPod("custom", "uid-custom", "Insufficient custom.io/xpu", corev1.ResourceList{
				"custom.io/xpu": resource.MustParse("1"),
			})
			repo := schedulingCatalogTestRepo(t, client, &conf.Scheduling{ResourceNames: []string{"custom.io/xpu"}}, tc.catalog, nvPod, ascendPod, customPod)
			listed, err := repo.ListSchedulingPods(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(listed) != 2 {
				t.Fatalf("expected NVIDIA default + configured custom pod (2), got %d", len(listed))
			}
			for _, item := range listed {
				if item.UID == "uid-ascend" {
					t.Fatal("unloaded catalog must not guess Ascend pod")
				}
			}
		})
	}
}

func TestSchedulingCatalogHotReloadSurfacesAlreadyPendingPodsAndDropsRemovedKeys(t *testing.T) {
	client := fake.NewSimpleClientset()
	catalog := &mutableCatalog{current: &devicecatalog.Snapshot{State: devicecatalog.StateLoading}}

	nvPod := schedulingTestPod("nv-pending", "uid-nv")
	ascendPod := pendingVendorPod("ascend-pending", "uid-ascend", "0/2 nodes are available: 2 Insufficient huawei.com/Ascend910B2.", corev1.ResourceList{
		"huawei.com/Ascend910B2": resource.MustParse("1"),
	})
	hygonPod := pendingVendorPod("hygon-pending", "uid-hygon", "0/1 nodes are available: 1 Insufficient hygon.com/dcunum.", corev1.ResourceList{
		"hygon.com/dcunum": resource.MustParse("1"),
	})
	metaxPod := pendingVendorPod("metax-pending", "uid-metax", "0/1 nodes are available: 1 Insufficient metax-tech.com/sgpu.", corev1.ResourceList{
		"metax-tech.com/sgpu": resource.MustParse("1"),
	})

	// Pods are already pending BEFORE the catalog finishes loading.
	repo := schedulingCatalogTestRepo(t, client, nil, catalog, nvPod, ascendPod, hygonPod, metaxPod)

	before, err := repo.ListSchedulingPods(context.Background())
	if err != nil || len(before) != 1 || before[0].UID != "uid-nv" {
		t.Fatalf("before catalog load = %#v, %v; want only uid-nv", before, err)
	}
	if _, err := repo.GetSchedulingPod(context.Background(), "ml", "ascend-pending", "uid-ascend"); kratoserrors.FromError(err).Code != 404 {
		t.Fatalf("before catalog load GetSchedulingPod(ascend) = %v, want 404", err)
	}

	// Catalog finishes loading without any Pod updates.
	full := fullTestCatalogSnapshot(t)
	catalog.set(full)

	after, err := repo.ListSchedulingPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 4 {
		t.Fatalf("after catalog load = %d pods, want 4", len(after))
	}
	byUID := make(map[string]*biz.SchedulingPod, len(after))
	for _, p := range after {
		byUID[p.UID] = p
	}
	for _, uid := range []string{"uid-ascend", "uid-hygon", "uid-metax"} {
		view := byUID[uid]
		if view == nil || !reflect.DeepEqual(view.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || view.ReasonSource != "kubernetes" {
			t.Fatalf("hot-reloaded pod %s diagnosis = %#v", uid, view)
		}
	}
	if len(client.Actions()) != 0 {
		t.Fatalf("hot-reload discovery unexpectedly queried API server: %v", client.Actions())
	}
	if detail, err := repo.GetSchedulingPod(context.Background(), "ml", "ascend-pending", "uid-ascend"); err != nil || detail.Pod.UID != "uid-ascend" {
		t.Fatalf("after catalog load GetSchedulingPod(ascend) = %#v, %v", detail, err)
	}

	// ConfigMap edit removes MetaX keys: MetaX Pod stops matching immediately and leaves no index leaks on delete.
	withoutMetax := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{
			"NVIDIA": full.ResourceNames["NVIDIA"],
			"DCU":    full.ResourceNames["DCU"],
		},
		Ascend: full.Ascend,
	}
	catalog.set(withoutMetax)

	shrunk, err := repo.ListSchedulingPods(context.Background())
	if err != nil || len(shrunk) != 3 {
		t.Fatalf("after removing MetaX key = %d pods (%v), want 3", len(shrunk), err)
	}
	for _, p := range shrunk {
		if p.UID == "uid-metax" {
			t.Fatal("removed catalog key still surfaced MetaX pod")
		}
	}
	if err := repo.podIndexer.Delete(metaxPod); err != nil {
		t.Fatal(err)
	}
	if remaining, _ := repo.podIndexer.ByIndex(schedulingGPUIndex, "metax-tech.com/sgpu"); len(remaining) != 0 {
		t.Fatalf("deleted pod left stale index entries: %v", remaining)
	}
}

func TestSchedulingCatalogHotReloadConcurrentRaceSafety(t *testing.T) {
	client := fake.NewSimpleClientset()
	full := fullTestCatalogSnapshot(t)
	loading := &devicecatalog.Snapshot{State: devicecatalog.StateLoading}
	catalog := &mutableCatalog{current: loading}

	ascendPod := pendingVendorPod("ascend-race", "uid-ascend-race", "Insufficient huawei.com/Ascend910B2", corev1.ResourceList{
		"huawei.com/Ascend910B2": resource.MustParse("1"),
	})
	repo := schedulingCatalogTestRepo(t, client, nil, catalog, schedulingTestPod("nv-race", "uid-nv-race"), ascendPod)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writer 1: rapidly flip catalog snapshots through subscribers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if i%2 == 0 {
				catalog.set(full)
			} else {
				catalog.set(loading)
			}
		}
		close(stop)
	}()

	// Writer 2: mutate Pod informer concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			p := pendingVendorPod("hygon-race", "uid-hygon-race", "Insufficient hygon.com/dcunum", corev1.ResourceList{
				"hygon.com/dcunum": resource.MustParse("1"),
			})
			p.ResourceVersion = fmt.Sprintf("%d", i+1)
			_ = repo.podIndexer.Update(p)
		}
	}()

	// Readers: concurrently query ListSchedulingPods, schedulingCandidate, and GetSchedulingPod.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := repo.ListSchedulingPods(context.Background()); err != nil {
					t.Errorf("ListSchedulingPods: %v", err)
					return
				}
				_ = repo.schedulingCandidate(ascendPod)
				_, _ = repo.GetSchedulingPod(context.Background(), "ml", "ascend-race", "uid-ascend-race")
			}
		}()
	}
	wg.Wait()
}

type scriptedCatalog struct {
	mu        sync.Mutex
	snapshots []*devicecatalog.Snapshot
	calls     int
}

func (s *scriptedCatalog) Snapshot() *devicecatalog.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	if idx >= len(s.snapshots) {
		idx = len(s.snapshots) - 1
	}
	s.calls++
	return s.snapshots[idx]
}

func (s *scriptedCatalog) Subscribe(func(previous, current *devicecatalog.Snapshot)) {}

type indexCountingIndexer struct {
	cache.Indexer
	indexCalls   atomic.Int32
	byIndexCalls atomic.Int32
}

func (i *indexCountingIndexer) Index(indexName string, obj interface{}) ([]interface{}, error) {
	i.indexCalls.Add(1)
	return i.Indexer.Index(indexName, obj)
}

func (i *indexCountingIndexer) ByIndex(indexName, indexedValue string) ([]interface{}, error) {
	i.byIndexCalls.Add(1)
	return i.Indexer.ByIndex(indexName, indexedValue)
}

func TestSchedulingCatalogDiscoversRemoteGPUKeysAndAMDLinkBindConstraint(t *testing.T) {
	parsed, err := devicecatalog.Parse([]byte(`
remotegpu:
  resourceCountName: hami.io/remotegpu
  resourceMemoryName: hami.io/remotegpumem
amd:
  resourceCountName: amd.com/gpu
`))
	if err != nil {
		t.Fatal(err)
	}
	catalog := &mutableCatalog{current: &devicecatalog.Snapshot{
		State:             devicecatalog.StateLoaded,
		ResourceNames:     parsed.ResourceNames,
		NodeResourceNames: parsed.NodeResourceNames,
	}}
	remotePod := pendingVendorPod("remote-job", "uid-remote", "0/2 nodes are available: 2 Insufficient hami.io/remotegpu.", corev1.ResourceList{
		"hami.io/remotegpu":    resource.MustParse("1"),
		"hami.io/remotegpumem": resource.MustParse("4096"),
	})
	amdPod := pendingVendorPod("amd-5gpu", "uid-amd-5", "0/1 nodes are available: 1 AllocatedCardsInsufficientRequest, 1 4/5 GPULinkNotFit.", corev1.ResourceList{
		"amd.com/gpu": resource.MustParse("5"),
	})
	amdPod.Annotations = map[string]string{"amd.com/link-bind": "true"}

	repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, catalog, remotePod, amdPod)
	listed, err := repo.ListSchedulingPods(context.Background())
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListSchedulingPods = %#v, %v; want 2 pods", listed, err)
	}

	remoteDetail, err := repo.GetSchedulingPod(context.Background(), "ml", "remote-job", "uid-remote")
	if err != nil {
		t.Fatalf("GetSchedulingPod(remote-job): %v", err)
	}
	if !reflect.DeepEqual(remoteDetail.Pod.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || remoteDetail.Pod.ReasonSource != "kubernetes" {
		t.Fatalf("remote reasons = %v/%s", remoteDetail.Pod.ReasonCodes, remoteDetail.Pod.ReasonSource)
	}
	if len(remoteDetail.Pod.Requests) != 1 || len(remoteDetail.Pod.Requests[0].Resources) != 2 ||
		remoteDetail.Pod.Requests[0].Resources[0].Name != "hami.io/remotegpu" || remoteDetail.Pod.Requests[0].Resources[0].Kind != "raw" ||
		remoteDetail.Pod.Requests[0].Resources[1].Name != "hami.io/remotegpumem" || remoteDetail.Pod.Requests[0].Resources[1].Kind != "raw" {
		t.Fatalf("remote requests = %#v", remoteDetail.Pod.Requests)
	}

	amdDetail, err := repo.GetSchedulingPod(context.Background(), "ml", "amd-5gpu", "uid-amd-5")
	if err != nil {
		t.Fatalf("GetSchedulingPod(amd-5gpu): %v", err)
	}
	if !reflect.DeepEqual(amdDetail.Pod.ReasonCodes, []string{"AllocatedCardsInsufficientRequest", "GPULinkNotFit"}) {
		t.Fatalf("amd reasons = %v", amdDetail.Pod.ReasonCodes)
	}
	wantConstraint := biz.SchedulingConstraint{Name: "amd.com/link-bind", Value: "true", Kind: "linkBind"}
	if !reflect.DeepEqual(amdDetail.Pod.Constraints, []biz.SchedulingConstraint{wantConstraint}) {
		t.Fatalf("amd constraints = %#v, want [%#v]", amdDetail.Pod.Constraints, wantConstraint)
	}
}

func TestSchedulingListUsesSingleAtomicIndexUnionAcrossSameNameRecreation(t *testing.T) {
	oldPod := pendingVendorPod("trainer-0", "uid-old", "CardInsufficientMemory", nil)
	oldPod.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a"}
	newPod := pendingVendorPod("trainer-0", "uid-new", "CardInsufficientMemory", corev1.ResourceList{
		"nvidia.com/gpu": resource.MustParse("1"),
	})

	repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, nil, oldPod)
	counted := &indexCountingIndexer{Indexer: repo.podIndexer}
	repo.podIndexer = counted

	items, err := repo.ListSchedulingPods(context.Background())
	if err != nil || len(items) != 1 || items[0].UID != "uid-old" {
		t.Fatalf("initial list = %#v, %v", items, err)
	}
	if counted.indexCalls.Load() != 1 || counted.byIndexCalls.Load() != 0 {
		t.Fatalf("expected single Index() call and 0 ByIndex() calls, got Index=%d ByIndex=%d", counted.indexCalls.Load(), counted.byIndexCalls.Load())
	}

	// Rapidly replace ml/trainer-0 between assignment-indexed uid-old and resource-indexed uid-new.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			if i%2 == 0 {
				_ = counted.Update(newPod.DeepCopy())
			} else {
				_ = counted.Update(oldPod.DeepCopy())
			}
		}
		close(stop)
	}()
	for {
		select {
		case <-stop:
			wg.Wait()
			return
		default:
		}
		got, err := repo.ListSchedulingPods(context.Background())
		if err != nil {
			t.Fatalf("ListSchedulingPods: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("same-name recreated Pod appeared %d times in one list: %#v", len(got), got)
		}
	}
}

func TestSchedulingDetailUsesOneConsistentCatalogSnapshotAfterEvents(t *testing.T) {
	full := fullTestCatalogSnapshot(t)
	emptyLoaded := &devicecatalog.Snapshot{State: devicecatalog.StateLoaded}
	ascendPod := pendingVendorPod("ascend-detail", "uid-ascend-detail", "0/2 nodes are available: 2 Insufficient huawei.com/Ascend910B2.", corev1.ResourceList{
		"huawei.com/Ascend910B2": resource.MustParse("1"),
	})

	t.Run("key removed during event fetch returns 404", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		catalog := &mutableCatalog{current: full}
		repo := schedulingCatalogTestRepo(t, client, nil, catalog, ascendPod)
		client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
			catalog.set(emptyLoaded)
			return true, &corev1.EventList{}, nil
		})
		if _, err := repo.GetSchedulingPod(context.Background(), "ml", "ascend-detail", "uid-ascend-detail"); kratoserrors.FromError(err).Code != 404 {
			t.Fatalf("expected 404 after key removal during event fetch, got %v", err)
		}
	})

	t.Run("post-event eligibility and detail rendering share one snapshot", func(t *testing.T) {
		// Call 1 (pre-events) and Call 2 (post-events) see full; a hypothetical 3rd call would see emptyLoaded.
		scripted := &scriptedCatalog{snapshots: []*devicecatalog.Snapshot{full, full, emptyLoaded}}
		repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, scripted, ascendPod)
		// Reset counter after repo initialization's refreshSchedulingResources call.
		scripted.mu.Lock()
		scripted.calls = 0
		scripted.mu.Unlock()

		detail, err := repo.GetSchedulingPod(context.Background(), "ml", "ascend-detail", "uid-ascend-detail")
		if err != nil {
			t.Fatalf("GetSchedulingPod: %v", err)
		}
		if len(detail.Pod.Requests) != 1 || len(detail.Pod.Requests[0].Resources) != 1 || detail.Pod.Requests[0].Resources[0].Name != "huawei.com/Ascend910B2" {
			t.Fatalf("split-brain lost Ascend requests: %#v", detail.Pod.Requests)
		}
		if !reflect.DeepEqual(detail.Pod.ReasonCodes, []string{"ExtendedResourceUnavailable"}) || detail.Pod.ReasonSource != "kubernetes" {
			t.Fatalf("split-brain corrupted reasons: %v/%s", detail.Pod.ReasonCodes, detail.Pod.ReasonSource)
		}
		scripted.mu.Lock()
		calls := scripted.calls
		scripted.mu.Unlock()
		if calls != 2 {
			t.Fatalf("expected exactly 2 catalog Snapshot() reads (pre- and post-events), got %d", calls)
		}
	})
}

func TestSchedulingParserGrammarPreservesCountsAndBlocksTaintFalseMatches(t *testing.T) {
	defaults, err := schedulingResources(nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("taint value containing HAMi code never triggers HAMi memory shortage", func(t *testing.T) {
		for _, msg := range []string{
			"0/2 nodes are available: 2 node(s) had untolerated taint {lab.hami.io/block: CardInsufficientMemory}. preemption: 0/2 nodes are available: 2 Preemption is not helpful for scheduling.",
			"0/2 nodes are available: 2 node(s) had untolerated taint(s) that the pod didn't tolerate. preemption: 0/2 nodes are available: 2 Preemption is not helpful for scheduling.",
		} {
			parsed := parseSchedulingMessage(msg, "", defaults)
			if parsed.TotalNodes != 2 || parsed.ReasonSource != "kubernetes" || !reflect.DeepEqual(parsed.ReasonCodes, []string{"UntoleratedTaint"}) {
				t.Fatalf("taint msg %q parsed as %#v", msg, parsed)
			}
			if len(parsed.Breakdown) != 1 || parsed.Breakdown[0].NodeCount != 2 || parsed.Breakdown[0].Background {
				t.Fatalf("taint breakdown = %#v", parsed.Breakdown)
			}
		}
	})

	t.Run("fragmentation multi-reason keeps node count, matched numerator, and demotes CPU noise", func(t *testing.T) {
		msg := "0/50 nodes are available: 48 node unregistered, 2 1/8 AllocatedCardsInsufficientRequest, 7/8 CardInsufficientMemory. preemption: 0/50 nodes are available: 50 Preemption is not helpful for scheduling."
		parsed := parseSchedulingMessage(msg, "", defaults)
		if parsed.TotalNodes != 50 || parsed.ReasonSource != "hami" || parsed.HasUnrecognizedClause {
			t.Fatalf("unexpected header/source: %#v", parsed)
		}
		if len(parsed.Breakdown) != 3 {
			t.Fatalf("breakdown len = %d: %#v", len(parsed.Breakdown), parsed.Breakdown)
		}
		byCode := map[string]biz.SchedulingReasonBreakdown{}
		for _, b := range parsed.Breakdown {
			byCode[b.Code] = b
		}
		if unreg := byCode["NodeUnregistered"]; unreg.NodeCount != 48 || !unreg.Background {
			t.Fatalf("NodeUnregistered = %#v, want 48 background=true", unreg)
		}
		if alloc := byCode["AllocatedCardsInsufficientRequest"]; alloc.NodeCount != 2 || alloc.CardNumerator != 1 || alloc.CardDenominator != 8 || alloc.Background {
			t.Fatalf("AllocatedCardsInsufficientRequest = %#v, want 2 nodes 1/8 primary", alloc)
		}
		if mem := byCode["CardInsufficientMemory"]; mem.NodeCount != 2 || mem.CardNumerator != 7 || mem.CardDenominator != 8 || mem.Background {
			t.Fatalf("CardInsufficientMemory = %#v, want 2 nodes 7/8 primary", mem)
		}
	})

	t.Run("bare NodeInsufficientDevice stays primary alongside card failures and demotes unregistered nodes", func(t *testing.T) {
		// Upstream HAMi emits bare "NodeInsufficientDevice" (never "<k>/<n> NodeInsufficientDevice")
		// whenever a node has fewer physical cards of the requested vendor than requested.
		mixed := parseSchedulingMessage(
			"0/6 nodes are available: 2 8/8 CardInsufficientMemory, 4 NodeInsufficientDevice.", "",
			defaults,
		)
		if mixed.TotalNodes != 6 || mixed.ReasonSource != "hami" {
			t.Fatalf("mixed parsed = %#v", mixed)
		}
		var mem, bare *biz.SchedulingReasonBreakdown
		for i := range mixed.Breakdown {
			b := &mixed.Breakdown[i]
			switch b.Code {
			case "CardInsufficientMemory":
				mem = b
			case "NodeInsufficientDevice":
				bare = b
			}
		}
		if mem == nil || mem.NodeCount != 2 || mem.CardNumerator != 8 || mem.CardDenominator != 8 || mem.Background {
			t.Fatalf("CardInsufficientMemory = %#v", mem)
		}
		if bare == nil || bare.NodeCount != 4 || bare.CardNumerator != 0 || bare.Background {
			t.Fatalf("bare NodeInsufficientDevice must stay primary, got %#v", bare)
		}

		withUnreg := parseSchedulingMessage(
			"0/12 nodes are available: 8 node unregistered, 4 NodeInsufficientDevice.", "",
			defaults,
		)
		var bareOnly, bgUnreg *biz.SchedulingReasonBreakdown
		for i := range withUnreg.Breakdown {
			b := &withUnreg.Breakdown[i]
			switch b.Code {
			case "NodeInsufficientDevice":
				bareOnly = b
			case "NodeUnregistered":
				bgUnreg = b
			}
		}
		if bareOnly == nil || bareOnly.NodeCount != 4 || bareOnly.Background {
			t.Fatalf("bare NodeInsufficientDevice = %#v", bareOnly)
		}
		if bgUnreg == nil || bgUnreg.NodeCount != 8 || !bgUnreg.Background {
			t.Fatalf("node unregistered must fold behind bare NodeInsufficientDevice, got %#v", bgUnreg)
		}
	})

	t.Run("newly supported HAMi bare phrases and Metax codes", func(t *testing.T) {
		for _, tc := range []struct {
			msg  string
			code string
		}{
			{"0/4 nodes are available: 4 node unregistered.", "NodeUnregistered"},
			{"0/2 nodes are available: 2 node usage unavailable.", "NodeUsageUnavailable"},
			{"0/3 nodes are available: 3 Device type not found.", "DeviceTypeNotFound"},
			{"0/1 nodes are available: 1 core limit out of range.", "CoreLimitOutOfRange"},
			{"0/1 nodes are available: 1 1/8 CardUnhealthy.", "CardUnhealthy"},
			{"0/1 nodes are available: 1 2/8 CardAppClassMismatch.", "CardAppClassMismatch"},
			{"0/1 nodes are available: 1 3/8 CardQosPolicyMismatch.", "CardQosPolicyMismatch"},
		} {
			parsed := parseSchedulingMessage(tc.msg, "", defaults)
			if parsed.ReasonSource != "hami" || !reflect.DeepEqual(parsed.ReasonCodes, []string{tc.code}) {
				t.Fatalf("%q => %#v, want %s", tc.msg, parsed, tc.code)
			}
		}
	})

	t.Run("partial unrecognized tail sets HasUnrecognizedClause", func(t *testing.T) {
		parsed := parseSchedulingMessage("0/3 nodes are available: 2 8/8 CardInsufficientMemory, 1 custom filter rejected pod.", "", defaults)
		if !parsed.HasUnrecognizedClause || !reflect.DeepEqual(parsed.ReasonCodes, []string{"CardInsufficientMemory"}) {
			t.Fatalf("parsed = %#v", parsed)
		}
	})

	t.Run("Kubernetes 1.34 PostFilter no new claims to deallocate preserves final clause", func(t *testing.T) {
		for _, tc := range []struct {
			msg  string
			code string
		}{
			{"0/1 nodes are available: 1 1/1 CardInsufficientMemory. no new claims to deallocate, preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling.", "CardInsufficientMemory"},
			{"0/1 nodes are available: 1 Insufficient cpu. no new claims to deallocate, preemption: 0/1 nodes are available: 1 Preemption is not helpful for scheduling.", "InsufficientCPU"},
		} {
			parsed := parseSchedulingMessage(tc.msg, "", defaults)
			if parsed.HasUnrecognizedClause || !reflect.DeepEqual(parsed.ReasonCodes, []string{tc.code}) {
				t.Fatalf("%q => %#v, want [%s] without unrecognized clause", tc.msg, parsed, tc.code)
			}
		}

		// Real captured 113-node DeviceLab K8s 1.34 message.
		captured := "0/113 nodes are available: 1 8/8 CardNotHealth, 1 node unregistered, 1 node(s) were unschedulable, 17 8/8 CardInsufficientMemory, 2 node(s) had untolerated taint(s), 91 node(s) didn't match Pod's node affinity/selector. no new claims to deallocate, preemption: 0/113 nodes are available: 19 No preemption victims found for incoming pod, 94 Preemption is not helpful for scheduling."
		parsed := parseSchedulingMessage(captured, "", defaults)
		if parsed.TotalNodes != 113 || parsed.HasUnrecognizedClause || parsed.ReasonSource != "mixed" {
			t.Fatalf("captured K8s 1.34 message parsed unexpectedly: %#v", parsed)
		}
		if len(parsed.Breakdown) != 6 {
			t.Fatalf("expected 6 breakdown clauses, got %d: %#v", len(parsed.Breakdown), parsed.Breakdown)
		}
	})

	t.Run("separate HAMi node groups get distinct ClauseGroup so cross-group pairing cannot happen", func(t *testing.T) {
		msg := "0/3 nodes are available: 1 1/8 AllocatedCardsInsufficientRequest, 7/8 CardTypeMismatch, 2 8/8 CardInsufficientMemory."
		parsed := parseSchedulingMessage(msg, "", defaults)
		if len(parsed.Breakdown) != 3 {
			t.Fatalf("breakdown = %#v", parsed.Breakdown)
		}
		byCode := map[string]biz.SchedulingReasonBreakdown{}
		for _, b := range parsed.Breakdown {
			byCode[b.Code] = b
		}
		frag := byCode["AllocatedCardsInsufficientRequest"]
		model := byCode["CardTypeMismatch"]
		mem := byCode["CardInsufficientMemory"]
		if frag.ClauseGroup == 0 || frag.ClauseGroup != model.ClauseGroup {
			t.Fatalf("expected frag & model to share non-zero ClauseGroup: frag=%#v model=%#v", frag, model)
		}
		if mem.ClauseGroup == frag.ClauseGroup {
			t.Fatalf("distinct node group must not share ClauseGroup with frag: frag=%#v mem=%#v", frag, mem)
		}
	})
}

func TestSchedulingLimitsTakePrecedenceOverRequests(t *testing.T) {
	r := schedulingTestRepo(t, fake.NewSimpleClientset())
	pod := schedulingTestPod("limits-first", "uid-limits")
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			"nvidia.com/gpu":    resource.MustParse("1"),
			"nvidia.com/gpumem": resource.MustParse("24576"),
		},
		Requests: corev1.ResourceList{
			"nvidia.com/gpu":      resource.MustParse("1"),
			"nvidia.com/gpumem":   resource.MustParse("12288"),
			"nvidia.com/gpucores": resource.MustParse("30"),
		},
	}
	got := r.schedulingPod(pod)
	vals := map[string]string{}
	for _, res := range got.Requests[0].Resources {
		vals[res.Name] = res.Value
	}
	if vals["nvidia.com/gpumem"] != "24576" || vals["nvidia.com/gpucores"] != "30" || vals["nvidia.com/gpu"] != "1" {
		t.Fatalf("expected Limits precedence with Requests fallback, got %+v", vals)
	}
}

func TestSchedulingConstraintsCaptureAllVendorAnnotations(t *testing.T) {
	r := schedulingTestRepo(t, fake.NewSimpleClientset())
	pod := schedulingTestPod("constraints", "uid-constraints")
	pod.Annotations = map[string]string{
		"nvidia.com/vgpu-mode":            "mig",
		"huawei.com/vnpu-mode":            "hami-core",
		"hygon.com/use-dcutype":           "K100",
		"cambricon.com/use-mlutype":       "MLU370",
		"amd.com/use-gpu-uuid":            "AMD-0",
		"metax-tech.com/sgpu-qos-policy":  "best-effort",
		"metax-tech.com/sgpu-app-class":   "online",
		"hami.io/use-Ascend910B3-uuid":    "npu-0",
		"hami.io/no-use-Ascend910B3-uuid": "npu-1",
		"hami.io/numa-alignment":          "true",
		"unrelated.io/ignored":            "nope",
	}
	got := r.schedulingPod(pod)
	found := map[string]string{}
	for _, c := range got.Constraints {
		found[c.Name] = c.Value
	}
	for _, want := range []string{
		"nvidia.com/vgpu-mode", "huawei.com/vnpu-mode", "hygon.com/use-dcutype",
		"cambricon.com/use-mlutype", "amd.com/use-gpu-uuid",
		"metax-tech.com/sgpu-qos-policy", "metax-tech.com/sgpu-app-class",
		"hami.io/use-Ascend910B3-uuid", "hami.io/no-use-Ascend910B3-uuid",
		"hami.io/numa-alignment",
	} {
		if found[want] == "" {
			t.Fatalf("missing constraint %q in %+v", want, found)
		}
	}
	if _, leaked := found["unrelated.io/ignored"]; leaked {
		t.Fatalf("unexpected unrelated annotation captured: %+v", found)
	}
}

func TestSchedulingBindPhaseBindingFailedAndLastFeedbackAt(t *testing.T) {
	tFilter := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	tBindFail := time.Date(2026, 12, 7, 10, 0, 12, 0, time.UTC)
	tCond := time.Date(2026, 12, 7, 9, 55, 0, 0, time.UTC)

	t.Run("unbound Pod with active trusted BindingFailed keeps LastFeedbackAt on FilteringFailed/FailedScheduling and ignores unrelated sources", func(t *testing.T) {
		p := schedulingTestPod("bind-stuck", "uid-bind-stuck")
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations: "gpu-02",
			util.AssignedTimeAnnotations: strconv.FormatInt(tFilter.Add(time.Second).Unix(), 10),
			util.BindPhaseAnnotation:     "allocating",
		}
		p.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Message: "0/2 nodes are available: 2 binding rejected.", LastTransitionTime: metav1.NewTime(tCond),
		}}
		client := fake.NewSimpleClientset(&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "dev", UID: "ev-1"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-bind-stuck"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "FilteringFailed", Type: corev1.EventTypeWarning,
			Message:       "2 nodes CardInsufficientMemory(gpu-01,gpu-02)",
			LastTimestamp: metav1.NewTime(tFilter),
		}, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e-rogue", Namespace: "dev", UID: "ev-rogue"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-bind-stuck"},
			Source:         corev1.EventSource{Component: "unrelated-controller"},
			Reason:         "FailedScheduling", Type: corev1.EventTypeWarning,
			Message:       "rogue event",
			LastTimestamp: metav1.NewTime(tFilter.Add(time.Minute)),
		}, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e2", Namespace: "dev", UID: "ev-2"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-bind-stuck"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "BindingFailed", Type: corev1.EventTypeWarning,
			Message:       "node gpu-02 lock conflict",
			LastTimestamp: metav1.NewTime(tBindFail),
		})
		r := schedulingTestRepo(t, client, p)
		detail, err := r.GetSchedulingPod(context.Background(), "dev", "bind-stuck", "uid-bind-stuck")
		if err != nil {
			t.Fatal(err)
		}
		if detail.Pod.PreallocatedNode != "gpu-02" || detail.Pod.BindPhase != "allocating" {
			t.Fatalf("preallocated/bindPhase = %q/%q", detail.Pod.PreallocatedNode, detail.Pod.BindPhase)
		}
		// LastFeedbackAt reflects trusted FilteringFailed (10:00), NOT unrelated-controller or BindingFailed.
		if !detail.Pod.LastFeedbackAt.Equal(tFilter) {
			t.Fatalf("LastFeedbackAt = %v, want trusted FilteringFailed %v", detail.Pod.LastFeedbackAt, tFilter)
		}
		if !detail.Pod.BindFailureAt.Equal(tBindFail) || detail.Pod.BindFailureMessage != "node gpu-02 lock conflict" {
			t.Fatalf("BindFailure = %v / %q", detail.Pod.BindFailureAt, detail.Pod.BindFailureMessage)
		}

		// Unrelated BindingFailed on a NoFeedback Pod must NOT fabricate bindFailureAt.
		noFb := schedulingTestPod("no-fb", "uid-no-fb")
		noFb.Spec.SchedulerName = "custom-scheduler"
		c2 := fake.NewSimpleClientset(&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e-rogue-bind", Namespace: "dev", UID: "ev-rb"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-no-fb"},
			Source:         corev1.EventSource{Component: "unrelated-controller"},
			Reason:         "BindingFailed", Type: corev1.EventTypeWarning,
			Message:       "unrelated controller event",
			LastTimestamp: metav1.NewTime(tBindFail),
		})
		r2 := schedulingTestRepo(t, c2, noFb)
		d2, err := r2.GetSchedulingPod(context.Background(), "dev", "no-fb", "uid-no-fb")
		if err != nil {
			t.Fatal(err)
		}
		if !d2.Pod.BindFailureAt.IsZero() || !d2.Pod.LastFeedbackAt.IsZero() {
			t.Fatalf("unrelated controller poisoned NoFeedback Pod: %#v", d2.Pod)
		}

		// Renamed HAMi extender ("gpu-extender") behind default-scheduler is corroborated
		// by native FailedScheduling from default-scheduler and preserves BindingFailed.
		extPod := schedulingTestPod("ext-bind", "uid-ext-bind")
		extPod.Spec.SchedulerName = corev1.DefaultSchedulerName
		tExtBind := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		tExtFail := time.Date(2026, 12, 7, 9, 0, 1, 0, time.UTC)
		c3 := fake.NewSimpleClientset(&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e-ext-bind", Namespace: "dev", UID: "ev-eb"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-ext-bind"},
			Source:         corev1.EventSource{Component: "gpu-extender"},
			Reason:         "BindingFailed", Type: corev1.EventTypeWarning,
			Message:       "node gpu-02 lock conflict",
			LastTimestamp: metav1.NewTime(tExtBind),
		}, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e-ext-fs", Namespace: "dev", UID: "ev-efs"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-ext-bind"},
			Source:         corev1.EventSource{Component: corev1.DefaultSchedulerName},
			Reason:         "FailedScheduling", Type: corev1.EventTypeWarning,
			Message:       "0/2 nodes are available: binding rejected.",
			LastTimestamp: metav1.NewTime(tExtFail),
		})
		r3 := schedulingTestRepo(t, c3, extPod)
		d3, err := r3.GetSchedulingPod(context.Background(), "dev", "ext-bind", "uid-ext-bind")
		if err != nil {
			t.Fatal(err)
		}
		if !d3.Pod.LastFeedbackAt.Equal(tExtFail) {
			t.Fatalf("LastFeedbackAt = %v, want %v", d3.Pod.LastFeedbackAt, tExtFail)
		}
		if !d3.Pod.BindFailureAt.Equal(tExtBind) || d3.Pod.BindFailureMessage != "node gpu-02 lock conflict" {
			t.Fatalf("renamed HAMi extender lost bind diagnostics: %v / %q", d3.Pod.BindFailureAt, d3.Pod.BindFailureMessage)
		}
	})

	t.Run("bound Pod suppresses historical BindingFailed while preserving bind-phase", func(t *testing.T) {
		p := schedulingTestPod("allocating", "uid-allocating")
		p.Spec.NodeName = "gpu-02"
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations: "gpu-02",
			util.BindPhaseAnnotation:     "allocating",
		}
		client := fake.NewSimpleClientset(&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e-old", Namespace: "dev", UID: "ev-old"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-allocating"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "BindingFailed", Type: corev1.EventTypeWarning,
			Message:       "old lock conflict",
			LastTimestamp: metav1.NewTime(tBindFail),
		})
		r := schedulingTestRepo(t, client, p)
		detail, err := r.GetSchedulingPod(context.Background(), "dev", "allocating", "uid-allocating")
		if err != nil {
			t.Fatal(err)
		}
		if detail.Pod.Stage != "bound" || detail.Pod.BindPhase != "allocating" {
			t.Fatalf("bound allocating = %#v", detail.Pod)
		}
		if !detail.Pod.BindFailureAt.IsZero() || detail.Pod.BindFailureMessage != "" {
			t.Fatalf("historical BindingFailed leaked onto bound Pod: %#v", detail.Pod)
		}
	})

	t.Run("events forbidden keeps LastFeedbackAt zero instead of faking with TransitionAt", func(t *testing.T) {
		p := schedulingTestPod("no-events", "uid-no-events")
		p.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Message: "0/2 nodes are available: 2 8/8 CardInsufficientMemory.", LastTransitionTime: metav1.NewTime(tCond),
		}}
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", fmt.Errorf("denied"))
		})
		r := schedulingTestRepo(t, client, p)
		detail, err := r.GetSchedulingPod(context.Background(), "dev", "no-events", "uid-no-events")
		if err != nil {
			t.Fatal(err)
		}
		if detail.Events.Status != "forbidden" || !detail.Pod.LastFeedbackAt.IsZero() {
			t.Fatalf("expected forbidden with zero LastFeedbackAt, got status=%s lastFeedback=%v", detail.Events.Status, detail.Pod.LastFeedbackAt)
		}
	})
}

func TestSchedulingNativeGPUShortageNotPlatformFault(t *testing.T) {
	// Native NVIDIA device plugin nodes without HAMi annotations running default-scheduler
	// must report standard Kubernetes ExtendedResourceUnavailable, never a platform fault.
	nativePod := schedulingTestPod("native-gpu", "uid-native-gpu")
	nativePod.Spec.SchedulerName = "default-scheduler"
	nativePod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
	}
	nativePod.Status.Conditions = []corev1.PodCondition{{
		Type:    corev1.PodScheduled,
		Status:  corev1.ConditionFalse,
		Reason:  "Unschedulable",
		Message: "0/1 nodes are available: 1 Insufficient nvidia.com/gpu.",
	}}

	r := schedulingTestRepo(t, fake.NewSimpleClientset(), nativePod)
	got := r.schedulingPod(nativePod)
	if got.Stage != "waiting" {
		t.Fatalf("stage=%q, want waiting", got.Stage)
	}
	if got.ReasonSource != "kubernetes" {
		t.Fatalf("reasonSource=%q, want kubernetes", got.ReasonSource)
	}
	if !reflect.DeepEqual(got.ReasonCodes, []string{"ExtendedResourceUnavailable"}) {
		t.Fatalf("reasonCodes=%v, want [ExtendedResourceUnavailable]", got.ReasonCodes)
	}
	if len(got.ReasonBreakdown) != 1 || got.ReasonBreakdown[0].Code != "ExtendedResourceUnavailable" || got.ReasonBreakdown[0].ResourceName != "nvidia.com/gpu" {
		t.Fatalf("unexpected breakdown: %+v", got.ReasonBreakdown)
	}

	// Custom extended resource stays conservative and preserves resource name.
	catalog := &mutableCatalog{current: fullTestCatalogSnapshot(t)}
	customPod := pendingVendorPod("custom-pending", "uid-custom", "0/2 nodes are available: 2 Insufficient example.com/gpu.", corev1.ResourceList{
		"example.com/gpu": resource.MustParse("1"),
	})
	rCustom := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), &conf.Scheduling{ResourceNames: []string{"example.com/gpu"}}, catalog, customPod)
	gotCustom := rCustom.schedulingPod(customPod)
	if gotCustom.Stage != "waiting" || gotCustom.ReasonSource != "kubernetes" || !reflect.DeepEqual(gotCustom.ReasonCodes, []string{"ExtendedResourceUnavailable"}) {
		t.Fatalf("unexpected custom resource diagnosis: %+v", gotCustom)
	}
}

func TestObserveTargetNodeAndNodeLockEvidence(t *testing.T) {
	baseTime := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	nodeBirth := baseTime.Add(15 * time.Minute)
	lockTime := nodeBirth.Add(2 * time.Minute)

	addNodes := func(t *testing.T, r *podRepo, nodes ...*corev1.Node) {
		t.Helper()
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		for _, n := range nodes {
			if err := indexer.Add(n); err != nil {
				t.Fatal(err)
			}
		}
		r.nodeLister = listers.NewNodeLister(indexer)
	}

	holderPod := schedulingTestPod("busy-pod", "uid-busy")
	holderPod.Namespace = "ai"
	holderPod.CreationTimestamp = metav1.NewTime(nodeBirth.Add(time.Minute))

	nodeLive := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gpu-02",
			UID:               "uid-node-gpu-02",
			CreationTimestamp: metav1.NewTime(nodeBirth),
			Annotations:       map[string]string{hamiNodeLockAnnotation: lockTime.Format(time.RFC3339) + ",ai,busy-pod"},
		},
	}
	nodeDangling := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gpu-03",
			UID:               "uid-node-gpu-03",
			CreationTimestamp: metav1.NewTime(nodeBirth),
			Annotations:       map[string]string{hamiNodeLockAnnotation: lockTime.Format(time.RFC3339) + ",ai,gone-pod"},
		},
	}
	nodeLegacy := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gpu-04",
			UID:               "uid-node-gpu-04",
			CreationTimestamp: metav1.NewTime(nodeBirth),
			Annotations:       map[string]string{hamiNodeLockAnnotation: lockTime.Format(time.RFC3339)},
		},
	}

	r := schedulingTestRepo(t, fake.NewSimpleClientset(), holderPod)
	addNodes(t, r, nodeLive, nodeDangling, nodeLegacy)

	waiterRaw := schedulingTestPod("waiter", "uid-waiter")
	waiterRaw.Namespace = "ai"
	waiterRaw.CreationTimestamp = metav1.NewTime(nodeBirth.Add(time.Minute))

	// 1. Preallocated bind-failed Pod reads verifiable node UID and live holder status.
	uid, lock := r.observeTargetNodeEvidence(waiterRaw, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "waiting",
		PreallocatedNode: "gpu-02", BindPhase: "allocating", BindFailureAt: lockTime,
	})
	if uid != "uid-node-gpu-02" || lock == nil || lock.HolderStatus != "present" || lock.IsSelfPod || !lock.LockedAt.Equal(lockTime) {
		t.Fatalf("unexpected live lock observation: uid=%q lock=%+v", uid, lock)
	}

	// 2. Dangling holder Pod is flagged as not_found.
	uid, lock = r.observeTargetNodeEvidence(waiterRaw, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "waiting",
		PreallocatedNode: "gpu-03", BindFailureAt: lockTime,
	})
	if uid != "uid-node-gpu-03" || lock == nil || lock.HolderStatus != "not_found" {
		t.Fatalf("expected not_found holder, got uid=%q lock=%+v", uid, lock)
	}

	// 3. Self Pod holder verified by UID + creation time sets IsSelfPod=true.
	holderBound := holderPod.DeepCopy()
	holderBound.Spec.NodeName = "gpu-02"
	_, lock = r.observeTargetNodeEvidence(holderBound, &biz.SchedulingPod{
		Name: "busy-pod", Namespace: "ai", Stage: "bound", NodeName: "gpu-02", BindPhase: "allocating",
	})
	if lock == nil || !lock.IsSelfPod || lock.HolderStatus != "present" {
		t.Fatalf("expected self pod lock, got %+v", lock)
	}

	// 4. Legacy timestamp-only lock leaves holder fields empty.
	_, lock = r.observeTargetNodeEvidence(waiterRaw, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "waiting", PreallocatedNode: "gpu-04",
	})
	if lock == nil || !lock.LockedAt.Equal(lockTime) || lock.HolderStatus != "" || lock.HolderPodName != "" {
		t.Fatalf("unexpected legacy lock: %+v", lock)
	}

	// 5. Normal bound+success Pod resolves TargetNodeUID without attaching lock noise.
	okBound := waiterRaw.DeepCopy()
	okBound.Spec.NodeName = "gpu-02"
	uid, lock = r.observeTargetNodeEvidence(okBound, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "bound", NodeName: "gpu-02", BindPhase: "success",
	})
	if uid != "uid-node-gpu-02" || lock != nil {
		t.Fatalf("bound success pod should resolve uid without node lock: uid=%q lock=%+v", uid, lock)
	}

	// 6. Historical event message naming gpu-02 without live NodeName/PreallocatedNode must NOT attach live lock.
	uid, lock = r.observeTargetNodeEvidence(waiterRaw, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "waiting",
		BindFailureAt: lockTime, BindFailureMessage: "node gpu-02 has been locked within 5 minutes",
	})
	if uid != "" || lock != nil {
		t.Fatalf("must not infer live node identity from historical event text: uid=%q lock=%+v", uid, lock)
	}

	// 7. Missing podLister reports holder_status="unreadable" (explicit evidence gap).
	rNoPods := &podRepo{nodeLister: r.nodeLister}
	_, lock = rNoPods.observeTargetNodeEvidence(waiterRaw, &biz.SchedulingPod{
		Name: "waiter", Namespace: "ai", Stage: "waiting", PreallocatedNode: "gpu-02",
	})
	if lock == nil || lock.HolderStatus != "unreadable" {
		t.Fatalf("expected unreadable holder status when podLister is unavailable, got %+v", lock)
	}

	// 8. End-to-end GetSchedulingPod identity regressions across node/Pod recreation.
	const replacementName = "gpu-recreated"
	const replacementUID = "replacement-node-uid"
	boundPod := func(name, uid string, createdAt, scheduledAt time.Time, phase string) *corev1.Pod {
		p := schedulingTestPod(name, uid)
		p.CreationTimestamp = metav1.NewTime(createdAt)
		p.Spec.NodeName = replacementName
		p.Annotations = map[string]string{util.BindPhaseAnnotation: phase}
		p.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(scheduledAt),
		}}
		return p
	}
	repoWithReplacement := func(t *testing.T, p *corev1.Pod, bornAt time.Time, lockValue string) *podRepo {
		t.Helper()
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:              replacementName,
			UID:               replacementUID,
			CreationTimestamp: metav1.NewTime(bornAt),
		}}
		if lockValue != "" {
			node.Annotations = map[string]string{hamiNodeLockAnnotation: lockValue}
		}
		repo := schedulingTestRepo(t, fake.NewSimpleClientset(node), p)
		addNodes(t, repo, node)
		return repo
	}
	getDetail := func(t *testing.T, repo *podRepo, p *corev1.Pod) *biz.SchedulingDetail {
		t.Helper()
		detail, err := repo.GetSchedulingPod(context.Background(), p.Namespace, p.Name, string(p.UID))
		if err != nil {
			t.Fatal(err)
		}
		return detail
	}

	t.Run("pod scheduled before replacement node existed omits replacement UID and lock", func(t *testing.T) {
		p := boundPod("old-bound", "uid-old-bound", baseTime, baseTime.Add(2*time.Minute), "allocating")
		repo := repoWithReplacement(t, p, nodeBirth, lockTime.Format(time.RFC3339)+",dev,new-lock-holder")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "" || detail.NodeLock != nil {
			t.Fatalf("expected unverified replacement node to omit UID and lock, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
	})

	t.Run("pod preallocated before replacement node existed omits replacement UID and lock", func(t *testing.T) {
		p := schedulingTestPod("old-prealloc", "uid-old-prealloc")
		p.CreationTimestamp = metav1.NewTime(baseTime)
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations: replacementName,
			util.BindPhaseAnnotation:     "allocating",
			"hami.io/vgpu-time":          strconv.FormatInt(baseTime.Add(2*time.Minute).Unix(), 10),
		}
		repo := repoWithReplacement(t, p, nodeBirth, lockTime.Format(time.RFC3339)+",dev,new-lock-holder")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "" || detail.NodeLock != nil {
			t.Fatalf("expected stale preallocation before replacement node birth to omit UID and lock, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
	})

	t.Run("pod created earlier but validly bound after replacement node birth keeps current UID", func(t *testing.T) {
		p := boundPod("late-bound", "uid-late-bound", baseTime, nodeBirth.Add(3*time.Minute), "success")
		repo := repoWithReplacement(t, p, nodeBirth, "")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "replacement-node-uid" || detail.NodeLock != nil {
			t.Fatalf("expected valid post-replacement bind to resolve current UID without lock, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
	})

	t.Run("lock written before recreated same-name pod existed is marked replaced and never self", func(t *testing.T) {
		p := boundPod("reused-holder-name", "uid-new-pod", nodeBirth.Add(5*time.Minute), nodeBirth.Add(6*time.Minute), "allocating")
		olderLockAt := nodeBirth.Add(3*time.Minute + 30*time.Second)
		repo := repoWithReplacement(t, p, nodeBirth, olderLockAt.Format(time.RFC3339)+",dev,reused-holder-name")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "replacement-node-uid" || detail.NodeLock == nil {
			t.Fatalf("expected valid node UID and live lock annotation, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
		if detail.NodeLock.IsSelfPod || detail.NodeLock.HolderStatus != "replaced" {
			t.Fatalf("expected replaced holder status and IsSelfPod=false, got %+v", detail.NodeLock)
		}
		if detail.NodeLock.HolderNamespace != "dev" || detail.NodeLock.HolderPodName != "reused-holder-name" {
			t.Fatalf("expected verbatim holder name preserved, got %+v", detail.NodeLock)
		}
	})

	t.Run("same-second lock and recreated same-name pod stays ambiguous (unreadable, never self)", func(t *testing.T) {
		sameSec := nodeBirth.Add(4 * time.Minute).Truncate(time.Second)
		p := boundPod("same-sec-holder", "uid-same-sec-new", sameSec, sameSec.Add(time.Second), "allocating")
		repo := repoWithReplacement(t, p, nodeBirth, sameSec.Format(time.RFC3339)+",dev,same-sec-holder")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "replacement-node-uid" || detail.NodeLock == nil {
			t.Fatalf("expected valid node UID and live lock annotation, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
		if detail.NodeLock.IsSelfPod || detail.NodeLock.HolderStatus != "unreadable" {
			t.Fatalf("same-second lock vs pod creation must stay unreadable and IsSelfPod=false, got %+v", detail.NodeLock)
		}
		if detail.NodeLock.HolderNamespace != "dev" || detail.NodeLock.HolderPodName != "same-sec-holder" {
			t.Fatalf("expected verbatim holder name preserved, got %+v", detail.NodeLock)
		}
	})

	t.Run("same-second bind and replacement node creation omits ambiguous UID and lock", func(t *testing.T) {
		sameSec := nodeBirth.Truncate(time.Second)
		p := boundPod("same-sec-bound", "uid-same-sec-bound", sameSec.Add(-time.Minute), sameSec, "allocating")
		repo := repoWithReplacement(t, p, sameSec, sameSec.Add(2*time.Second).Format(time.RFC3339)+",dev,other-holder")
		repo.facts = podfacts.NewLedger()
		repo.factsCatalog = &mutableCatalog{current: fullTestCatalogSnapshot(t)}
		// Also populate r.facts as NewPodRepo's initial cold LIST does via syncPodFacts,
		// ensuring cached facts.NodeAssignment cannot bypass the same-second guard.
		repo.syncPodFacts(p, nil)
		if cached := repo.facts.NodeAssignment(p.UID).UID; cached != replacementUID {
			t.Fatalf("expected cold-LIST syncPodFacts to cache replacement UID %q, got %q", replacementUID, cached)
		}
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "" || detail.NodeLock != nil {
			t.Fatalf("same-second bind vs replacement node creation (even after syncPodFacts) must omit ambiguous UID and lock, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
	})

	t.Run("cross-second bind after replacement node birth (+1s) still resolves current UID", func(t *testing.T) {
		sameSec := nodeBirth.Truncate(time.Second)
		p := boundPod("next-sec-bound", "uid-next-sec-bound", sameSec.Add(-time.Minute), sameSec.Add(time.Second), "success")
		repo := repoWithReplacement(t, p, sameSec, "")
		detail := getDetail(t, repo, p)
		if detail.TargetNodeUID != "replacement-node-uid" || detail.NodeLock != nil {
			t.Fatalf("cross-second (+1s) post-replacement bind must resolve current UID, got uid=%q lock=%+v", detail.TargetNodeUID, detail.NodeLock)
		}
	})
}

func TestSchedulingParserRealHAMiIssueGaps(t *testing.T) {
	resources := defaultSchedulingResourceMap

	t.Run("Extender RPC timeout distinguishes HAMi vs unrelated third-party extender without taint false match", func(t *testing.T) {
		for _, tc := range []struct {
			msg           string
			schedulerName string
			wantSource    string
		}{
			{`Post "https://127.0.0.1:443/filter": context deadline exceeded`, "hami-scheduler", "hami"},
			{`Post "http://hami-scheduler.kube-system.svc:443/filter": dial tcp 10.96.0.10:443: connect: connection refused`, "default-scheduler", "hami"},
			{`error calling extender hami-scheduler: context deadline exceeded`, "default-scheduler", "hami"},
			{`Post "https://storage-extender.svc:8443/filter": context deadline exceeded`, "hami-scheduler", "kubernetes"},
			{`Post "https://storage-extender.hami-system.svc:8443/filter": context deadline exceeded`, "default-scheduler", "kubernetes"},
			{`Post "http://127.0.0.1:23000/storage/filter": context deadline exceeded`, "hami-scheduler", "kubernetes"},
			{`0/4 nodes are available: 4 Post "https://other-extender.svc:443/filter": unexpected status code 503.`, "default-scheduler", "kubernetes"},
		} {
			parsed := parseSchedulingMessage(tc.msg, tc.schedulerName, resources)
			if len(parsed.ReasonCodes) != 1 || parsed.ReasonCodes[0] != "ExtenderUnavailable" || parsed.ReasonSource != tc.wantSource {
				t.Fatalf("msg=%q sched=%q -> codes=%v source=%q, want [ExtenderUnavailable] %s", tc.msg, tc.schedulerName, parsed.ReasonCodes, parsed.ReasonSource, tc.wantSource)
			}
		}
		taintTrap := parseSchedulingMessage(`0/2 nodes are available: 2 node(s) had untolerated taint {lab.hami.io/block: error calling extender}.`, "", resources)
		if len(taintTrap.ReasonCodes) != 1 || taintTrap.ReasonCodes[0] != "UntoleratedTaint" || taintTrap.ReasonSource != "kubernetes" {
			t.Fatalf("taint trap misclassified: codes=%v source=%q", taintTrap.ReasonCodes, taintTrap.ReasonSource)
		}
	})

	t.Run("zero nodes available, topology spread, NotReady (including K8s v1.34 taint), and ephemeral-storage parse cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			msg  string
			want string
		}{
			{"0/0 nodes are available: preemption: 0/0 nodes are available: 0 Preemption is not helpful for scheduling.", "NoNodesAvailable"},
			{"0/0 nodes are available.", "NoNodesAvailable"},
			{"no nodes available to schedule pods", "NoNodesAvailable"},
			{"0/3 nodes are available: 3 node(s) didn't match pod topology spread constraints.", "TopologySpread"},
			{"0/2 nodes are available: 2 node(s) were not ready.", "NodeNotReady"},
			{"0/1 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/not-ready: }.", "NodeNotReady"},
			{"0/1 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/unreachable: }.", "NodeNotReady"},
			{"0/1 nodes are available: 1 node(s) had untolerated taint {lab.hami.io/block: node.kubernetes.io/not-ready}.", "UntoleratedTaint"},
			{"0/2 nodes are available: 2 Insufficient ephemeral-storage.", "InsufficientEphemeralStorage"},
		} {
			parsed := parseSchedulingMessage(tc.msg, "", resources)
			if len(parsed.ReasonCodes) != 1 || parsed.ReasonCodes[0] != tc.want || parsed.ReasonSource != "kubernetes" {
				t.Fatalf("msg=%q -> codes=%v source=%q, want [%s] kubernetes", tc.msg, parsed.ReasonCodes, parsed.ReasonSource, tc.want)
			}
		}
	})
}

func TestUnexpectedAdmissionErrorAndNumaRefitSurfacing(t *testing.T) {
	tStart := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	tBindFailA := time.Date(2026, 12, 7, 10, 0, 1, 0, time.UTC)
	tBindSucceedB := time.Date(2026, 12, 7, 10, 0, 3, 0, time.UTC)
	tEvent := time.Date(2026, 12, 7, 10, 0, 5, 0, time.UTC)

	admitFail := schedulingTestPod("admit-fail", "uid-admit-fail")
	admitFail.Spec.NodeName = "gpu-01"
	admitFail.Spec.SchedulerName = corev1.DefaultSchedulerName
	admitFail.Status = corev1.PodStatus{
		Phase:     corev1.PodFailed,
		Reason:    "UnexpectedAdmissionError",
		Message:   "Allocate failed due to rpc error: code = Unknown desc = no binding pod found on node gpu-01, which is unexpected",
		StartTime: &metav1.Time{Time: tStart},
	}

	memMgrFail := schedulingTestPod("memmgr-fail", "uid-memmgr-fail")
	memMgrFail.Spec.NodeName = "gpu-01"
	memMgrFail.Status = corev1.PodStatus{
		Phase:     corev1.PodFailed,
		Reason:    "UnexpectedAdmissionError",
		Message:   "Allocate failed due to [memorymanager]: unable to satisfy guaranteed memory request",
		StartTime: &metav1.Time{Time: tStart},
	}

	sriovFail := schedulingTestPod("sriov-fail", "uid-sriov-fail")
	sriovFail.Spec.NodeName = "gpu-01"
	sriovFail.Status = corev1.PodStatus{
		Phase:     corev1.PodFailed,
		Reason:    "UnexpectedAdmissionError",
		Message:   "Allocate failed due to unknown Device Plugin intel.com/sriov_netdevice, which is unexpected",
		StartTime: &metav1.Time{Time: tStart},
	}

	preemptFail := schedulingTestPod("preempt-fail", "uid-preempt-fail")
	preemptFail.Spec.NodeName = "gpu-01"
	preemptFail.Status = corev1.PodStatus{
		Phase:     corev1.PodFailed,
		Reason:    "UnexpectedAdmissionError",
		Message:   "Pod was rejected as the node had insufficient resource nvidia.com/gpu after preemption",
		StartTime: &metav1.Time{Time: tStart},
	}

	normalFail := schedulingTestPod("normal-fail", "uid-normal-fail")
	normalFail.Spec.NodeName = "gpu-01"
	normalFail.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}

	numaRefitPod := schedulingTestPod("numa-refit-fail", "uid-numa-refit")
	numaRefitPod.Spec.NodeName = "gpu-02"
	numaRefitPod.Annotations = map[string]string{
		util.AssignedNodeAnnotations: "gpu-02",
		util.BindPhaseAnnotation:     "failed",
	}
	numaRefitPod.Status = corev1.PodStatus{Phase: corev1.PodPending}

	// Cross-node sequence: BindingFailed on gpu-a -> BindingSucceed on gpu-b -> bind-phase=failed on gpu-b (no refit event).
	// Stale BindingFailed from gpu-a MUST NEVER become the current allocation_failed cause on gpu-b.
	crossNodeFail := schedulingTestPod("cross-node-fail", "uid-cross-node")
	crossNodeFail.Spec.NodeName = "gpu-b"
	crossNodeFail.Annotations = map[string]string{
		util.AssignedNodeAnnotations: "gpu-b",
		util.BindPhaseAnnotation:     "failed",
	}
	crossNodeFail.Status = corev1.PodStatus{Phase: corev1.PodPending}

	evNuma := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev-numa", Namespace: "dev", UID: "ev-numa-uid"},
		InvolvedObject: corev1.ObjectReference{UID: "uid-numa-refit", Name: "numa-refit-fail", Namespace: "dev"},
		Reason:         "NumaRefitFailed",
		Type:           corev1.EventTypeWarning,
		Source:         corev1.EventSource{Component: "hami-scheduler"},
		Message:        "strict NUMA refit failed on gpu-02: no GPU matches kubelet NUMA node 1",
		LastTimestamp:  metav1.NewTime(tEvent),
		Count:          1,
	}
	evStaleBindA := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev-bind-a", Namespace: "dev", UID: "ev-bind-a-uid"},
		InvolvedObject: corev1.ObjectReference{UID: "uid-cross-node", Name: "cross-node-fail", Namespace: "dev"},
		Reason:         "BindingFailed",
		Type:           corev1.EventTypeWarning,
		Source:         corev1.EventSource{Component: "hami-scheduler"},
		Message:        "node gpu-a has been locked within 2m0s",
		LastTimestamp:  metav1.NewTime(tBindFailA),
		Count:          1,
	}
	evBindOkB := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev-bind-b", Namespace: "dev", UID: "ev-bind-b-uid"},
		InvolvedObject: corev1.ObjectReference{UID: "uid-cross-node", Name: "cross-node-fail", Namespace: "dev"},
		Reason:         "BindingSucceed",
		Type:           corev1.EventTypeNormal,
		Source:         corev1.EventSource{Component: "hami-scheduler"},
		Message:        "BindingSucceed on gpu-b",
		LastTimestamp:  metav1.NewTime(tBindSucceedB),
		Count:          1,
	}

	r := schedulingTestRepo(t, fake.NewSimpleClientset(evNuma, evStaleBindA, evBindOkB), admitFail, memMgrFail, sriovFail, preemptFail, normalFail, numaRefitPod, crossNodeFail)

	listed, err := r.ListSchedulingPods(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byUID := map[string]*biz.SchedulingPod{}
	for _, p := range listed {
		byUID[p.UID] = p
	}
	if _, leaked := byUID["uid-normal-fail"]; leaked {
		t.Fatal("normal Evicted/PodFailed pod must remain excluded from ListSchedulingPods")
	}
	gotAdmit := byUID["uid-admit-fail"]
	if gotAdmit == nil || gotAdmit.Stage != "allocation_failed" || gotAdmit.ReasonSource != "hami" {
		t.Fatalf("HAMi UnexpectedAdmissionError pod = %#v, want stage=allocation_failed source=hami", gotAdmit)
	}
	if !strings.Contains(gotAdmit.BindFailureMessage, "no binding pod found") {
		t.Fatalf("BindFailureMessage = %q, want kubelet admission message", gotAdmit.BindFailureMessage)
	}

	// Generic kubelet UnexpectedAdmissionError (memorymanager, non-HAMi device plugin, preemption)
	// MUST stay reasonSource=kubernetes (never attributed to HAMi).
	for _, uid := range []string{"uid-memmgr-fail", "uid-sriov-fail", "uid-preempt-fail"} {
		got := byUID[uid]
		if got == nil || got.Stage != "allocation_failed" || got.ReasonSource != "kubernetes" {
			t.Fatalf("non-HAMi UnexpectedAdmissionError %s = %#v, want stage=allocation_failed source=kubernetes", uid, got)
		}
	}

	detailNuma, err := r.GetSchedulingPod(context.Background(), "dev", "numa-refit-fail", "uid-numa-refit")
	if err != nil {
		t.Fatal(err)
	}
	if !detailNuma.Pod.BindFailureAt.Equal(tEvent) || !strings.Contains(detailNuma.Pod.BindFailureMessage, "strict NUMA refit failed") {
		t.Fatalf("NumaRefitFailed did not enrich bound bind-phase=failed pod: at=%v msg=%q", detailNuma.Pod.BindFailureAt, detailNuma.Pod.BindFailureMessage)
	}

	detailCross, err := r.GetSchedulingPod(context.Background(), "dev", "cross-node-fail", "uid-cross-node")
	if err != nil {
		t.Fatal(err)
	}
	if detailCross.Pod.BindFailureMessage != "" || !detailCross.Pod.BindFailureAt.IsZero() {
		t.Fatalf("stale BindingFailed from gpu-a leaked into gpu-b allocation_failed: at=%v msg=%q", detailCross.Pod.BindFailureAt, detailCross.Pod.BindFailureMessage)
	}
}

func TestSchedulingCatalogResourceClassificationAndBackendSSOT(t *testing.T) {
	parsed, err := devicecatalog.Parse([]byte(`
nvidia:
  resourceCountName: custom.io/gpu
  resourceMemoryName: custom.io/gpumem
  resourceCoreName: custom.io/gpucores
  resourceMemoryPercentageName: custom.io/gpumem-pct
hygon:
  resourceCountName: hygon.com/dcunum
  resourceMemoryName: hygon.com/dcumem
  resourceCoreName: hygon.com/dcucores
metax:
  resourceVCountName: metax-tech.com/sgpu
  resourceVCoreName: metax-tech.com/vcore
  resourceVMemoryName: metax-tech.com/vmemory
enflame:
  resourceNameDRSGCU: enflame.com/drs-gcu
cambricon:
  resourceCountName: cambricon.com/vmlu
  resourceMemoryName: cambricon.com/mlu.smlu.vmemory
  resourceCoreName: cambricon.com/mlu.smlu.vcore
awsneuron:
  resourceCountName: aws.amazon.com/neuron
  resourceCoreName: aws.amazon.com/neuroncore
`))
	if err != nil {
		t.Fatal(err)
	}
	snap := &devicecatalog.Snapshot{
		State:             devicecatalog.StateLoaded,
		ResourceNames:     parsed.ResourceNames,
		ResourceMeta:      parsed.ResourceMeta,
		ResourceVendors:   parsed.ResourceVendors,
		Cambricon:         parsed.Cambricon,
		Ascend:            parsed.Ascend,
		NodeResourceNames: parsed.NodeResourceNames,
	}
	snap.PrimeCache()

	customPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "custom-nv-0",
			Namespace: "ml",
			UID:       "uid-custom-nv",
			Annotations: map[string]string{
				"nvidia.com/use-gputype":       "NVIDIA-A100",
				"nvidia.com/vgpu-mode":         "mig",
				"hami.io/use-Ascend910B3-uuid": "npu-0,npu-1",
				"hami.io/vgpu-node":            "gpu-02",
				"hami.io/vgpu-time":            strconv.FormatInt(time.Date(2026, 12, 8, 8, 59, 55, 0, time.UTC).Unix(), 10),
				"hami.io/bind-phase":           "allocating",
				"hami.io/numa-alignment":       "true",
			},
		},
		Spec: corev1.PodSpec{
			SchedulerName: "hami-scheduler",
			Containers: []corev1.Container{{
				Name: "train",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"custom.io/gpu":                  resource.MustParse("2"),
						"custom.io/gpumem":               resource.MustParse("16384"),
						"custom.io/gpucores":             resource.MustParse("50"),
						"hygon.com/dcunum":               resource.MustParse("1"),
						"metax-tech.com/vmemory":         resource.MustParse("2048Mi"),
						"enflame.com/drs-gcu":            resource.MustParse("3"),
						"cambricon.com/mlu.smlu.vmemory": resource.MustParse("16"),
						"aws.amazon.com/neuroncore":      resource.MustParse("4"),
					},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	prebindPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "normal-prebind-0",
			Namespace: "ml",
			UID:       "uid-prebind",
			Annotations: map[string]string{
				"hami.io/vgpu-node":  "gpu-02",
				"hami.io/bind-phase": "allocating",
			},
		},
		Spec: corev1.PodSpec{
			SchedulerName: "hami-scheduler",
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"custom.io/gpu": resource.MustParse("1")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	lockEvent := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev-lock", Namespace: "ml", UID: "ev-lock-uid"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "ml", Name: "custom-nv-0", UID: "uid-custom-nv"},
		Reason:         "BindingFailed",
		Type:           corev1.EventTypeWarning,
		Source:         corev1.EventSource{Component: "hami-scheduler"},
		Message:        "timed out waiting for node gpu-02 to be unlocked: hami.io/mutex.lock",
		LastTimestamp:  metav1.NewTime(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)),
		Count:          1,
	}

	repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(lockEvent), nil, &mutableCatalog{current: snap}, customPod, prebindPod)
	detail, err := repo.GetSchedulingPod(context.Background(), "ml", "custom-nv-0", "uid-custom-nv")
	if err != nil {
		t.Fatal(err)
	}
	pod := detail.Pod
	if pod.DiagnosticStage != "bind_failed" || pod.FailureCode != "bind_node_lock" {
		t.Fatalf("backend SSOT stage/failure = (%q, %q), want (bind_failed, bind_node_lock)", pod.DiagnosticStage, pod.FailureCode)
	}

	// Normal pre-bind without failure evidence must keep FailureCode empty.
	prebindDetail, err := repo.GetSchedulingPod(context.Background(), "ml", "normal-prebind-0", "uid-prebind")
	if err != nil {
		t.Fatal(err)
	}
	if prebindDetail.Pod.DiagnosticStage != "preallocated" || prebindDetail.Pod.FailureCode != "" {
		t.Fatalf("normal prebind stage/failure = (%q, %q), want (preallocated, \"\")", prebindDetail.Pod.DiagnosticStage, prebindDetail.Pod.FailureCode)
	}

	// Pod names containing "numa" must not trigger allocation_numa_refit on unrelated allocation failures.
	if got := biz.ClassifySchedulingFailureCode("allocation_failed", "pod numa-train failed to allocate device"); got != "allocation_failed" {
		t.Fatalf("unrelated pod name numa-train misclassified as %q", got)
	}
	if got := biz.ClassifySchedulingFailureCode("allocation_failed", "strict NUMA refit failed for pod train-0"); got != "allocation_numa_refit" {
		t.Fatalf("strict NUMA refit classified as %q, want allocation_numa_refit", got)
	}

	resByName := map[string]biz.SchedulingResource{}
	for _, r := range pod.Requests[0].Resources {
		resByName[r.Name] = r
	}
	for name, want := range map[string]biz.SchedulingResource{
		"custom.io/gpu":                  {Name: "custom.io/gpu", Value: "2", Unit: "", Kind: "count", Vendor: "NVIDIA"},
		"custom.io/gpumem":               {Name: "custom.io/gpumem", Value: "16384", Unit: "MiB", Kind: "memory", Vendor: "NVIDIA"},
		"custom.io/gpucores":             {Name: "custom.io/gpucores", Value: "50", Unit: "%", Kind: "core", Vendor: "NVIDIA"},
		"hygon.com/dcunum":               {Name: "hygon.com/dcunum", Value: "1", Unit: "", Kind: "count", Vendor: "DCU"},
		"metax-tech.com/vmemory":         {Name: "metax-tech.com/vmemory", Value: "2048", Unit: "MiB", Kind: "memory", Vendor: "Metax"},
		"enflame.com/drs-gcu":            {Name: "enflame.com/drs-gcu", Value: "3", Unit: "", Kind: "raw", Vendor: ""},
		"cambricon.com/mlu.smlu.vmemory": {Name: "cambricon.com/mlu.smlu.vmemory", Value: "4096", Unit: "MiB", Kind: "memory", Vendor: "MLU"},
		"aws.amazon.com/neuroncore":      {Name: "aws.amazon.com/neuroncore", Value: "4", Unit: "", Kind: "raw", Vendor: ""},
	} {
		if got := resByName[name]; got != want {
			t.Errorf("resource %q = %+v, want %+v", name, got, want)
		}
	}
	kindByName := map[string]string{}
	for _, c := range pod.Constraints {
		kindByName[c.Name] = c.Kind
	}
	for name, wantKind := range map[string]string{
		"nvidia.com/use-gputype":       "useGpuType",
		"nvidia.com/vgpu-mode":         "vgpuMode",
		"hami.io/use-Ascend910B3-uuid": "useGpuUuid",
		"hami.io/numa-alignment":       "numaAlignment",
	} {
		if kindByName[name] != wantKind {
			t.Errorf("constraint %q kind = %q, want %q", name, kindByName[name], wantKind)
		}
	}

	// Bare MetaX vmemory (unit Gi = 1024 MiB) scales to MiB alongside sgpu count and vcore %.
	metaxPod := pendingVendorPod("metax-bare-0", "uid-metax-bare", "0/1 nodes are available: 1 1/1 CardInsufficientMemory.", corev1.ResourceList{
		"metax-tech.com/sgpu":    resource.MustParse("1"),
		"metax-tech.com/vcore":   resource.MustParse("20"),
		"metax-tech.com/vmemory": resource.MustParse("65"),
	})
	metaxRepo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, &mutableCatalog{current: snap}, metaxPod)
	metaxDetail, err := metaxRepo.GetSchedulingPod(context.Background(), "ml", "metax-bare-0", "uid-metax-bare")
	if err != nil {
		t.Fatal(err)
	}
	metaxByName := map[string]biz.SchedulingResource{}
	for _, r := range metaxDetail.Pod.Requests[0].Resources {
		metaxByName[r.Name] = r
	}
	for name, want := range map[string]biz.SchedulingResource{
		"metax-tech.com/sgpu":    {Name: "metax-tech.com/sgpu", Value: "1", Unit: "", Kind: "count", Vendor: "Metax"},
		"metax-tech.com/vcore":   {Name: "metax-tech.com/vcore", Value: "20", Unit: "%", Kind: "core", Vendor: "Metax"},
		"metax-tech.com/vmemory": {Name: "metax-tech.com/vmemory", Value: "66560", Unit: "MiB", Kind: "memory", Vendor: "Metax"},
	} {
		if got := metaxByName[name]; got != want {
			t.Errorf("metax bare %q = %+v, want %+v", name, got, want)
		}
	}

	// Default nvidia.com/gpumem explicitly configured with memoryFactor > 1 scales to exact MiB,
	// while unit-suffixed quantities stay raw.
	scaledParsed, err := devicecatalog.Parse([]byte(`
nvidia:
  resourceCountName: nvidia.com/gpu
  resourceMemoryName: nvidia.com/gpumem
  resourceCoreName: nvidia.com/gpucores
  memoryFactor: 2
`))
	if err != nil {
		t.Fatal(err)
	}
	scaledSnap := &devicecatalog.Snapshot{
		State:           devicecatalog.StateLoaded,
		ResourceNames:   scaledParsed.ResourceNames,
		ResourceMeta:    scaledParsed.ResourceMeta,
		ResourceVendors: scaledParsed.ResourceVendors,
	}
	scaledSnap.PrimeCache()
	scaledPod := pendingVendorPod("nv-scaled-0", "uid-nv-scaled", "0/1 nodes are available: 1 1/1 CardInsufficientMemory.", corev1.ResourceList{
		"nvidia.com/gpu":    resource.MustParse("1"),
		"nvidia.com/gpumem": resource.MustParse("2048"),
	})
	scaledRepo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, &mutableCatalog{current: scaledSnap}, scaledPod)
	scaledDetail, err := scaledRepo.GetSchedulingPod(context.Background(), "ml", "nv-scaled-0", "uid-nv-scaled")
	if err != nil {
		t.Fatal(err)
	}
	scaledByName := map[string]biz.SchedulingResource{}
	for _, r := range scaledDetail.Pod.Requests[0].Resources {
		scaledByName[r.Name] = r
	}
	if got := scaledByName["nvidia.com/gpumem"]; got != (biz.SchedulingResource{Name: "nvidia.com/gpumem", Value: "4096", Unit: "MiB", Kind: "memory", Vendor: "NVIDIA"}) {
		t.Fatalf("configured memoryFactor=2 on default key = %+v, want scaled 4096 MiB", got)
	}
	if got := scaledByName["nvidia.com/gpu"]; got != (biz.SchedulingResource{Name: "nvidia.com/gpu", Value: "1", Kind: "count", Vendor: "NVIDIA"}) {
		t.Fatalf("configured nvidia.com/gpu = %+v, want count NVIDIA", got)
	}
}

func TestSchedulingClusterNoiseDemotionAndListBindFailure(t *testing.T) {
	t.Run("non-candidate affinity, taint, and cordon clauses fold behind target HAMi or extended-resource failures", func(t *testing.T) {
		frag := parseSchedulingMessage(
			"0/51 nodes are available: 1 node(s) were unschedulable, 2 1/8 AllocatedCardsInsufficientRequest, 7/8 CardInsufficientMemory, 3 node(s) had untolerated taint(s), 36 node(s) didn't match Pod's node affinity/selector, 9 node unregistered.", "",
			defaultSchedulingResourceMap,
		)
		primaryCodes := []string{}
		bgNodes := int32(0)
		for _, item := range frag.Breakdown {
			if item.Background {
				bgNodes += item.NodeCount
			} else {
				primaryCodes = append(primaryCodes, item.Code)
			}
		}
		if !reflect.DeepEqual(primaryCodes, []string{"AllocatedCardsInsufficientRequest", "CardInsufficientMemory"}) || bgNodes != 49 {
			t.Fatalf("frag primary=%v bgNodes=%d, want [AllocatedCardsInsufficientRequest CardInsufficientMemory] bgNodes=49", primaryCodes, bgNodes)
		}

		native := parseSchedulingMessage(
			"0/51 nodes are available: 1 node(s) were unschedulable, 2 Insufficient nvidia.com/gpu, 3 node(s) had untolerated taint(s), 45 node(s) didn't match Pod's node affinity/selector.", "",
			defaultSchedulingResourceMap,
		)
		nativePrimary := []string{}
		nativeBg := int32(0)
		for _, item := range native.Breakdown {
			if item.Background {
				nativeBg += item.NodeCount
			} else {
				nativePrimary = append(nativePrimary, item.Code)
			}
		}
		if !reflect.DeepEqual(nativePrimary, []string{"ExtendedResourceUnavailable"}) || nativeBg != 49 {
			t.Fatalf("native primary=%v bgNodes=%d, want [ExtendedResourceUnavailable] bgNodes=49", nativePrimary, nativeBg)
		}

		taintOnly := parseSchedulingMessage(
			"0/51 nodes are available: 1 node(s) were unschedulable, 3 node(s) had untolerated taint(s), 47 node(s) didn't match Pod's node affinity/selector.", "",
			defaultSchedulingResourceMap,
		)
		for _, item := range taintOnly.Breakdown {
			if item.Background {
				t.Fatalf("taint-only prefilter clause %+v must stay primary when no node reached device filtering", item)
			}
		}
	})

	t.Run("ListSchedulingPods surfaces bind-specific SchedulerError without fabricating BindFailureAt", func(t *testing.T) {
		ts := time.Date(2026, 12, 10, 2, 54, 0, 0, time.UTC)
		locked := schedulingTestPod("bind-locked-0", "uid-bind-locked")
		locked.Annotations = map[string]string{
			util.AssignedNodeAnnotations: "gpu-02",
			util.AssignedTimeAnnotations: strconv.FormatInt(ts.Unix(), 10),
		}
		locked.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             "SchedulerError",
			Message:            "node gpu-02 has been locked within 5m0s: node lock contention",
			LastTransitionTime: metav1.NewTime(ts),
		}}
		repo := schedulingTestRepo(t, fake.NewSimpleClientset(), locked)
		listed, err := repo.ListSchedulingPods(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(listed) != 1 || listed[0].DiagnosticStage != "bind_failed" || listed[0].FailureCode != "bind_node_lock" || !listed[0].BindFailureAt.IsZero() {
			t.Fatalf("listed preselected SchedulerError pod = %+v, want bind_failed/bind_node_lock with zero BindFailureAt", listed)
		}
		if got := biz.ClassifySchedulingFailureCode("bind_failed", "node gpu-02 lock expired while ml/holder-0 still waits to be allocated: node lock contention"); got != "bind_node_lock" {
			t.Fatalf("lock expired bind failure classified as %q, want bind_node_lock", got)
		}

		// Detail with 403 events preserves bind_failed classification while keeping BindFailureAt zero.
		forbiddenClient := fake.NewSimpleClientset()
		forbiddenClient.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "events"}, "", fmt.Errorf("denied"))
		})
		detail403, err := schedulingTestRepo(t, forbiddenClient, locked).GetSchedulingPod(context.Background(), "dev", "bind-locked-0", "uid-bind-locked")
		if err != nil {
			t.Fatal(err)
		}
		if detail403.Pod.DiagnosticStage != "bind_failed" || detail403.Pod.FailureCode != "bind_node_lock" || !detail403.Pod.BindFailureAt.IsZero() {
			t.Fatalf("403 detail = %+v, want bind_failed/bind_node_lock with zero BindFailureAt", detail403.Pod)
		}

		// Non-bind SchedulerError (e.g., later extender /filter timeout) must stay in filtering diagnostics.
		filterErr := schedulingTestPod("filter-err-0", "uid-filter-err")
		filterErr.Annotations = map[string]string{
			util.AssignedNodeAnnotations: "gpu-02",
			util.AssignedTimeAnnotations: strconv.FormatInt(ts.Unix(), 10),
		}
		filterErr.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             "SchedulerError",
			Message:            `Post "https://other-extender.svc:443/filter": context deadline exceeded`,
			LastTransitionTime: metav1.NewTime(ts),
		}}
		filterListed, err := schedulingTestRepo(t, fake.NewSimpleClientset(), filterErr).ListSchedulingPods(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(filterListed) != 1 || filterListed[0].DiagnosticStage == "bind_failed" || filterListed[0].BindFailureMessage != "" || len(filterListed[0].ReasonCodes) != 1 || filterListed[0].ReasonCodes[0] != "ExtenderUnavailable" {
			t.Fatalf("filter SchedulerError misclassified as bind failure: %+v", filterListed)
		}
	})

	t.Run("Previous reservation BindingFailed does not promote onto newer preallocated target", func(t *testing.T) {
		tOldFail := time.Date(2026, 12, 10, 10, 0, 5, 0, time.UTC)
		tNewReserve := time.Date(2026, 12, 10, 10, 1, 0, 0, time.UTC)
		tNewFail := time.Date(2026, 12, 10, 10, 1, 4, 0, time.UTC)

		p := schedulingTestPod("re-reserved", "uid-re-reserved")
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations: "gpu-b",
			util.AssignedTimeAnnotations: strconv.FormatInt(tNewReserve.Unix(), 10),
			util.BindPhaseAnnotation:     "allocating",
		}
		oldEvent := &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-old-bind", Namespace: "dev", UID: "ev-old-bind"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-re-reserved"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "BindingFailed", Type: corev1.EventTypeWarning,
			Message:       "node gpu-a has been locked within 5m0s: node lock contention",
			LastTimestamp: metav1.NewTime(tOldFail),
		}
		detail, err := schedulingTestRepo(t, fake.NewSimpleClientset(oldEvent), p).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if detail.Pod.DiagnosticStage != "preallocated" || !detail.Pod.BindFailureAt.IsZero() || detail.Pod.BindFailureMessage != "" {
			t.Fatalf("stale BindingFailed promoted onto gpu-b: %+v", detail.Pod)
		}
		if len(detail.Events.Items) != 1 {
			t.Fatalf("stale event should remain visible in history, got %d", len(detail.Events.Items))
		}

		// A lingering SchedulerError Condition from gpu-a must NOT promote onto a newer gpu-b reservation
		// in either List or Detail, even when FilteringSucceed refreshed the reservation.
		pStaleCond := p.DeepCopy()
		pStaleCond.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             "SchedulerError",
			Message:            "node gpu-a has been locked within 5m0s: node lock contention",
			LastTransitionTime: metav1.NewTime(tOldFail),
		}}
		staleFilterOk := &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-re-reserve-ok", Namespace: "dev", UID: "ev-re-reserve-ok"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-re-reserved"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "FilteringSucceed", Type: corev1.EventTypeNormal,
			Message:       "node gpu-b selected",
			LastTimestamp: metav1.NewTime(tNewReserve),
		}
		staleCondRepo := schedulingTestRepo(t, fake.NewSimpleClientset(oldEvent, staleFilterOk), pStaleCond)
		staleCondList, err := staleCondRepo.ListSchedulingPods(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(staleCondList) != 1 || staleCondList[0].DiagnosticStage != "preallocated" || staleCondList[0].BindFailureMessage != "" {
			t.Fatalf("list promoted stale gpu-a condition onto gpu-b: %+v", staleCondList)
		}
		staleCondDetail, err := staleCondRepo.GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if staleCondDetail.Pod.DiagnosticStage != "preallocated" || !staleCondDetail.Pod.BindFailureAt.IsZero() || staleCondDetail.Pod.BindFailureMessage != "" {
			t.Fatalf("detail promoted stale gpu-a condition onto gpu-b: %+v", staleCondDetail.Pod)
		}

		// Same-second or missing vgpu-time without condition corroboration also stays preallocated.
		sameSecGpuAEvent := oldEvent.DeepCopy()
		sameSecGpuAEvent.LastTimestamp = metav1.NewTime(tNewReserve)
		sameSecDetail, err := schedulingTestRepo(t, fake.NewSimpleClientset(sameSecGpuAEvent), p).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if sameSecDetail.Pod.DiagnosticStage != "preallocated" || !sameSecDetail.Pod.BindFailureAt.IsZero() {
			t.Fatalf("uncorroborated same-second BindingFailed promoted: %+v", sameSecDetail.Pod)
		}

		// A same-second gpu-a BindingFailed event must NOT overwrite a current gpu-b lock condition
		// or supply a BindFailureAt for gpu-b.
		pCorroborated := p.DeepCopy()
		pCorroborated.Status.Conditions = []corev1.PodCondition{{
			Type:               corev1.PodScheduled,
			Status:             corev1.ConditionFalse,
			Reason:             "SchedulerError",
			Message:            "node gpu-b has been locked within 5m0s: node lock contention",
			LastTransitionTime: metav1.NewTime(tOldFail),
		}}
		mismatchDetail, err := schedulingTestRepo(t, fake.NewSimpleClientset(sameSecGpuAEvent), pCorroborated).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if mismatchDetail.Pod.DiagnosticStage != "bind_failed" || !mismatchDetail.Pod.BindFailureAt.IsZero() || !strings.Contains(mismatchDetail.Pod.BindFailureMessage, "gpu-b") {
			t.Fatalf("same-second gpu-a event contaminated gpu-b failure: %+v", mismatchDetail.Pod)
		}

		// A same-second gpu-b BindingFailed corroborated by the matching gpu-b SchedulerError promotes cleanly.
		sameSecGpuBEvent := oldEvent.DeepCopy()
		sameSecGpuBEvent.Name = "ev-same-sec-b"
		sameSecGpuBEvent.UID = "ev-same-sec-b"
		sameSecGpuBEvent.Message = "node gpu-b has been locked within 5m0s: node lock contention"
		sameSecGpuBEvent.LastTimestamp = metav1.NewTime(tNewReserve)
		corrDetail, err := schedulingTestRepo(t, fake.NewSimpleClientset(sameSecGpuAEvent, sameSecGpuBEvent), pCorroborated).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if corrDetail.Pod.DiagnosticStage != "bind_failed" || !corrDetail.Pod.BindFailureAt.Equal(tNewReserve) || !strings.Contains(corrDetail.Pod.BindFailureMessage, "gpu-b") {
			t.Fatalf("corroborated same-second BindingFailed = %+v, want gpu-b bind_failed at %v", corrDetail.Pod, tNewReserve)
		}

		// A BindingFailed strictly newer than vgpu-time promotes onto the current target.
		newEvent := oldEvent.DeepCopy()
		newEvent.Name = "ev-new-bind"
		newEvent.UID = "ev-new-bind"
		newEvent.Message = "node gpu-b has been locked within 5m0s: node lock contention"
		newEvent.LastTimestamp = metav1.NewTime(tNewFail)
		newDetail, err := schedulingTestRepo(t, fake.NewSimpleClientset(oldEvent, newEvent), p).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if newDetail.Pod.DiagnosticStage != "bind_failed" || !newDetail.Pod.BindFailureAt.Equal(tNewFail) || newDetail.Pod.FailureCode != "bind_node_lock" {
			t.Fatalf("current-attempt BindingFailed = %+v, want bind_failed at %v", newDetail.Pod, tNewFail)
		}

		// A newer FilteringSucceed after BindingFailed suppresses the older bind failure.
		filterSucceed := &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "ev-filter-ok", Namespace: "dev", UID: "ev-filter-ok"},
			InvolvedObject: corev1.ObjectReference{UID: "uid-re-reserved"},
			Source:         corev1.EventSource{Component: "hami-scheduler"},
			Reason:         "FilteringSucceed", Type: corev1.EventTypeNormal,
			Message:       "node gpu-b selected",
			LastTimestamp: metav1.NewTime(tNewFail.Add(2 * time.Second)),
		}
		suppressed, err := schedulingTestRepo(t, fake.NewSimpleClientset(newEvent, filterSucceed), p).GetSchedulingPod(context.Background(), "dev", "re-reserved", "uid-re-reserved")
		if err != nil {
			t.Fatal(err)
		}
		if suppressed.Pod.DiagnosticStage != "preallocated" || !suppressed.Pod.BindFailureAt.IsZero() {
			t.Fatalf("BindingFailed older than FilteringSucceed promoted: %+v", suppressed.Pod)
		}
	})

	t.Run("Memory unit conversion survives Quantity canonicalization across fixed-factor and MetaX vendors", func(t *testing.T) {
		parsed, err := devicecatalog.Parse([]byte(`
nvidia:
  resourceCountName: nvidia.com/gpu
  resourceMemoryName: nvidia.com/gpumem
  memoryFactor: 2
metax:
  resourceVCountName: metax-tech.com/sgpu
  resourceVMemoryName: metax-tech.com/vmemory
cambricon:
  resourceCountName: cambricon.com/vmlu
  resourceMemoryName: cambricon.com/mlu.smlu.vmemory
`))
		if err != nil {
			t.Fatal(err)
		}
		snap := &devicecatalog.Snapshot{}
		snap.LoadParsed(parsed)
		repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(), nil, &mutableCatalog{current: snap})

		cases := []struct {
			name      string
			resName   corev1.ResourceName
			qty       string
			wantKind  string
			wantValue string
			wantUnit  string
		}{
			{"nvidia memoryFactor=2 canonical 4000->4k", "nvidia.com/gpumem", "4000", "memory", "8000", "MiB"},
			{"nvidia memoryFactor=2 explicit BinarySI stays raw", "nvidia.com/gpumem", "2048Mi", "raw", "2Gi", ""},
			{"cambricon factor=256 canonical 1000->1k", "cambricon.com/mlu.smlu.vmemory", "1000", "memory", "256000", "MiB"},
			{"metax bare 65 GiB", "metax-tech.com/vmemory", "65", "memory", "66560", "MiB"},
			{"metax BinarySI 2048Mi", "metax-tech.com/vmemory", "2048Mi", "memory", "2048", "MiB"},
			{"metax canonicalized DecimalSI 1048576000->1048576k stays raw", "metax-tech.com/vmemory", "1048576000", "raw", "1048576k", ""},
			{"metax DecimalSI 1G stays raw", "metax-tech.com/vmemory", "1G", "raw", "1G", ""},
			{"metax DecimalExponent 1e3 stays raw", "metax-tech.com/vmemory", "1e3", "raw", "1e3", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := schedulingTestPod("unit-pod", "uid-unit")
				p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{tc.resName: resource.MustParse(tc.qty)}
				view := repo.schedulingPod(p)
				if len(view.Requests) != 1 || len(view.Requests[0].Resources) != 1 {
					t.Fatalf("unexpected requests: %+v", view.Requests)
				}
				got := view.Requests[0].Resources[0]
				if got.Kind != tc.wantKind || got.Value != tc.wantValue || got.Unit != tc.wantUnit {
					t.Fatalf("got (%s, %q, %q), want (%s, %q, %q)", got.Kind, got.Value, got.Unit, tc.wantKind, tc.wantValue, tc.wantUnit)
				}
			})
		}
	})
}

func TestSchedulingHygonResourcePrefixDiscoveryAndConstraints(t *testing.T) {
	t.Run("prefix-only device-config discovers dcu pending pods and constraints", func(t *testing.T) {
		parsed, err := devicecatalog.Parse([]byte(`
hygon:
  resourcePrefix: dcu
  resourceCountName: hygon.com/hcunum
  resourceMemoryName: hygon.com/hcumem
  resourceCoreName: hygon.com/hcucores
  memoryFactor: 1
`))
		if err != nil {
			t.Fatal(err)
		}
		snap := &devicecatalog.Snapshot{}
		snap.LoadParsed(parsed)

		pod := schedulingTestPod("dcu-pending", "uid-dcu")
		pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			"hygon.com/dcunum": resource.MustParse("1"),
			"hygon.com/dcumem": resource.MustParse("4096"),
		}
		pod.Annotations = map[string]string{
			"hygon.com/use-hcutype":     "K100_AI",
			"hygon.com/nouse-hcutype":   "Z100",
			"hygon.com/use-dcutype":     "DCU-K100_AI",
			"hygon.com/nouse-dcutype":   "DCU-Z100",
			"hygon.com/use-othercutype": "should-ignore",
		}
		repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(pod), nil, &mutableCatalog{current: snap}, pod)
		list, err := repo.ListSchedulingPods(context.Background())
		if err != nil || len(list) != 1 || list[0].Name != "dcu-pending" {
			t.Fatalf("ListSchedulingPods() = (%+v, %v), want dcu-pending", list, err)
		}
		detail, err := repo.GetSchedulingPod(context.Background(), "dev", "dcu-pending", "uid-dcu")
		if err != nil {
			t.Fatalf("GetSchedulingPod() error = %v", err)
		}
		gotConstraints := map[string]string{}
		for _, c := range detail.Pod.Constraints {
			gotConstraints[c.Name] = c.Kind + "=" + c.Value
		}
		for name, want := range map[string]string{
			"hygon.com/use-dcutype":   "useGpuType=DCU-K100_AI",
			"hygon.com/nouse-dcutype": "noUseGpuType=DCU-Z100",
		} {
			if gotConstraints[name] != want {
				t.Fatalf("constraint %s = %q, want %q (all=%v)", name, gotConstraints[name], want, gotConstraints)
			}
		}
		for _, inactive := range []string{"hygon.com/use-hcutype", "hygon.com/nouse-hcutype", "hygon.com/use-othercutype"} {
			if _, leaked := gotConstraints[inactive]; leaked {
				t.Fatalf("inactive prefix constraint %s leaked: %v", inactive, gotConstraints)
			}
		}
	})

	t.Run("configured custom hygon prefix surfaces only its active model constraints", func(t *testing.T) {
		parsed, err := devicecatalog.Parse([]byte("hygon:\n  resourcePrefix: cutest\n"))
		if err != nil {
			t.Fatal(err)
		}
		snap := &devicecatalog.Snapshot{}
		snap.LoadParsed(parsed)

		pod := schedulingTestPod("cutest-pending", "uid-cutest")
		pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			"hygon.com/cutestnum": resource.MustParse("1"),
		}
		pod.Annotations = map[string]string{
			"hygon.com/use-cutesttype":   "CUTEST-K100_AI",
			"hygon.com/nouse-cutesttype": "CUTEST-Z100",
			"hygon.com/use-dcutype":      "Z100L",
			"hygon.com/use-hcutype":      "HCU-OLD",
		}
		repo := schedulingCatalogTestRepo(t, fake.NewSimpleClientset(pod), nil, &mutableCatalog{current: snap}, pod)
		detail, err := repo.GetSchedulingPod(context.Background(), "dev", "cutest-pending", "uid-cutest")
		if err != nil {
			t.Fatalf("GetSchedulingPod() error = %v", err)
		}
		got := map[string]string{}
		for _, c := range detail.Pod.Constraints {
			got[c.Name] = c.Kind + "=" + c.Value
		}
		if got["hygon.com/use-cutesttype"] != "useGpuType=CUTEST-K100_AI" || got["hygon.com/nouse-cutesttype"] != "noUseGpuType=CUTEST-Z100" {
			t.Fatalf("custom prefix constraints = %v", got)
		}
		for _, stale := range []string{"hygon.com/use-dcutype", "hygon.com/use-hcutype"} {
			if _, leaked := got[stale]; leaked {
				t.Fatalf("stale prefix constraint %s leaked under custom prefix: %v", stale, got)
			}
		}
	})

	t.Run("omitted or missing resourcePrefix exposes hcu and dcu model annotations as raw constraints only", func(t *testing.T) {
		pod := schedulingTestPod("fallback-pending", "uid-fallback")
		pod.Annotations = map[string]string{
			"hygon.com/use-hcutype": "HCU-K100_AI",
			"hygon.com/use-dcutype": "DCU-K100_AI",
		}
		omittedPrefixParsed, err := devicecatalog.Parse([]byte("hygon:\n  resourceCountName: hygon.com/dcunum\n"))
		if err != nil {
			t.Fatal(err)
		}
		omittedPrefixSnap := &devicecatalog.Snapshot{}
		omittedPrefixSnap.LoadParsed(omittedPrefixParsed)

		for _, tc := range []struct {
			name string
			snap *devicecatalog.Snapshot
		}{
			{"missing catalog", &devicecatalog.Snapshot{State: devicecatalog.StateMissing}},
			{"omitted resourcePrefix with custom count", omittedPrefixSnap},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := map[string]biz.SchedulingConstraint{}
				for _, c := range schedulingConstraints(pod, tc.snap) {
					got[c.Name] = c
				}
				for key, wantVal := range map[string]string{
					"hygon.com/use-hcutype": "HCU-K100_AI",
					"hygon.com/use-dcutype": "DCU-K100_AI",
				} {
					c, ok := got[key]
					if !ok || c.Value != wantVal || c.Kind != "" {
						t.Fatalf("%s constraint %s = %+v, want raw (empty kind) value %q", tc.name, key, c, wantVal)
					}
				}
			})
		}
	})
}
