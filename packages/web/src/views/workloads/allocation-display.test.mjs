import assert from 'node:assert/strict';
import test from 'node:test';

import en from '../../locales/en.js';
import zh from '../../locales/zh.js';
import {
  CORES_UNKNOWN_REASONS,
  SHAPE_UNKNOWN_REASONS,
  buildContainerCardTypeMap,
  getAllocationShapeCopy,
  getCoresOnlyReasonKey,
  getCoresUnknownReasonKey,
  getShapeUnknownReasonKey,
  isUnreservedSoftSplit,
  resolveAllocatedMemoryMiB,
  resolveContainerDeviceModels,
  resolveContainerMemoryDisplay,
  resolveContainerSplitDeviceIds,
} from './allocation-display.mjs';

const lookup = (messages, key) => key.split('.').reduce((value, part) => value?.[part], messages);

test('allocation shapes name the applied template', () => {
  assert.deepEqual(getAllocationShapeCopy({ allocationShape: 'template', template: 'vir05_1c_16g' }), {
    key: 'task.allocation.shape.templateNamed',
    params: { template: 'vir05_1c_16g' },
  });
  assert.equal(getAllocationShapeCopy({ allocationShape: 'template' }).key, 'task.allocation.shape.template');
  assert.equal(getAllocationShapeCopy({ allocationShape: 'whole' }).key, 'task.allocation.shape.whole');
  assert.equal(getAllocationShapeCopy({ allocationShape: 'soft' }).key, 'task.allocation.shape.soft');
  assert.equal(getAllocationShapeCopy({ allocationShape: 'enpu' }).key, 'task.allocation.shape.enpu');
  assert.equal(getAllocationShapeCopy({ allocationShape: 'unknown' }).key, 'task.allocation.shape.unknown');
  assert.deepEqual(getAllocationShapeCopy({ allocationShape: 'mig', template: '3g.40gb' }), {
    key: 'task.allocation.shape.migNamed',
    params: { template: '3g.40gb' },
  });
  assert.equal(getAllocationShapeCopy({ allocationShape: 'mig' }).key, 'task.allocation.shape.mig');
  for (const row of [{}, { allocationShape: '' }, { allocationShape: 'vgpu' }, undefined]) {
    assert.equal(getAllocationShapeCopy(row), undefined);
  }
});

test('unknown compute shares explain why only when the server gives a reason', () => {
  assert.equal(
    getCoresUnknownReasonKey({ allocatedCoresKnown: false, allocatedCoresReason: 'mode_ambiguous' }),
    'task.allocation.reason.mode_ambiguous',
  );
  assert.equal(getCoresUnknownReasonKey({ allocatedCoresKnown: false }), '');
  assert.equal(getCoresUnknownReasonKey({ allocatedCoresKnown: false, allocatedCoresReason: 'future_reason' }), '');
  assert.equal(getCoresUnknownReasonKey({ allocatedCoresKnown: true, allocatedCoresReason: 'mode_ambiguous' }), '');
  assert.equal(getCoresUnknownReasonKey({ allocatedCoresReason: 'mode_ambiguous' }), '');
});

test('an unknown shape says why', () => {
  assert.equal(
    getShapeUnknownReasonKey({ allocationShape: 'unknown', allocationShapeReason: 'mig_reservation_invalid' }),
    'task.allocation.shapeReason.mig_reservation_invalid',
  );
  assert.equal(
    getShapeUnknownReasonKey({ allocationShape: 'unknown', allocatedCoresKnown: false, allocatedCoresReason: 'mode_ambiguous' }),
    'task.allocation.reason.mode_ambiguous',
  );
  assert.equal(getShapeUnknownReasonKey({ allocationShape: 'unknown' }), '');
  assert.equal(getShapeUnknownReasonKey({ allocationShape: 'mig', allocationShapeReason: 'mig_reservation_invalid' }), '');
  assert.equal(getShapeUnknownReasonKey({ allocationShape: 'unknown', allocationShapeReason: 'future_reason' }), '');
});

test('one reason is shown once', () => {
  const ambiguous = { allocationShape: 'unknown', allocatedCoresKnown: false, allocatedCoresReason: 'mode_ambiguous' };
  assert.equal(getCoresOnlyReasonKey(ambiguous), '');
  const template = { allocationShape: 'template', allocatedCoresKnown: false, allocatedCoresReason: 'template_not_configured' };
  assert.equal(getCoresOnlyReasonKey(template), 'task.allocation.reason.template_not_configured');
});

