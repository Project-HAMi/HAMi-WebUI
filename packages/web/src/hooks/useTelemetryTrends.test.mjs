import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import test from 'node:test';
import { effectScope, nextTick, ref } from 'vue';
import { REQUEST_STATUS } from './request-state.mjs';
import { projectTrendSeries, useTelemetryTrends } from './useTelemetryTrends.mjs';

const goldensDir = resolve(import.meta.dirname, '../../../../test/contracts/http-goldens');
const clusterGolden = JSON.parse(readFileSync(resolve(goldensDir, 'telemetry-trends-cluster.json'), 'utf8'));
const circuitOpenGolden = JSON.parse(readFileSync(resolve(goldensDir, 'telemetry-trends-circuit-open.json'), 'utf8'));

const OVERVIEW_METRICS = [
  { key: 'compute-allocation', metric: 'compute_allocation_percent', sectionIndex: 'compute' },
  { key: 'compute-usage', metric: 'compute_utilization_percent', sectionIndex: 'compute' },
  { key: 'memory-allocation', metric: 'memory_allocation_percent', sectionIndex: 'memory' },
  { key: 'memory-usage', metric: 'memory_utilization_percent', sectionIndex: 'memory' },
];

test('projectTrendSeries maps HTTP golden known series and preserves gaps without coercing to zero', () => {
  const projected = projectTrendSeries(clusterGolden, OVERVIEW_METRICS);
  assert.equal(projected.length, 4);
  for (const series of projected) {
    assert.equal(series.status, REQUEST_STATUS.READY);
    assert.deepEqual(
      series.data.map((point) => point.value),
      [null, 42.5, 50],
    );
    assert.equal(series.data[0].timestamp, Date.parse('2023-11-14T22:11:00Z'));
  }
});

test('projectTrendSeries maps circuit_open golden, no_data, and conflict states accurately', () => {
  const openProjected = projectTrendSeries(circuitOpenGolden, OVERVIEW_METRICS);
  for (const series of openProjected) {
    assert.equal(series.status, REQUEST_STATUS.ERROR);
    assert.deepEqual(series.data, []);
  }

  const mixed = projectTrendSeries({
    series: [
      { metric: 'compute_allocation_percent', state: { state: 'unknown', reason: 'no_data' }, points: [{ at: '2026-10-06T12:00:00Z' }] },
      { metric: 'compute_utilization_percent', state: { state: 'conflict', reason: 'ambiguous_series' }, points: [] },
      { metric: 'memory_allocation_percent', state: { state: 'known' }, points: [{ at: '2026-10-06T12:00:00Z' }] },
    ],
  }, OVERVIEW_METRICS);

  assert.equal(mixed[0].status, REQUEST_STATUS.MISSING);
  assert.equal(mixed[1].status, REQUEST_STATUS.INVALID);
  assert.equal(mixed[2].status, REQUEST_STATUS.MISSING);
  assert.equal(mixed[3].status, REQUEST_STATUS.ERROR);
});

test('useTelemetryTrends aborts stale requests and preserves resolved data on refresh failure', async () => {
  let call = 0;
  let abortedFirst = false;
  let resolveFirst;
  const times = ref([new Date('2026-10-06T11:00:00Z'), new Date('2026-10-06T12:00:00Z')]);
  const client = {
    getTelemetryTrends(query, { signal }) {
      call += 1;
      assert.equal(query.scope, 'cluster');
      assert.equal(query.step, undefined);
      if (call === 1) {
        return new Promise((_resolve, reject) => {
          resolveFirst = reject;
          signal.addEventListener('abort', () => {
            abortedFirst = true;
            reject(Object.assign(new Error('Aborted'), { name: 'AbortError' }));
          });
        });
      }
      if (call === 2) {
        return Promise.resolve(clusterGolden);
      }
      return Promise.reject(new Error('Upstream failed'));
    },
  };

  const scope = effectScope();
  const state = scope.run(() => useTelemetryTrends({
    scope: 'cluster',
    metrics: OVERVIEW_METRICS,
    times,
    client,
  }));

  assert.equal(call, 1);
  assert.equal(abortedFirst, false);

  times.value = [new Date('2026-10-06T11:05:00Z'), new Date('2026-10-06T12:05:00Z')];
  await Promise.resolve();
  assert.equal(abortedFirst, true);
  assert.equal(call, 2);

  await new Promise((r) => setTimeout(r, 10));
  for (const item of state.data.value) {
    assert.equal(item.status, REQUEST_STATUS.READY);
    assert.equal(item.refreshing, false);
    assert.equal(item.refreshError, null);
  }

  // Refresh failure preserves the resolved points and reports refreshError.
  await state.refresh();
  for (const item of state.data.value) {
    assert.equal(item.status, REQUEST_STATUS.READY);
    assert.equal(item.data.length, 3);
    assert.equal(item.refreshing, false);
    assert.ok(item.refreshError instanceof Error);
  }

  resolveFirst?.();
  scope.stop();
});

