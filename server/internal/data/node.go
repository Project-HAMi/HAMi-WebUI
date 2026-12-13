package data

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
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
	data            *Data
	nodeNotify      chan struct{}
	refreshInterval time.Duration
	nodeLister      listerscorev1.NodeLister
	nodes           map[k8stypes.UID]*biz.Node
	log             *log.Helper
	mutex           sync.RWMutex
	providers       []nodeProvider
	hasHeaderFP     bool
	lastHeaderFP    string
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
		mlu.NewCambricon(data.promCl, providerLog, nodeSelectors[biz.CambriconGPUDevice]),
		ascend.NewAscend(data.promCl, providerLog, nodeSelectors[biz.AscendGPUDevice], catalog),
		hygon.NewHygonWithConfig(data.promCl, providerLog, nodeSelectors[biz.HygonGPUDevice], hygonSelectors.HCU, catalog),
		hygon.NewHCUWithConfig(providerLog, nodeSelectors[biz.HygonHCUDevice], hygonSelectors.DCU, catalog),
		metax.NewMetax(data.promCl, providerLog, nodeSelectors[biz.MetaxGPUDevice]),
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
		nodeRepo.notifyNodeChange()
	})
	if err := nodeRepo.init(); err != nil {
		return nil, err
	}
	return nodeRepo, nil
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

func (r *nodeRepo) refreshLocalNodes(stopCh <-chan struct{}) {
	r.mutex.RLock()
	prevNodes := r.nodes
	r.mutex.RUnlock()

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
		pinnedCtx, fp, pinErr := r.data.promCl.PinHeaders(baseCtx)
		if pinErr != nil {
			r.log.Warnw("msg", "skipping Prometheus enrichment for legacy node refresh: unable to pin routing headers", "err", pinErr)
			cancel()
		} else {
			refreshCtx = pinnedCtx
			if r.hasHeaderFP && r.lastHeaderFP != fp {
				prevNodes = nil
			}
			r.hasHeaderFP = true
			r.lastHeaderFP = fp
		}
	}

	n := map[k8stypes.UID]*biz.Node{}
	for _, p := range r.providers {
		select {
		case <-stopCh:
			return
		default:
		}
		nodes, err := r.nodeLister.List(p.selector)
		if err != nil {
			r.log.Warnf("list node info error: %s", err)
			continue
		}
		for _, node := range nodes {
			select {
			case <-stopCh:
				return
			default:
			}
			bizNode := r.fetchNodeInfo(node)
			if _, ok := n[node.UID]; !ok {
				n[node.UID] = bizNode
			}
			var devices []*util.DeviceInfo
			if ctxProvider, ok := p.Provider.(provider.ContextProvider); ok {
				devices, err = ctxProvider.FetchDevicesContext(refreshCtx, node)
			} else {
				devices, err = p.FetchDevices(node)
			}
			if err != nil {
				r.log.Warnf("list devices info error: %s", err)
				if errors.Is(err, util.ErrTelemetryUnavailable) {
					if prev := prevNodes[node.UID]; prev != nil {
						var prevForProvider []*biz.DeviceInfo
						for _, d := range prev.Devices {
							if d.Provider == p.GetProvider() {
								prevForProvider = append(prevForProvider, d)
							}
						}
						canReuse := len(prevForProvider) > 0
						if canReuse {
							if validator, ok := p.Provider.(provider.PreviousDevicesValidator); ok {
								canReuse = validator.CanReusePreviousDevices(node, bizDevicesToUtil(prevForProvider))
							}
						}
						if canReuse {
							n[node.UID].Devices = append(n[node.UID].Devices, prevForProvider...)
						}
					}
				}
				continue
			}
			for _, device := range devices {
				devmem := device.Devmem
				if device.MemoryUnavailable {
					prevMem := findPrevDeviceMemory(prevNodes[node.UID], p.GetProvider(), device)
					if prevMem <= 0 {
						continue
					}
					devmem = prevMem
				}
				n[node.UID].Devices = append(n[node.UID].Devices, &biz.DeviceInfo{
					Index:          int(device.Index),
					Id:             device.ID,
					AliasId:        device.AliasId,
					RegistrationID: device.RegistrationID,
					Count:          device.Count,
					Devmem:         devmem,
					Devcore:        device.Devcore,
					Type:           device.Type,
					Numa:           device.Numa,
					Mode:           device.Mode,
					Health:         device.Health,
					NodeName:       node.Name,
					NodeUid:        string(node.UID),
					Provider:       p.GetProvider(),
					Driver:         device.Driver,
					MigProfiles:    bizMigProfiles(device.MigProfiles),
					Unconfigured:   device.Unconfigured,
				})
			}
		}
	}
	r.mutex.Lock()
	r.nodes = n
	r.mutex.Unlock()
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
	go r.updateLocalNodes()
	r.notifyNodeChange()
	return nil
}

func (r *nodeRepo) onAddNode(obj interface{}) {
	r.notifyNodeChange()
}

func (r *nodeRepo) onUpdateNode(old interface{}, new interface{}) {
	if !nodeUpdateAffectsInventory(old, new) {
		return
	}
	r.notifyNodeChange()
}

func (r *nodeRepo) onDeletedNode(obj interface{}) {
	r.notifyNodeChange()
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
		!maps.Equal(oldNode.Annotations, newNode.Annotations) ||
		!resourceListsEqual(oldNode.Status.Capacity, newNode.Status.Capacity) ||
		!resourceListsEqual(oldNode.Status.Allocatable, newNode.Status.Allocatable)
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
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	var nodeList []*biz.Node
	for _, node := range r.nodes {
		nodeList = append(nodeList, node)
	}
	return nodeList, nil
}

func (r *nodeRepo) GetNode(_ context.Context, uid string) (*biz.Node, error) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	node, ok := r.nodes[k8stypes.UID(uid)]
	if !ok {
		return nil, errors.New("node not found")
	}
	return node, nil
}

func (r *nodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	var deviceList []*biz.DeviceInfo
	for _, node := range r.nodes {
		deviceList = append(deviceList, node.Devices...)
	}
	return deviceList, nil
}

func bizDevicesToUtil(devices []*biz.DeviceInfo) []*util.DeviceInfo {
	out := make([]*util.DeviceInfo, 0, len(devices))
	for _, d := range devices {
		out = append(out, &util.DeviceInfo{
			ID:      d.Id,
			AliasId: d.AliasId,
			Index:   uint(d.Index),
			Count:   d.Count,
			Devmem:  d.Devmem,
			Mode:    d.Mode,
		})
	}
	return out
}

func findPrevDeviceMemory(prev *biz.Node, providerName string, device *util.DeviceInfo) int32 {
	if prev == nil || device == nil {
		return 0
	}
	for _, d := range prev.Devices {
		if d.Provider == providerName &&
			d.Id == device.ID &&
			d.AliasId == device.AliasId &&
			d.Mode == device.Mode &&
			d.Count == device.Count &&
			d.Devmem > 0 {
			return d.Devmem
		}
	}
	return 0
}

func (r *nodeRepo) FindDeviceByAliasId(aliasId string) (*biz.DeviceInfo, error) {
	if aliasId == "" {
		return nil, errors.New("empty device alias")
	}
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
