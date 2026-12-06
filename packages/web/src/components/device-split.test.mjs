import assert from 'node:assert/strict';
import test from 'node:test';

import {
  buildDeviceSplit,
  collectHolders,
  coreRoundingTolerance,
  hasIncompleteOccupancy,
  holderSecondaryIdentity,
  parseDeviceSplitPage,
} from './device-split.mjs';

// An A100 as HAMi's plugin registers it: 8 slices, 1g only in 0-6, 7g spans all 8.
const a100 = {
  uuid: 'GPU-A',
  mode: 'mig',
  memoryTotal: 40960,
  migProfiles: [
    { name: '1g.5gb', placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) },
    { name: '2g.10gb', placements: [0, 2, 4].map((start) => ({ start, size: 2 })) },
    { name: '3g.20gb', placements: [{ start: 0, size: 4 }, { start: 4, size: 4 }] },
    { name: '7g.40gb', placements: [{ start: 0, size: 8 }] },
  ],
};

const container = (podUid, name, devices) => ({ podUid, name, appName: `app-${podUid}`, namespace: 'ml', devices });
const mig = (id, template, migStart, migSize, extra = {}) => ({
  id, allocationShape: 'mig', template, migStart, migSize, allocatedMem: 5120 * migSize, allocatedCores: 14 * migSize, ...extra,
});

test('MIG instances sit in their registered slices and the rest says what still fits', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [
      container('p1', 'train', [mig('GPU-A', '3g.20gb', 0, 4)]),
      container('p2', 'serve', [mig('GPU-A', '1g.5gb', 4, 1)]),
    ],
    highlight: { podUid: 'p2', container: 'serve' },
  });
  assert.equal(split.kind, 'mig');
  assert.equal(split.slots, 8);
  assert.equal(split.lanes, 1);
  assert.deepEqual(split.blocks.map(({ placement, current }) => [placement.start, placement.size, current]), [[0, 4, false], [4, 1, true]]);
  // Slices 5 and 6 still take a 1g; slice 7 takes nothing on its own.
  assert.deepEqual(split.cells.map(({ state }) => state), ['used', 'used', 'used', 'used', 'used', 'open', 'open', 'stranded']);
  assert.deepEqual(split.fits, [{ name: '1g.5gb', count: 2 }]);
});

test('a full A100 has stranded slices and nothing left to place', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [0, 1, 2, 3, 4, 5, 6].map((start) => container(`p${start}`, 'c', [mig('GPU-A', '1g.5gb', start, 1)])),
  });
  assert.equal(split.cells[7].state, 'stranded');
  assert.deepEqual(split.fits, []);
});

test('two instances of one card in one request are two parts, both current', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [container('p1', 'train', [mig('GPU-A', '1g.5gb', 0, 1), mig('GPU-A', '1g.5gb', 1, 1)])],
    highlight: { podUid: 'p1', container: 'train' },
  });
  assert.equal(split.blocks.length, 2);
  assert.ok(split.blocks.every((block) => block.current));
  assert.equal(new Set(split.holders.map((holder) => holder.key)).size, 2);
});

test('overlapping or unregistered placements are drawn where they are, not repacked, and suppress fits', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [
      container('p1', 'a', [mig('GPU-A', '3g.20gb', 0, 4)]),
      container('p2', 'b', [mig('GPU-A', '1g.5gb', 2, 1)]),
      container('p3', 'c', [mig('GPU-A', '1g.5gb', 9, 1)]),
    ],
  });
  assert.equal(split.overlapping, true);
  assert.equal(split.lanes, 2);
  assert.deepEqual(split.blocks.map(({ placement, lane }) => [placement.start, lane]), [[0, 0], [2, 1], [9, 0]]);
  assert.equal(split.beyondRegistered, true);
  assert.equal(split.slots, 10);
  assert.equal(split.fits, undefined);
  assert.ok(split.cells.filter((cell) => cell.state !== 'used').every((cell) => cell.state === 'unknown'));

  const overlapOnly = buildDeviceSplit({
    device: a100,
    containers: [
      container('p1', 'a', [mig('GPU-A', '3g.20gb', 0, 4)]),
      container('p2', 'b', [mig('GPU-A', '1g.5gb', 1, 1)]),
    ],
  });
  assert.equal(overlapOnly.overlapping, true);
  assert.equal(overlapOnly.beyondRegistered, false);
  assert.equal(overlapOnly.fits, undefined);
  assert.ok(overlapOnly.cells.slice(4).every((cell) => cell.state === 'unknown'));

  const beyondOnly = buildDeviceSplit({
    device: a100,
    containers: [container('p1', 'a', [mig('GPU-A', '1g.5gb', 8, 1)])],
  });
  assert.equal(beyondOnly.overlapping, false);
  assert.equal(beyondOnly.beyondRegistered, true);
  assert.equal(beyondOnly.fits, undefined);
  assert.ok(beyondOnly.cells.slice(0, 8).every((cell) => cell.state === 'unknown'));
});

