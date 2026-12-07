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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/util"

	"github.com/go-kratos/kratos/v2/log"
	kratoserrors "github.com/go-kratos/kratos/v2/errors"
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

	// Verify Ascend interprets catalog roles & units while other vendors stay raw.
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
	if len(hygonView.Requests) != 1 || len(hygonView.Requests[0].Resources) != 2 || hygonView.Requests[0].Resources[0].Kind != "raw" {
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
	if len(accepted) != 64+len(defaultSchedulingResources) {
		t.Fatalf("expected 64 custom + %d default keys, got %d", len(defaultSchedulingResources), len(accepted))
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
	wantConstraint := biz.SchedulingConstraint{Name: "amd.com/link-bind", Value: "true"}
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
