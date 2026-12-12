import assert from 'node:assert/strict';
import test from 'node:test';

import {
  computeAllocationPercent,
  getAllocatedTotalText,
  getAllocationPercent,
  memoryAllocationPercent,
} from './allocation-percent.mjs';

test('allocation text preserves overcommit while progress remains bounded', () => {
  assert.deepEqual(getAllocationPercent(150, 100), {
    raw: 150,
    progress: 100,
  });
});

test('allocation percentage rejects an unavailable capacity', () => {
  assert.equal(getAllocationPercent(10, 0), undefined);
  assert.equal(getAllocationPercent(10, undefined), undefined);
});

test('unconfigured, external, and unknown-core accelerators omit allocation rates while configured idle stays 0%', () => {
  const unconfiguredIdle = { unconfigured: true, coreUsed: 0, coreTotal: 100, memoryUsed: 0, memoryTotal: 32768 };
  const unconfiguredUsed = { unconfigured: true, coreUsed: 50, coreTotal: 100, memoryUsed: 16384, memoryTotal: 32768 };
  assert.equal(computeAllocationPercent(unconfiguredIdle), undefined);
  assert.equal(memoryAllocationPercent(unconfiguredIdle), undefined);
  assert.equal(computeAllocationPercent(unconfiguredUsed), undefined);
  assert.equal(memoryAllocationPercent(unconfiguredUsed), undefined);

  const externalCard = { isExternal: true, coreUsed: 20, coreTotal: 100, memoryUsed: 8192, memoryTotal: 32768 };
  assert.equal(computeAllocationPercent(externalCard), undefined);
  assert.equal(memoryAllocationPercent(externalCard), undefined);

  const unknownCores = { coreUsedKnown: false, coreUsed: 0, coreTotal: 100, memoryUsed: 16384, memoryTotal: 32768 };
  assert.equal(computeAllocationPercent(unknownCores), undefined);
  assert.deepEqual(memoryAllocationPercent(unknownCores), { raw: 50, progress: 50 });

  const incompleteNode = { nodeAllocationComplete: false, coreUsed: 0, coreTotal: 100, memoryUsed: 0, memoryTotal: 16384 };
  assert.equal(computeAllocationPercent(incompleteNode), undefined);
  assert.equal(memoryAllocationPercent(incompleteNode), undefined);

  const configuredIdle = { coreUsed: 0, coreTotal: 100, memoryUsed: 0, memoryTotal: 32768 };
  assert.deepEqual(computeAllocationPercent(configuredIdle), { raw: 0, progress: 0 });
  assert.deepEqual(memoryAllocationPercent(configuredIdle), { raw: 0, progress: 0 });

  const migFull = { mode: 'mig', coreUsed: 105, coreTotal: 100, memoryUsed: 71680, memoryTotal: 81920 };
  assert.equal(computeAllocationPercent(migFull), undefined);
  assert.deepEqual(memoryAllocationPercent(migFull), { raw: 87.5, progress: 87.5 });

  const migVerified = {
    mode: 'mig',
    coreUsed: 71,
    coreUsedExact: (5 / 7) * 100,
    coreTotal: 100,
    migComputeSlicesUsed: 5,
    migComputeSlicesTotal: 7,
    memoryUsed: 29824,
    memoryTotal: 40960,
  };
  assert.deepEqual(computeAllocationPercent(migVerified), {
    raw: (5 / 7) * 100,
    progress: (5 / 7) * 100,
  });
});

test('getAllocatedTotalText formats used and total shares without clamping overcommit', () => {
  assert.deepEqual(
    getAllocatedTotalText({ total: 100, used: 25, divisor: 100, digits: 2 }),
    { used: 0.25, total: 1, unitText: '' },
  );
  assert.deepEqual(
    getAllocatedTotalText({ total: 80, used: 12.25, unit: 'GiB', digits: 1 }),
    { used: 12.3, total: 80, unitText: ' GiB' },
  );
  assert.deepEqual(
    getAllocatedTotalText({ total: 100, used: 140, divisor: 100, digits: 2 }),
    { used: 1.4, total: 1, unitText: '' },
  );
  assert.equal(getAllocatedTotalText({ total: 0, used: 0 }), null);
  assert.equal(getAllocatedTotalText({ total: 100, used: -1 }), null);
});
