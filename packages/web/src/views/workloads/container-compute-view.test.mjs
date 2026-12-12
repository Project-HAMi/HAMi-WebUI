import assert from 'node:assert/strict';
import test from 'node:test';
import { REQUEST_STATUS } from '../../hooks/request-state.mjs';
import {
  buildContainerComputeView,
  buildContainerMemoryView,
  resolveCurrentPerCardQuotaPercent,
} from './container-compute-view.mjs';

const translations = {
  'common.notLimited': 'Unlimited',
  'task.compute.cardTitle': 'GPU Compute',
  'task.compute.quotaUtilization': 'Quota Utilization',
  'task.compute.boardActivity': 'Card Compute Activity',
  'task.compute.avgBoardActivity': 'Avg Card Compute Activity',
  'task.compute.computeUsage': 'Utilization',
  'task.compute.avgComputeUsage': 'Avg utilization',
  'task.compute.migInstanceActivity': 'MIG instance utilization',
  'task.compute.neutralLabel': 'Utilization',
  'task.compute.computeQuota': 'Quota',
  'task.memoryTrend.cardTitle': 'GPU Memory',
  'task.memoryTrend.utilization': 'Utilization',
  'task.memoryTrend.usedOverQuota': 'Used / Quota',
};

const t = (key) => translations[key] || key;

const readySeries = (points) => ({
  status: REQUEST_STATUS.READY,
  data: points,
  refreshing: false,
  refreshError: null,
});

test('NVIDIA finite quota shows uncapped quota curve with 100% line and same-timestamp activity without current-quota denominator', () => {
  const t0 = 1760000000000;
  const t1 = t0 + 30000;
  const detail = {
    vendor: 'NVIDIA',
    allocationShape: 'soft',
    allocatedCores: 20,
    allocatedCoresKnown: true,
    allocatedDevices: 1,
    deviceIds: ['GPU-1'],
  };

  for (const [tailQuota, wantPrimary] of [[175, '175.0%'], [100, '100.0%'], [null, '--']]) {
    const view = buildContainerComputeView({
      detail,
      seriesByMetric: {
        compute_quota_utilization_percent: readySeries([[t0, 175], [t1, tailQuota]]),
        compute_board_activity_percent: readySeries([[t0, 35], [t1, 35]]),
      },
      t,
    });

    assert.equal(view.mode, 'quota');
    assert.equal(view.title, 'GPU Compute');
    assert.deepEqual(view.referenceLine, { value: 100, label: '100%' });
    assert.deepEqual(view.readouts, [
      { key: 'quota', emphasis: 'primary', label: 'Quota Utilization', value: wantPrimary },
      { key: 'board-activity', emphasis: 'secondary', label: 'Card Compute Activity', value: '35.0%' },
    ]);
    assert.deepEqual(view.tooltipExtraRows(t1).map((r) => [r.color, r.name, r.value]), [
      ['#94a3b8', 'Card Compute Activity', '35.0%'],
    ]);
  }
});

test('multi-card NVIDIA container displays avg board activity and omits activity on missing timestamps without fabricating zero', () => {
  const t0 = 1760000000000;
  const t1 = t0 + 30000;
  const detail = {
    vendor: 'NVIDIA',
    allocationShape: 'soft',
    allocatedCores: 80,
    allocatedCoresKnown: true,
    allocatedDevices: 2,
    deviceIds: ['GPU-1', 'GPU-2'],
    devices: [
      { id: 'GPU-1', type: 'NVIDIA', allocationShape: 'soft', allocatedCores: 40, allocatedCoresKnown: true },
      { id: 'GPU-2', type: 'NVIDIA', allocationShape: 'soft', allocatedCores: 40, allocatedCoresKnown: true },
    ],
  };

  const view = buildContainerComputeView({
    detail,
    seriesByMetric: {
      compute_quota_utilization_percent: readySeries([[t0, 39], [t1, 100]]),
      compute_board_activity_percent: readySeries([[t0, 15.6], [t1, null]]),
    },
    t,
  });

  assert.deepEqual(view.readouts, [
    { key: 'quota', emphasis: 'primary', label: 'Quota Utilization', value: '100.0%' },
    { key: 'board-activity', emphasis: 'secondary', label: 'Avg Card Compute Activity', value: '--' },
  ]);
  assert.deepEqual(view.tooltipExtraRows(t0).map((r) => [r.color, r.name, r.value]), [
    ['#94a3b8', 'Avg Card Compute Activity', '15.6%'],
  ]);
  assert.deepEqual(view.tooltipExtraRows(t1), []);

  // Even if current quota is unknown, same-timestamp historical activity stays valid.
  const unknownQuota = buildContainerComputeView({
    detail: {
      vendor: 'NVIDIA',
      allocationShape: 'soft',
      allocatedCores: 0,
      allocatedCoresKnown: false,
      allocatedDevices: 1,
      deviceIds: ['GPU-1'],
    },
    seriesByMetric: {
      compute_quota_utilization_percent: readySeries([[t0, 40]]),
      compute_board_activity_percent: readySeries([[t0, 8]]),
    },
    t,
  });
  assert.equal(unknownQuota.readouts[1].value, '8.0%');
  assert.deepEqual(unknownQuota.tooltipExtraRows(t0).map((r) => [r.name, r.value]), [
    ['Card Compute Activity', '8.0%'],
  ]);
});

