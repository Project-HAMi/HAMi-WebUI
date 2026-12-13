package provider

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"vgpu/internal/provider/util"
)

type Provider interface {
	GetNodeDevicePluginLabels() (labels.Selector, error)
	GetProvider() string
	FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error)
}

// ContextProvider is optionally implemented by providers that enrich node device
// inventory with upstream queries so callers can propagate cancellation and
// pinned Prometheus routing headers across a refresh cycle.
type ContextProvider interface {
	FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error)
}

// PreviousDevicesValidator is optionally implemented by providers returning
// util.ErrTelemetryUnavailable so node refresh only reuses prior devices when
// they still match the node's current Kubernetes registration and capacity.
type PreviousDevicesValidator interface {
	CanReusePreviousDevices(node *corev1.Node, prev []*util.DeviceInfo) bool
}
