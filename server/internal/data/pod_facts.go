package data

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/resourceview"
)

const factsNodeIndex = "pod-facts-node"

// NewPodFactsLedger is the production read boundary for device allocation accounting. Construction is
// rooted in NewPodRepo, which registers the new handler on its existing informer.
func NewPodFactsLedger(repo *podRepo) *podfacts.Ledger { return repo.facts }
func (r *podRepo) initFacts(informer cache.SharedIndexInformer, catalog devicecatalog.Source) error {
	if r.facts == nil {
		return nil
	} // legacy unit fixtures may construct a repository directly
	if err := informer.AddIndexers(cache.Indexers{factsNodeIndex: func(obj interface{}) ([]string, error) {
		p, ok := obj.(*corev1.Pod)
		if !ok {
			return nil, nil
		}
		bound, assigned := p.Spec.NodeName, p.Annotations["hami.io/vgpu-node"]
		switch {
		case bound == "" && assigned == "":
			return nil, nil
		case assigned == "" || bound == assigned:
			return []string{bound}, nil
		case bound == "":
			return []string{assigned}, nil
		default:
			return []string{bound, assigned}, nil
		}
	}}); err != nil {
		return fmt.Errorf("index Pod facts by node: %w", err)
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: r.onFactsPod, UpdateFunc: func(_, current interface{}) { r.onFactsPod(current) }, DeleteFunc: r.onFactsDelete}); err != nil {
		return err
	}
	catalog.Subscribe(func(_, _ *devicecatalog.Snapshot) { r.replayFacts() })
	// A node registration/configuration update can make a previously unknown
	// allocation mode/identity interpretable even if the Pod itself did not change.
	_, err := r.data.informers.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: r.onFactsNode,
		UpdateFunc: func(oldObj, current interface{}) {
			var snapshot *devicecatalog.Snapshot
			if r.factsCatalog != nil {
				snapshot = r.factsCatalog.Snapshot()
			}
			if oldNode, okOld := oldObj.(*corev1.Node); okOld && oldNode != nil {
				if curNode, okCur := current.(*corev1.Node); okCur && curNode != nil &&
					sameNodeFactInputs(oldNode, curNode, snapshot) {
					return
				}
			}
			r.onFactsNode(current)
		},
		DeleteFunc: r.onFactsNode,
	})
	return err
}
func (r *podRepo) replayFacts() {
	pods, err := r.podLister.List(labels.Everything())
	if err != nil {
		r.log.Warnf("Pod fact replay: %v", err)
		return
	}
	for _, p := range pods {
		r.onFactsPod(p)
	}
}
func (r *podRepo) onFactsNode(obj interface{}) {
	defer r.recoverEvent("fact node", obj)
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	node, ok := obj.(*corev1.Node)
	if !ok || node == nil {
		return
	}
	nodeGen := r.recordNodeEvent(node.Name)
	pods, err := r.podIndexer.ByIndex(factsNodeIndex, node.Name)
	if err != nil {
		return
	}
	var snapshot *devicecatalog.Snapshot
	var currHygonPrefix string
	if r.factsCatalog != nil {
		snapshot = r.factsCatalog.Snapshot()
		currHygonPrefix = snapshot.HygonResourcePrefix()
	}
	var cachedNode *corev1.Node
	if r.nodeLister != nil {
		cachedNode, _ = r.nodeLister.Get(node.Name)
	}
	var cachedRevision string
	if snapshot != nil {
		cachedRevision = factInputRevision(snapshot, cachedNode)
	}
	var ctx context.Context
	if r.data != nil {
		ctx = r.data.context()
	}
	for _, pod := range pods {
		p, ok := pod.(*corev1.Pod)
		if !ok || p == nil {
			continue
		}
		if snapshot != nil && factTargetNodeName(p) == node.Name {
			r.syncPodFactsWithInput(p, snapshot, cachedNode, cachedRevision, nil)
		} else {
			r.onFactsPod(p)
		}
		if hygon.HasAnyAllocationAnnotation(p, currHygonPrefix) {
			podNode := cachedNode
			podNodeGen := nodeGen
			if target := assignedNodeName(p); target != node.Name {
				podNode = r.cachedAssignedNode(p)
				podNodeGen = r.nodeGeneration(target)
			}
			r.syncPodInfo(ctx, p, podNode, true, podNodeGen)
		}
	}
}
func (r *podRepo) onFactsDelete(obj interface{}) {
	defer r.recoverEvent("fact delete", obj)
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	if pod, ok := obj.(*corev1.Pod); ok && pod != nil {
		if r.podLister != nil {
			if current, err := r.podLister.Pods(pod.Namespace).Get(pod.Name); err == nil && current != nil && current.UID == pod.UID {
				return
			}
		}
		r.facts.Delete(pod.UID)
	}
}
func (r *podRepo) onFactsPod(obj interface{}) {
	defer r.recoverEvent("fact update", obj)
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod == nil || r.facts == nil {
		return
	}
	r.syncPodFacts(pod, nil)
}

func factTargetNodeName(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	return pod.Annotations["hami.io/vgpu-node"]
}

func (r *podRepo) syncPodFacts(pod *corev1.Pod, beforeCommit func()) {
	snapshot := r.factsCatalog.Snapshot()
	nodeName := factTargetNodeName(pod)
	var node *corev1.Node
	if nodeName != "" {
		node, _ = r.nodeLister.Get(nodeName)
	}
	r.syncPodFactsWithInput(pod, snapshot, node, factInputRevision(snapshot, node), beforeCommit)
}

