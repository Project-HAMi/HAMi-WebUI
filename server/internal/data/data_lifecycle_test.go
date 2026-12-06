package data

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"

	"github.com/go-kratos/kratos/v2/log"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestStartInformersTimesOutOnSyncFailureAndStopsInformers(t *testing.T) {
	t.Run("rbac_forbidden", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no RBAC"))
		})
		stop := make(chan struct{})
		defer close(stop)
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 150 * time.Millisecond,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		started := time.Now()
		err := d.startInformers()
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("startInformers took %s, expected bounded timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("startInformers error = %v, want context.DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "*v1.Node") || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("startInformers error = %q, want unsynced resource and timeout detail", err)
		}
		select {
		case <-d.done():
		default:
			t.Fatal("Data lifecycle was not closed after cache sync timeout")
		}
		// Repeated close and subsequent startInformers must remain safe and fail immediately.
		d.close()
		if err := d.startInformers(); !errors.Is(err, context.Canceled) {
			t.Fatalf("second startInformers after close = %v, want context.Canceled", err)
		}
	})

	t.Run("hung_apiserver_list", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			<-release
			return true, nil, context.DeadlineExceeded
		})
		stop := make(chan struct{})
		defer close(stop)
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 150 * time.Millisecond,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		started := time.Now()
		err := d.startInformers()
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("startInformers took %s on hung APIServer, expected bounded timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("startInformers error = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-d.done():
		default:
			t.Fatal("Data lifecycle was not closed after hung APIServer timeout")
		}
	})
}

func TestStartInformersCancelsPromptlyOnStopAndContextCancel(t *testing.T) {
	t.Run("stopCh_closed", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		listStarted := make(chan struct{})
		var once sync.Once
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			once.Do(func() { close(listStarted) })
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no RBAC"))
		})
		stop := make(chan struct{})
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 10 * time.Second,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		go func() {
			<-listStarted
			close(stop)
		}()

		started := time.Now()
		err := d.startInformers()
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("startInformers took %s after stopCh closed", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("startInformers error = %v, want context.Canceled", err)
		}
	})

	t.Run("parent_context_canceled", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		listStarted := make(chan struct{})
		var once sync.Once
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			once.Do(func() { close(listStarted) })
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no RBAC"))
		})
		ctx, cancel := context.WithCancel(context.Background())
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
			cacheSyncTimeout: 10 * time.Second,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		go func() {
			<-listStarted
			cancel()
		}()

		started := time.Now()
		err := d.startInformers()
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("startInformers took %s after parent context canceled", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("startInformers error = %v, want context.Canceled", err)
		}
	})

	t.Run("already_closed_stopCh", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		stop := make(chan struct{})
		close(stop)
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 10 * time.Second,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		if err := d.startInformers(); !errors.Is(err, context.Canceled) {
			t.Fatalf("startInformers on closed stopCh = %v, want context.Canceled", err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Fatalf("expected no API calls on pre-closed stopCh, got %d", len(actions))
		}
	})
}

func TestNewNodeRepoAndNewPodRepoFailFastOnCacheSyncTimeout(t *testing.T) {
	t.Run("node_repo_timeout", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no RBAC"))
		})
		stop := make(chan struct{})
		defer close(stop)
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 150 * time.Millisecond,
		}
		catalog := devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateDisabled}}
		started := time.Now()
		_, err := NewNodeRepo(d, nil, log.NewStdLogger(io.Discard), catalog)
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("NewNodeRepo took %s, expected bounded startup timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("NewNodeRepo error = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-d.done():
		default:
			t.Fatal("Data lifecycle was not closed after NewNodeRepo cache sync timeout")
		}
	})

	t.Run("pod_repo_timeout_after_nodes_synced", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no RBAC"))
		})
		stop := make(chan struct{})
		defer close(stop)
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			stopCh:           stop,
			cacheSyncTimeout: 300 * time.Millisecond,
		}
		catalog := devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateDisabled}}
		started := time.Now()
		_, err := NewPodRepo(d, log.NewStdLogger(io.Discard), &conf.Bootstrap{}, catalog)
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("NewPodRepo took %s, expected bounded startup timeout", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("NewPodRepo error = %v, want context.DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "*v1.Pod") {
			t.Fatalf("NewPodRepo error = %q, want *v1.Pod", err)
		}
		select {
		case <-d.done():
		default:
			t.Fatal("Data lifecycle was not closed after NewPodRepo cache sync timeout")
		}
	})
}
