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
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/registry"
	providerutil "vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
	"vgpu/internal/service"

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

type instantQuerier interface {
	QueryInstant(context.Context, *pb.QueryInstantRequest) (*pb.InstantResponse, error)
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
	promClient     *prom.Client
	nodeUsecase    *biz.NodeUsecase
	podUsecase     *biz.PodUseCase
	monitorService instantQuerier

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
	// container disappears.
	cellMu       sync.Mutex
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
	resourceSnapshot         *resourceview.Snapshot
	physicalGroups           []resourceview.PhysicalGroup
	observations             resourceview.DeviceObservations
	deviceExtras             map[resourceview.DeviceIdentity]deviceTelemetryExtras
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

func legacyPhysicalQueryAllowed(device *biz.DeviceInfo) bool {
	if device.Id == "" {
		return false
	}
	switch device.Provider {
	case biz.CambriconGPUDevice:
		return true
	case biz.MetaxGPUDevice:
		// Native MetaX (metax-tech.com/gpu) has no sGPU node annotation; its AliasId is "<node>-metax-<index>".
		return device.AliasId != "" && device.AliasId != device.Id
	case biz.HygonGPUDevice:
		// Legacy numeric DCU registrations (DCU-N) resolve Id via dcu_temp and AliasId to "<node>-dcu-<N>".
		return isLegacyNumericDCU(device.NodeName, device.Id, device.AliasId)
	default:
		return false
	}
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
	monitorService *service.MonitorService,
	logger log.Logger,
	resourceSource resourceview.SnapshotSource,
) *MetricsGenerator {
	interval, timeout := resolveCollectorIntervals(bc)
	return &MetricsGenerator{
		resourceSource: resourceSource,
		promClient:     promClient,
		nodeUsecase:    nodeUsecase,
		podUsecase:     podUsecase,
		monitorService: monitorService,
		interval:       interval,
		timeout:        timeout,
		log:            log.NewHelper(log.With(logger, "module", "exporter")),
	}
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
	var resourceErr error
	if s.resourceSource != nil && s.promClient != nil {
		obsCtx, obsCancel := context.WithTimeout(parent, s.timeout)
		resourceErr = s.refreshResourceSnapshot(obsCtx, s.promClient.QueryAt)
		obsCancel()
		if resourceErr != nil && parent.Err() == nil {
			s.log.Warnw("msg", "resource metrics refresh incomplete", "err", resourceErr)
		}
	}
	genCtx, genCancel := context.WithTimeout(parent, s.timeout)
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
		var driver, deviceNo = "", ""
		extras, hasExtras := lookupDeviceExtras(deviceExtras, provider, device.NodeName, device.NodeUid, device.Id, device.AliasId)
		if hasExtras {
			driver = extras.driverVersion
			deviceNo = extras.deviceNo
		} else if device.Id != "" && provider != biz.NvidiaGPUDevice {
			if deviceAdditional, err := s.queryDeviceAdditional(ctx, device.NodeName, provider, device.Id); err == nil && deviceAdditional != nil {
				driver = deviceAdditional.DriverVersion
				deviceNo = deviceAdditional.DeviceNo
			}
		}

		// HAMi does not schedule unconfigured devices, so they add no schedulable capacity.
		if !device.Unconfigured {
			s.set(HamiVgpuCount, float64(device.Count), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiVmemorySize, float64(device.Devmem), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiVcoreSize, float64(device.Devcore), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiVCoreScaling, float64(device.Devcore)/100, device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			s.set(HamiCoreSize, float64(biz.PhysicalCoreBaselinePerDevice), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
		}
		var (
			deviceMemUsed, deviceMemSize, actualCoreUtil float32
			hasMemUsed, hasMemSize, hasCoreUtil          bool
			obsEntry                                     resourceview.DeviceObservation
		)
		if obs, observed := lookupDeviceObservation(observations, provider, device.NodeName, device.NodeUid, device.Id, device.AliasId); observed {
			if usedBytes, known := obs.MemoryUsedBytes.KnownValue(); known {
				deviceMemUsed = float32(usedBytes / bytesPerMiB)
				hasMemUsed = true
			}
			if totalBytes, known := obs.MemoryPhysicalBytes.KnownValue(); known {
				deviceMemSize = float32(totalBytes / bytesPerMiB)
				hasMemSize = true
			}
			if utilRatio, known := obs.UtilizationRatio.KnownValue(); known {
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
			if !device.Unconfigured {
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
			if rawObs, ok := lookupRawDeviceObservation(observations, provider, device.NodeName, device.NodeUid, device.Id, device.AliasId); ok {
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
			gpuTemperature, err := s.gpuTemperature(ctx, device.NodeName, provider, device.Id)
			if err == nil {
				s.set(HamiDeviceTemperature, float64(gpuTemperature), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				if q, ok := supplementalFloatQuantity(float64(gpuTemperature), "celsius", now); ok {
					obsEntry.TemperatureCelsius = q
				}
			}
			memoryTemperature, err := s.memoryTemperature(ctx, device.NodeName, provider, device.Id)
			if err == nil {
				s.set(HamiDeviceMemoryTemperature, float64(memoryTemperature), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			}
			gpuPower, err := s.gpuPower(ctx, device.NodeName, provider, device.Id)
			if err == nil {
				s.set(HamiDevicePower, float64(gpuPower), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
				if q, ok := supplementalFloatQuantity(float64(gpuPower), "watts", now); ok {
					obsEntry.PowerWatts = q
				}
			}
			fanSpeed, err := s.fanSpeed(ctx, provider, device.Id)
			if err == nil && provider == biz.CambriconGPUDevice {
				s.set(HamiDeviceFanSpeedR, float64(fanSpeed), device.NodeName, provider, device.Type, device.Id, driver, deviceNo)
			}
		}
		if provider == biz.NvidiaGPUDevice && device.Mode == "mig" && (!hasMemUsed || !hasMemSize) {
			migQuery := fmt.Sprintf(`{__name__=~"DCGM_FI_DEV_FB_(USED|FREE)(_BYTES)?",UUID=%q,GPU_I_ID!="",GPU_CI_ID=""}`, device.Id)
			if migRows, err := s.queryInstantVector(ctx, migQuery, now.Truncate(time.Millisecond)); err == nil {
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

type migSourceKey struct {
	cluster, job, instance string
}

type migMemoryAcc struct {
	hasLegacy bool
	legacyMiB float64
	hasBytes  bool
	bytesVal  int64
}

func (a *migMemoryAcc) record(isBytes bool, raw float64) bool {
	if isBytes {
		if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0 || raw >= 0x1p63 || math.Trunc(raw) != raw {
			return false
		}
		bytesVal := int64(raw)
		if a.hasBytes && a.bytesVal != bytesVal {
			return false
		}
		a.bytesVal = bytesVal
		a.hasBytes = true
		return true
	}
	scaled := math.Round(raw * bytesPerMiB)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled < 0 || scaled >= 0x1p63 {
		return false
	}
	if a.hasLegacy && a.legacyMiB != raw {
		return false
	}
	a.legacyMiB = raw
	a.hasLegacy = true
	return true
}

func (a migMemoryAcc) resolve() (int64, bool, bool) {
	if !a.hasBytes && !a.hasLegacy {
		return 0, false, true
	}
	if a.hasBytes && a.hasLegacy {
		legacyBytes := int64(math.Round(a.legacyMiB * bytesPerMiB))
		if legacyBytes != a.bytesVal && a.legacyMiB != float64(a.bytesVal/bytesPerMiB) {
			return 0, false, false
		}
		return a.bytesVal, true, true
	}
	if a.hasBytes {
		return a.bytesVal, true, true
	}
	return int64(math.Round(a.legacyMiB * bytesPerMiB)), true, true
}

type migInstanceAcc struct {
	used migMemoryAcc
	free migMemoryAcc
}

func sumMigInstanceMemory(samples model.Vector, uuid string) (int64, *int64, bool) {
	instances := map[string]*migInstanceAcc{}
	var (
		hasSource bool
		source    migSourceKey
	)
	for _, sample := range samples {
		if sample == nil {
			continue
		}
		if sample.Histogram != nil {
			return 0, nil, false
		}
		m := sample.Metric
		name := string(m[model.MetricNameLabel])
		var (
			kind    string
			isBytes bool
		)
		switch name {
		case "DCGM_FI_DEV_FB_USED":
			kind, isBytes = "USED", false
		case "DCGM_FI_DEV_FB_USED_BYTES":
			kind, isBytes = "USED", true
		case "DCGM_FI_DEV_FB_FREE":
			kind, isBytes = "FREE", false
		case "DCGM_FI_DEV_FB_FREE_BYTES":
			kind, isBytes = "FREE", true
		default:
			continue
		}
		id := string(m["GPU_I_ID"])
		if id == "" || m["GPU_CI_ID"] != "" || string(m["UUID"]) != uuid {
			continue
		}
		src := migSourceKey{cluster: string(m["cluster"]), job: string(m["job"]), instance: string(m["instance"])}
		if hasSource && src != source {
			return 0, nil, false
		}
		source = src
		hasSource = true

		acc := instances[id]
		if acc == nil {
			acc = &migInstanceAcc{}
			instances[id] = acc
		}
		// DCGM emits a separate FB_USED with Pod UID for each process-attributed Pod.
		// FREE stays instance-wide even when DCGM copies it onto multiple Pods.
		if kind == "USED" && (m["pod_uid"] != "" || m["exported_pod_uid"] != "" || m["vgpu"] != "" || m["exported_vgpu"] != "") {
			continue
		}
		val := float64(sample.Value)
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			return 0, nil, false
		}
		if kind == "USED" {
			if !acc.used.record(isBytes, val) {
				return 0, nil, false
			}
		} else {
			if !acc.free.record(isBytes, val) {
				return 0, nil, false
			}
		}
	}
	if len(instances) == 0 {
		return 0, nil, false
	}
	var (
		used        int64
		free        int64
		hasCapacity = true
	)
	for _, acc := range instances {
		usedBytes, hasUsed, ok := acc.used.resolve()
		if !ok || !hasUsed {
			return 0, nil, false
		}
		used += usedBytes
		freeBytes, hasFree, ok := acc.free.resolve()
		if !ok {
			return 0, nil, false
		}
		if !hasFree {
			hasCapacity = false
		} else {
			free += freeBytes
		}
	}
	if hasCapacity {
		total := used + free
		return used, &total, true
	}
	return used, nil, true
}

func (s *MetricsGenerator) generateMetricsForMetaxGPU(ctx context.Context, containers []*biz.Container, observations resourceview.DeviceObservations) error {
	for _, c := range containers {
		if err := ctx.Err(); err != nil {
			return s.recordFatalError(err)
		}
		// MetaX allocation UUIDs cannot currently be correlated with telemetry UUIDs,
		// so this path pairs the two lists by index and emits telemetry identities.
		// A mixed container also lists other vendors' devices, which must not take a MetaX index.
		var core []int32
		var memory []int32
		for _, cd := range c.ContainerDevices {
			if cd.Type != metax.MetaxGPUDevice {
				continue
			}
			core = append(core, cd.Usedcores)
			memory = append(memory, cd.Usedmem)
		}
		if len(core) == 0 {
			continue
		}

		query := fmt.Sprintf("mx_memory_used{exported_namespace=\"%s\", exported_pod=\"%s\", exported_container=\"%s\", type=\"vram\"}",
			c.Namespace, c.PodName, c.Name)

		res, err := s.queryInstant(ctx, query)
		if err != nil {
			if ctx.Err() != nil {
				return s.currentRefreshError()
			}
			continue
		}
		reportLen := min(len(res.Data), len(core))
		for i := range reportLen {
			if err := ctx.Err(); err != nil {
				return s.recordFatalError(err)
			}
			deviceUUID := res.Data[i].Metric["uuid"]
			deviceType := res.Data[i].Metric["modelName"]
			nodeName := res.Data[i].Metric["Hostname"]

			podUIDLabel := fmt.Sprintf("%s:%s", c.Name, c.PodUID)
			s.set(HamiContainerVgpuAllocated, float64(1), nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace, podUIDLabel)
			s.set(HamiContainerVmemoryAllocated, float64(memory[i]), nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace, podUIDLabel)
			s.set(HamiContainerVcoreAllocated, float64(core[i]), nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace, podUIDLabel)

			taskMemoryUsed := float32(res.Data[i].Value) // KB
			if !math.IsNaN(float64(taskMemoryUsed)) && !math.IsInf(float64(taskMemoryUsed), 0) {
				s.set(HamiContainerMemoryUsed, float64(taskMemoryUsed/1024), nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace)
				if memory[i] > 0 {
					s.set(HamiContainerMemoryUtil, roundToOneDecimal(100*float64(taskMemoryUsed/1024)/float64(memory[i])), nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace)
				}
			}

			taskCoreUsed, err := s.taskCoreUsed(ctx, metax.MetaxGPUDevice, c.Namespace, c.PodName, c.Name, c.PodUID, deviceUUID, nodeName)
			if err == nil {
				used := float64(taskCoreUsed)
				util := math.NaN()
				if core[i] > 0 {
					util = roundToOneDecimal(100 * float64(taskCoreUsed) / float64(core[i]))
				}
				var cardCoreUtil float32
				cardErr := errNoMetricData
				if obs, observed := lookupDeviceObservation(observations, biz.MetaxGPUDevice, nodeName, c.NodeUID, deviceUUID, ""); observed {
					if ratio, known := obs.UtilizationRatio.KnownValue(); known {
						cardCoreUtil, cardErr = float32(ratio*100), nil
					}
				} else if deviceUUID != "" {
					cardCoreUtil, cardErr = s.deviceCoreUtil(ctx, metax.MetaxGPUDevice, deviceUUID)
				}
				if cardErr == nil && used != 0 && cardCoreUtil > 95 {
					used = float64(cardCoreUtil) / 100 * float64(core[i])
					util = float64(cardCoreUtil)
				} else if ctx.Err() != nil {
					return s.currentRefreshError()
				}
				s.set(HamiContainerCoreUsed, used, nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace)
				if !math.IsNaN(util) && !math.IsInf(util, 0) {
					s.set(HamiContainerCoreUtil, util, nodeName, metax.MetaxGPUDevice, deviceType, deviceUUID, c.PodName, c.Name, c.Namespace)
				}
			} else if ctx.Err() != nil {
				return s.currentRefreshError()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return s.recordFatalError(err)
	}
	return s.currentRefreshError()
}

// GenerateContainerMetrics refreshes workload-level allocation and usage metrics.
func (s *MetricsGenerator) GenerateContainerMetrics(ctx context.Context) error {
	deviceInfos, err := s.nodeUsecase.ListAllDevices(ctx)
	if err != nil {
		return s.recordFatalError(fmt.Errorf("list devices for container metrics: %w", err))
	}
	containers, err := s.podUsecase.ListAll(ctx)
	if err != nil {
		return s.recordFatalError(fmt.Errorf("list containers: %w", err))
	}

	observations := s.DeviceObservations()
	if err := s.generateMetricsForMetaxGPU(ctx, containers, observations); isFatalRefreshFailure(err) {
		return err
	}
	for _, device := range deviceInfos {
		if err := ctx.Err(); err != nil {
			return s.recordFatalError(err)
		}
		if device.AliasId == "" {
			continue
		}
		for _, c := range containers {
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
			for _, cd := range c.ContainerDevices {
				if cd.UUID != device.AliasId && (device.Provider != biz.HygonHCUDevice || device.RegistrationID == "" || cd.UUID != device.RegistrationID) {
					continue
				}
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
			}
			if provider == "" || provider == metax.MetaxGPUDevice {
				continue
			}
			podUIDLabel := fmt.Sprintf("%s:%s", c.Name, c.PodUID)
			s.set(HamiContainerVgpuAllocated, float64(vGPU), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			s.set(HamiContainerVmemoryAllocated, float64(memory), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			allocationKnown := float64(1)
			if !coreAllocationKnown {
				allocationKnown = 0
			}
			s.set(HamiContainerVcoreAllocationKnown, allocationKnown, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
			if coreAllocationKnown {
				s.set(HamiContainerVcoreAllocated, float64(core), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace, podUIDLabel)
				used, util, err := s.containerCoreMetrics(ctx, provider, c.Namespace, c.PodName, c.Name, c.PodUID, device.Id, device.NodeName, device.NodeUid, device.AliasId, core, observations)
				if err == nil {
					s.set(HamiContainerCoreUsed, used, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
					s.set(HamiContainerCoreUtil, util, device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
				}
			}
			taskMemoryUsed, err := s.taskMemoryUsed(ctx, provider, c.Namespace, c.PodName, c.Name, c.PodUID, device.Id, device.NodeName)
			if err == nil {
				switch provider {
				case biz.CambriconGPUDevice:
					taskMemoryUsed = float32((taskMemoryUsed/100)*float32(memory)) * 1024 * 1024
				case metax.MetaxSGPUDevice:
					taskMemoryUsed = float32(taskMemoryUsed) * 1024 // KB->Byte
				default:
				}
				s.set(HamiContainerMemoryUsed, float64(taskMemoryUsed/1024/1024), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
				if memory > 0 {
					s.set(HamiContainerMemoryUtil, roundToOneDecimal(100*float64(taskMemoryUsed/1024/1024)/float64(memory)), device.NodeName, provider, device.Type, device.Id, c.PodName, c.Name, c.Namespace)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return s.recordFatalError(err)
	}
	return s.currentRefreshError()
}

func (s *MetricsGenerator) queryInstantVector(ctx context.Context, query string, at time.Time) (model.Vector, error) {
	if s.promClient == nil {
		return nil, errNoMetricData
	}
	value, err := s.promClient.QueryAt(ctx, query, at)
	if err != nil {
		s.recordTelemetryError(ctx, fmt.Errorf("prometheus query %q: %w", query, err))
		return nil, err
	}
	rows, ok := value.(model.Vector)
	if !ok {
		err := fmt.Errorf("prometheus query %q: expected an instant vector", query)
		s.recordTelemetryError(ctx, err)
		return nil, err
	}
	return rows, nil
}

func (s *MetricsGenerator) queryInstant(ctx context.Context, query string) (*pb.InstantResponse, error) {
	res, err := s.monitorService.QueryInstant(ctx, &pb.QueryInstantRequest{Query: query})
	if err != nil {
		s.recordTelemetryError(ctx, fmt.Errorf("prometheus query %q: %w", query, err))
	}
	return res, err
}

func (s *MetricsGenerator) queryInstantValWithPresence(ctx context.Context, query string) (float32, bool, error) {
	res, err := s.queryInstant(ctx, query)
	if err != nil {
		return 0, false, err
	}
	if len(res.Data) > 0 {
		return res.Data[0].Value, true, nil
	}
	return 0, false, nil
}

func (s *MetricsGenerator) queryRequiredInstantVal(ctx context.Context, query string) (float32, error) {
	val, present, err := s.queryInstantValWithPresence(ctx, query)
	if err != nil {
		return 0, err
	}
	if !present || math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
		return 0, errNoMetricData
	}
	return val, nil
}

func (s *MetricsGenerator) deviceMemUsed(ctx context.Context, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_memory_used{uuid=\"%s\"})", deviceUUID)
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(dcu_usedmemory_bytes{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice:
		// mxExporter attaches exported_* labels onto physical card series while a Pod holds the card.
		query = fmt.Sprintf("avg(mx_memory_used{uuid=\"%s\", type=\"vram\"})", deviceUUID)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	val, err := s.queryRequiredInstantVal(ctx, query)
	if err != nil {
		return val, err
	}
	switch provider {
	case biz.CambriconGPUDevice, biz.HygonGPUDevice:
		return val / bytesPerMiB, nil
	case biz.MetaxGPUDevice:
		return val / bytesPerKiB, nil
	default:
		return val, nil
	}
}

func (s *MetricsGenerator) deviceMemTotal(ctx context.Context, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_memory_total{uuid=\"%s\"})", deviceUUID)
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(dcu_memorycap_bytes{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_memory_total{uuid=\"%s\", type=\"vram\"})", deviceUUID)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	val, err := s.queryRequiredInstantVal(ctx, query)
	if err != nil {
		return val, err
	}
	switch provider {
	case biz.CambriconGPUDevice, biz.HygonGPUDevice:
		return val / bytesPerMiB, nil
	case biz.MetaxGPUDevice:
		return val / bytesPerKiB, nil
	default:
		return val, nil
	}
}

func (s *MetricsGenerator) deviceCoreUtil(ctx context.Context, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_utilization{uuid=\"%s\"})", deviceUUID)
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(dcu_utilizationrate{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice, metax.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_gpu_usage{uuid=\"%s\"})", deviceUUID)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, query)
}

func (s *MetricsGenerator) taskCoreUsed(ctx context.Context, provider, namespace, pod, container, podUUID, deviceUUID, hostname string) (float32, error) {
	query := ""
	switch provider {
	case biz.NvidiaGPUDevice:
		query = nvidiaTaskCoreUsedQuery(deviceUUID, namespace, pod, container)
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_utilization * on(uuid) group_right mlu_container{namespace=\"%s\",pod=\"%s\",container=\"%s\",type=~\".+[.]smlu[.]vcore\"})", namespace, pod, container)
	case biz.AscendGPUDevice:
		return 0, errWorkloadTelemetryUnsupported
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(vdcu_percent{pod_uuid=\"%s\", container_name=\"%s\"})", podUUID, container)
	case biz.HygonHCUDevice:
		// hcu-exporter reads an instantaneous busy percent; average the last
		// minute like NVIDIA container utilization.
		query = hcuTaskQuery("utilizationrate", "1m", deviceUUID, hostname, namespace, pod, container)
	case biz.MetaxGPUDevice, metax.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_gpu_usage{uuid=\"%s\", exported_namespace=\"%s\", exported_pod=\"%s\", exported_container=\"%s\"})", deviceUUID, namespace, pod, container)
	case metax.MetaxSGPUDevice:
		query = metaxSGPUTaskQuery("mx_sgpu_usage", hostname, deviceUUID, namespace, pod, container)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, query)
}

// Resolve the physical UUID from current exporter samples. A Node update is not
// required when an sGPU's metrics arrive after its registration.
func metaxSGPUTaskQuery(metric, hostname, deviceUUID, namespace, pod, container string) string {
	return fmt.Sprintf("avg(%s{Hostname=%q, exported_namespace=%q, exported_pod=%q, exported_container=%q} and on(Hostname, deviceId) mx_gpu_state{Hostname=%q, uuid=%q})",
		metric, hostname, namespace, pod, container, hostname, deviceUUID)
}

func nvidiaTaskCoreUsedQuery(deviceUUID, namespace, pod, container string) string {
	selector := fmt.Sprintf("hami_container_device_utilization_ratio{device_uuid=\"%s\", namespace=\"%s\", pod=\"%s\", container=\"%s\"}", deviceUUID, namespace, pod, container)
	return fmt.Sprintf("avg(avg_over_time(%s[1m]))", selector)
}

func hcuTaskQuery(metric, window, deviceUUID, node, namespace, pod, container string) string {
	workload := fmt.Sprintf("device_id=%q, node=%q, hcu_pod_namespace=%q, hcu_pod_name=%q", deviceUUID, node, namespace, pod)
	// hcu-exporter prefixes its namespace and Pod labels, but its container
	// label is bare and collides with the target label Prometheus Operator
	// attaches. Without honor_labels the workload value is kept as
	// exported_container, so accept either spelling.
	selectors := []string{
		fmt.Sprintf("%s, container=%q", workload, container),
		fmt.Sprintf("%s, exported_container=%q", workload, container),
	}
	// Dynamic vHCU allocations use vhcu_*. Whole-card allocations have explicit
	// workload labels on hcu_* instead. Never use an unlabelled physical-card
	// sample as a substitute for a missing container sample.
	parts := make([]string, 0, 2*len(selectors))
	for _, family := range []string{"vhcu_", "hcu_"} {
		for _, selector := range selectors {
			series := fmt.Sprintf("%s%s{%s}", family, metric, selector)
			if window != "" {
				series = fmt.Sprintf("avg_over_time(%s[%s])", series, window)
			}
			parts = append(parts, fmt.Sprintf("avg(%s)", series))
		}
	}
	return strings.Join(parts, " or ")
}

// containerCoreMetrics preserves each provider's existing task-compute conversion.
// For NVIDIA and HCU, used estimates active allocated compute in vCore percentage points
// and excludes elastic borrowing; util is allocated-compute activity (0-100), not
// physical-card utilization.
func (s *MetricsGenerator) containerCoreMetrics(
	ctx context.Context,
	provider, namespace, pod, container, podUUID, deviceUUID, hostname, nodeUID, aliasID string,
	allocatedCore int32,
	observations resourceview.DeviceObservations,
) (float64, float64, error) {
	if allocatedCore <= 0 {
		return 0, 0, errInvalidCoreCapacity
	}

	taskCoreUsed, err := s.taskCoreUsed(ctx, provider, namespace, pod, container, podUUID, deviceUUID, hostname)
	if err != nil {
		return 0, 0, err
	}

	used := float64(0)
	util := float64(0)
	switch provider {
	case biz.NvidiaGPUDevice, biz.HygonHCUDevice:
		rawActivity := float64(taskCoreUsed)
		if math.IsNaN(rawActivity) || math.IsInf(rawActivity, 0) {
			return 0, 0, errNoMetricData
		}
		activity := math.Max(0, math.Min(100, rawActivity))
		used = roundToTwoDecimal(math.Min(100, activity*float64(allocatedCore)/100))
		util = roundToOneDecimal(activity)
		return used, util, nil
	case biz.CambriconGPUDevice:
		used = float64(taskCoreUsed) / 100 * float64(allocatedCore)
		util = float64(taskCoreUsed)
	case biz.HygonGPUDevice, metax.MetaxSGPUDevice:
		used = float64(taskCoreUsed)
		util = roundToOneDecimal(100 * float64(taskCoreUsed) / float64(allocatedCore))
	}

	// Keep the legacy fallback for providers whose task-level metrics still need it.
	// It must not be used for NVIDIA or HCU: physical-card activity cannot be
	// attributed to one container when several workloads share the same card.
	var cardCoreUtil float32
	cardErr := errNoMetricData
	if provider == biz.CambriconGPUDevice {
		cardCoreUtil, cardErr = s.deviceCoreUtil(ctx, provider, deviceUUID)
	} else if obs, observed := lookupDeviceObservation(observations, provider, hostname, nodeUID, deviceUUID, aliasID); observed {
		if ratio, known := obs.UtilizationRatio.KnownValue(); known {
			cardCoreUtil, cardErr = float32(ratio*100), nil
		}
	} else if provider == biz.HygonGPUDevice && isLegacyNumericDCU(hostname, deviceUUID, aliasID) {
		cardCoreUtil, cardErr = s.deviceCoreUtil(ctx, provider, deviceUUID)
	}
	if cardErr == nil && used != 0 && cardCoreUtil > 95 {
		used = float64(cardCoreUtil) / 100 * float64(allocatedCore)
		util = float64(cardCoreUtil)
	} else if ctx.Err() != nil {
		return 0, 0, ctx.Err()
	}
	return used, util, nil
}

func (s *MetricsGenerator) taskMemoryUsed(ctx context.Context, provider, namespace, pod, container, podUUID, deviceUUID, hostname string) (float32, error) {
	query := ""
	switch provider {
	case biz.NvidiaGPUDevice:
		query = fmt.Sprintf("avg(hami_vgpu_memory_used_bytes{device_uuid=\"%s\", namespace=\"%s\", pod=\"%s\", container=\"%s\"})", deviceUUID, namespace, pod, container)
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_memory_utilization * on(uuid) group_right mlu_container{namespace=\"%s\",pod=\"%s\",container=\"%s\",type=~\".+[.]smlu[.]vmemory\"})", namespace, pod, container)
	case biz.AscendGPUDevice:
		return 0, errWorkloadTelemetryUnsupported
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(vdcu_usage_memory_size{pod_uuid=\"%s\", container_name=\"%s\"})", podUUID, container)
	case biz.HygonHCUDevice:
		query = hcuTaskQuery("usedmemory_bytes", "", deviceUUID, hostname, namespace, pod, container)
	case metax.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_memory_used{uuid=\"%s\", exported_namespace=\"%s\", exported_pod=\"%s\", exported_container=\"%s\", type=\"vram\"})", deviceUUID, namespace, pod, container)
	case metax.MetaxSGPUDevice:
		query = metaxSGPUTaskQuery("mx_sgpu_used_memory", hostname, deviceUUID, namespace, pod, container)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, query)
}

func ascendDeviceSelector(nodeName, deviceUUID string) string {
	if nodeName != "" {
		return fmt.Sprintf(`node=%q,vdie_id=%q`, nodeName, deviceUUID)
	}
	return fmt.Sprintf(`vdie_id=%q`, deviceUUID)
}

func (s *MetricsGenerator) gpuTemperature(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_temperature{uuid=\"%s\"})", deviceUUID)
	case biz.AscendGPUDevice:
		query = fmt.Sprintf("avg(npu_chip_info_temperature{%s})", ascendDeviceSelector(nodeName, deviceUUID))
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(dcu_temp{device_id=\"%s\"})", deviceUUID)
	case biz.HygonHCUDevice:
		query = fmt.Sprintf("avg(hcu_temp{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_chip_hotspot_temp{uuid=\"%s\"})", deviceUUID)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, query)
}

func (s *MetricsGenerator) memoryTemperature(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_memory_temperature{uuid=\"%s\",memory_die=\"\"})", deviceUUID)
	case biz.AscendGPUDevice:
		query = fmt.Sprintf("avg(npu_chip_info_hbm_temperature{%s})", ascendDeviceSelector(nodeName, deviceUUID))
	case biz.HygonHCUDevice:
		query = fmt.Sprintf("avg(hcu_temp_mem{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_chip_hbm_temp{uuid=\"%s\"})", deviceUUID)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, query)
}

func (s *MetricsGenerator) gpuPower(ctx context.Context, nodeName, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_power_usage{uuid=\"%s\",vf=\"\"})", deviceUUID)
	case biz.AscendGPUDevice:
		query = fmt.Sprintf("avg(npu_chip_info_power{%s})", ascendDeviceSelector(nodeName, deviceUUID))
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("avg(dcu_power_usage{device_id=\"%s\"})", deviceUUID)
	case biz.HygonHCUDevice:
		query = fmt.Sprintf("avg(hcu_power_usage{device_id=\"%s\"})", deviceUUID)
	case biz.MetaxGPUDevice:
		query = fmt.Sprintf("avg(mx_board_power{uuid=\"%s\"})", deviceUUID) // mW
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}

	power, err := s.queryRequiredInstantVal(ctx, query)
	if err == nil && provider == biz.MetaxGPUDevice {
		power = power / 1000 // mW -> W
	}
	return power, err
}

func (s *MetricsGenerator) fanSpeed(ctx context.Context, provider, deviceUUID string) (float32, error) {
	query := ""
	switch provider {
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("avg(mlu_fan_speed{uuid=\"%s\"})", deviceUUID)
	default:
		return 0, errFanSpeedTelemetryUnsupported
	}
	fanSpeed, err := s.queryRequiredInstantVal(ctx, query)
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
	query := ""
	switch provider {
	case biz.AscendGPUDevice:
		query = fmt.Sprintf("npu_chip_info_power{%s}", ascendDeviceSelector(nodeName, deviceUUID))
	case biz.CambriconGPUDevice:
		query = fmt.Sprintf("mlu_power_usage{uuid=\"%s\",vf=\"\"}", deviceUUID)
	case biz.HygonGPUDevice:
		query = fmt.Sprintf("dcu_power_usage{device_id=\"%s\"}", deviceUUID)
	case biz.HygonHCUDevice:
		query = fmt.Sprintf("hcu_power_usage{device_id=\"%s\"}", deviceUUID)
	case biz.MetaxGPUDevice:
		query = fmt.Sprintf("mx_board_power{uuid=\"%s\"}", deviceUUID)
	default:
		return nil, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	res, err := s.queryInstant(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(res.Data) > 0 {
		sample := res.Data[0]
		metric := sample.Metric
		info := &DeviceAdditionalInfo{}
		switch provider {
		case biz.CambriconGPUDevice:
			info.DriverVersion = metric["driver"]
			info.DeviceNo = metric["sn"]
		case biz.AscendGPUDevice:
			info.DeviceNo = "ascend-" + metric["id"]
		case biz.HygonGPUDevice:
			info.DeviceNo = "dcu-" + metric["minor_number"]
		case biz.HygonHCUDevice:
			info.DeviceNo = "hcu-" + metric["minor_number"]
		case biz.MetaxGPUDevice:
			info.DriverVersion = metric["driver_version"]
			info.DeviceNo = metric["deviceId"]
		}
		return info, nil
	}
	return nil, errNoMetricData
}
