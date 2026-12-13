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

// RegistrationInputsMatcher is optionally implemented by providers whose device
// inventory is asynchronously enriched from upstream telemetry. Returning true
// means none of the node fields or annotations read by this provider changed
// between prev and next, so a local-only sync can safely retain prior enriched
// devices for the same node UID and device catalog version.
type RegistrationInputsMatcher interface {
	SameRegistrationInputs(prev, next *corev1.Node) bool
}
