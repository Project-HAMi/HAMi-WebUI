package data

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/provider/util"
)

const defaultNodeRefreshInterval = 30 * time.Second

type nodeRepo struct {
	data                  *Data
	nodeNotify            chan struct{}
	refreshInterval       time.Duration
	nodeLister            listerscorev1.NodeLister
	nodes                 map[k8stypes.UID]*biz.Node
	rawNodes              map[k8stypes.UID]*corev1.Node
	nodeCatalogVersion    uint64
	log                   *log.Helper
	mutex                 sync.RWMutex
	syncMu                sync.Mutex
	localVersion          atomic.Uint64
	publishedLocalVersion atomic.Uint64
	catalogVersion        atomic.Uint64
	hasSeeded             atomic.Bool
	providers             []nodeProvider
}

type nodeReuseSnapshot struct {
	nodes          map[k8stypes.UID]*biz.Node
	rawNodes       map[k8stypes.UID]*corev1.Node
	catalogVersion uint64
}

type nodeProvider struct {
	provider.Provider
	selector labels.Selector
}

// NewNodeProviders resolves the same selectors for legacy and physical inventories.
// Each provider owns the default used when its configuration is omitted.
func NewNodeProviders(data *Data, nodeSelectors map[string]string, logger log.Logger, catalog devicecatalog.Source) []nodeProvider {
	providerLog := log.NewHelper(logger)
	hygonSelectors := hygon.ParseSelectors(nodeSelectors[biz.HygonHCUDevice], nodeSelectors[biz.HygonGPUDevice])
	registered := []provider.Provider{
		nvidia.NewNvidia(data.promCl, providerLog, nodeSelectors[biz.NvidiaGPUDevice]),
		mlu.NewCambricon(nodeSelectors[biz.CambriconGPUDevice], catalog),
		ascend.NewAscend(data.promCl, providerLog, nodeSelectors[biz.AscendGPUDevice], catalog),
		hygon.NewHygonWithConfig(data.promCl, providerLog, nodeSelectors[biz.HygonGPUDevice], hygonSelectors.HCU, catalog),
		hygon.NewHCUWithConfig(providerLog, nodeSelectors[biz.HygonHCUDevice], hygonSelectors.DCU, catalog),
		metax.NewMetax(providerLog, nodeSelectors[biz.MetaxGPUDevice], catalog),
	}
	enabled := make([]nodeProvider, 0, len(registered))
	for _, p := range registered {
		selector, err := p.GetNodeDevicePluginLabels()
		if err != nil {
			providerLog.Warnw("msg", "ignoring provider with invalid node selector", "provider", p.GetProvider(), "err", err)
			continue
		}
		enabled = append(enabled, nodeProvider{Provider: p, selector: selector})
	}
	return enabled
}

func NewNodeRepo(data *Data, providers []nodeProvider, logger log.Logger, catalog devicecatalog.Source) (biz.NodeRepo, error) {
	nodeRepo := &nodeRepo{
		data:            data,
		nodeNotify:      make(chan struct{}, 1),
		refreshInterval: defaultNodeRefreshInterval,
		nodes:           map[k8stypes.UID]*biz.Node{},
		log:             log.NewHelper(logger),
		providers:       providers,
	}
	// Subscribe first: the initial node sync must not miss a catalog change.
	catalog.Subscribe(func(_, _ *devicecatalog.Snapshot) {
		nodeRepo.catalogVersion.Add(1)
		nodeRepo.markLocalChange()
	})
	if err := nodeRepo.init(); err != nil {
		return nil, err
	}
	return nodeRepo, nil
}

func (r *nodeRepo) markLocalChange() {
	r.localVersion.Add(1)
	r.notifyNodeChange()
}

func (r *nodeRepo) notifyNodeChange() {
	select {
	case r.nodeNotify <- struct{}{}:
	default:
	}
}

func (r *nodeRepo) stopChan() <-chan struct{} {
	if r.data == nil {
		return nil
	}
	return r.data.done()
}

func (r *nodeRepo) updateLocalNodes() {
	stopCh := r.stopChan()
	var tickCh <-chan time.Time
	if r.refreshInterval > 0 {
		ticker := time.NewTicker(r.refreshInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-stopCh:
			return
		case <-r.nodeNotify:
		case <-tickCh:
		}
		select {
		case <-stopCh:
			return
		default:
		}
		r.refreshLocalNodes(stopCh)
	}
}

func (r *nodeRepo) seedLocalNodes() {
	r.syncLocalNodes()
}

