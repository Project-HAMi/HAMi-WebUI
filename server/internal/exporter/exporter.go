package exporter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/registry"
	providerutil "vgpu/internal/provider/util"
	"vgpu/internal/resourceview"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/google/wire"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

// ProviderSet is service providers.
var ProviderSet = wire.NewSet(
	NewMetricsGenerator,
	NewMetricsGatherer,
	NewObservedSnapshotSource,
)

const (
	defaultGenerateInterval = 30 * time.Second
	defaultGenerateTimeout  = 60 * time.Second
	bytesPerKiB             = 1024
	bytesPerMiB             = bytesPerKiB * 1024
)

var (
	errNoMetricData                 = errors.New("prometheus query returned no data")
	errInvalidCoreCapacity          = errors.New("allocated core capacity must be greater than zero")
	errWorkloadTelemetryUnsupported = errors.New("workload telemetry is not supported by provider")
	errFanSpeedTelemetryUnsupported = errors.New("fan speed telemetry is not supported by provider")
	errTelemetryUnsupported         = errors.New("telemetry is not supported by provider")
)

type promInstantQuerier interface {
	Instant(ctx context.Context, expr prom.Expr, at time.Time) (prom.Result, error)
	Scope() prom.Scope
}

type refreshFailure struct {
	fatal bool
	count int
	first error
}

func (e *refreshFailure) Error() string {
	kind := "degraded"
	if e.fatal {
		kind = "fatal"
	}
	return fmt.Sprintf("%s metrics refresh: %d error(s); first: %v", kind, e.count, e.first)
}

func (e *refreshFailure) Unwrap() error {
	return e.first
}

func isFatalRefreshFailure(err error) bool {
	var failure *refreshFailure
	return errors.As(err, &failure) && failure.fatal
}

// MetricsGenerator owns the lifecycle of the background /metrics collector.
//
// It satisfies kratos transport.Server: Start spins up a single refresh goroutine that
// periodically re-fans out PromQL into the in-memory Prometheus registry; Stop waits
// for the goroutine to drain.
//
// The HTTP /metrics handler does NOT call GenerateMetrics directly anymore: scrapes
// only serialize whatever the registry currently holds, which is what makes the
// endpoint scrape-timeout safe even at customer-scale fanout (~1800 PromQL/cycle).
type MetricsGenerator struct {
	promClient  *prom.Client
	promQuerier promInstantQuerier
	nodeUsecase *biz.NodeUsecase
	podUsecase  *biz.PodUseCase

	interval time.Duration
	timeout  time.Duration

	log *log.Helper

	startOnce sync.Once
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}

	runMu      sync.Mutex
	generating bool

	// Diff-based cell tracking. See cells.go for the full rationale.
	// current holds tuples written during the in-progress cycle; prev holds the
	// last committed cycle so we know which tuples to delete when a device or
	// container disappears. publishMu serializes committed GaugeVec mutations
	// against /metrics gathers without stalling in-flight staging writes.
	cellMu       sync.Mutex
	publishMu    sync.RWMutex
	current      map[cellKey]cell
	prev         map[cellKey]cell
	lastCommitAt time.Time

	degradedCount int
	firstDegraded error
	fatalErr      error

	now func() time.Time

	resourceSource           resourceview.SnapshotSource
	telemetryDialects        []provider.TelemetryDialect
	batchTimeout             time.Duration
	splitCounts              [len(batchSplitReasons)]atomic.Uint64
	observationsMu           sync.RWMutex
	hasHeaderFP              bool
	lastHeaderFP             string
	resourceSnapshot         *resourceview.Snapshot
	observations             resourceview.DeviceObservations
	lastDeviceTargets        map[resourceview.DeviceIdentity]provider.TelemetryTarget
	deviceExtras             map[resourceview.DeviceIdentity]deviceTelemetryExtras
	instanceProfiling        map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling
	migBindingMinAt          map[migBindingKey]time.Time
	migContainerSeen         map[migOwnerRef]time.Time
	migSlotLastOccupied      map[migSlotKey]migSlotLastOwner
	supplementalObservations resourceview.DeviceObservations
}

func (s *MetricsGenerator) telemetryChunkTimeout() time.Duration {
	if s.batchTimeout > 0 {
		return s.batchTimeout
	}
	return telemetryBatchTimeout
}

func (s *MetricsGenerator) activeTelemetryDialects() []provider.TelemetryDialect {
	if len(s.telemetryDialects) > 0 {
		return s.telemetryDialects
	}
	return registry.DefaultTelemetryDialects()
}

func hasPhysicalObservation(obs resourceview.DeviceObservation) bool {
	return obs.MemoryUsedBytes.State != nil || obs.MemoryPhysicalBytes.State != nil || obs.UtilizationRatio.State != nil
}

func lookupRawDeviceObservation(
	observations resourceview.DeviceObservations,
	providerName, nodeName, nodeUID, deviceID, aliasID string,
) (resourceview.DeviceObservation, bool) {
	if len(observations) == 0 {
		return resourceview.DeviceObservation{}, false
	}
	if providerName == metax.MetaxSGPUDevice {
		providerName = biz.MetaxGPUDevice
	}
	uid := types.UID(nodeUID)
	if deviceID != "" {
		if obs, ok := observations[resourceview.DeviceIdentity{Provider: providerName, Node: nodeName, NodeUID: uid, DeviceID: deviceID}]; ok {
			return obs, true
		}
	}
	if aliasID != "" && aliasID != deviceID {
		if obs, ok := observations[resourceview.DeviceIdentity{Provider: providerName, Node: nodeName, NodeUID: uid, DeviceID: aliasID}]; ok {
			return obs, true
		}
	}
	return resourceview.DeviceObservation{}, false
}

func lookupDeviceObservation(
	observations resourceview.DeviceObservations,
	providerName, nodeName, nodeUID, deviceID, aliasID string,
) (resourceview.DeviceObservation, bool) {
	obs, ok := lookupRawDeviceObservation(observations, providerName, nodeName, nodeUID, deviceID, aliasID)
	if !ok || !hasPhysicalObservation(obs) {
		return resourceview.DeviceObservation{}, false
	}
	return obs, true
}

