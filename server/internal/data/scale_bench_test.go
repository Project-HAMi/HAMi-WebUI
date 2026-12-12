package data

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/resourceview"
)

func buildRealisticScalePods(podCount, nodeCount int) []*corev1.Pod {
	lastApplied := strings.Repeat(`{"apiVersion":"v1","kind":"Pod","metadata":{"labels":{"app":"train"}}}`, 32)
	pods := make([]*corev1.Pod, podCount)
	now := metav1.Now()
	for i := range podCount {
		nodeName := fmt.Sprintf("gpu-node-%03d", i%nodeCount)
		podUID := types.UID(fmt.Sprintf("pod-uid-%05d", i))
		env := make([]corev1.EnvVar, 12)
		for e := range env {
			env[e] = corev1.EnvVar{
				Name:  fmt.Sprintf("ENV_KEY_%02d", e),
				Value: "0123456789abcdef0123456789abcdef",
			}
		}
		pods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         "ml-training",
				Name:              fmt.Sprintf("trainer-%05d", i),
				UID:               podUID,
				ResourceVersion:   fmt.Sprintf("%d", 10000+i),
				CreationTimestamp: now,
				Labels: map[string]string{
					"app.kubernetes.io/name": "trainer",
					"team":                   "ai-platform",
				},
				Annotations: map[string]string{
					lastAppliedConfigAnnotation:      lastApplied,
					"hami.io/vgpu-devices-allocated": fmt.Sprintf("GPU-%03d,NVIDIA,4096,25:;", (i%nodeCount)*8+(i%8)),
					"hami.io/vgpu-time":              "1700000000",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "trainer",
					UID:        types.UID("owner-uid-1"),
				}},
				ManagedFields: []metav1.ManagedFieldsEntry{{
					Manager:   "kube-scheduler",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:nodeName":{}}}`)},
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:      nodeName,
				SchedulerName: "hami-scheduler",
				Volumes: []corev1.Volume{{
					Name: "shm",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
					},
				}},
				Containers: []corev1.Container{{
					Name:  "worker",
					Image: "registry.example.com/ml/pytorch:2.5.1-cuda12.4",
					Env:   env,
					VolumeMounts: []corev1.VolumeMount{{
						Name:      "shm",
						MountPath: "/dev/shm",
					}},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("1"),
							"nvidia.com/gpumem": resource.MustParse("4096"),
						},
					},
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: fmt.Sprintf("10.244.%d.%d", (i/250)%250, i%250+1),
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:        "worker",
					ContainerID: fmt.Sprintf("containerd://%064d", i),
					Ready:       true,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{StartedAt: now},
					},
				}},
			},
		}
	}
	return pods
}

func BenchmarkInformerTransformPods(b *testing.B) {
	for _, tc := range []struct {
		name      string
		podCount  int
		nodeCount int
	}{
		{name: "5000_pods", podCount: 5000, nodeCount: 100},
		{name: "10000_pods", podCount: 10000, nodeCount: 200},
	} {
		b.Run(tc.name, func(b *testing.B) {
			rawPods := buildRealisticScalePods(tc.podCount, tc.nodeCount)
			trimmed := make([]*corev1.Pod, len(rawPods))

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				for i, p := range rawPods {
					trimmed[i] = trimInformerPod(p)
				}
			}
		})
	}
}

func buildScaleSnapshotSource(b *testing.B, podCount, nodeCount, devicesPerNode int) *resourceSnapshotSource {
	b.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	catalog := &mutableCatalog{current: &devicecatalog.Snapshot{
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}},
	}}
	ledger := podfacts.NewLedger()
	now := metav1.Now()
	for n := range nodeCount {
		nodeName := fmt.Sprintf("gpu-node-%03d", n)
		var reg strings.Builder
		for d := range devicesPerNode {
			fmt.Fprintf(&reg, "GPU-%03d-%d,10,81920,100,NVIDIA-A100-SXM4-80GB,0,true:", n, d)
		}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:              nodeName,
				UID:               types.UID(fmt.Sprintf("node-uid-%03d", n)),
				ResourceVersion:   "1",
				CreationTimestamp: now,
				Labels:            map[string]string{"gpu": "on"},
				Annotations:       map[string]string{"hami.io/node-nvidia-register": reg.String()},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
		if err := indexer.Add(node); err != nil {
			b.Fatal(err)
		}
		rev := factInputRevision(catalog.current, node)
		podsPerNode := podCount / nodeCount
		for p := range podsPerNode {
			idx := n*podsPerNode + p
			devIdx := p % devicesPerNode
			uid := types.UID(fmt.Sprintf("pod-uid-%05d", idx))
			facts := &podfacts.Facts{
				Metadata: metav1.ObjectMeta{
					Namespace:       "ml",
					Name:            fmt.Sprintf("trainer-%05d", idx),
					UID:             uid,
					ResourceVersion: "1",
				},
				NodeName: nodeName,
				Containers: []podfacts.Container{{
					Key:  podfacts.ContainerKey{PodUID: uid, Name: "worker"},
					Kind: podfacts.Regular,
					Allocations: []podfacts.AllocationSet{{
						Source:   &viewv1.SourceState{Source: "hami_annotation:NVIDIA", State: resourceview.Known},
						Complete: true,
						Records: []podfacts.Allocation{{
							Container:   "worker",
							RecordID:    "0/0",
							Node:        nodeName,
							NodeUID:     node.UID,
							Resource:    "nvidia.com/gpu",
							DeviceID:    fmt.Sprintf("GPU-%03d-%d", n, devIdx),
							RawDeviceID: fmt.Sprintf("GPU-%03d-%d", n, devIdx),
							Quantities: map[string]podfacts.Quantity{
								"slots":   {Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots"},
								"memory":  {Value: resource.NewQuantity(4096*1024*1024, resource.BinarySI), Unit: "bytes"},
								"compute": {Value: resource.NewQuantity(20, resource.DecimalSI), Unit: "percent"},
							},
						}},
					}},
				}},
			}
			ledger.PutWithRevision(facts, func() bool { return true }, rev)
		}
	}
	return &resourceSnapshotSource{
		nodes:     listers.NewNodeLister(indexer),
		pods:      ledger,
		catalog:   catalog,
		selectors: map[string]labels.Selector{"NVIDIA": labels.Everything()},
		log:       log.NewHelper(log.NewStdLogger(io.Discard)),
	}
}

func BenchmarkResourceSnapshot(b *testing.B) {
	for _, tc := range []struct {
		name      string
		podCount  int
		nodeCount int
	}{
		{name: "2000_pods_100_nodes", podCount: 2000, nodeCount: 100},
		{name: "5000_pods_100_nodes", podCount: 5000, nodeCount: 100},
	} {
		b.Run(tc.name, func(b *testing.B) {
			src := buildScaleSnapshotSource(b, tc.podCount, tc.nodeCount, 8)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				snap, err := src.Snapshot(ctx)
				if err != nil {
					b.Fatal(err)
				}
				runtime.KeepAlive(snap)
			}
		})
	}
}
