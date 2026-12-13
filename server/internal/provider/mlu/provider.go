package mlu

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

type Cambricon struct {
	labelsSelector string
	catalog        devicecatalog.Source
}

func NewCambricon(labelSelector string, catalog devicecatalog.Source) *Cambricon {
	return &Cambricon{
		labelsSelector: labelSelector,
		catalog:        catalog,
	}
}

func (c *Cambricon) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Parse(c.labelsSelector)
}

func (c *Cambricon) GetProvider() string {
	return CambriconMLUDevice
}

func (c *Cambricon) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	var catalog *devicecatalog.Snapshot
	if c.catalog != nil {
		catalog = c.catalog.Snapshot()
	}
	plan, found := resolveSMLUCapacity(node, catalog)
	if !found {
		return nil, nil
	}
	if plan.invalid {
		return nil, fmt.Errorf("node %s has invalid or conflicting Cambricon SMLU capacity", node.Name)
	}
	unconfigured := catalog != nil && catalog.Loaded() && !plan.configured
	nodedevices := make([]*util.DeviceInfo, 0, plan.cards)
	for i := int64(0); i < plan.cards; i++ {
		slotID := fmt.Sprintf("%s-cambricon-mlu-%d", node.Name, i)
		nodedevices = append(nodedevices, &util.DeviceInfo{
			Index:        uint(i),
			ID:           slotID,
			AliasId:      slotID,
			Count:        100,
			Devmem:       int32(plan.perCardMiB),
			Devcore:      100,
			Numa:         0,
			Mode:         ModeSMLU,
			Unconfigured: unconfigured,
		})
	}
	return nodedevices, nil
}