test('a MIG card without registered profiles cannot tell open slices from stranded ones', () => {
  const split = buildDeviceSplit({
    device: { uuid: 'GPU-A', mode: 'mig' },
    containers: [container('p1', 'a', [mig('GPU-A', '1g.5gb', 1, 1)])],
  });
  assert.equal(split.slots, 2);
  assert.equal(split.fits, undefined);
  assert.equal(split.cells[0].state, 'unknown');
});

test('a corrupt placement is laid out by memory, never as billions of slices', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [container('p1', 'a', [mig('GPU-A', '1g.5gb', 2 ** 31 - 2, 1)])],
  });
  assert.equal(split.kind, 'memory');
  assert.equal(split.holders[0].placement, undefined);
});

test('a MIG allocation without a placement is laid out by memory', () => {
  const split = buildDeviceSplit({
    device: a100,
    containers: [container('p1', 'a', [{ id: 'GPU-A', allocationShape: 'mig', allocatedMem: 5120 }])],
  });
  assert.equal(split.kind, 'memory');
  assert.equal(split.blocks[0].share, 5120 / 40960);
});

test('HAMi-core devices report memory and compute quotas, and zero compute is unlimited', () => {
  const split = buildDeviceSplit({
    device: { uuid: 'GPU-C', mode: 'hami-core', memoryTotal: 24000, coreTotal: 100, vgpuTotal: 10 },
    containers: [
      container('p1', 'a', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 8000, allocatedCores: 100 }]),
      container('p2', 'b', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 2000, allocatedCores: 0 }]),
    ],
    highlight: { podUid: 'p2', container: 'b' },
  });
  assert.equal(split.kind, 'shared');
  assert.deepEqual([split.memory.used, split.memory.total, split.memory.over], [10000, 24000, 0]);
  assert.deepEqual(split.compute.parts.map(({ value, share }) => [value, share]), [[100, 1]]);
  assert.equal(split.unlimited, 1);
  assert.deepEqual([split.holderCount, split.limit], [2, 10]);
});

test('overcommitted or unknown memory is reported, not hidden in the scale', () => {
  const over = buildDeviceSplit({
    device: { uuid: 'GPU-C', mode: 'hami-core', memoryTotal: 20000 },
    containers: [container('p1', 'a', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 16000 }]),
      container('p2', 'b', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 16000 }])],
  });
  assert.equal(over.memory.over, 12000);
  assert.equal(over.memory.parts[0].share, 0.5);
  const unknown = buildDeviceSplit({
    device: { uuid: 'B3-0', mode: 'template' },
    containers: [container('p1', 'a', [{ id: 'B3-0', allocationShape: 'template', template: 'vir05', allocatedMem: 16384 }])],
  });
  assert.deepEqual([unknown.kind, unknown.total, unknown.free, unknown.over], ['memory', 0, 0, 0]);
});

test('template splits are parts of the device memory with the unallocated rest', () => {
  const split = buildDeviceSplit({
    device: { uuid: 'B3-0', mode: 'template', memoryTotal: 65536 },
    containers: [
      container('p1', 'a', [{ id: 'B3-0', allocationShape: 'template', template: 'vir05_1c_16g', allocatedMem: 16384 }]),
      container('p2', 'b', [{ id: 'B3-0', allocationShape: 'unknown', allocatedMem: 32768, allocatedCoresKnown: false }]),
    ],
  });
  assert.equal(split.kind, 'memory');
  assert.deepEqual([split.used, split.free], [49152, 16384]);
  assert.deepEqual(split.holders.map(({ shape, name, coresKnown }) => [shape, name, coresKnown]), [
    ['template', 'vir05_1c_16g', true], ['unknown', '', false],
  ]);
});