test('resolveCurrentPerCardQuotaPercent computes reliable positive per-card quota for overview display only', () => {
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 20, allocatedCoresKnown: true, deviceIds: ['GPU-1'],
  }), '20%');
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 75, allocatedCoresKnown: true, deviceIds: ['GPU-1', 'GPU-2'],
  }), '37.5%');
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: true, deviceIds: ['GPU-1'],
  }), '');
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 20, allocatedCoresKnown: false, deviceIds: ['GPU-1'],
  }), '');
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'mig', allocatedCores: 29, allocatedCoresKnown: true, deviceIds: ['GPU-1'],
  }), '');
  assert.equal(resolveCurrentPerCardQuotaPercent({
    vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 20, allocatedCoresKnown: true, allocatedDevices: 0,
  }), '');
});

test('confirmed unlimited NVIDIA container switches cleanly to compute usage without 100% quota line', () => {
  const ts = 1760000000000;
  const view = buildContainerComputeView({
    detail: {
      vendor: 'NVIDIA',
      allocationShape: 'soft',
      allocatedCores: 0,
      allocatedCoresKnown: true,
      allocatedDevices: 1,
      deviceIds: ['GPU-1'],
    },
    seriesByMetric: {
      compute_board_activity_percent: readySeries([[ts, 35]]),
    },
    t,
  });

  assert.equal(view.mode, 'board');
  assert.equal(view.referenceLine, null);
  assert.deepEqual(view.readouts, [
    { key: 'board', emphasis: 'primary', label: 'Utilization', value: '35.0%' },
    { key: 'quota-state', emphasis: 'secondary', label: 'Quota', value: 'Unlimited' },
  ]);

  const multiUnlimited = buildContainerComputeView({
    detail: {
      vendor: 'NVIDIA',
      allocationShape: 'soft',
      allocatedCores: 0,
      allocatedCoresKnown: true,
      allocatedDevices: 2,
      deviceIds: ['GPU-1', 'GPU-2'],
    },
    seriesByMetric: {
      compute_board_activity_percent: readySeries([[ts, 22]]),
    },
    t,
  });
  assert.deepEqual(multiUnlimited.readouts, [
    { key: 'board', emphasis: 'primary', label: 'Avg utilization', value: '22.0%' },
    { key: 'quota-state', emphasis: 'secondary', label: 'Quota', value: 'Unlimited' },
  ]);
});

test('HCU and MetaX sGPU containers preserve provider-native activity labels even when history is empty', () => {
  const ts = 1760000000000;
  const hcu = buildContainerComputeView({
    detail: { vendor: 'HCU', allocatedCores: 20, allocatedDevices: 1, deviceIds: ['HCU-0'] },
    seriesByMetric: { compute_utilization_percent: readySeries([[ts, 80]]) },
    t,
  });
  assert.equal(hcu.mode, 'vdev');
  assert.deepEqual(hcu.readouts, [{ key: 'vdev', emphasis: 'primary', label: 'Utilization', value: '80.0%' }]);

  const sgpu = buildContainerComputeView({
    detail: { vendor: 'Metax', type: 'Metax-SGPU', allocatedCores: 20, allocatedDevices: 1, deviceIds: ['MX-0'], devices: [{ type: 'Metax-SGPU' }] },
    seriesByMetric: { compute_utilization_percent: readySeries([[ts, 0]]) },
    t,
  });
  assert.equal(sgpu.mode, 'vdev');
  assert.deepEqual(sgpu.readouts, [{ key: 'vdev', emphasis: 'primary', label: 'Utilization', value: '0.0%' }]);

  const sgpuEmpty = buildContainerComputeView({
    detail: { vendor: 'Metax', type: 'Metax-SGPU', allocatedCores: 25, allocatedDevices: 1, deviceIds: ['MX-0'], devices: [{ type: 'Metax-SGPU' }] },
    seriesByMetric: {},
    t,
  });
  assert.equal(sgpuEmpty.mode, 'vdev');
  assert.equal(sgpuEmpty.referenceLine, null);
  assert.deepEqual(sgpuEmpty.readouts, [{ key: 'vdev', emphasis: 'primary', label: 'Utilization', value: '--' }]);

  const missing = buildContainerComputeView({
    detail: { vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 20, allocatedCoresKnown: true, deviceIds: ['GPU-1'] },
    seriesByMetric: {},
    t,
  });
  assert.deepEqual(missing.readouts, [
    { key: 'quota', emphasis: 'primary', label: 'Quota Utilization', value: '--' },
    { key: 'board-activity', emphasis: 'secondary', label: 'Card Compute Activity', value: '--' },
  ]);
});

