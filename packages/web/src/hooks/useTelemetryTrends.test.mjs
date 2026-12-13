import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import test from 'node:test';
import { effectScope, ref } from 'vue';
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
  assert.equal(state.stepSeconds.value, Number(clusterGolden.stepSeconds));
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
  assert.equal(state.stepSeconds.value, Number(clusterGolden.stepSeconds));

  scope.stop();
});

test('useTelemetryTrends never mixes windows when only one chart can advance', async () => {
  let call = 0;
  const times = ref([new Date('2026-10-06T11:00:00Z'), new Date('2026-10-06T12:00:00Z')]);
  const client = {
    getTelemetryTrends() {
      call += 1;
      if (call === 1) {
        return Promise.resolve({ ...clusterGolden, stepSeconds: 60 });
      }
      if (call === 2) {
        return Promise.resolve({
          ...clusterGolden,
          stepSeconds: 21600,
          series: clusterGolden.series.map((item) => (
            item.metric.startsWith('memory_')
              ? { metric: item.metric, state: { state: 'unknown', reason: 'query_failed' }, points: [] }
              : { ...item, points: [{ at: '2026-10-06T12:00:00Z', value: 75 }] }
          )),
        });
      }
      return Promise.resolve({
        ...clusterGolden,
        stepSeconds: 21600,
        series: clusterGolden.series.map((item) => ({
          ...item,
          points: [{ at: '2026-10-06T12:00:00Z', value: 70 }],
        })),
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
  assert.equal(state.stepSeconds.value, 60);

  // Switch from 1h (60s) to 30d (21600s); only the new 30d window is drawn so memory shows error rather than stale 1h data.
  times.value = [new Date('2026-09-06T12:00:00Z'), new Date('2026-10-06T12:00:00Z')];
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(state.stepSeconds.value, 21600);
  assert.equal(state.data.value[0].data[0].value, 75);
  assert.equal(state.data.value[2].refreshError, null);
  assert.equal(state.data.value[2].status, REQUEST_STATUS.ERROR);
  assert.deepEqual(state.data.value[2].data, []);

  // Once all drawable sections succeed at 30d, shared stepSeconds stays at 21600 and memory recovers.
  await state.refresh();
  assert.equal(state.stepSeconds.value, 21600);
  for (const item of state.data.value) {
    assert.equal(item.refreshError, null);
    assert.equal(item.data[0].value, 70);
  }

  scope.stop();
});

test('useTelemetryTrends advances partial cross-window results and updates across repeated same-window partial refreshes', async () => {
  let call = 0;
  const times = ref([new Date('2026-10-06T10:00:00Z'), new Date('2026-10-06T11:00:00Z')]);
  const makeSeries = (allocVal, utilVal) => ([
    allocVal == null
      ? { metric: 'compute_allocation_percent', state: { state: 'unknown', reason: 'query_failed' }, points: [] }
      : { metric: 'compute_allocation_percent', state: { state: 'known' }, points: [{ at: '2026-10-06T09:00:00Z', value: allocVal }] },
    utilVal == null
      ? { metric: 'compute_utilization_percent', state: { state: 'unknown', reason: 'query_failed' }, points: [] }
      : { metric: 'compute_utilization_percent', state: { state: 'known' }, points: [{ at: '2026-10-06T09:00:00Z', value: utilVal }] },
    { metric: 'memory_allocation_percent', state: { state: 'known' }, points: [{ at: '2026-10-06T09:00:00Z', value: 72 }] },
    { metric: 'memory_utilization_percent', state: { state: 'known' }, points: [{ at: '2026-10-06T09:00:00Z', value: 73 }] },
  ]);
  const client = {
    getTelemetryTrends() {
      call += 1;
      if (call === 1) return Promise.resolve({ stepSeconds: 60, series: makeSeries(10, 11) });
      if (call === 2) return Promise.resolve({ stepSeconds: 60, series: makeSeries(70, null) });
      if (call === 3) return Promise.resolve({ stepSeconds: 60, series: makeSeries(80, null) });
      if (call === 4) return Promise.resolve({ stepSeconds: 60, series: makeSeries(null, 91) });
      if (call === 5) return Promise.resolve({ stepSeconds: 60, series: makeSeries(null, null) });
      return Promise.resolve({ stepSeconds: 60, series: makeSeries(95, 92) });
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
  assert.equal(state.data.value[0].data[0].value, 10);
  assert.equal(state.data.value[1].data[0].value, 11);

  // 1. Switch to 08:00-09:00 where compute allocation succeeds (70) and utilization fails: must advance to 70 + ERROR.
  times.value = [new Date('2026-10-06T08:00:00Z'), new Date('2026-10-06T09:00:00Z')];
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(state.data.value[0].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[0].data[0].value, 70);
  assert.equal(state.data.value[1].status, REQUEST_STATUS.ERROR);
  assert.equal(state.data.value[0].refreshError, null);

  // 2. Repeated same-window partial refresh (80, ERROR) must advance to 80 instead of freezing on 70.
  await state.refresh();
  assert.equal(state.data.value[0].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[0].data[0].value, 80);
  assert.equal(state.data.value[1].status, REQUEST_STATUS.ERROR);

  // 3. Consecutive flipped partial refresh (ERROR, 91) must show 91 on utilization instead of freezing.
  await state.refresh();
  assert.equal(state.data.value[0].status, REQUEST_STATUS.ERROR);
  assert.equal(state.data.value[1].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[1].data[0].value, 91);

  // 4. Whole-group failure on same window retains the last drawable same-window state with refreshError.
  await state.refresh();
  assert.equal(state.data.value[1].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[1].data[0].value, 91);
  assert.ok(state.data.value[1].refreshError instanceof Error);

  // 5. Full recovery clears refreshError and renders both fresh series.
  await state.refresh();
  assert.equal(state.data.value[0].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[0].data[0].value, 95);
  assert.equal(state.data.value[1].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[1].data[0].value, 92);
  assert.equal(state.data.value[0].refreshError, null);
  assert.equal(state.data.value[1].refreshError, null);

  scope.stop();
});

test('useTelemetryTrends retains same-window curve when the only active series fails beside MISSING siblings and clears on all-MISSING', async () => {
  const times = ref([new Date('2026-10-06T09:00:00Z'), new Date('2026-10-06T10:00:00Z')]);
  const migMetrics = [
    { key: 'quota', metric: 'compute_utilization_percent', sectionIndex: 0, defaultValue: [] },
    { key: 'board', metric: 'container_board_compute_utilization_percent', sectionIndex: 0, defaultValue: [] },
    { key: 'mig', metric: 'container_mig_compute_utilization_percent', sectionIndex: 0, defaultValue: [] },
    { key: 'alloc', metric: 'compute_allocation_percent', sectionIndex: 0, defaultValue: [] },
    { key: 'mem', metric: 'memory_utilization_percent', sectionIndex: 1, defaultValue: [] },
  ];
  const noData = (metric) => ({ metric, state: { state: 'unknown', reason: 'no_data' }, points: [] });
  const queryErr = (metric) => ({ metric, state: { state: 'unknown', reason: 'query_failed' }, points: [] });
  const known = (metric, value) => ({
    metric,
    state: { state: 'known' },
    points: [{ at: '2026-10-06T09:30:00Z', value }],
  });

  let call = 0;
  const client = {
    getTelemetryTrends() {
      call += 1;
      if (call === 1) {
        return Promise.resolve({
          stepSeconds: 60,
          series: [
            noData('compute_utilization_percent'),
            noData('container_board_compute_utilization_percent'),
            known('container_mig_compute_utilization_percent', 42),
            noData('compute_allocation_percent'),
            known('memory_utilization_percent', 20),
          ],
        });
      }
      if (call === 2) {
        // Active MIG series fails while sibling compute metrics remain no_data (MISSING); memory advances to 30.
        return Promise.resolve({
          stepSeconds: 60,
          series: [
            noData('compute_utilization_percent'),
            noData('container_board_compute_utilization_percent'),
            queryErr('container_mig_compute_utilization_percent'),
            noData('compute_allocation_percent'),
            known('memory_utilization_percent', 30),
          ],
        });
      }
      if (call === 3) {
        return Promise.resolve({
          stepSeconds: 60,
          series: [
            noData('compute_utilization_percent'),
            noData('container_board_compute_utilization_percent'),
            known('container_mig_compute_utilization_percent', 44),
            noData('compute_allocation_percent'),
            known('memory_utilization_percent', 35),
          ],
        });
      }
      // Genuine all-MISSING (no_data across the whole compute group) clears cleanly without refreshError.
      return Promise.resolve({
        stepSeconds: 60,
        series: [
          noData('compute_utilization_percent'),
          noData('container_board_compute_utilization_percent'),
          noData('container_mig_compute_utilization_percent'),
          noData('compute_allocation_percent'),
          known('memory_utilization_percent', 40),
        ],
      });
    },
  };

  const scope = effectScope();
  const state = scope.run(() => useTelemetryTrends({
    scope: 'container',
    params: { namespace: 'work', pod: 'mig-0', container: 'app', podUid: 'pod-1' },
    metrics: migMetrics,
    times,
    client,
  }));

  await new Promise((r) => setTimeout(r, 10));
  assert.equal(state.data.value[2].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[2].data[0].value, 42);
  assert.equal(state.data.value[4].data[0].value, 20);

  // Refresh 2: MIG series fails alongside 3 MISSING siblings -> preserves 42% curve with refreshError while memory advances to 30%.
  await state.refresh();
  assert.equal(state.data.value[2].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[2].data[0].value, 42);
  assert.ok(state.data.value[2].refreshError instanceof Error);
  assert.equal(state.data.value[4].data[0].value, 30);
  assert.equal(state.data.value[4].refreshError, null);

  // Refresh 3: recovery updates MIG curve to 44% and clears refreshError.
  await state.refresh();
  assert.equal(state.data.value[2].status, REQUEST_STATUS.READY);
  assert.equal(state.data.value[2].data[0].value, 44);
  assert.equal(state.data.value[2].refreshError, null);

  // Refresh 4: genuine all-MISSING clears the group without refreshError.
  await state.refresh();
  assert.equal(state.data.value[2].status, REQUEST_STATUS.MISSING);
  assert.equal(state.data.value[2].data.length, 0);
  assert.equal(state.data.value[2].refreshError, null);

  scope.stop();
});

test('projectTrendSeries preserves ratioUnit and finite point numerator/denominator pairs', () => {
  const projected = projectTrendSeries({
    series: [
      {
        metric: 'compute_allocation_percent',
        unit: 'percent',
        ratioUnit: 'shares',
        state: { state: 'known' },
        points: [
          { at: '2026-10-06T12:00:00Z', value: 73.75, numerator: 5.9, denominator: 8 },
          { at: '2026-10-06T12:01:00Z' },
        ],
      },
      {
        metric: 'compute_utilization_percent',
        unit: 'percent',
        ratioUnit: 'devices',
        state: { state: 'known' },
        points: [
          { at: '2026-10-06T12:00:00Z', value: 33.4, denominator: 8 },
        ],
      },
    ],
  }, OVERVIEW_METRICS.slice(0, 2));

  assert.equal(projected[0].ratioUnit, 'shares');
  assert.equal(projected[0].data[0].numerator, 5.9);
  assert.equal(projected[0].data[0].denominator, 8);
  assert.equal(projected[0].data[1].numerator, undefined);
  assert.equal(projected[1].ratioUnit, 'devices');
  assert.equal(projected[1].data[0].numerator, undefined);
  assert.equal(projected[1].data[0].denominator, 8);
});