func (r *nodeRepo) ensureFreshLocalNodes() {
	if !r.hasSeeded.Load() || r.publishedLocalVersion.Load() == r.localVersion.Load() {
		return
	}
	r.syncLocalNodes()
}

func (r *nodeRepo) syncLocalNodes() {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	// Load localVersion before catalogVersion: catalog.Subscribe increments
	// catalogVersion before markLocalChange, so observing a newer localVersion
	// guarantees observing the corresponding catalogVersion too.
	targetVersion := r.localVersion.Load()
	if r.hasSeeded.Load() && r.publishedLocalVersion.Load() >= targetVersion {
		return
	}
	r.mutex.RLock()
	reuse := &nodeReuseSnapshot{
		nodes:          r.nodes,
		rawNodes:       r.rawNodes,
		catalogVersion: r.nodeCatalogVersion,
	}
	r.mutex.RUnlock()
	curCatalogVersion := r.catalogVersion.Load()
	// A pre-canceled context lets ContextProvider implementations decode local
	// Kubernetes node registrations without blocking on Prometheus.
	localCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, raw, ok := r.buildLocalNodes(localCtx, r.stopChan(), reuse, curCatalogVersion); ok {
		r.mutex.Lock()
		if !r.hasSeeded.Load() || r.publishedLocalVersion.Load() < targetVersion {
			r.nodes = n
			r.rawNodes = raw
			r.nodeCatalogVersion = curCatalogVersion
			r.publishedLocalVersion.Store(targetVersion)
			r.hasSeeded.Store(true)
		}
		r.mutex.Unlock()
	}
}

func (r *nodeRepo) refreshLocalNodes(stopCh <-chan struct{}) {
	startVersion := r.localVersion.Load()
	curCatalogVersion := r.catalogVersion.Load()
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stopCh != nil {
		go func(done <-chan struct{}) {
			select {
			case <-stopCh:
				cancel()
			case <-done:
			}
		}(baseCtx.Done())
	}
	refreshCtx := baseCtx
	if r.data != nil && r.data.promCl != nil {
		pinnedCtx, _, pinErr := r.data.promCl.PinHeaders(baseCtx)
		if pinErr != nil {
			r.log.Warnw("msg", "skipping Prometheus enrichment for legacy node refresh: unable to pin routing headers", "err", pinErr)
			cancel()
		} else {
			refreshCtx = pinnedCtx
		}
	}

	if n, raw, ok := r.buildLocalNodes(refreshCtx, stopCh, nil, curCatalogVersion); ok {
		r.mutex.Lock()
		if r.hasSeeded.Load() && r.localVersion.Load() != startVersion {
			// Local Kubernetes state moved ahead while Prometheus enrichment was in
			// flight; do not overwrite the newer local snapshot with an older pass.
			r.mutex.Unlock()
			r.notifyNodeChange()
			return
		}
		r.nodes = n
		r.rawNodes = raw
		r.nodeCatalogVersion = curCatalogVersion
		r.publishedLocalVersion.Store(startVersion)
		r.mutex.Unlock()
	}
}

func (r *nodeRepo) buildLocalNodes(
	fetchCtx context.Context,
	stopCh <-chan struct{},
	reuse *nodeReuseSnapshot,
	catalogVersion uint64,
) (map[k8stypes.UID]*biz.Node, map[k8stypes.UID]*corev1.Node, bool) {
	n := map[k8stypes.UID]*biz.Node{}
	raw := map[k8stypes.UID]*corev1.Node{}
	allNodes, err := r.nodeLister.List(labels.Everything())
	if err != nil {
		r.log.Warnf("list node info error: %s", err)
		return n, raw, true
	}
	for _, p := range r.providers {
		select {
		case <-stopCh:
			return nil, nil, false
		default:
		}
		providerName := p.GetProvider()
		for _, node := range allNodes {
			select {
			case <-stopCh:
				return nil, nil, false
			default:
			}
			if !p.selector.Matches(labels.Set(node.Labels)) {
				continue
			}
			if _, ok := n[node.UID]; !ok {
				n[node.UID] = r.fetchNodeInfo(node)
				raw[node.UID] = node
			}
			// On local-only refreshes, preserve prior Prometheus-enriched devices
			// (such as legacy DCU serial mappings and Ascend health) whenever this
			// exact node's registration inputs and the device catalog did not change.
			if reuse != nil && reuse.catalogVersion == catalogVersion {
				prevRaw := reuse.rawNodes[node.UID]
				prevBiz := reuse.nodes[node.UID]
				if prevRaw != nil && prevBiz != nil && providerCanReuseDevices(p.Provider, prevRaw, node) {
					for _, prevDev := range prevBiz.Devices {
						if prevDev.Provider == providerName {
							n[node.UID].Devices = append(n[node.UID].Devices, prevDev)
						}
					}
					continue
				}
			}
			var devices []*util.DeviceInfo
			if ctxProvider, ok := p.Provider.(provider.ContextProvider); ok {
				devices, err = ctxProvider.FetchDevicesContext(fetchCtx, node)
			} else {
				devices, err = p.FetchDevices(node)
			}
			if err != nil {
				r.log.Warnf("list devices info error: %s", err)
				continue
			}
			for _, device := range devices {
				n[node.UID].Devices = append(n[node.UID].Devices, &biz.DeviceInfo{
					Index:                   int(device.Index),
					Id:                      device.ID,
					AliasId:                 device.AliasId,
					RegistrationID:          device.RegistrationID,
					Count:                   device.Count,
					Devmem:                  device.Devmem,
					Devcore:                 device.Devcore,
					CoreCapacityUnavailable: device.CoreCapacityUnavailable,
					AscendHamiCoreEnabled:   device.AscendHamiCoreEnabled,
					Type:                    device.Type,
					Numa:                    device.Numa,
					Mode:                    device.Mode,
					Health:                  device.Health,
					NodeName:                node.Name,
					NodeUid:                 string(node.UID),
					Provider:                providerName,
					Driver:                  device.Driver,
					MigProfiles:             bizMigProfiles(device.MigProfiles),
					Unconfigured:            device.Unconfigured,
				})
			}
		}
	}
	return n, raw, true
}

