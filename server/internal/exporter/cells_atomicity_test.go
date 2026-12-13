package exporter

import (
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	dto "github.com/prometheus/client_model/go"
)

func TestGathererObservesAtomicPodRecreationSnapshot(t *testing.T) {
	gen := &MetricsGenerator{
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() {
		gen.clearCommittedCells()
	})
	gatherer := NewMetricsGatherer(gen)

	const (
		nodeName      = "atomicity-test-node"
		namespace     = "atomicity-test-ns"
		podName       = "recreated-pod"
		containerName = "worker"
		deviceVendor  = "NVIDIA"
		deviceModel   = "A100"
		targetDevID   = "GPU-atomicity-000"
		uidA          = "uid-generation-a"
		uidB          = "uid-generation-b"
		memA          = 1024
		memB          = 2048
		deviceCount   = 64
	)

	stageGeneration := func(uid string, targetMem float64) {
		gen.beginCycle()
		for i := range deviceCount {
			devID := fmt.Sprintf("GPU-atomicity-%03d", i)
			gen.set(HamiMemoryUsed, 512+float64(i), nodeName, deviceVendor, deviceModel, devID, "", fmt.Sprintf("nvidia%d", i))
			gen.set(HamiCoreUtil, 25, nodeName, deviceVendor, deviceModel, devID, "", fmt.Sprintf("nvidia%d", i))
		}
		gen.set(HamiContainerVmemoryAllocated, 4096, nodeName, deviceVendor, deviceModel, targetDevID, podName, containerName, namespace, uid)
		gen.set(HamiContainerMemoryUsed, targetMem, nodeName, deviceVendor, deviceModel, targetDevID, podName, containerName, namespace)
		gen.commitCycle()
	}

	// Commit initial generation before starting concurrent scrapes.
	stageGeneration(uidA, memA)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan string, 16)

	reportErr := func(msg string) {
		select {
		case errCh <- msg:
		default:
		}
	}

	// Reader goroutines continuously gather /metrics while commits alternate generations.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				families, err := gatherer.Gather()
				if err != nil {
					reportErr(fmt.Sprintf("gather failed: %v", err))
					return
				}
				allocUIDs := extractTargetPodAllocUIDs(families, namespace, podName, containerName, targetDevID)
				usedMem, ok := extractTargetPodMemUsed(families, namespace, podName, containerName, targetDevID)
				if len(allocUIDs) != 1 || !ok {
					reportErr(fmt.Sprintf("torn scrape: allocUIDs=%v memUsedPresent=%v", allocUIDs, ok))
					return
				}
				uid := allocUIDs[0]
				if (uid == uidA && usedMem != memA) || (uid == uidB && usedMem != memB) {
					reportErr(fmt.Sprintf("cross-generation mismatch: uid=%s memUsed=%v", uid, usedMem))
					return
				}
				if uid != uidA && uid != uidB {
					reportErr(fmt.Sprintf("unexpected pod uid %q", uid))
					return
				}
			}
		}()
	}

	// Alternate same-name Pod recreation and steady-state refreshes.
	for i := range 120 {
		switch i % 3 {
		case 0:
			stageGeneration(uidB, memB)
		case 1:
			stageGeneration(uidB, memB)
		case 2:
			stageGeneration(uidA, memA)
		}
	}

	close(stop)
	wg.Wait()
	select {
	case msg := <-errCh:
		t.Fatal(msg)
	default:
	}
}

func TestGathererObservesAtomicClearAndExpire(t *testing.T) {
	gen := &MetricsGenerator{
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	t.Cleanup(func() {
		gen.clearCommittedCells()
	})
	gatherer := NewMetricsGatherer(gen)

	const (
		nodeName      = "clear-atomicity-node"
		namespace     = "clear-atomicity-ns"
		podName       = "clear-pod"
		containerName = "worker"
		deviceVendor  = "NVIDIA"
		deviceModel   = "A100"
		deviceCount   = 32
	)

	commitBatch := func() {
		gen.beginCycle()
		for i := range deviceCount {
			devID := fmt.Sprintf("GPU-clear-%03d", i)
			gen.set(HamiContainerVmemoryAllocated, 1024, nodeName, deviceVendor, deviceModel, devID, podName, containerName, namespace, "uid-clear")
		}
		gen.commitCycle()
		gen.recordCommitTime(time.Unix(1000, 0))
	}

	commitBatch()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan string, 16)

	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				families, err := gatherer.Gather()
				if err != nil {
					select {
					case errCh <- fmt.Sprintf("gather failed: %v", err):
					default:
					}
					return
				}
				n := countPodAllocSeries(families, namespace, podName)
				if n != 0 && n != deviceCount {
					select {
					case errCh <- fmt.Sprintf("observed partially cleared snapshot: %d/%d series", n, deviceCount):
					default:
					}
					return
				}
			}
		}()
	}

	for i := range 60 {
		if i%2 == 0 {
			gen.clearCommittedCells()
		} else {
			gen.expireCommittedCells(time.Unix(2000, 0), 5*time.Minute)
		}
		commitBatch()
	}

	close(stop)
	wg.Wait()
	select {
	case msg := <-errCh:
		t.Fatal(msg)
	default:
	}
}

func TestGatherDoesNotBlockOnStagingCellLock(t *testing.T) {
	gen := &MetricsGenerator{
		log: log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	gatherer := NewMetricsGatherer(gen)

	gen.cellMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := gatherer.Gather()
		done <- err
	}()

	select {
	case err := <-done:
		gen.cellMu.Unlock()
		if err != nil {
			t.Fatalf("Gather returned error while cellMu was held: %v", err)
		}
	case <-time.After(2 * time.Second):
		gen.cellMu.Unlock()
		t.Fatal("Gather blocked while staging cellMu was held")
	}
}

func metricLabels(m *dto.Metric) map[string]string {
	out := make(map[string]string, len(m.GetLabel()))
	for _, lp := range m.GetLabel() {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

func extractTargetPodAllocUIDs(families []*dto.MetricFamily, namespace, pod, container, deviceID string) []string {
	var uids []string
	for _, mf := range families {
		if mf.GetName() != "hami_container_vmemory_allocated" {
			continue
		}
		for _, m := range mf.GetMetric() {
			lbl := metricLabels(m)
			if lbl["namespace_name"] == namespace && lbl["pod_name"] == pod && lbl["container_name"] == container && lbl["device_uuid"] == deviceID {
				uids = append(uids, lbl["container_pod_uuid"])
			}
		}
	}
	return uids
}

func extractTargetPodMemUsed(families []*dto.MetricFamily, namespace, pod, container, deviceID string) (float64, bool) {
	for _, mf := range families {
		if mf.GetName() != "hami_container_memory_used" {
			continue
		}
		for _, m := range mf.GetMetric() {
			lbl := metricLabels(m)
			if lbl["namespace_name"] == namespace && lbl["pod_name"] == pod && lbl["container_name"] == container && lbl["device_uuid"] == deviceID {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func countPodAllocSeries(families []*dto.MetricFamily, namespace, pod string) int {
	count := 0
	for _, mf := range families {
		if mf.GetName() != "hami_container_vmemory_allocated" {
			continue
		}
		for _, m := range mf.GetMetric() {
			lbl := metricLabels(m)
			if lbl["namespace_name"] == namespace && lbl["pod_name"] == pod {
				count++
			}
		}
	}
	return count
}