test('only a HAMi-core allocation without a share reads as unreserved', () => {
  assert.equal(isUnreservedSoftSplit({ allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: true }), true);
  assert.equal(isUnreservedSoftSplit({ allocationShape: 'soft', allocatedCores: 25, allocatedCoresKnown: true }), false);
  assert.equal(isUnreservedSoftSplit({ allocationShape: 'template', allocatedCores: 0, allocatedCoresKnown: true }), false);
  assert.equal(isUnreservedSoftSplit({ allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: false }), false);
  assert.equal(isUnreservedSoftSplit({}), false);
});

test('every shape and reason has copy in both languages', () => {
  const keys = [
    ...['whole', 'template', 'templateNamed', 'soft', 'enpu', 'mig', 'migNamed', 'unknown'].map((shape) => `task.allocation.shape.${shape}`),
    ...CORES_UNKNOWN_REASONS.map((reason) => `task.allocation.reason.${reason}`),
    ...SHAPE_UNKNOWN_REASONS.map((reason) => `task.allocation.shapeReason.${reason}`),
    'task.allocation.label',
    'task.allocation.reasonLabel',
    'task.singleCardMemory',
    'task.totalCardMemory',
  ];
  for (const key of keys) {
    assert.equal(typeof lookup(zh, key), 'string', `zh ${key}`);
    assert.equal(typeof lookup(en, key), 'string', `en ${key}`);
  }
  for (const key of ['task.allocation.shape.templateNamed', 'task.allocation.shape.migNamed']) {
    assert.match(lookup(zh, key), /\{template\}/);
    assert.match(lookup(en, key), /\{template\}/);
  }
});

test('container memory display preserves per-card values when uniform and shows total when heterogeneous', () => {
  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 14336,
    devices: [
      { id: 'hcu-0', allocatedMem: 4096 },
      { id: 'gpu-0', allocatedMem: 10240 },
    ],
  }), { value: '14 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 16384,
    devices: [
      { id: 'gpu-0', allocatedMem: 8192 },
      { id: 'gpu-1', allocatedMem: 8192 },
    ],
  }), { value: '8 GiB', labelKey: 'task.singleCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 1,
    allocatedMem: 4096,
    devices: [{ id: 'hcu-0', allocatedMem: 4096 }],
  }), { value: '4 GiB', labelKey: 'task.singleCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 30720,
    devices: [
      { id: 'gpu-0', allocatedMem: 10240 },
      { id: 'gpu-0', allocatedMem: 20480 },
    ],
  }), { value: '30 GiB', labelKey: 'task.totalCardMemory' });

  // Repeated MIG slices on the same physical card must not report per-slice size as single-card memory.
  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 3,
    allocatedMem: 30720,
    devices: [
      { id: 'gpu-a', allocatedMem: 10240 },
      { id: 'gpu-a', allocatedMem: 10240 },
      { id: 'gpu-b', allocatedMem: 10240 },
    ],
  }), { value: '30 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 20480,
    devices: [
      { id: 'gpu-a', allocatedMem: 10240 },
      { id: 'gpu-a', allocatedMem: 10240 },
    ],
  }), { value: '20 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 16384,
    devices: [
      { allocatedMem: 8192 },
      { allocatedMem: 8192 },
    ],
  }), { value: '16 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 14336,
    devices: [{ id: 'hcu-0', allocatedMem: 4096 }],
  }), { value: '14 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 16384,
    deviceIds: ['gpu-0', 'gpu-1'],
  }), { value: '8 GiB', labelKey: 'task.singleCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 30720,
    deviceIds: ['GPU-one', 'GPU-one'],
  }), { value: '30 GiB', labelKey: 'task.totalCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay({
    allocatedDevices: 2,
    allocatedMem: 16384,
  }), { value: '8 GiB', labelKey: 'task.singleCardMemory' });

  assert.deepEqual(resolveContainerMemoryDisplay(null), {
    value: '--',
    labelKey: 'task.singleCardMemory',
  });

  // Whole-card allocations with unmeasured/placeholder memory show "--", not "0 GiB".
  assert.deepEqual(resolveContainerMemoryDisplay({
    allocationShape: 'whole',
    allocatedDevices: 1,
    allocatedMem: 0,
    devices: [{ id: 'mx-node-metax-0', allocationShape: 'whole', allocatedMem: 0 }],
  }), {
    value: '--',
    labelKey: 'task.singleCardMemory',
  });
});