func bizMigProfiles(profiles []util.MigProfile) []biz.MigProfile {
	if len(profiles) == 0 {
		return nil
	}
	result := make([]biz.MigProfile, 0, len(profiles))
profiles:
	for _, profile := range profiles {
		if profile.SliceCount > math.MaxInt32 {
			continue
		}
		converted := biz.MigProfile{
			Name:       profile.Name,
			MemoryMB:   profile.MemoryMB,
			SliceCount: int32(profile.SliceCount),
			Core:       profile.Core,
		}
		for _, placement := range profile.Placements {
			if placement.Start > math.MaxInt32 || placement.Size > math.MaxInt32 {
				continue profiles
			}
			converted.Placements = append(converted.Placements, biz.MigPlacement{Start: int32(placement.Start), Size: int32(placement.Size)})
		}
		result = append(result, converted)
	}
	return result
}

func (r *nodeRepo) init() error {
	nodes := r.data.informers.Core().V1().Nodes()
	r.nodeLister = nodes.Lister()
	if _, err := nodes.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    r.onAddNode,
		UpdateFunc: r.onUpdateNode,
		DeleteFunc: r.onDeletedNode,
	}); err != nil {
		return fmt.Errorf("watch nodes: %w", err)
	}
	if err := r.data.startInformers(); err != nil {
		return err
	}
	r.seedLocalNodes()
	go r.updateLocalNodes()
	r.notifyNodeChange()
	return nil
}

func (r *nodeRepo) onAddNode(obj interface{}) {
	r.markLocalChange()
}

func (r *nodeRepo) onUpdateNode(old interface{}, new interface{}) {
	if !nodeUpdateAffectsInventory(old, new) {
		return
	}
	r.markLocalChange()
}

func (r *nodeRepo) onDeletedNode(obj interface{}) {
	r.markLocalChange()
}

func providerCanReuseDevices(p provider.Provider, prev, next *corev1.Node) bool {
	if matcher, ok := p.(provider.RegistrationInputsMatcher); ok {
		return matcher.SameRegistrationInputs(prev, next)
	}
	return !nodeUpdateAffectsInventory(prev, next)
}

func nodeUpdateAffectsInventory(oldObj, newObj interface{}) bool {
	oldNode, okOld := oldObj.(*corev1.Node)
	newNode, okNew := newObj.(*corev1.Node)
	if !okOld || !okNew || oldNode == nil || newNode == nil {
		return true
	}
	if oldNode.UID != newNode.UID ||
		oldNode.Name != newNode.Name ||
		!oldNode.CreationTimestamp.Equal(&newNode.CreationTimestamp) ||
		oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
		oldNode.Status.NodeInfo != newNode.Status.NodeInfo ||
		nodeInternalIP(oldNode) != nodeInternalIP(newNode) ||
		nodeReady(oldNode) != nodeReady(newNode) {
		return true
	}
	return !maps.Equal(oldNode.Labels, newNode.Labels) ||
		!nodeInventoryAnnotationsEqual(oldNode, newNode) ||
		!resourceListsEqual(oldNode.Status.Capacity, newNode.Status.Capacity) ||
		!resourceListsEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable)
}