func (r *podRepo) syncPodFactsWithInput(pod *corev1.Pod, snapshot *devicecatalog.Snapshot, node *corev1.Node, inputRevision string, beforeCommit func()) {
	if r.facts == nil {
		return
	}
	nodeName := factTargetNodeName(pod)
	evidence, options := r.hamiFactEvidence(pod, node, snapshot)
	baseAllocations := evidence.Allocations
	current := func() bool {
		if !r.isCachedVersion(pod) || r.factsCatalog.Snapshot() != snapshot {
			return false
		}
		if nodeName != "" {
			cur, err := r.nodeLister.Get(nodeName)
			if node == nil {
				return err != nil
			}
			if err != nil || !sameNodeFactInputs(cur, node, snapshot) {
				return false
			}
		}
		return true
	}
	for {
		expected := r.facts.NodeAssignment(pod.UID)
		assignment, conflict := expected.Observe(pod, node, baseAllocations)
		if conflict {
			evidence.Allocations = markIdentityConflict(baseAllocations)
		} else {
			evidence.Allocations = baseAllocations
		}
		facts, err := podfacts.Extract(pod, evidence, options)
		if err != nil {
			r.log.Warnf("Pod facts %s/%s: %v", pod.Namespace, pod.Name, err)
			return
		}
		if beforeCommit != nil {
			beforeCommit()
		}
		committed, assignmentChanged := r.facts.PutIfAssignmentUnchanged(facts, current, inputRevision, expected, assignment)
		if committed || !assignmentChanged {
			return
		}
	}
}

func markIdentityConflict(base []podfacts.AllocationSnapshot) []podfacts.AllocationSnapshot {
	out := make([]podfacts.AllocationSnapshot, len(base))
	for i, source := range base {
		if source.Source != nil {
			cloned := proto.Clone(source.Source).(*viewv1.SourceState)
			cloned.State, cloned.Reason = resourceview.Unknown, "identity_conflict"
			cloned.Params = map[string]string{"identity": "node_uid_replaced"}
			source.Source = cloned
		}
		source.Complete = false
		source.HasAllocationEvidence = source.HasAllocationEvidence || len(source.Records) > 0
		out[i] = source
	}
	return out
}

func isPodFactNodeAnnotation(key, hygonConfiguredKey string) bool {
	return key == nvidia.RegisterAnnos ||
		key == hygon.RegisterAnnos ||
		key == hygon.HCURegisterAnnos ||
		(hygonConfiguredKey != "" && key == hygonConfiguredKey) ||
		key == ascend.NodeHamiCoreAnnotation ||
		key == ascend.NodeENPUAnnotation ||
		strings.HasPrefix(key, ascend.RegisterAnnotationPrefix)
}

// sameNodeFactInputs reports whether every Node field read by Pod allocation
// extraction and decoding is identical between a and b for catalog. It shares
// the exact field set hashed by factInputRevision so informer update filters,
// commit guards, and ledger revisions stay consistent.
func sameNodeFactInputs(a, b *corev1.Node, catalog *devicecatalog.Snapshot) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.UID != b.UID || a.Name != b.Name || !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return false
	}
	if !maps.Equal(a.Labels, b.Labels) {
		return false
	}
	hygonConfiguredKey := hygon.ConfiguredRegistrationAnnotation(catalog)
	for k, av := range a.Annotations {
		if !isPodFactNodeAnnotation(k, hygonConfiguredKey) {
			continue
		}
		bv, ok := b.Annotations[k]
		if !ok || av != bv {
			return false
		}
	}
	for k := range b.Annotations {
		if !isPodFactNodeAnnotation(k, hygonConfiguredKey) {
			continue
		}
		if _, ok := a.Annotations[k]; !ok {
			return false
		}
	}
	return true
}

func writeFactLength(h hash.Hash, n int) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(n))
	_, _ = h.Write(buf[:])
}

func writeFactString(h hash.Hash, s string) {
	writeFactLength(h, len(s))
	_, _ = io.WriteString(h, s)
}

func factInputRevision(catalog *devicecatalog.Snapshot, node *corev1.Node) string {
	// Catalog snapshots are immutable. This process-local identity is never
	// exposed in public output; it detects configuration or node-registration
	// reinterpretation without invalidating Pod facts on status heartbeats or
	// unrelated runtime annotations.
	if node == nil {
		return fmt.Sprintf("%p/missing-node", catalog)
	}
	h := sha256.New()
	writeFactString(h, string(node.UID))
	writeFactString(h, node.Name)
	if node.CreationTimestamp.IsZero() {
		_, _ = h.Write([]byte{0})
	} else {
		var ts [13]byte
		ts[0] = 1
		binary.LittleEndian.PutUint64(ts[1:9], uint64(node.CreationTimestamp.Unix()))
		binary.LittleEndian.PutUint32(ts[9:13], uint32(node.CreationTimestamp.Nanosecond()))
		_, _ = h.Write(ts[:])
	}
	labelKeys := make([]string, 0, len(node.Labels))
	for k := range node.Labels {
		labelKeys = append(labelKeys, k)
	}
	slices.Sort(labelKeys)
	writeFactLength(h, len(labelKeys))
	for _, k := range labelKeys {
		writeFactString(h, k)
		writeFactString(h, node.Labels[k])
	}
	hygonConfiguredKey := hygon.ConfiguredRegistrationAnnotation(catalog)
	annoKeys := make([]string, 0, 4)
	for k := range node.Annotations {
		if isPodFactNodeAnnotation(k, hygonConfiguredKey) {
			annoKeys = append(annoKeys, k)
		}
	}
	slices.Sort(annoKeys)
	writeFactLength(h, len(annoKeys))
	for _, k := range annoKeys {
		writeFactString(h, k)
		writeFactString(h, node.Annotations[k])
	}
	var sum [sha256.Size]byte
	return fmt.Sprintf("%p/%x", catalog, h.Sum(sum[:0]))
}