func lookupDeviceExtras(
	extras map[resourceview.DeviceIdentity]deviceTelemetryExtras,
	providerName, nodeName, nodeUID, deviceID, aliasID string,
) (deviceTelemetryExtras, bool) {
	if len(extras) == 0 {
		return deviceTelemetryExtras{}, false
	}
	if providerName == metax.MetaxSGPUDevice {
		providerName = biz.MetaxGPUDevice
	}
	uid := types.UID(nodeUID)
	if deviceID != "" {
		if e, ok := extras[resourceview.DeviceIdentity{Provider: providerName, Node: nodeName, NodeUID: uid, DeviceID: deviceID}]; ok {
			return e, true
		}
	}
	if aliasID != "" && aliasID != deviceID {
		if e, ok := extras[resourceview.DeviceIdentity{Provider: providerName, Node: nodeName, NodeUID: uid, DeviceID: aliasID}]; ok {
			return e, true
		}
	}
	return deviceTelemetryExtras{}, false
}

func isLegacyNumericDCU(nodeName, deviceID, aliasID string) bool {
	if deviceID == "" || nodeName == "" {
		return false
	}
	minor, ok := strings.CutPrefix(aliasID, nodeName+"-dcu-")
	return ok && minor != "" && strings.Trim(minor, "0123456789") == ""
}

func isSyntheticSlotID(device *biz.DeviceInfo) bool {
	if device == nil || device.NodeName == "" || device.Id == "" {
		return false
	}
	switch device.Provider {
	case biz.CambriconGPUDevice:
		_, ok := resourceview.ParseSlotIndex(device.NodeName, mlu.SlotMarker, device.Id)
		return ok
	case biz.MetaxGPUDevice:
		_, ok := resourceview.ParseSlotIndex(device.NodeName, metax.SlotMarker, device.Id)
		return ok
	default:
		return false
	}
}

func legacyPhysicalQueryAllowed(device *biz.DeviceInfo) bool {
	if device == nil || device.Id == "" {
		return false
	}
	// Only legacy numeric DCU registrations (DCU-N) still rely on per-device physical queries;
	// MLU and MetaX now flow exclusively through their schema-2 telemetry dialects.
	return device.Provider == biz.HygonGPUDevice && isLegacyNumericDCU(device.NodeName, device.Id, device.AliasId)
}

func (s *MetricsGenerator) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// roundToTwoDecimal rounds value to two decimal places.
func roundToTwoDecimal(value float64) float64 {
	return float64(math.Round(value*100) / 100)
}

// roundToOneDecimal rounds value to one decimal place.
func roundToOneDecimal(value float64) float64 {
	return math.Round(value*10) / 10
}

func NewMetricsGenerator(
	bc *conf.Bootstrap,
	promClient *prom.Client,
	nodeUsecase *biz.NodeUsecase,
	podUsecase *biz.PodUseCase,
	logger log.Logger,
	resourceSource resourceview.SnapshotSource,
) *MetricsGenerator {
	interval, timeout := resolveCollectorIntervals(bc)
	var querier promInstantQuerier
	if promClient != nil {
		querier = promClient
	}
	return &MetricsGenerator{
		resourceSource: resourceSource,
		promClient:     promClient,
		promQuerier:    querier,
		nodeUsecase:    nodeUsecase,
		podUsecase:     podUsecase,
		interval:       interval,
		timeout:        timeout,
		log:            log.NewHelper(log.With(logger, "module", "exporter")),
	}
}

func (s *MetricsGenerator) querier() promInstantQuerier {
	if s.promQuerier != nil {
		return s.promQuerier
	}
	if s.promClient != nil {
		return s.promClient
	}
	return nil
}

func resolveCollectorIntervals(bc *conf.Bootstrap) (interval, timeout time.Duration) {
	interval, timeout = defaultGenerateInterval, defaultGenerateTimeout
	if bc == nil || bc.Exporter == nil {
		return
	}
	if d := bc.Exporter.Interval.AsDuration(); d > 0 {
		interval = d
	}
	if d := bc.Exporter.Timeout.AsDuration(); d > 0 {
		timeout = d
	}
	return
}

// recordTelemetryError records a failed query that was actually sent upstream.
// Only cancellation of the cycle context itself is fatal; an upstream request
// timeout while that context remains valid is a degraded query failure.
func (s *MetricsGenerator) recordTelemetryError(ctx context.Context, err error) {
	s.cellMu.Lock()
	defer s.cellMu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		if s.fatalErr == nil {
			s.fatalErr = ctxErr
		}
		return
	}
	if s.firstDegraded == nil {
		s.firstDegraded = err
	}
	s.degradedCount++
}

func (s *MetricsGenerator) recordFatalError(err error) error {
	if err == nil {
		return nil
	}
	s.cellMu.Lock()
	if s.fatalErr == nil {
		s.fatalErr = err
	}
	s.cellMu.Unlock()
	return s.currentRefreshError()
}

func (s *MetricsGenerator) currentRefreshError() error {
	s.cellMu.Lock()
	defer s.cellMu.Unlock()
	if s.fatalErr != nil {
		return &refreshFailure{fatal: true, count: 1, first: s.fatalErr}
	}
	if s.degradedCount > 0 {
		return &refreshFailure{count: s.degradedCount, first: s.firstDegraded}
	}
	return nil
}

// Start launches the background collector loop. It is invoked once by the kratos
// app lifecycle. The loop deliberately runs against context.Background() so a
// graceful shutdown is the only thing that can cancel it; per-cycle ctx is bounded
// by s.timeout.
func (s *MetricsGenerator) Start(_ context.Context) error {
	s.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		s.done = make(chan struct{})
		s.log.Infow("msg", "starting metrics collector", "interval", s.interval, "timeout", s.timeout)
		go func() {
			defer close(s.done)
			s.loop(ctx, s.runOnce)
		}()
	})
	return nil
}

// Stop signals the loop to exit and waits for it to drain or for the caller's
// ctx to expire.
func (s *MetricsGenerator) Stop(ctx context.Context) error {
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.done != nil {
			select {
			case <-s.done:
			case <-ctx.Done():
				s.log.Warn("msg", "metrics collector did not stop before shutdown deadline")
			}
		}
	})
	return nil
}

func (s *MetricsGenerator) loop(ctx context.Context, refresh func(context.Context)) {
	refresh(ctx)
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			refresh(ctx)
		}
	}
}

type cycleHeaderPinner interface {
	PinHeaders(ctx context.Context) (context.Context, string, error)
}