func nodeInventoryAnnotationsEqual(oldNode, newNode *corev1.Node) bool {
	if maps.Equal(oldNode.Annotations, newNode.Annotations) {
		return true
	}
	multiAscendReg := countAscendRegisterAnnotations(oldNode.Annotations) > 1 ||
		countAscendRegisterAnnotations(newNode.Annotations) > 1
	for k, oldVal := range oldNode.Annotations {
		if newVal, ok := newNode.Annotations[k]; ok && oldVal == newVal {
			continue
		}
		if !isIgnorableNodeInventoryAnnotation(k, multiAscendReg) {
			return false
		}
	}
	for k := range newNode.Annotations {
		if _, ok := oldNode.Annotations[k]; ok {
			continue
		}
		if !isIgnorableNodeInventoryAnnotation(k, multiAscendReg) {
			return false
		}
	}
	return true
}

func countAscendRegisterAnnotations(annotations map[string]string) int {
	count := 0
	for k := range annotations {
		if strings.HasPrefix(k, ascend.RegisterAnnotationPrefix) {
			count++
		}
	}
	return count
}

func isIgnorableNodeInventoryAnnotation(key string, multiAscendReg bool) bool {
	switch key {
	case nvidia.NodeLockNvidia, nvidia.HandshakeAnnos:
		return true
	}
	if word, ok := strings.CutPrefix(key, ascend.HandshakeAnnotationPrefix); ok && word != "" {
		// Multi-model Ascend registrations use per-model handshake timestamps to
		// break duplicate device ID ties; keep refreshing whenever more than one
		// Ascend registration annotation is present on the node.
		return !multiAscendReg
	}
	return false
}

func resourceListsEqual(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !av.Equal(bv) {
			return false
		}
	}
	return true
}

func nodeInternalIP(node *corev1.Node) string {
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP {
			return addr.Address
		}
	}
	return ""
}

func nodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// A Node that no kubelet created can lack nodeInfo.
func capitalize(value string) string {
	runes := []rune(value)
	if len(runes) == 0 {
		return ""
	}
	return strings.ToUpper(string(runes[0])) + strings.ToLower(string(runes[1:]))
}

func (r *nodeRepo) fetchNodeInfo(node *corev1.Node) *biz.Node {
	n := &biz.Node{
		IsSchedulable: !node.Spec.Unschedulable,
		IP:            nodeInternalIP(node),
		IsReady:       nodeReady(node),
	}
	n.Uid = string(node.UID)
	n.Name = node.Name
	n.OSImage = node.Status.NodeInfo.OSImage
	n.OperatingSystem = capitalize(node.Status.NodeInfo.OperatingSystem)
	n.KernelVersion = node.Status.NodeInfo.KernelVersion
	n.ContainerRuntimeVersion = node.Status.NodeInfo.ContainerRuntimeVersion
	n.KubeletVersion = node.Status.NodeInfo.KubeletVersion
	n.KubeProxyVersion = node.Status.NodeInfo.KubeProxyVersion
	n.Architecture = strings.ToUpper(node.Status.NodeInfo.Architecture)
	n.CreationTimestamp = node.CreationTimestamp.Format("2006-01-02 15:04:05")
	return n
}

func (r *nodeRepo) ListAll(context.Context) ([]*biz.Node, error) {
	r.ensureFreshLocalNodes()
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	var nodeList []*biz.Node
	for _, node := range r.nodes {
		nodeList = append(nodeList, node)
	}
	return nodeList, nil
}

func (r *nodeRepo) GetNode(_ context.Context, uid string) (*biz.Node, error) {
	r.ensureFreshLocalNodes()
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	node, ok := r.nodes[k8stypes.UID(uid)]
	if !ok {
		return nil, errors.New("node not found")
	}
	return node, nil
}

func (r *nodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	r.ensureFreshLocalNodes()
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	var deviceList []*biz.DeviceInfo
	for _, node := range r.nodes {
		deviceList = append(deviceList, node.Devices...)
	}
	return deviceList, nil
}

func (r *nodeRepo) FindDeviceByAliasId(aliasId string) (*biz.DeviceInfo, error) {
	if aliasId == "" {
		return nil, errors.New("empty device alias")
	}
	r.ensureFreshLocalNodes()
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	for _, node := range r.nodes {
		for _, d := range node.Devices {
			if d.AliasId == aliasId {
				return d, nil
			}
		}
	}
	return nil, errors.New(fmt.Sprintf("aliasID:%s device not found", aliasId))
}