test('an idle device keeps its mode and a workload without identity is never current', () => {
  assert.equal(buildDeviceSplit({ device: a100 }).kind, 'mig');
  assert.equal(buildDeviceSplit({ device: { uuid: 'G', mode: 'hami-core' } }).kind, 'shared');
  assert.equal(buildDeviceSplit({ device: { uuid: 'B', mode: 'template' } }).kind, 'memory');
  const [holder] = collectHolders({ uuid: 'G' }, [{ devices: [{ id: 'G' }] }], {});
  assert.equal(holder.current, false);
  assert.deepEqual(collectHolders({ uuid: 'G' }, [{ devices: [{ id: 'other' }, null] }]), []);
});

test('truncated holder pages never claim unallocated free memory or open MIG slots', () => {
  const memSplit = buildDeviceSplit({
    device: { uuid: 'B3-0', mode: 'template', memoryTotal: 65536 },
    containers: [
      container('p1', 'a', [{ id: 'B3-0', allocationShape: 'template', allocatedMem: 16384 }]),
    ],
    totalContainers: 120,
  });
  assert.equal(memSplit.truncated, true);
  assert.equal(memSplit.freeKnown, false);
  assert.equal(memSplit.free, 0);
  assert.equal(memSplit.totalContainers, 120);

  const migSplit = buildDeviceSplit({
    device: a100,
    containers: [container('p1', 'train', [mig('GPU-A', '3g.20gb', 0, 4)])],
    totalContainers: 105,
  });
  assert.equal(migSplit.truncated, true);
  assert.equal(migSplit.fits, undefined);
  assert.ok(migSplit.cells.slice(4).every((cell) => cell.state === 'unknown'));
});

test('parseDeviceSplitPage validates shape and marks full pages truncated when total is missing or stale', () => {
  assert.throws(() => parseDeviceSplitPage([]), TypeError);
  assert.throws(() => parseDeviceSplitPage({}), TypeError);

  assert.deepEqual(
    parseDeviceSplitPage({ items: [{ id: 1 }], total: 1 }, 100),
    { items: [{ id: 1 }], totalContainers: 1, truncated: false },
  );
  assert.deepEqual(
    parseDeviceSplitPage({ items: [{ id: 1 }], total: 120 }, 100),
    { items: [{ id: 1 }], totalContainers: 120, truncated: true },
  );

  const fullPage = Array.from({ length: 100 }, (_, i) => ({ id: i }));
  assert.deepEqual(
    parseDeviceSplitPage({ items: fullPage }, 100),
    { items: fullPage, totalContainers: undefined, truncated: true },
  );
  assert.deepEqual(
    parseDeviceSplitPage({ items: fullPage, total: 50 }, 100),
    { items: fullPage, totalContainers: undefined, truncated: true },
  );
});

test('init reservations or incomplete node occupancy prevent advertising open MIG slots or free memory', () => {
  const migInit = buildDeviceSplit({
    device: { ...a100, vgpuUsed: 1, hasInitReservation: true },
    containers: [],
  });
  assert.equal(migInit.kind, 'mig');
  assert.equal(migInit.fits, undefined);
  assert.ok(migInit.cells.every((cell) => cell.state === 'unknown'));

  const migIncomplete = buildDeviceSplit({
    device: { ...a100, vgpuUsed: 1, nodeAllocationComplete: false },
    containers: [container('p1', 'train', [mig('GPU-A', '1g.5gb', 0, 1)])],
  });
  assert.equal(migIncomplete.fits, undefined);
  assert.equal(migIncomplete.cells[0].state, 'used');
  assert.ok(migIncomplete.cells.slice(1).every((cell) => cell.state === 'unknown'));

  const memHidden = buildDeviceSplit({
    device: { uuid: 'B3-0', mode: 'template', memoryTotal: 65536, vgpuUsed: 1, memoryUsed: 16384 },
    containers: [],
  });
  assert.equal(memHidden.kind, 'memory');
  assert.equal(memHidden.freeKnown, false);
  assert.equal(memHidden.free, 0);

  const sharedHidden = buildDeviceSplit({
    device: { uuid: 'GPU-C', mode: 'hami-core', memoryTotal: 24000, coreTotal: 100, hasInitReservation: true },
    containers: [container('p1', 'app', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 4000, allocatedCores: 25 }])],
  });
  assert.equal(sharedHidden.kind, 'shared');
  assert.equal(sharedHidden.incomplete, true);

  const sharedInitOnly = buildDeviceSplit({
    device: { uuid: 'GPU-C', mode: 'hami-core', memoryTotal: 24000, coreTotal: 100, hasInitReservation: true, vgpuUsed: 1 },
    containers: [],
  });
  assert.equal(sharedInitOnly.kind, 'shared');
  assert.equal(sharedInitOnly.holders.length, 0);
  assert.equal(sharedInitOnly.incomplete, true);
});

