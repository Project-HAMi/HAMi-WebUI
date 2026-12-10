package data

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/hygon"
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
	_, err := r.data.informers.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: r.onFactsNode, UpdateFunc: func(_, current interface{}) { r.onFactsNode(current) }, DeleteFunc: r.onFactsNode})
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
	var currHygonPrefix string
	if r.factsCatalog != nil {
		currHygonPrefix = r.factsCatalog.Snapshot().HygonResourcePrefix()
	}
	var cachedNode *corev1.Node
	if r.nodeLister != nil {
		cachedNode, _ = r.nodeLister.Get(node.Name)
	}
	var ctx context.Context
	if r.data != nil {
		ctx = r.data.context()
	}
	for _, pod := range pods {
		r.onFactsPod(pod)
		if p, ok := pod.(*corev1.Pod); ok && hygon.HasAnyAllocationAnnotation(p, currHygonPrefix) {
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

func (r *podRepo) syncPodFacts(pod *corev1.Pod, beforeCommit func()) {
	snapshot := r.factsCatalog.Snapshot()
	nodeName := pod.Spec.NodeName
	if nodeName == "" {
		nodeName = pod.Annotations["hami.io/vgpu-node"]
	}
	var node *corev1.Node
	if nodeName != "" {
		node, _ = r.nodeLister.Get(nodeName)
	}
	evidence, options := r.hamiFactEvidence(pod, node, snapshot)
	baseAllocations := evidence.Allocations
	inputRevision := factInputRevision(snapshot, node)
	current := func() bool {
		if !r.isCachedVersion(pod) || r.factsCatalog.Snapshot() != snapshot {
			return false
		}
		if nodeName != "" {
			cur, err := r.nodeLister.Get(nodeName)
			if node == nil {
				return err != nil
			}
			if err != nil || cur.UID != node.UID || cur.ResourceVersion != node.ResourceVersion {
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

func factInputRevision(catalog *devicecatalog.Snapshot, node *corev1.Node) string {
	// Catalog snapshots are immutable. This process-local identity is never
	// exposed in public output; it detects same-RV configuration reinterpretation.
	if node == nil {
		return fmt.Sprintf("%p/missing-node", catalog)
	}
	return fmt.Sprintf("%p/%s/%s", catalog, node.UID, node.ResourceVersion)
}