func (s *MetricsGenerator) pinCycleHeaders(ctx context.Context) (context.Context, string, error) {
	q := s.querier()
	if q == nil {
		return ctx, "", nil
	}
	pinner, ok := q.(cycleHeaderPinner)
	if !ok {
		return ctx, "", nil
	}
	pinnedCtx, fp, err := pinner.PinHeaders(ctx)
	if err != nil {
		return ctx, "", err
	}
	s.observationsMu.Lock()
	routeChanged := s.hasHeaderFP && s.lastHeaderFP != fp
	if routeChanged {
		s.observations = nil
		s.lastDeviceTargets = nil
		s.deviceExtras = nil
		s.instanceProfiling = nil
		s.migBindingMinAt = nil
		s.migContainerSeen = nil
		s.migSlotLastOccupied = nil
		s.supplementalObservations = nil
	}
	s.hasHeaderFP = true
	s.lastHeaderFP = fp
	s.observationsMu.Unlock()
	if routeChanged {
		s.clearCommittedCells()
	}
	return pinnedCtx, fp, nil
}

// runOnce executes a single refresh cycle with a bounded context. It refuses to
// overlap cycles: a cycle that runs longer than s.interval simply skips the next
// tick instead of piling up parallel PromQL fanouts onto vmselect.
func (s *MetricsGenerator) runOnce(parent context.Context) {
	s.runMu.Lock()
	if s.generating {
		s.runMu.Unlock()
		s.log.Warnw("msg", "skip metrics refresh: previous cycle still running")
		return
	}
	s.generating = true
	s.runMu.Unlock()
	defer func() {
		s.runMu.Lock()
		s.generating = false
		s.runMu.Unlock()
	}()

	start := s.clockNow()
	cycleParent, _, pinErr := s.pinCycleHeaders(parent)
	if pinErr != nil {
		s.beginCycle()
		_ = s.recordFatalError(pinErr)
		s.dropCurrentCycle()
		finished := s.clockNow()
		if s.expireCommittedCells(finished, provider.TelemetryMaxSampleAge) {
			s.log.Warnw("msg", "expired stale metrics cells after repeated fatal refresh failures", "maxAge", provider.TelemetryMaxSampleAge)
		}
		HamiWebUIMetricsRefreshDurationSeconds.Set(finished.Sub(start).Seconds())
		HamiWebUIMetricsRefreshSuccess.Set(0)
		s.log.Errorw("msg", "metrics refresh failed: unable to pin Prometheus routing headers", "err", pinErr, "elapsed", finished.Sub(start))
		return
	}
	var resourceErr error
	if s.resourceSource != nil {
		if q := s.querier(); q != nil {
			obsCtx, obsCancel := context.WithTimeout(cycleParent, s.timeout)
			resourceErr = s.refreshResourceSnapshot(obsCtx, q.Instant, q.Scope())
			obsCancel()
			if resourceErr != nil && cycleParent.Err() == nil {
				s.log.Warnw("msg", "resource metrics refresh incomplete", "err", resourceErr)
			}
		}
	}
	genCtx, genCancel := context.WithTimeout(cycleParent, s.timeout)
	defer genCancel()
	err := s.GenerateMetrics(genCtx)
	if isFatalRefreshFailure(err) {
		s.dropCurrentCycle()
		finished := s.clockNow()
		if s.expireCommittedCells(finished, provider.TelemetryMaxSampleAge) {
			s.log.Warnw("msg", "expired stale metrics cells after repeated fatal refresh failures", "maxAge", provider.TelemetryMaxSampleAge)
		}
		HamiWebUIMetricsRefreshDurationSeconds.Set(finished.Sub(start).Seconds())
		HamiWebUIMetricsRefreshSuccess.Set(0)
		s.log.Errorw("msg", "metrics refresh failed (partial cycle, last-known cells retained)", "err", err, "elapsed", finished.Sub(start))
		return
	}
	s.commitCycle()
	finished := s.clockNow()
	s.recordCommitTime(finished)
	HamiWebUIMetricsRefreshDurationSeconds.Set(finished.Sub(start).Seconds())
	if refreshErr := errors.Join(resourceErr, err); refreshErr != nil {
		HamiWebUIMetricsRefreshSuccess.Set(0)
		s.log.Warnw("msg", "metrics refresh degraded (best-effort snapshot committed)", "err", refreshErr, "elapsed", finished.Sub(start))
		return
	}
	HamiWebUIMetricsRefreshLastSuccessTimestampSeconds.Set(float64(finished.Unix()))
	HamiWebUIMetricsRefreshSuccess.Set(1)
	s.log.Debugw("msg", "metrics refresh complete", "elapsed", finished.Sub(start))
}

// GenerateMetrics runs one full fanout cycle (device + container dimensions) into
// the in-memory Prometheus registry. It is exported so it can be unit-tested and
// triggered manually if needed, but on the request path it must never be called
// synchronously: the registry is the only thing /metrics serves.
//
// Each Set goes through s.set, which stages the value and label tuple without
// touching the live GaugeVec. runOnce decides whether to commit the staged
// snapshot or drop it and keep the previous registry values intact. See cells.go.
func (s *MetricsGenerator) GenerateMetrics(ctx context.Context) error {
	s.beginCycle()
	var pinErr error
	ctx, _, pinErr = s.pinCycleHeaders(ctx)
	if pinErr != nil {
		return s.recordFatalError(pinErr)
	}

	if err := s.GenerateDeviceMetrics(ctx); isFatalRefreshFailure(err) {
		return err
	}
	if err := s.GenerateContainerMetrics(ctx); isFatalRefreshFailure(err) {
		return err
	}

	// Surface ctx cancellation so runOnce treats this as a partial cycle and
	// preserves the prior snapshot. Without this guard, a mid-cycle timeout
	// would silently commit an incomplete map and erase real series.
	if err := ctx.Err(); err != nil {
		return s.recordFatalError(err)
	}
	return s.currentRefreshError()
}