test('mixed-vendor, corrupt MIG, and non-NVIDIA non-vdev containers keep neutral labels without quota placeholders', () => {
  for (const detail of [
    { vendor: '', type: 'NVIDIA', allocationShape: '', devices: [{ type: 'HCU-K100_AI', allocationShape: '' }, { type: 'NVIDIA', allocationShape: 'mig' }] },
    { vendor: 'NVIDIA', type: 'NVIDIA', allocationShape: 'unknown', devices: [{ type: 'NVIDIA', allocationShape: 'unknown' }] },
    { vendor: 'Ascend', type: 'Ascend910B3', allocationShape: 'template', devices: [{ type: 'Ascend910B3', allocationShape: 'template' }] },
  ]) {
    const view = buildContainerComputeView({ detail, seriesByMetric: {}, t });
    assert.equal(view.mode, 'neutral');
    assert.equal(view.title, 'GPU Compute');
    assert.equal(view.referenceLine, null);
    assert.deepEqual(view.readouts, [
      { key: 'neutral', emphasis: 'primary', label: 'Utilization', value: '--' },
    ]);
  }
});

test('container memory view shows symmetric utilization and backend-authoritative used/quota readouts and tooltip rows', () => {
  const ts = 1760000000000;
  const GiB = 1024 ** 3;
  const MiB = 1024 ** 2;

  const view = buildContainerMemoryView({
    seriesByMetric: {
      memory_utilization_percent: readySeries([[ts, 50.8]]),
      memory_used_bytes: readySeries([[ts, 20.32 * GiB]]),
      memory_allocated_bytes: readySeries([[ts, 40 * GiB]]),
    },
    t,
  });
  assert.equal(view.title, 'GPU Memory');
  assert.deepEqual(view.readouts, [
    { key: 'memory-util', emphasis: 'primary', label: 'Utilization', value: '50.8%' },
    { key: 'memory-bytes', emphasis: 'secondary', label: 'Used / Quota', value: '20.3 / 40 GiB' },
  ]);
  assert.deepEqual(view.tooltipExtraRows(ts).map((r) => [r.name, r.value]), [
    ['Used / Quota', '20.3 / 40 GiB'],
  ]);

  const small = buildContainerMemoryView({
    seriesByMetric: {
      memory_utilization_percent: readySeries([[ts, 50]]),
      memory_used_bytes: readySeries([[ts, 256 * MiB]]),
      memory_allocated_bytes: readySeries([[ts, 512 * MiB]]),
    },
    t,
  });
  assert.equal(small.readouts[1].value, '256 / 512 MiB');

  const empty = buildContainerMemoryView({ seriesByMetric: {}, t });
  assert.deepEqual(empty.readouts, [
    { key: 'memory-util', emphasis: 'primary', label: 'Utilization', value: '--' },
    { key: 'memory-bytes', emphasis: 'secondary', label: 'Used / Quota', value: '--' },
  ]);
  assert.deepEqual(empty.tooltipExtraRows(ts), []);
});

