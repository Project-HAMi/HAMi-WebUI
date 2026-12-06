package data

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/google/wire"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
)

const (
	informerResyncPeriod     = time.Hour
	informerCacheSyncTimeout = 30 * time.Second
)

// ProviderSet is data providers.
var ProviderSet = wire.NewSet(
	NewData,
	NewDeviceCatalog,
	NewNodeProviders,
	NewNodeRepo,
	NewPodRepo,
	NewClusterRepo,
	NewPodFactsLedger,
	NewResourceSnapshotSource,
	wire.Bind(new(biz.PodRepo), new(*podRepo)),
	wire.Bind(new(biz.SchedulingRepo), new(*podRepo)),
)

// Data .
type Data struct {
	k8sCl      kubernetes.Interface
	eventsCl   kubernetes.Interface
	metadataCl metadata.Interface
	promCl     *prom.Client
	// Shared by the repositories, so each resource has one cache.
	continuity       *sharedContinuity
	informers        informers.SharedInformerFactory
	stopCh           <-chan struct{}
	cacheSyncTimeout time.Duration

	lifecycleOnce sync.Once
	ctx           context.Context
	cancel        context.CancelFunc
}

// NewData .
func NewData(ctx context.Context, logger log.Logger, promCl *prom.Client) (*Data, func(), error) {
	log := log.NewHelper(log.With(logger, "module", "vgpu-service/data"))
	cfg := config.GetConfigOrDie()
	k8sCl, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	eventsCl, err := newBoundedSchedulingEventClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	metadataCl, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	factory, continuity := newTrackedInformerFactory(k8sCl, informerResyncPeriod)
	d := &Data{
		k8sCl:            k8sCl,
		eventsCl:         eventsCl,
		metadataCl:       metadataCl,
		promCl:           promCl,
		informers:        factory,
		continuity:       continuity,
		stopCh:           runCtx.Done(),
		cacheSyncTimeout: informerCacheSyncTimeout,
		ctx:              runCtx,
		cancel:           cancel,
	}
	return d, func() {
		d.close()
		log.Info("message", "closing the data resources")
	}, nil
}

// MetadataClient returns the Kubernetes metadata-only client used for optional controller owner lookups.
func (d *Data) MetadataClient() metadata.Interface {
	if d == nil {
		return nil
	}
	return d.metadataCl
}

func (d *Data) initLifecycle() {
	d.lifecycleOnce.Do(func() {
		if d.ctx != nil && d.cancel != nil {
			return
		}
		base := d.ctx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithCancel(base)
		d.ctx = ctx
		d.cancel = cancel
		if d.stopCh != nil {
			select {
			case <-d.stopCh:
				cancel()
			default:
				go func() {
					select {
					case <-d.stopCh:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
		}
	})
}

func (d *Data) context() context.Context {
	if d == nil {
		return context.Background()
	}
	d.initLifecycle()
	return d.ctx
}

func (d *Data) done() <-chan struct{} {
	if d == nil {
		return nil
	}
	return d.context().Done()
}

func (d *Data) close() {
	if d == nil {
		return
	}
	d.initLifecycle()
	d.cancel()
	if d.informers != nil {
		d.informers.Shutdown()
	}
}

// startInformers starts the informers requested so far and waits for their caches.
func (d *Data) startInformers() error {
	if d == nil || d.informers == nil {
		return nil
	}
	runCtx := d.context()
	if err := runCtx.Err(); err != nil {
		return fmt.Errorf("sync kubernetes informer caches: %w", err)
	}
	timeout := d.cacheSyncTimeout
	if timeout <= 0 {
		timeout = informerCacheSyncTimeout
	}
	d.informers.Start(runCtx.Done())

	syncCtx, cancelSync := context.WithTimeout(runCtx, timeout)
	defer cancelSync()

	synced := d.informers.WaitForCacheSync(syncCtx.Done())
	var unsynced []string
	for typ, ok := range synced {
		if !ok {
			unsynced = append(unsynced, typ.String())
		}
	}
	if len(unsynced) > 0 {
		slices.Sort(unsynced)
		parentErr := runCtx.Err()
		d.close()
		if parentErr != nil {
			return fmt.Errorf("sync kubernetes informer caches (%s): %w", strings.Join(unsynced, ", "), parentErr)
		}
		return fmt.Errorf("sync kubernetes informer caches (%s) timed out after %s: %w", strings.Join(unsynced, ", "), timeout, context.DeadlineExceeded)
	}
	if err := runCtx.Err(); err != nil {
		d.close()
		return fmt.Errorf("sync kubernetes informer caches: %w", err)
	}
	return nil
}
