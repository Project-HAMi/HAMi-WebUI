import assert from 'node:assert/strict';
import test from 'node:test';

import {
  getDetailHealth,
  resolveNodeDeviceHealth,
} from './physical-inventory.mjs';

test('resolveNodeDeviceHealth requires nodeUid match and limits registration fallback to Ascend910C', () => {
  const inventory = {
    nodes: [{ name: 'worker-1', uid: 'uid-current' }],
    devices: [
      { node: 'worker-1', provider: 'NVIDIA', deviceId: 'gpu-ok', healthy: true },
      { node: 'worker-1', provider: 'NVIDIA', deviceId: 'gpu-bad', healthy: false },
      { node: 'worker-1', provider: 'NVIDIA', deviceId: 'gpu-unknown', healthy: undefined },
    ],
  };

  const resolved = resolveNodeDeviceHealth(
    [
      { uuid: 'gpu-ok', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'NVIDIA', type: 'H100', health: false },
      { uuid: 'gpu-bad', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'NVIDIA', type: 'H100', health: true },
      { uuid: 'gpu-unknown', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'NVIDIA', type: 'H100', health: false },
      { uuid: 'gpu-wrong-uid', nodeName: 'worker-1', nodeUid: 'uid-stale', vendor: 'Ascend', type: 'Ascend910C', health: false },
      { uuid: 'ascend-910c-mod', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'Ascend', type: 'Ascend910C', health: false },
      { uuid: 'unmatched-h100', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'NVIDIA', type: 'H100', health: true },
    ],
    inventory,
  );

  assert.equal(resolved.get('gpu-ok'), true);
  assert.equal(resolved.get('gpu-bad'), false);
  assert.equal(resolved.get('gpu-unknown'), undefined);
  assert.equal(resolved.has('gpu-wrong-uid'), false);
  assert.equal(resolved.get('ascend-910c-mod'), false);
  assert.equal(resolved.has('unmatched-h100'), false);
});

test('getDetailHealth returns {} when card nodeUid does not match physical inventory nodeUid', async () => {
  const client = {
    async getOverviewInventory() {
      return {
        nodes: [{ name: 'worker-1', uid: 'uid-current', ready: true, schedulable: true }],
        devices: [{ node: 'worker-1', provider: 'NVIDIA', deviceId: 'gpu-1', model: 'H100', healthy: true }],
        nodeCoverage: { entity: 'node', observed: 1, total: 1, complete: true },
        deviceCoverage: { entity: 'device', observed: 1, total: 1, complete: true },
      };
    },
  };

  assert.deepEqual(
    await getDetailHealth({ uuid: 'gpu-1', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'NVIDIA', type: 'H100', health: false }, undefined, client),
    { health: true },
  );
  assert.deepEqual(
    await getDetailHealth({ uuid: 'gpu-1', nodeName: 'worker-1', nodeUid: 'uid-stale', vendor: 'NVIDIA', type: 'H100', health: false }, undefined, client),
    {},
  );
  assert.deepEqual(
    await getDetailHealth({ uuid: 'mod-910c', nodeName: 'worker-1', nodeUid: 'uid-stale', vendor: 'Ascend', type: 'Ascend910C', health: true }, undefined, client),
    {},
  );
  assert.deepEqual(
    await getDetailHealth({ uuid: 'mod-910c', nodeName: 'worker-1', nodeUid: 'uid-current', vendor: 'Ascend', type: 'Ascend910C', health: false }, undefined, client),
    { health: false },
  );
});