test('useTelemetryTrends preserves failed chart section on partial refresh without blocking healthy section', async () => {
  let call = 0;
  const times = ref([new Date('2026-10-06T11:00:00Z'), new Date('2026-10-06T12:00:00Z')]);
  const client = {
    getTelemetryTrends() {
      call += 1;
      if (call === 1) return Promise.resolve(clusterGolden);
      return Promise.resolve({
        ...clusterGolden,
        series: clusterGolden.series.map((item) => (
          item.metric.startsWith('memory_')
            ? { metric: item.metric, state: { state: 'unknown', reason: 'query_failed' }, points: [] }
            : { ...item, points: [{ at: '2026-10-06T12:00:00Z', value: 88 }] }
        )),
      });
    },
  };

  const scope = effectScope();
  const state = scope.run(() => useTelemetryTrends({
    scope: 'cluster',
    metrics: OVERVIEW_METRICS,
    times,
    client,
  }));

  await new Promise((r) => setTimeout(r, 10));
  await state.refresh();

  const compute = state.data.value.filter((item) => item.sectionIndex === 'compute');
  const memory = state.data.value.filter((item) => item.sectionIndex === 'memory');
  for (const item of compute) {
    assert.equal(item.status, REQUEST_STATUS.READY);
    assert.equal(item.refreshError, null);
    assert.deepEqual(item.data.map((point) => point.value), [88]);
  }
  for (const item of memory) {
    assert.equal(item.status, REQUEST_STATUS.READY);
    assert.ok(item.refreshError instanceof Error);
    assert.deepEqual(item.data.map((point) => point.value), [null, 42.5, 50]);
  }

  scope.stop();
});

test('useTelemetryTrends shows fresh points after a range change with a partial response', async (t) => {
  const times = ref([new Date('2026-10-06T11:00:00Z'), new Date('2026-10-06T12:00:00Z')]);
  const client = {
    async getTelemetryTrends({ start }) {
      if (start === '2026-10-06T11:00:00Z') return clusterGolden;
      return {
        series: [
          { metric: 'compute_allocation_percent', state: { state: 'known' }, points: [{ at: start, value: 70 }] },
          { metric: 'compute_utilization_percent', state: { state: 'unknown', reason: 'query_failed' }, points: [] },
        ],
      };
    },
  };
  const scope = effectScope();
  t.after(() => scope.stop());
  const state = scope.run(() => useTelemetryTrends({
    scope: 'cluster',
    metrics: OVERVIEW_METRICS.slice(0, 2),
    times,
    client,
  }));
  await nextTick();
  assert.ok(state.data.value.every((item) => item.status === REQUEST_STATUS.READY));

  const newStart = new Date('2026-10-06T08:00:00Z');
  times.value = [newStart, new Date('2026-10-06T09:00:00Z')];
  await nextTick();

  const [allocation, usage] = state.data.value;
  assert.equal(allocation.status, REQUEST_STATUS.READY);
  assert.deepEqual(allocation.data, [{ timestamp: newStart.getTime(), value: 70 }]);
  assert.equal(usage.status, REQUEST_STATUS.ERROR);
  assert.deepEqual(usage.data, []);
  assert.ok(state.data.value.every((item) => !item.refreshing && item.refreshError === null));
});