// GenerateDeviceMetrics refreshes device-level metrics from inventory and provider telemetry.
func (s *MetricsGenerator) GenerateDeviceMetrics(ctx context.Context) error {
	var pinErr error
	ctx, _, pinErr = s.pinCycleHeaders(ctx)
	if pinErr != nil {
		return s.recordFatalError(pinErr)
	}
	deviceInfos, err := s.nodeUsecase.ListAllDevices(ctx)
	if err != nil {
		return s.recordFatalError(fmt.Errorf("list devices: %w", err))
	}
	var now time.Time
	observations, deviceExtras := s.publishedDeviceTelemetry()
	supplemental := resourceview.DeviceObservations{}
	for _, device := range deviceInfos {
		if err := ctx.Err(); err != nil {
			return s.recordFatalError(err)
		}
		if now.IsZero() {
			now = s.clockNow()
		}
		provider := device.Provider
		rawObs, hasRawObs := lookupRawDeviceObservation(observations, provider, device.NodeName, device.NodeUid, device.Id, device.AliasId)
		sensorQueryID := device.Id
		if hasRawObs && rawObs.UUIDState.GetState() == resourceview.Known && rawObs.ObservedUUID != "" {
			sensorQueryID = rawObs.ObservedUUID
		} else if isSyntheticSlotID(device) {
			sensorQueryID = ""
		}
		var driver, deviceNo = "", ""
		extras, hasExtras := lookupDeviceExtras(deviceExtras, provider, device.NodeName, device.NodeUid, device.Id, device.AliasId)
		if hasExtras {
			driver = extras.driverVersion
			deviceNo = extras.deviceNo
		} else if sensorQueryID != "" && provider != biz.NvidiaGPUDevice {
			if deviceAdditional, err := s.queryDeviceAdditional(ctx, device.NodeName, provider, sensorQueryID); err == nil && deviceAdditional != nil {
				driver = deviceAdditional.DriverVersion
				deviceNo = deviceAdditional.DeviceNo
			}
		}

		// HAMi does not schedule unconfigured devices, so they add no schedulable capacity.
		if !device.Unconfigured {
			s.set(HamiVgpuCount, float64(device.Count), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			if device.Devmem > 0 {
				s.set(HamiVmemorySize, float64(device.Devmem), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			}
			s.set(HamiVcoreSize, float64(device.Devcore), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiVCoreScaling, float64(device.Devcore)/100, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiCoreSize, float64(biz.PhysicalCoreBaselinePerDevice), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
		}
		var (
			deviceMemUsed, deviceMemSize, actualCoreUtil float32
			hasMemUsed, hasMemSize, hasCoreUtil          bool
			obsEntry                                     resourceview.DeviceObservation
		)
		if hasRawObs && hasPhysicalObservation(rawObs) {
			if usedBytes, known := rawObs.MemoryUsedBytes.KnownValue(); known {
				deviceMemUsed = float32(usedBytes / bytesPerMiB)
				hasMemUsed = true
			}
			if totalBytes, known := rawObs.MemoryPhysicalBytes.KnownValue(); known {
				deviceMemSize = float32(totalBytes / bytesPerMiB)
				hasMemSize = true
			}
			if utilRatio, known := rawObs.UtilizationRatio.KnownValue(); known {
				actualCoreUtil = float32(utilRatio * 100)
				hasCoreUtil = true
			}
		} else if legacyPhysicalQueryAllowed(device) {
			if v, err := s.deviceMemUsed(ctx, provider, device.Id); err == nil {
				deviceMemUsed = v
				hasMemUsed = true
				if bytes := int64(math.Round(float64(v) * bytesPerMiB)); bytes >= 0 {
					obsEntry.MemoryUsedBytes = supplementalBytesQuantity(bytes, now)
				}
			}
			if v, err := s.deviceMemTotal(ctx, provider, device.Id); err == nil {
				deviceMemSize = v
				hasMemSize = true
				if v > 0 {
					if bytes := int64(math.Round(float64(v) * bytesPerMiB)); bytes > 0 {
						obsEntry.MemoryPhysicalBytes = supplementalBytesQuantity(bytes, now)
					}
				}
			}
			if v, err := s.deviceCoreUtil(ctx, provider, device.Id); err == nil {
				actualCoreUtil = v
				hasCoreUtil = true
				if q, ok := supplementalFloatQuantity(float64(v)/100, "ratio", now); ok {
					obsEntry.UtilizationRatio = q
				}
			}
		}
		if hasMemUsed {
			s.set(HamiMemoryUsed, float64(deviceMemUsed), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
		}
		if hasMemSize && deviceMemSize > 0 {
			s.set(HamiMemorySize, float64(deviceMemSize), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			if !device.Unconfigured && device.Devmem > 0 {
				s.set(HamiVMemoryScaling, roundToOneDecimal(float64(float32(device.Devmem)/deviceMemSize)), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			}
			if hasMemUsed {
				s.set(HamiMemoryUtil, roundToOneDecimal(100*float64(deviceMemUsed/deviceMemSize)), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			}
		}
		if hasCoreUtil {
			s.set(HamiCoreUsed, float64(actualCoreUtil), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiCoreUtil, float64(actualCoreUtil), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiCoreUsedAvg, float64(actualCoreUtil), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiCoreUtilAvg, float64(actualCoreUtil), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
		}
		if device.Id == "" {
			continue
		}
		if provider == biz.NvidiaGPUDevice {
			if hasRawObs {
				if v, known := rawObs.TemperatureCelsius.KnownValue(); known {
					s.set(HamiDeviceTemperature, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
				if v, known := rawObs.PowerWatts.KnownValue(); known {
					s.set(HamiDevicePower, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			}
			if hasExtras {
				if v, known := extras.memoryTemp.knownAt(now); known {
					s.set(HamiDeviceMemoryTemperature, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
				if v, known := extras.fanSpeedP.knownAt(now); known {
					s.set(HamiDeviceFanSpeedP, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
				if v, known := extras.lastErrorCode.knownAt(now); known {
					s.set(HamiDeviceLastXIDErrorCode, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			}
		} else {
			if hasRawObs && rawObs.TemperatureCelsius.State != nil {
				if v, known := rawObs.TemperatureCelsius.KnownValue(); known {
					s.set(HamiDeviceTemperature, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			} else if sensorQueryID != "" {
				gpuTemperature, err := s.gpuTemperature(ctx, device.NodeName, provider, sensorQueryID)
				if err == nil {
					s.set(HamiDeviceTemperature, float64(gpuTemperature), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
					if q, ok := supplementalFloatQuantity(float64(gpuTemperature), "celsius", now); ok {
						obsEntry.TemperatureCelsius = q
					}
				}
			}
			if sensorQueryID != "" {
				memoryTemperature, err := s.memoryTemperature(ctx, device.NodeName, provider, sensorQueryID)
				if err == nil {
					s.set(HamiDeviceMemoryTemperature, float64(memoryTemperature), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			}
			if hasRawObs && rawObs.PowerWatts.State != nil {
				if v, known := rawObs.PowerWatts.KnownValue(); known {
					s.set(HamiDevicePower, v, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			} else if sensorQueryID != "" {
				gpuPower, err := s.gpuPower(ctx, device.NodeName, provider, sensorQueryID)
				if err == nil {
					s.set(HamiDevicePower, float64(gpuPower), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
					if q, ok := supplementalFloatQuantity(float64(gpuPower), "watts", now); ok {
						obsEntry.PowerWatts = q
					}
				}
			}
			if sensorQueryID != "" {
				fanSpeed, err := s.fanSpeed(ctx, provider, sensorQueryID)
				if err == nil && provider == biz.CambriconGPUDevice {
					s.set(HamiDeviceFanSpeedR, float64(fanSpeed), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				}
			}
		}
		if provider == biz.NvidiaGPUDevice && device.Mode == "mig" && (!hasMemUsed || !hasMemSize) {
			// DCGM 3.x emits MIG FB metrics with GPU_I_ID and empty GPU_CI_ID, while
			// DCGM 4.8+ emits them on compute instances with GPU_CI_ID set. Query all
			// MIG instance rows and let sumMigInstanceMemory prefer GI-level rows and
			// deduplicate CI-level rows per GPU_I_ID.
			migExpr := prom.Families(
				"DCGM_FI_DEV_FB_(USED|FREE)(_BYTES)?",
				prom.Eq("UUID", device.Id),
				prom.Neq("GPU_I_ID", ""),
			)
			if migRows, err := s.queryInstantVector(ctx, migExpr, now.Truncate(time.Millisecond)); err == nil {
				if usedBytes, totalBytes, ok := sumMigInstanceMemory(migRows, device.Id); ok {
					obsEntry.MigMemoryUsedBytes = supplementalBytesQuantity(usedBytes, now)
					if totalBytes != nil {
						obsEntry.MigMemoryTotalBytes = supplementalBytesQuantity(*totalBytes, now)
					}
				}
			}
		}
		if device.NodeUid != "" && (hasPhysicalObservation(obsEntry) || obsEntry.TemperatureCelsius.State != nil || obsEntry.PowerWatts.State != nil || obsEntry.MigMemoryUsedBytes.State != nil) {
			normProvider := provider
			if normProvider == metax.MetaxSGPUDevice {
				normProvider = biz.MetaxGPUDevice
			}
			deviceID := device.Id
			if provider == biz.HygonHCUDevice && device.AliasId != "" {
				deviceID = device.AliasId
			}
			id := resourceview.DeviceIdentity{
				Provider: normProvider,
				Node:     device.NodeName,
				NodeUID:  types.UID(device.NodeUid),
				DeviceID: deviceID,
			}
			supplemental[id] = obsEntry
		}
	}
	if err := ctx.Err(); err != nil {
		return s.recordFatalError(err)
	}
	s.observationsMu.Lock()
	s.supplementalObservations = supplemental
	s.observationsMu.Unlock()
	return s.currentRefreshError()
}

func supplementalFloatQuantity(value float64, unit string, at time.Time) (resourceview.Quantity, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || at.IsZero() {
		return resourceview.Quantity{}, false
	}
	q, err := resource.ParseQuantity(strconv.FormatFloat(value, 'f', -1, 64))
	if err != nil {
		return resourceview.Quantity{}, false
	}
	return resourceview.Quantity{
		Value: &q,
		Unit:  unit,
		State: &viewv1.FieldState{
			State:      resourceview.Known,
			Source:     "exporter",
			Scope:      "device",
			ObservedAt: timestamppb.New(at.UTC()),
		},
	}, true
}

func supplementalBytesQuantity(bytes int64, at time.Time) resourceview.Quantity {
	return resourceview.Quantity{
		Value: resource.NewQuantity(bytes, resource.DecimalSI),
		Unit:  "bytes",
		State: &viewv1.FieldState{
			State:      resourceview.Known,
			Source:     "exporter",
			Scope:      "device",
			ObservedAt: timestamppb.New(at.UTC()),
		},
	}
}

// GenerateContainerMetrics refreshes workload-level allocation and usage metrics.
func (s *MetricsGenerator) GenerateContainerMetrics(ctx context.Context) error {
	var pinErr error
	ctx, _, pinErr = s.pinCycleHeaders(ctx)
	if pinErr != nil {
		return s.recordFatalError(pinErr)
	}
	deviceInfos, err := s.nodeUsecase.ListAllDevices(ctx)
	if err != nil {
		return s.recordFatalError(fmt.Errorf("list devices for container metrics: %w", err))
	}
	containers, err := s.podUsecase.ListAll(ctx)
	if err != nil {
		return s.recordFatalError(fmt.Errorf("list containers: %w", err))
	}

	var now time.Time
	cycleNow := func() time.Time {
		if now.IsZero() {
			now = s.clockNow()
		}
		return now
	}
	nodeUIDByName := make(map[string]string, len(deviceInfos))
	for _, device := range deviceInfos {
		if device.NodeName != "" && device.NodeUid != "" {
			nodeUIDByName[device.NodeName] = device.NodeUid
		}
	}
	migAttr := s.prepareMigContainerAttribution(deviceInfos, containers, nodeUIDByName, cycleNow)
	type ascendMemoryRead struct {
		query     prom.Expr
		labels    []string
		quota     int32
		container *biz.Container
	}
	var ascendReads []ascendMemoryRead
	matched := make([][]bool, len(containers))
	matchedNodeName := make([]string, len(containers))
	matchedNodeUID := make([]string, len(containers))
	for _, device := range deviceInfos {
		if err := ctx.Err(); err != nil {
			return s.recordFatalError(err)
		}
		if device.AliasId == "" {
			continue
		}
		for ci, c := range containers {
			if err := ctx.Err(); err != nil {
				return s.recordFatalError(err)
			}
			if device.NodeUid != "" {
				if c.NodeUID != "" {
					if c.NodeUID != device.NodeUid {
						continue
					}
				} else if c.NodeName == "" || (device.NodeName != "" && c.NodeName != device.NodeName) {
					continue
				}
			} else if device.NodeName != "" && c.NodeName != "" && c.NodeName != device.NodeName {
				continue
			}
			var vGPU int32 = 0
			var core int32 = 0
			var memory int32 = 0
			var provider string = ""
			coreAllocationKnown := true
			isMig := device.Mode == "mig"
			var matchedDevs []biz.ContainerDevice
			for di, cd := range c.ContainerDevices {
				if cd.UUID != device.AliasId && (device.Provider != biz.HygonHCUDevice || device.RegistrationID == "" || cd.UUID != device.RegistrationID) {
					continue
				}
				if matched[ci] == nil {
					matched[ci] = make([]bool, len(c.ContainerDevices))
				}
				matched[ci][di] = true
				matchedDevs = append(matchedDevs, cd)
				vGPU = vGPU + 1
				core = core + cd.Usedcores
				memory = memory + cd.Usedmem
				provider = cd.Vendor
				if provider == "" {
					provider = providerutil.VendorOf(cd.Type)
				}
				if cd.CoreAllocationUnknown {
					coreAllocationKnown = false
				}
				if cd.Shape == biz.SplitShapeMig {
					isMig = true
				}
			}
			if vGPU > 0 {
				if matchedNodeName[ci] == "" && device.NodeName != "" {
					matchedNodeName[ci] = device.NodeName
				}
				if matchedNodeUID[ci] == "" && device.NodeUid != "" {
					matchedNodeUID[ci] = device.NodeUid
				}
			}
			if provider == "" || provider == metax.MetaxGPUDevice {
				continue
			}
			podUIDLabel := fmt.Sprintf("%s:%s", c.Name, c.PodUID)
			s.set(HamiContainerVgpuAllocated, float64(vGPU), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			s.set(HamiContainerVmemoryAllocated, float64(memory), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			canonicalDeviceID := containerCanonicalDeviceID(provider, device.NodeName, device.Id)
			s.set(HamiWebUIContainerAllocatedSlots, float64(vGPU), device.NodeUid, provider, canonicalDeviceID, c.PodUID, c.Name, device.NodeName, c.Namespace, c.PodName)
			allocationKnown := float64(1)
			if !coreAllocationKnown {
				allocationKnown = 0
			}
			s.set(HamiContainerVcoreAllocationKnown, allocationKnown, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			if coreAllocationKnown {
				s.set(HamiContainerVcoreAllocated, float64(core), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			}
			if provider == biz.NvidiaGPUDevice && coreAllocationKnown && core > 0 && !isMig {
				s.set(HamiWebUIContainerComputeQuotaRatio, float64(core)/100, device.NodeUid, provider, canonicalDeviceID, c.PodUID, c.Name, device.NodeName, c.Namespace, c.PodName)
			}
			queryUUIDs := []string{device.Id}
			canQueryTelemetry := true
			if provider == biz.NvidiaGPUDevice {
				queryUUIDs, canQueryTelemetry = nvidiaContainerQueryUUIDs(device.Id, matchedDevs, isMig, migAttr.containerMigUUIDCounts[ci])
			}
			if !canQueryTelemetry {
				continue
			}
			evalNow := now
			if !c.CreateTime.IsZero() && evalNow.IsZero() {
				evalNow = cycleNow()
			}
			if provider == biz.NvidiaGPUDevice && isMig {
				if ratio, ok := migAttr.resolveActivity(device, c, matchedDevs, cycleNow()); ok {
					s.set(HamiWebUIContainerComputeActivityRatio, ratio, device.NodeUid, provider, canonicalDeviceID, c.PodUID, c.Name, computeBasisMigInstanceDCGM, device.NodeName, c.Namespace, c.PodName)
					s.set(HamiContainerCoreUsed, roundToTwoDecimal(ratio*100), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
				}
			} else {
				res, err := s.containerCoreMetrics(ctx, containerCoreQuery{
					provider:            provider,
					namespace:           c.Namespace,
					pod:                 c.PodName,
					container:           c.Name,
					deviceUUID:          device.Id,
					hostname:            device.NodeName,
					allocatedCore:       core,
					coreAllocationKnown: coreAllocationKnown,
					isMig:               isMig,
					now:                 evalNow,
					createTime:          c.CreateTime,
				})
				if err == nil {
					s.set(HamiWebUIContainerComputeActivityRatio, res.activityRatio, device.NodeUid, provider, canonicalDeviceID, c.PodUID, c.Name, res.basis, device.NodeName, c.Namespace, c.PodName)
					if res.hasUsed {
						s.set(HamiContainerCoreUsed, res.used, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
					}
					if res.hasUtil {
						s.set(HamiContainerCoreUtil, res.util, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
					}
				}
			}
			labels := []string{device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace}
			if provider == biz.AscendGPUDevice {
				if query := ascendContainerMemoryQuery(c, device, matchedDevs, cycleNow()); !query.IsZero() {
					ascendReads = append(ascendReads, ascendMemoryRead{query: query, labels: labels, quota: memory, container: c})
				}
				continue
			}
			taskMemoryUsed, err := s.containerMemoryUsed(ctx, provider, c.Namespace, c.PodName, c.Name, c.PodUID, queryUUIDs, device.NodeName, evalNow, c.CreateTime)
			if err == nil {
				if provider == metax.MetaxSGPUDevice {
					taskMemoryUsed *= 1024 // KB -> Byte
				}
				s.setContainerMemoryUsage(taskMemoryUsed, memory, labels)
			}
		}
	}
	// Preserve full per-container allocation completeness D(t) even when one
	// allocated device disappears from node registration; omitting telemetry for
	// the unregistered device causes historical trends to withhold partial averages.
	type unmatchedKey struct {
		provider string
		rawID    string
	}
	type unmatchedAlloc struct {
		vGPU       int32
		deviceType string
	}
	for ci, c := range containers {
		if err := ctx.Err(); err != nil {
			return s.recordFatalError(err)
		}
		nodeName := c.NodeName
		if nodeName == "" {
			nodeName = matchedNodeName[ci]
		}
		nodeUID := c.NodeUID
		if nodeUID == "" {
			nodeUID = matchedNodeUID[ci]
		}
		if nodeUID == "" && nodeName != "" {
			nodeUID = nodeUIDByName[nodeName]
		}
		if nodeName == "" && nodeUID == "" {
			continue
		}
		var unmatched map[unmatchedKey]*unmatchedAlloc
		for di, cd := range c.ContainerDevices {
			if matched[ci] != nil && matched[ci][di] {
				continue
			}
			provider := cd.Vendor
			if provider == "" {
				provider = providerutil.VendorOf(cd.Type)
			}
			if provider == "" || provider == metax.MetaxGPUDevice {
				continue
			}
			rawID := cd.UUID
			if rawID == "" {
				rawID = fmt.Sprintf("unregistered-%d", di)
			}
			if unmatched == nil {
				unmatched = make(map[unmatchedKey]*unmatchedAlloc)
			}
			key := unmatchedKey{provider: provider, rawID: rawID}
			acc := unmatched[key]
			if acc == nil {
				acc = &unmatchedAlloc{deviceType: cd.Type}
				unmatched[key] = acc
			}
			acc.vGPU++
		}
		if len(unmatched) == 0 {
			continue
		}
		podUIDLabel := fmt.Sprintf("%s:%s", c.Name, c.PodUID)
		for key, acc := range unmatched {
			s.set(HamiContainerVgpuAllocated, float64(acc.vGPU), nodeName, key.provider, acc.deviceType, key.rawID, c.PodName, c.Name, c.Namespace, podUIDLabel)
			canonicalDeviceID := containerCanonicalDeviceID(key.provider, nodeName, key.rawID)
			s.set(HamiWebUIContainerAllocatedSlots, float64(acc.vGPU), nodeUID, key.provider, canonicalDeviceID, c.PodUID, c.Name, nodeName, c.Namespace, c.PodName)
		}
	}
	// Ascend reads are optional and run after the existing provider queries.
	// Use at most half the remaining cycle time so they cannot consume the
	// time needed to commit the rest of the snapshot.
	if len(ascendReads) > 0 {
		budget := s.telemetryChunkTimeout()
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)/2)
		}
		budgetCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		for _, read := range ascendReads {
			if !hasInstantQueryBudget(budgetCtx) {
				s.recordTelemetryError(ctx, fmt.Errorf("memory query budget exhausted for Ascend: %w", context.DeadlineExceeded))
				break
			}
			used, err := s.ascendContainerMemoryUsed(ctx, budgetCtx, read.query, now)
			if err != nil {
				continue
			}
			// Verify after the query so a newer Pod's sample cannot be published
			// for a predecessor that is still in the cached inventory.
			current, err := s.podUsecase.MatchesLiveContainer(budgetCtx, read.container)
			if err != nil {
				s.recordTelemetryError(ctx, fmt.Errorf("verify Ascend memory workload: %w", err))
				continue
			}
			if current {
				s.setContainerMemoryUsage(used, read.quota, read.labels)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return s.recordFatalError(err)
	}
	return s.currentRefreshError()
}

func (s *MetricsGenerator) setContainerMemoryUsage(usedBytes float32, quotaMiB int32, labels []string) {
	usedMiB := float64(usedBytes / 1024 / 1024)
	s.set(HamiContainerMemoryUsed, usedMiB, labels...)
	if quotaMiB > 0 {
		s.set(HamiContainerMemoryUtil, roundToOneDecimal(100*usedMiB/float64(quotaMiB)), labels...)
	}
}

const minInstantQueryMargin = 15 * time.Millisecond

func hasInstantQueryBudget(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(deadline) > minInstantQueryMargin)
}

func (s *MetricsGenerator) queryInstantVector(ctx context.Context, expr prom.Expr, at time.Time) (model.Vector, error) {
	return s.queryInstantVectorWithin(ctx, ctx, expr, at)
}

// Report failures against the cycle context even when optional reads have a shorter budget.
func (s *MetricsGenerator) queryInstantVectorWithin(ctx, budgetCtx context.Context, expr prom.Expr, at time.Time) (model.Vector, error) {
	q := s.querier()
	if q == nil {
		return nil, errNoMetricData
	}
	queryCtx := budgetCtx
	var cancel context.CancelFunc
	if deadline, ok := budgetCtx.Deadline(); ok {
		rem := time.Until(deadline)
		commitMargin := 50 * time.Millisecond
		if s.timeout > 0 && s.timeout/5 < commitMargin {
			commitMargin = s.timeout / 5
		}
		if rem <= minInstantQueryMargin {
			err := context.DeadlineExceeded
			s.recordTelemetryError(ctx, fmt.Errorf("prometheus query budget exhausted: %w", err))
			return nil, err
		}
		var budget time.Duration
		if rem > commitMargin {
			budget = (rem - commitMargin) / 4
		} else {
			budget = (rem - minInstantQueryMargin) / 2
		}
		if budget < minInstantQueryMargin {
			budget = rem - minInstantQueryMargin
		}
		perQuery := s.telemetryChunkTimeout()
		if budget < perQuery {
			perQuery = budget
		}
		queryCtx, cancel = context.WithTimeout(budgetCtx, perQuery)
		defer cancel()
	}
	res, err := q.Instant(queryCtx, expr, at)
	if err != nil {
		rendered, _ := expr.Render(q.Scope())
		s.recordTelemetryError(ctx, fmt.Errorf("prometheus query %q: %w", rendered, err))
		return nil, err
	}
	if res.Incomplete() {
		rendered, _ := expr.Render(q.Scope())
		err := fmt.Errorf("prometheus query %q: incomplete upstream response", rendered)
		s.recordTelemetryError(ctx, err)
		return nil, err
	}
	rows, ok := res.Value.(model.Vector)
	if !ok {
		rendered, _ := expr.Render(q.Scope())
		err := fmt.Errorf("prometheus query %q: expected an instant vector", rendered)
		s.recordTelemetryError(ctx, err)
		return nil, err
	}
	return rows, nil
}

func (s *MetricsGenerator) queryInstant(ctx context.Context, expr prom.Expr) (model.Vector, error) {
	return s.queryInstantVector(ctx, expr, s.clockNow())
}

func (s *MetricsGenerator) queryInstantValWithPresence(ctx context.Context, expr prom.Expr) (float32, bool, error) {
	rows, err := s.queryInstant(ctx, expr)
	if err != nil {
		return 0, false, err
	}
	if len(rows) > 0 && rows[0] != nil {
		return float32(rows[0].Value), true, nil
	}
	return 0, false, nil
}

func (s *MetricsGenerator) queryRequiredInstantVal(ctx context.Context, expr prom.Expr) (float32, error) {
	val, present, err := s.queryInstantValWithPresence(ctx, expr)
	if err != nil {
		return 0, err
	}
	if !present || math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
		return 0, errNoMetricData
	}
	return val, nil
}

func (s *MetricsGenerator) deviceMemUsed(ctx context.Context, provider, deviceUUID string) (float32, error) {
	if provider != biz.HygonGPUDevice {
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	val, err := s.queryRequiredInstantVal(ctx, prom.Avg(prom.Series("dcu_usedmemory_bytes", prom.Eq("device_id", deviceUUID))))
	if err != nil {
		return val, err
	}
	return val / bytesPerMiB, nil
}

func (s *MetricsGenerator) deviceMemTotal(ctx context.Context, provider, deviceUUID string) (float32, error) {
	if provider != biz.HygonGPUDevice {
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	val, err := s.queryRequiredInstantVal(ctx, prom.Avg(prom.Series("dcu_memorycap_bytes", prom.Eq("device_id", deviceUUID))))
	if err != nil {
		return val, err
	}
	return val / bytesPerMiB, nil
}

func (s *MetricsGenerator) deviceCoreUtil(ctx context.Context, provider, deviceUUID string) (float32, error) {
	if provider != biz.HygonGPUDevice {
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, prom.Avg(prom.Series("dcu_utilizationrate", prom.Eq("device_id", deviceUUID))))
}

func ascendDeviceMatchers(nodeName, deviceUUID string) []prom.Matcher {
	if nodeName != "" {
		return []prom.Matcher{prom.Eq("node", nodeName), prom.Eq("vdie_id", deviceUUID)}
	}
	return []prom.Matcher{prom.Eq("vdie_id", deviceUUID)}
}

func metaxDeviceMatchers(nodeName, deviceUUID string) []prom.Matcher {
	if nodeName != "" {
		return []prom.Matcher{prom.Eq("Hostname", nodeName), prom.Eq("uuid", deviceUUID)}
	}
	return []prom.Matcher{prom.Eq("uuid", deviceUUID)}
}

func (s *MetricsGenerator) gpuTemperature(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.CambriconGPUDevice:
		expr = prom.Avg(prom.Series("mlu_temperature", prom.Eq("uuid", deviceUUID)))
	case biz.AscendGPUDevice:
		expr = prom.Avg(prom.Series("npu_chip_info_temperature", ascendDeviceMatchers(nodeName, deviceUUID)...))
	case biz.HygonGPUDevice:
		expr = prom.Avg(prom.Series("dcu_temp", prom.Eq("device_id", deviceUUID)))
	case biz.HygonHCUDevice:
		expr = prom.Avg(prom.Series("hcu_temp", prom.Eq("device_id", deviceUUID)))
	case biz.MetaxGPUDevice:
		expr = prom.Avg(prom.Series("mx_chip_hotspot_temp", metaxDeviceMatchers(nodeName, deviceUUID)...))
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, expr)
}

func (s *MetricsGenerator) memoryTemperature(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.CambriconGPUDevice:
		expr = prom.Avg(prom.Series("mlu_memory_temperature", prom.Eq("uuid", deviceUUID), prom.Eq("memory_die", "")))
	case biz.AscendGPUDevice:
		expr = prom.Avg(prom.Series("npu_chip_info_hbm_temperature", ascendDeviceMatchers(nodeName, deviceUUID)...))
	case biz.HygonHCUDevice:
		expr = prom.Avg(prom.Series("hcu_temp_mem", prom.Eq("device_id", deviceUUID)))
	case biz.MetaxGPUDevice:
		expr = prom.Avg(prom.Series("mx_chip_hbm_temp", metaxDeviceMatchers(nodeName, deviceUUID)...))
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, expr)
}

func (s *MetricsGenerator) gpuPower(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.CambriconGPUDevice:
		expr = prom.Avg(prom.Series("mlu_power_usage", prom.Eq("uuid", deviceUUID), prom.Eq("vf", "")))
	case biz.AscendGPUDevice:
		expr = prom.Avg(prom.Series("npu_chip_info_power", ascendDeviceMatchers(nodeName, deviceUUID)...))
	case biz.HygonGPUDevice:
		expr = prom.Avg(prom.Series("dcu_power_usage", prom.Eq("device_id", deviceUUID)))
	case biz.HygonHCUDevice:
		expr = prom.Avg(prom.Series("hcu_power_usage", prom.Eq("device_id", deviceUUID)))
	case biz.MetaxGPUDevice:
		expr = prom.Avg(prom.Series("mx_board_power", metaxDeviceMatchers(nodeName, deviceUUID)...)) // mW
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}

	power, err := s.queryRequiredInstantVal(ctx, expr)
	if err == nil && provider == biz.MetaxGPUDevice {
		power = power / 1000 // mW -> W
	}
	return power, err
}

func (s *MetricsGenerator) fanSpeed(ctx context.Context, provider, deviceUUID string) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.CambriconGPUDevice:
		expr = prom.Avg(prom.Series("mlu_fan_speed", prom.Eq("uuid", deviceUUID)))
	default:
		return 0, errFanSpeedTelemetryUnsupported
	}
	fanSpeed, err := s.queryRequiredInstantVal(ctx, expr)
	if err != nil {
		return 0, err
	}
	if provider == biz.CambriconGPUDevice && fanSpeed == -1 {
		return 0, errNoMetricData
	}
	return fanSpeed, nil
}

type DeviceAdditionalInfo struct {
	DriverVersion string
	DeviceNo      string
}

func (s *MetricsGenerator) queryDeviceAdditional(ctx context.Context, nodeName, provider, deviceUUID string) (*DeviceAdditionalInfo, error) {
	var expr prom.Expr
	switch provider {
	case biz.AscendGPUDevice:
		expr = prom.Series("npu_chip_info_power", ascendDeviceMatchers(nodeName, deviceUUID)...)
	case biz.CambriconGPUDevice:
		expr = prom.Series("mlu_power_usage", prom.Eq("uuid", deviceUUID), prom.Eq("vf", ""))
	case biz.HygonGPUDevice:
		expr = prom.Series("dcu_power_usage", prom.Eq("device_id", deviceUUID))
	case biz.HygonHCUDevice:
		expr = prom.Series("hcu_power_usage", prom.Eq("device_id", deviceUUID))
	case biz.MetaxGPUDevice:
		expr = prom.Series("mx_board_power", metaxDeviceMatchers(nodeName, deviceUUID)...)
	default:
		return nil, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	rows, err := s.queryInstant(ctx, expr)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 && rows[0] != nil {
		metric := rows[0].Metric
		info := &DeviceAdditionalInfo{}
		switch provider {
		case biz.CambriconGPUDevice:
			info.DriverVersion = string(metric["driver"])
			info.DeviceNo = string(metric["sn"])
		case biz.AscendGPUDevice:
			info.DeviceNo = "ascend-" + string(metric["id"])
		case biz.HygonGPUDevice:
			info.DeviceNo = "dcu-" + string(metric["minor_number"])
		case biz.HygonHCUDevice:
			info.DeviceNo = "hcu-" + string(metric["minor_number"])
		case biz.MetaxGPUDevice:
			info.DriverVersion = string(metric["driver_version"])
			info.DeviceNo = string(metric["deviceId"])
		}
		return info, nil
	}
	return nil, errNoMetricData
}