test('resolveAllocatedMemoryMiB treats zero whole-card memory as unknown while preserving soft-split zero and mixed sums', () => {
  assert.equal(resolveAllocatedMemoryMiB({ allocationShape: 'whole', allocatedMem: 0 }), null);
  assert.equal(resolveAllocatedMemoryMiB({ allocationShape: 'whole', allocatedMem: undefined }), null);
  assert.equal(resolveAllocatedMemoryMiB({ allocationShape: 'whole', allocatedMem: 40960 }), 40960);
  assert.equal(resolveAllocatedMemoryMiB({ allocationShape: 'soft', allocatedMem: 0 }), 0);
  assert.equal(resolveAllocatedMemoryMiB({
    allocationShape: '',
    allocatedMem: 0,
    devices: [{ id: 'mx-node-metax-0', allocationShape: 'whole', allocatedMem: 0 }],
  }), null);
  assert.equal(resolveAllocatedMemoryMiB({
    allocationShape: 'soft',
    allocatedMem: 4096,
    devices: [
      { id: 'mx-node-metax-0', allocationShape: 'whole', allocatedMem: 0 },
      { id: 'gpu-0', allocationShape: 'soft', allocatedMem: 4096 },
    ],
  }), 4096);
});

test('container device models prefer per-device types before inventory arrives and enrich node-scoped matches', () => {
  const detail = {
    type: 'NVIDIA',
    nodeUid: 'node-mig',
    nodeName: 'nvidia-a100-mig-bad-000',
    deviceIds: ['hcu-0', 'gpu-0'],
    devices: [
      { id: 'hcu-0', type: 'HCU-K100_AI', allocatedMem: 4096, allocationShape: '' },
      { id: 'gpu-0', type: 'NVIDIA', allocatedMem: 10240, allocationShape: 'mig' },
    ],
  };

  assert.deepEqual(resolveContainerDeviceModels(detail, {}), {
    byId: { 'hcu-0': 'HCU-K100_AI', 'gpu-0': 'NVIDIA' },
    grouped: [
      { model: 'HCU-K100_AI', count: 1 },
      { model: 'NVIDIA', count: 1 },
    ],
  });

  const scopedMap = buildContainerCardTypeMap([
    { uuid: 'hcu-0', nodeUid: 'other-node', nodeName: 'hygon-0', type: 'OTHER-MODEL' },
    { uuid: 'hcu-0', type: 'UNSCOPED-MODEL' },
    { uuid: 'gpu-0', nodeUid: 'node-mig', nodeName: 'nvidia-a100-mig-bad-000', type: 'NVIDIA-A100-SXM4-80GB' },
  ], { nodeUid: detail.nodeUid, nodeName: detail.nodeName });

  assert.deepEqual(scopedMap, { 'gpu-0': 'NVIDIA-A100-SXM4-80GB' });
  assert.deepEqual(resolveContainerDeviceModels(detail, scopedMap), {
    byId: { 'hcu-0': 'HCU-K100_AI', 'gpu-0': 'NVIDIA-A100-SXM4-80GB' },
    grouped: [
      { model: 'HCU-K100_AI', count: 1 },
      { model: 'NVIDIA-A100-SXM4-80GB', count: 1 },
    ],
  });

  // Node-less inventory rows only apply when the container itself has no node identity.
  assert.deepEqual(
    buildContainerCardTypeMap([{ uuid: 'hcu-0', type: 'UNSCOPED-MODEL' }], {}),
    { 'hcu-0': 'UNSCOPED-MODEL' },
  );
});

test('container split device IDs keep cards with empty allocationShape and deduplicate shared cards', () => {
  assert.deepEqual(resolveContainerSplitDeviceIds({
    deviceIds: ['hcu-0', 'gpu-0', 'gpu-0'],
    devices: [
      { id: 'hcu-0', allocationShape: '' },
      { id: 'gpu-0', allocationShape: 'mig' },
      { id: 'gpu-0', allocationShape: 'mig' },
    ],
  }), ['hcu-0', 'gpu-0']);

  assert.deepEqual(resolveContainerSplitDeviceIds({
    deviceIds: ['gpu-0'],
    devices: [],
  }), []);
});
