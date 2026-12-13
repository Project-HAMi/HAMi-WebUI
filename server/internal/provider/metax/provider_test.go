package metax

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider/util"
)

func TestRegisteredSGPUsSurviveMissingTelemetry(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Annotations: map[string]string{
		MetaxSDeviceAnno: `[{"uuid":"card-A","model":"sgpu","totalVRam":65536},{"uuid":"card-B","model":"C500","totalCompute":100}]`,
	}}}
	for _, tc := range []struct {
		name, samples, modelA string
		indexA                uint
	}{
		{"cold start", "[]", "", 0},
		{"only card A scraped", `[{"metric":{"uuid":"card-A","deviceId":"0","modelName":"MXC500"},"value":[1,"1"]}]`, "MXC500", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if q := r.FormValue("query"); q != `mx_gpu_state{Hostname="node"}` {
					t.Errorf("unexpected query %q", q)
				}
				if _, err := fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, tc.samples); err != nil {
					t.Errorf("write metrics response: %v", err)
				}
			}))
			defer srv.Close()
			logger := log.NewStdLogger(io.Discard)
			client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, logger)
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewMetax(client, log.NewHelper(logger), "").FetchDevices(node)
			if err != nil || len(got) != 2 {
				t.Fatalf("devices = %+v, error = %v", got, err)
			}
			if a := got[0]; a.ID != "card-A" || a.AliasId != a.ID || a.Type != tc.modelA || a.Index != tc.indexA || a.Devmem != 65536 {
				t.Errorf("card A = %+v", a)
			}
			if b := got[1]; b.ID != "card-B" || b.AliasId != b.ID || b.Type != "C500" || b.Devcore != 100 {
				t.Errorf("card B = %+v", b)
			}
		})
	}
}

func TestNativeDevicesReturnErrorWhenPrometheusFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "prometheus down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	logger := log.NewStdLogger(io.Discard)
	client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "metax-node"},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceName(MeteaxDevice): resource.MustParse("2"),
			},
		},
	}
	gotErr := func() error {
		_, err := NewMetax(client, log.NewHelper(logger), "").FetchDevices(node)
		return err
	}()
	if !errors.Is(gotErr, util.ErrTelemetryUnavailable) {
		t.Fatalf("expected ErrTelemetryUnavailable for native MetaX when Prometheus fails, got %v", gotErr)
	}
}

func TestNativeDevicesRejectIncompleteMemoryTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		w.Header().Set("Content-Type", "application/json")
		if q == `mx_gpu_state{Hostname="metax-node"}` {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+
				`{"metric":{"uuid":"GPU-mx-ok","deviceId":"0","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]},`+
				`{"metric":{"uuid":"GPU-mx-partial","deviceId":"1","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]}`+
				`]}}`)
			return
		}
		if strings.Contains(q, `uuid="GPU-mx-ok"`) {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"uuid":"GPU-mx-ok"},"value":[1,"67108864"]}]}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[{"metric":{"uuid":"GPU-mx-partial"},"value":[1,"67108864"]}]}}`)
	}))
	defer srv.Close()

	logger := log.NewStdLogger(io.Discard)
	client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "metax-node"},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceName(MeteaxDevice): resource.MustParse("2"),
			},
		},
	}
	devices, err := NewMetax(client, log.NewHelper(logger), "").FetchDevices(node)
	if err != nil || len(devices) != 2 {
		t.Fatalf("FetchDevices(one partial memory) = (%+v, %v), want 2 devices with per-card availability", devices, err)
	}
	byID := map[string]*util.DeviceInfo{}
	for _, d := range devices {
		byID[d.ID] = d
	}
	if okDev := byID["GPU-mx-ok"]; okDev == nil || okDev.MemoryUnavailable || okDev.Devmem != 65536 {
		t.Fatalf("healthy sibling device = %+v, want Devmem=65536 MemoryUnavailable=false", okDev)
	}
	if partialDev := byID["GPU-mx-partial"]; partialDev == nil || !partialDev.MemoryUnavailable || partialDev.Devmem != 0 {
		t.Fatalf("partial-memory device = %+v, want Devmem=0 MemoryUnavailable=true", partialDev)
	}
}
