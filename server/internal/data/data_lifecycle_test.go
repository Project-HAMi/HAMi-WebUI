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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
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
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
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
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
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

func TestStartInformersCancelsPromptlyOnContextCancel(t *testing.T) {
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

	t.Run("already_canceled_context", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
			cacheSyncTimeout: 10 * time.Second,
		}
		_ = d.informers.Core().V1().Nodes().Informer()

		if err := d.startInformers(); !errors.Is(err, context.Canceled) {
			t.Fatalf("startInformers on canceled context = %v, want context.Canceled", err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Fatalf("expected no API calls on pre-canceled context, got %d", len(actions))
		}
	})
}

func TestNewNodeRepoAndNewPodRepoFailFastOnCacheSyncTimeout(t *testing.T) {
	t.Run("node_repo_timeout", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no RBAC"))
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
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
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &Data{
			k8sCl:            client,
			informers:        informers.NewSharedInformerFactory(client, 0),
			ctx:              ctx,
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

func TestStartInformersCancelsStalledNodeWatchOnPodSyncTimeout(t *testing.T) {
	base := newResourceTestClient()
	base.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no RBAC"))
	})

	nodeWatchStarted := make(chan struct{})
	nodeWatchCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	client := ctxObservingClient{
		Interface: base,
		onNodeWatch: func(ctx context.Context, _ metav1.ListOptions) (watch.Interface, error) {
			startOnce.Do(func() { close(nodeWatchStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(nodeWatchCanceled) })
			return nil, ctx.Err()
		},
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory, continuity := newTrackedInformerFactory(runCtx, client, 0)
	d := &Data{
		k8sCl:            client,
		informers:        factory,
		continuity:       continuity,
		ctx:              runCtx,
		cancel:           cancel,
		cacheSyncTimeout: 300 * time.Millisecond,
	}

	catalog := devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateDisabled}}
	started := time.Now()
	_, err := NewPodRepo(d, log.NewStdLogger(io.Discard), &conf.Bootstrap{}, catalog)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("NewPodRepo took %s with stalled Node WATCH, expected prompt Shutdown", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewPodRepo error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "*v1.Pod") {
		t.Fatalf("NewPodRepo error = %q, want *v1.Pod", err)
	}
	select {
	case <-nodeWatchStarted:
	default:
		t.Fatal("expected Node informer to enter pre-header WATCH before Pod sync timed out")
	}
	select {
	case <-nodeWatchCanceled:
	default:
		t.Fatal("stalled pre-header Node WATCH was not canceled during d.close() -> Shutdown()")
	}
	select {
	case <-d.done():
	default:
		t.Fatal("Data lifecycle was not closed after Pod sync timeout")
	}
}