test('highlight.podUids marks all matching member pods as current', () => {
  const split = buildDeviceSplit({
    device: { uuid: 'GPU-C', mode: 'hami-core', memoryTotal: 24000, coreTotal: 100 },
    containers: [
      container('p1', 'worker-a', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 4000, allocatedCores: 25 }]),
      container('p2', 'worker-b', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 4000, allocatedCores: 25 }]),
      container('neighbor', 'other', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 4000, allocatedCores: 25 }]),
    ],
    highlight: { podUids: ['p1', 'p2'] },
  });
  assert.equal(split.holders.find((holder) => holder.workload.podUid === 'p1')?.current, true);
  assert.equal(split.holders.find((holder) => holder.workload.podUid === 'p2')?.current, true);
  assert.equal(split.holders.find((holder) => holder.workload.podUid === 'neighbor')?.current, false);
});

test('collectHolders preserves owning workload metadata when provided', () => {
  const owner = { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-gateway', uid: 'dep-1' };
  const [holder] = collectHolders({ uuid: 'GPU-C' }, [
    { ...container('p1', 'gw', [{ id: 'GPU-C', allocationShape: 'soft', allocatedMem: 4096 }]), owner },
  ]);
  assert.deepEqual(holder.workload.owner, owner);
});

test('unconfigured devices never advertise free memory, shared limits, or open MIG slots', () => {
  const ascend = buildDeviceSplit({
    device: { uuid: 'ascend-legacy', mode: 'template', memoryTotal: 32768, unconfigured: true },
    containers: [],
  });
  assert.equal(ascend.kind, 'memory');
  assert.equal(ascend.unconfigured, true);
  assert.deepEqual([ascend.total, ascend.free, ascend.freeKnown], [0, 0, false]);

  const shared = buildDeviceSplit({
    device: { uuid: 'gpu-unconf', mode: 'hami-core', memoryTotal: 24576, coreTotal: 100, vgpuTotal: 8, unconfigured: true },
    containers: [],
  });
  assert.equal(shared.kind, 'shared');
  assert.equal(shared.unconfigured, true);
  assert.deepEqual([shared.memory.total, shared.compute.total, shared.limit], [0, 0, 0]);

  const migSplit = buildDeviceSplit({
    device: { ...a100, unconfigured: true },
    containers: [],
  });
  assert.equal(migSplit.kind, 'mig');
  assert.equal(migSplit.unconfigured, true);
  assert.equal(migSplit.fits, undefined);
  assert.ok(migSplit.cells.every((cell) => cell.state === 'unknown'));
});

test('unknown-mode cards with reported core or memory usage and empty holders remain incomplete', () => {
  assert.equal(hasIncompleteOccupancy({ uuid: 'k100', mode: '', coreUsed: 25 }, []), true);
  assert.equal(hasIncompleteOccupancy({ uuid: 'k100', mode: '', memoryUsed: 8192 }, []), true);
  assert.equal(hasIncompleteOccupancy({ uuid: 'k100', mode: '', vgpuUsed: 1 }, []), true);
  assert.equal(hasIncompleteOccupancy({ uuid: 'k100', mode: '', vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }, []), false);
});

test('equal holder counts still mark incomplete when device memory or known core totals exceed visible holders', () => {
  const memMismatch = buildDeviceSplit({
    device: { uuid: 'k100', mode: '', vgpuUsed: 1, memoryUsed: 16384, memoryTotal: 65536, coreUsed: 25, coreUsedKnown: true },
    containers: [container('p1', 'worker', [{ id: 'k100', allocatedMem: 8192, allocatedCores: 25, allocatedCoresKnown: true }])],
  });
  assert.equal(memMismatch.incomplete, true);
  assert.equal(memMismatch.freeKnown, false);
  assert.equal(memMismatch.free, 0);

  const coreMismatch = buildDeviceSplit({
    device: { uuid: 'k100', mode: '', vgpuUsed: 1, memoryUsed: 8192, memoryTotal: 65536, coreUsed: 50, coreUsedKnown: true },
    containers: [container('p1', 'worker', [{ id: 'k100', allocatedMem: 8192, allocatedCores: 25, allocatedCoresKnown: true }])],
  });
  assert.equal(coreMismatch.incomplete, true);

  // Single-holder integer rounding cannot drift: 26% vs 25% must flag incomplete.
  assert.deepEqual([0, 1, 2, 3, 4].map(coreRoundingTolerance), [0, 0, 1, 1, 2]);
  const singleHolderDrift = buildDeviceSplit({
    device: { uuid: 'k100', mode: '', vgpuUsed: 1, memoryUsed: 8192, memoryTotal: 65536, coreUsed: 26, coreUsedKnown: true },
    containers: [container('p1', 'worker', [{ id: 'k100', allocatedMem: 8192, allocatedCores: 25, allocatedCoresKnown: true }])],
  });
  assert.equal(singleHolderDrift.incomplete, true);

  const exact = buildDeviceSplit({
    device: { uuid: 'k100', mode: '', vgpuUsed: 1, memoryUsed: 8192, memoryTotal: 65536, coreUsed: 25, coreUsedKnown: true },
    containers: [container('p1', 'worker', [{ id: 'k100', allocatedMem: 8192, allocatedCores: 25, allocatedCoresKnown: true }])],
  });
  assert.equal(exact.incomplete, false);

  // Two Ascend910A vir04 holders report 13% each (round(4/30*100)) while device coreUsed reports 27% (round(8/30*100)).
  const roundedHolders = [
    container('p1', 'worker-a', [{ id: 'npu-0', allocationShape: 'template', template: 'vir04', allocatedMem: 8192, allocatedCores: 13, allocatedCoresKnown: true }]),
    container('p2', 'worker-b', [{ id: 'npu-0', allocationShape: 'template', template: 'vir04', allocatedMem: 8192, allocatedCores: 13, allocatedCoresKnown: true }]),
  ];
  const roundedExact = buildDeviceSplit({
    device: { uuid: 'npu-0', mode: 'template', vgpuUsed: 2, memoryUsed: 16384, memoryTotal: 32768, coreUsed: 27, coreUsedKnown: true },
    containers: roundedHolders,
  });
  assert.equal(roundedExact.incomplete, false);
  assert.equal(roundedExact.freeKnown, true);
  assert.equal(roundedExact.free, 16384);

  const missingCoreBeyondRounding = buildDeviceSplit({
    device: { uuid: 'npu-0', mode: 'template', vgpuUsed: 2, memoryUsed: 16384, memoryTotal: 32768, coreUsed: 40, coreUsedKnown: true },
    containers: roundedHolders,
  });
  assert.equal(missingCoreBeyondRounding.incomplete, true);
  assert.equal(missingCoreBeyondRounding.freeKnown, false);
});

test('holderSecondaryIdentity distinguishes pods and containers sharing one owner without repeating the owner name', () => {
  assert.equal(
    holderSecondaryIdentity({
      owner: { kind: 'Deployment', name: 'llm-serve', uid: 'dep-1' },
      appName: 'llm-serve-7f8c-abc12',
      container: 'vllm',
    }),
    'llm-serve-7f8c-abc12 / vllm',
  );
  assert.equal(
    holderSecondaryIdentity({
      owner: { kind: 'Pod', name: 'eight-device-job', uid: 'pod-1' },
      appName: 'eight-device-job',
      container: 'worker-0',
    }),
    'worker-0',
  );
  assert.equal(
    holderSecondaryIdentity({
      owner: { kind: 'Pod', name: 'solo', uid: 'pod-2' },
      appName: 'solo',
      container: 'solo',
    }),
    '',
  );
  assert.equal(
    holderSecondaryIdentity({
      owner: null,
      appName: 'standalone-pod',
      container: 'worker',
    }),
    '',
  );
});