test('trailing null sample displays -- for current readout while preserving historical mode and sub-0.1% values format as <0.1%', () => {
  const t0 = 1760000000000;
  const t1 = t0 + 30000;

  const trailingNullBoard = buildContainerComputeView({
    detail: { vendor: 'NVIDIA', allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: true, deviceIds: ['GPU-1'] },
    seriesByMetric: {
      compute_board_activity_percent: readySeries([[t0, 79.5472], [t1, null]]),
    },
    t,
  });
  assert.equal(trailingNullBoard.mode, 'board');
  assert.equal(trailingNullBoard.readouts[0].value, '--');

  const tinyPositive = buildContainerComputeView({
    detail: { vendor: 'HCU', allocatedDevices: 1, deviceIds: ['HCU-0'] },
    seriesByMetric: {
      compute_utilization_percent: readySeries([[t0, 0.03]]),
    },
    t,
  });
  assert.equal(tinyPositive.readouts[0].value, '<0.1%');

  const trueZero = buildContainerComputeView({
    detail: { vendor: 'HCU', allocatedDevices: 1, deviceIds: ['HCU-0'] },
    seriesByMetric: {
      compute_utilization_percent: readySeries([[t0, 0]]),
    },
    t,
  });
  assert.equal(trueZero.readouts[0].value, '0.0%');

  const trailingNullMem = buildContainerMemoryView({
    seriesByMetric: {
      memory_utilization_percent: readySeries([[t0, 50.8], [t1, null]]),
      memory_used_bytes: readySeries([[t0, 20 * 1024 ** 3], [t1, null]]),
      memory_allocated_bytes: readySeries([[t0, 40 * 1024 ** 3], [t1, null]]),
    },
    t,
  });
  assert.deepEqual(trailingNullMem.readouts, [
    { key: 'memory-util', emphasis: 'primary', label: 'Utilization', value: '--' },
    { key: 'memory-bytes', emphasis: 'secondary', label: 'Used / Quota', value: '--' },
  ]);
});

test('MIG containers render DCGM instance utilization without a 100% quota reference line', () => {
  const t0 = 1760000000000;
  const t1 = t0 + 30000;
  const view = buildContainerComputeView({
    detail: {
      vendor: 'NVIDIA',
      allocationShape: 'mig',
      allocatedDevices: 1,
      deviceIds: ['GPU-MIG-0'],
      devices: [{ allocationShape: 'mig', type: 'NVIDIA-A100' }],
    },
    seriesByMetric: {
      compute_instance_activity_percent: readySeries([[t0, 59.3], [t1, 79.54]]),
    },
    t,
  });
  assert.equal(view.mode, 'migInstance');
  assert.equal(view.legendName, 'MIG instance utilization');
  assert.equal(view.referenceLine, null);
  assert.equal(view.tooltipExtraRows, null);
  assert.deepEqual(view.readouts, [
    { key: 'mig-instance', emphasis: 'primary', label: 'MIG instance utilization', value: '79.5%' },
  ]);

  const trailingNullMig = buildContainerComputeView({
    detail: { vendor: 'NVIDIA', allocationShape: 'mig', deviceIds: ['GPU-MIG-0'] },
    seriesByMetric: {
      compute_instance_activity_percent: readySeries([[t0, 49.6], [t1, null]]),
    },
    t,
  });
  assert.equal(trailingNullMig.mode, 'migInstance');
  assert.equal(trailingNullMig.readouts[0].value, '--');
});

test('quota view handles null, 100%, and 175% endpoints with same-timestamp board activity across 1 and 8 cards', () => {
  const t0 = 1760000000000;
  const t1 = t0 + 30000;
  for (const [cardCount, activityLabel] of [[1, 'Card Compute Activity'], [8, 'Avg Card Compute Activity']]) {
    const detail = {
      vendor: 'NVIDIA',
      allocationShape: 'soft',
      allocatedCores: 20 * cardCount,
      allocatedCoresKnown: true,
      allocatedDevices: cardCount,
      deviceIds: Array.from({ length: cardCount }, (_, i) => `GPU-${i}`),
    };
    for (const [endQuota, wantPrimary] of [[null, '--'], [100, '100.0%'], [175, '175.0%']]) {
      const view = buildContainerComputeView({
        detail,
        seriesByMetric: {
          compute_quota_utilization_percent: readySeries([[t0, 175], [t1, endQuota]]),
          compute_board_activity_percent: readySeries([[t0, 35], [t1, 35]]),
        },
        t,
      });
      assert.equal(view.mode, 'quota');
      assert.deepEqual(view.readouts, [
        { key: 'quota', emphasis: 'primary', label: 'Quota Utilization', value: wantPrimary },
        { key: 'board-activity', emphasis: 'secondary', label: activityLabel, value: '35.0%' },
      ]);
      assert.deepEqual(view.tooltipExtraRows(t1).map((r) => [r.name, r.value]), [
        [activityLabel, '35.0%'],
      ]);
    }
  }
});
