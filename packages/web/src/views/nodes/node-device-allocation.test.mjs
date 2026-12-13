import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildNodeDeviceAllocations,
  createNodeDeviceAllocationLoader,
  readAllocationNumber,
} from './node-device-allocation.mjs';

const node = { uid: 'node-uid', name: 'node-a', schedulable: true, ready: true };
const device = (overrides = {}) => ({
  uuid: 'gpu-a', nodeUid: node.uid, nodeName: node.name, mode: 'hami-core',
  memoryTotal: 81920, coreTotal: 100, memoryUsed: 4096, coreUsed: 20,
  coreUsedKnown: true, vgpuUsed: 1, vgpuTotal: 10,
  ...overrides,
});
const allocation = (overrides = {}) => ({
  id: 'gpu-a', allocatedMem: 4096, allocatedCores: 20, allocatedCoresKnown: true,
  allocationShape: 'soft', ...overrides,
});
const container = (overrides = {}) => ({
  podUid: 'pod-a', name: 'worker', namespace: 'research', nodeUid: node.uid,
  devices: [allocation()], ...overrides,
});
const build = (devices = [device()], containers = [container()], rest = {}) =>
  buildNodeDeviceAllocations({ node, devices, containers, ...rest });
const deferred = () => {
  let resolve;
  let reject;
  const promise = new Promise((ok, fail) => { resolve = ok; reject = fail; });
  return { promise, resolve, reject };
};
const flush = () => new Promise((resolve) => setImmediate(resolve));

test('allocation values retain real zero and reject missing or invalid measurements', () => {
  for (const value of [undefined, null, '', ' ', false, true, NaN, Infinity, -1, '-1', {}, []]) {
    assert.equal(readAllocationNumber(value), undefined);
  }
  for (const value of [0, '0']) assert.equal(readAllocationNumber(value), 0);
  assert.equal(readAllocationNumber('12.5'), 12.5);
});

test('node inventory is stably ordered and excludes other node lifecycles', () => {
  const devices = [device({ uuid: 'gpu-z', vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }), device(), device({ uuid: 'old-gpu', nodeUid: 'old-node-uid' })];
  const originalOrder = devices.map((item) => item.uuid);
  const entries = build(devices, [container(), container({ nodeUid: 'old-node-uid', podUid: 'old-pod' })]);
  assert.deepEqual(entries.map((entry) => entry.device.uuid), ['gpu-a', 'gpu-z']);
  assert.deepEqual(devices.map((item) => item.uuid), originalOrder);
  assert.equal(entries[0].allocationStatus, 'complete');
  assert.equal(entries[0].containerCount, 1);
  assert.equal(entries[1].containerCount, 0);

  const [enpuEntry] = build(
    [device({ uuid: 'npu-0', mode: 'enpu', memoryTotal: 65536, coreTotal: 100, memoryUsed: 16384, coreUsed: 40, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'npu-0', allocationShape: 'enpu', allocatedMem: 16384, allocatedCores: 40 })] })],
  );
  assert.equal(enpuEntry.allocationStatus, 'complete');
  assert.equal(enpuEntry.split.kind, 'shared');
  assert.equal(enpuEntry.split.compute.used, 40);
});

test('more than 100 holders are counted and segmented without paging truncation', () => {
  const containers = Array.from({ length: 125 }, (_, i) => container({
    podUid: `pod-${i}`, devices: [allocation({ allocatedMem: 100, allocatedCores: 1 })],
  }));
  const [entry] = build([device({ vgpuUsed: 125, memoryUsed: 12500, coreUsed: 125 })], containers);
  assert.equal(entry.allocationStatus, 'complete');
  assert.equal(entry.containerCount, 125);
  assert.equal(entry.split.holders.length, 125);
  assert.equal(entry.split.compute.parts.length, 125);
  assert.equal(entry.split.compute.over, 25);
});

test('one container holding two MIG instances stays one container with two allocation rows', () => {
  const [entry] = build([device({
    mode: 'mig', vgpuUsed: 2, memoryUsed: 20480, coreUsed: 28,
    migProfiles: [{ name: '1g.10gb', placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
  })], [container({ devices: [0, 1].map((start) => allocation({
    allocationShape: 'mig', allocatedMem: 10240, allocatedCores: 14,
    template: '1g.10gb', migStart: start, migSize: 1,
  })) })]);
  assert.equal(entry.allocationStatus, 'complete');
  assert.equal(entry.containerCount, 1);
  assert.equal(entry.split.kind, 'mig');
  assert.equal(entry.split.holders.length, 2);
  assert.notEqual(entry.split.holders[0].key, entry.split.holders[1].key);
});

test('each device gets only its own allocations from multi-device containers', () => {
  const [a, b] = build([device(), device({ uuid: 'gpu-b', memoryUsed: 8192, coreUsed: 40 })], [container({
    devices: [allocation(), allocation({ id: 'gpu-b', allocatedMem: 8192, allocatedCores: 40 })],
  })]);
  for (const entry of [a, b]) {
    assert.equal(entry.allocationStatus, 'complete');
    assert.equal(entry.containerCount, 1);
    assert.equal(entry.split.holders.length, 1);
  }
  assert.equal(a.split.memory.used, 4096);
  assert.equal(b.split.memory.used, 8192);
});

test('missing holders and mismatched totals never yield a free layout', () => {
  for (const [devices, containers] of [
    [[device()], []],
    [[device({ vgpuUsed: 2 })], [container()]],
    [[device({ memoryUsed: 8192 })], [container()]],
    [[device({ coreUsed: 30 })], [container()]],
    [[device({ vgpuUsed: undefined })], [container()]],
    [[device({ memoryTotal: undefined })], [container()]],
    [[device({ coreTotal: 0 })], [container()]],
  ]) {
    const [entry] = build(devices, containers);
    assert.equal(entry.allocationStatus, 'partial');
    assert.equal(entry.split, undefined);
  }
});

test('missing values and unknown shapes retain their records without inventing zeroes', () => {
  for (const overrides of [
    { allocatedMem: undefined }, { allocatedMem: null }, { allocatedCores: undefined },
    { allocatedCoresKnown: undefined }, { allocatedCoresKnown: false },
    { allocationShape: 'unknown' }, { allocationShape: 'template' },
  ]) {
    const row = container({ devices: [allocation(overrides)] });
    const [entry] = build([device()], [row]);
    assert.equal(entry.allocationStatus, 'partial');
    assert.equal(entry.split, undefined);
    assert.equal(entry.containers[0], row);
    assert.equal(entry.containerCount, 1);
  }
  assert.equal(build([device({ coreUsedKnown: false })])[0].allocationStatus, 'partial');
});

test('known zero compute remains unlimited, while confirmed empty allocations remain empty', () => {
  const [unlimited] = build([device({ coreUsed: 0, coreUsedKnown: false })], [container({ devices: [allocation({ allocatedCores: 0 })] })]);
  assert.equal(unlimited.allocationStatus, 'complete');
  assert.equal(unlimited.split.unlimited, 1);
  assert.equal(unlimited.containerCount, 1);

  const [mixedUnlimited] = build(
    [device({ vgpuUsed: 2, memoryUsed: 8192, coreUsed: 20, coreUsedKnown: false })],
    [
      container({ podUid: 'pod-a', devices: [allocation({ allocatedCores: 20 })] }),
      container({ podUid: 'pod-b', devices: [allocation({ allocatedCores: 0 })] }),
    ],
  );
  assert.equal(mixedUnlimited.allocationStatus, 'complete');
  assert.equal(mixedUnlimited.split.unlimited, 1);
  assert.equal(mixedUnlimited.containerCount, 2);

  const [empty] = build([device({ vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 })], []);
  assert.equal(empty.allocationStatus, 'complete');
  assert.equal(empty.containerCount, 0);
  assert.equal(empty.split.holders.length, 0);
});

test('unknown modes, unconfigured devices and unavailable holders remain visible', () => {
  assert.equal(build([device({ mode: '' })])[0].allocationStatus, 'partial');
  assert.equal(build([device({ unconfigured: true })])[0].allocationStatus, 'unconfigured');
  const [entry] = build([device()], [], { containersAvailable: false });
  assert.equal(entry.allocationStatus, 'unavailable');
  assert.equal(entry.containerCount, undefined);
  assert.equal(entry.split, undefined);
});

test('an uncertain node assignment keeps the card and any confirmed holders without declaring the card free', () => {
  const [old] = build([device({ nodeAllocationComplete: false, vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 })], []);
  assert.equal(old.allocationStatus, 'partial');
  assert.equal(old.containerCount, undefined);
  assert.equal(old.split, undefined);
  const [mixed] = build([device({ nodeAllocationComplete: false })], [container()]);
  assert.equal(mixed.allocationStatus, 'partial');
  assert.equal(mixed.containerCount, 1);
  assert.equal(mixed.containers[0].podUid, 'pod-a');
});

test('MIG with missing placement cannot fall back to a made-up memory layout', () => {
  const [entry] = build([device({ mode: 'mig' })], [container({ devices: [allocation({ allocationShape: 'mig' })] })]);
  assert.equal(entry.allocationStatus, 'partial');
  assert.equal(entry.split, undefined);
});

test('MIG without registered geometry retains allocations without inferring device extent', () => {
  const holders = [container({ devices: [allocation({
    allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1,
  })] })];
  for (const migProfiles of [
    undefined, [], [{ name: '1g.10gb' }],
    [{ name: '1g.10gb', placements: [{ start: 0, size: 0 }] }],
    [{ name: '1g.10gb', placements: [{ start: 0, size: 1 }] }, { name: 'incomplete-profile' }],
  ]) {
    const [entry] = build([device({ mode: 'mig', migProfiles })], holders);
    assert.equal(entry.allocationStatus, 'partial');
    assert.equal(entry.split, undefined);
    assert.equal(entry.containers[0].devices[0].template, '1g.10gb');
    assert.equal(entry.containerCount, 1);
  }
});

test('overlapping or out-of-registration MIG instances do not show remaining capacity', () => {
  const migProfiles = [{ name: '1g.10gb', placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }];
  for (const starts of [[0, 0], [0, 2]]) {
    const holders = starts.map((start, index) => container({
      podUid: `pod-${index}`,
      devices: [allocation({ allocationShape: 'mig', template: '1g.10gb', migStart: start, migSize: 1 })],
    }));
    const [entry] = build([device({
      mode: 'mig', vgpuUsed: 2, memoryUsed: 8192, coreUsed: 40, migProfiles,
    })], holders);
    assert.equal(entry.allocationStatus, 'partial');
    assert.equal(entry.split, undefined);
    assert.equal(entry.containerCount, 2);
  }
});

test('node reload cancels previous requests and ignores responses from old routes', async () => {
  const requests = [];
  const states = [];
  const loader = createNodeDeviceAllocationLoader({
    getDevices: (name, signal) => { const request = deferred(); requests.push({ name, signal, request }); return request.promise; },
    getContainers: async () => ({ items: [] }),
    onChange: (state) => states.push(state),
  });
  const oldLoad = loader.load(node);
  await flush();
  const next = { uid: 'node-b-uid', name: 'node-b' };
  const newLoad = loader.load(next);
  await flush();
  assert.equal(requests[0].signal.aborted, true);
  requests[1].request.resolve({ list: [device({ uuid: 'gpu-b', nodeUid: next.uid })] });
  await newLoad;
  requests[0].request.resolve({ list: [device()] });
  await oldLoad;
  assert.deepEqual(states.at(-1).entries.map((entry) => entry.device.uuid), ['gpu-b']);
  loader.dispose();
});

test('container failure retains devices, inventory failure is retryable, disposal cancels pending work', async () => {
  let failDevices = false;
  const states = [];
  const loader = createNodeDeviceAllocationLoader({
    getDevices: async () => { if (failDevices) throw new Error('inventory unavailable'); return { list: [device()] }; },
    getContainers: async () => { throw new Error('holders unavailable'); },
    onChange: (state) => states.push(state),
  });
  await loader.load(node);
  assert.equal(states.at(-1).status, 'ready');
  assert.equal(states.at(-1).entries[0].allocationStatus, 'unavailable');
  failDevices = true;
  await loader.load(node);
  assert.deepEqual(states.at(-1), { entries: [], status: 'error' });
  failDevices = false;
  await loader.load(node);
  assert.equal(states.at(-1).status, 'ready');
  loader.dispose();

  const pending = deferred();
  let signal;
  const disposedStates = [];
  const another = createNodeDeviceAllocationLoader({
    getDevices: (_, requestSignal) => { signal = requestSignal; return pending.promise; },
    getContainers: async () => ({ items: [] }),
    onChange: (state) => disposedStates.push(state),
  });
  const loading = another.load(node);
  await flush();
  another.dispose();
  assert.equal(signal.aborted, true);
  pending.resolve({ list: [device()] });
  await loading;
  assert.deepEqual(disposedStates.map((state) => state.status), ['loading']);
});

test('invalid sources issue no requests and malformed responses are not interpreted as empty data', async () => {
  let requests = 0;
  const states = [];
  const loader = createNodeDeviceAllocationLoader({
    getDevices: async () => { requests += 1; return {}; },
    getContainers: async () => { requests += 1; return {}; },
    onChange: (state) => states.push(state),
  });
  await loader.load(null);
  assert.equal(requests, 0);
  assert.equal(states.at(-1).status, 'idle');
  await loader.load(node);
  assert.equal(states.at(-1).status, 'error');
  loader.dispose();
});

test('wrong-node, duplicate or invalid inventory cannot masquerade as an empty node', async () => {
  for (const list of [
    [device({ nodeUid: 'previous-node-lifecycle' })],
    [device(), device({ uuid: 'gpu-old', nodeUid: 'old-node' })],
    [device(), device()],
    [device({ uuid: '' })],
    [null],
  ]) {
    let state;
    const loader = createNodeDeviceAllocationLoader({
      getDevices: async () => ({ list }),
      getContainers: async () => ({ items: [] }),
      onChange: (value) => { state = value; },
    });
    await loader.load(node);
    assert.deepEqual(state, { entries: [], status: 'error' });
    loader.dispose();
  }
});

test('init reservations keep scheduler totals separate from the app workload diagram', () => {
  for (const apps of [[], [container()]]) {
    const [entry] = build([device({ hasInitReservation: true, nodeAllocationComplete: true })], apps);
    assert.equal(entry.allocationStatus, 'initReservation');
    assert.equal(entry.containerCount, apps.length);
    assert.equal(entry.split, undefined);
  }
  const [ambiguous] = build([device({ hasInitReservation: true, nodeAllocationComplete: false })], []);
  assert.equal(ambiguous.allocationStatus, 'partial');
});

test('node device health requires confirmed physical health or Ascend910C module evidence and ignores inventory failure', async () => {
  const devices = [
    device({ uuid: 'gpu-1-bad', vendor: 'NVIDIA', type: 'H100', health: false, vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }),
    device({ uuid: 'gpu-2-missing', vendor: 'NVIDIA', type: 'H100', health: false, vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }),
    device({ uuid: 'gpu-3-ok', vendor: 'NVIDIA', type: 'H100', health: true, vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }),
    device({ uuid: 'gpu-4-910c', vendor: 'Ascend', type: 'Ascend910C', health: false, vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 }),
  ];
  const physicalInventory = {
    nodes: [{ name: node.name, uid: node.uid }],
    devices: [
      { node: node.name, provider: 'NVIDIA', deviceId: 'gpu-1-bad', healthy: false },
      { node: node.name, provider: 'NVIDIA', deviceId: 'gpu-2-missing', healthy: undefined },
      { node: node.name, provider: 'NVIDIA', deviceId: 'gpu-3-ok', healthy: true },
    ],
  };
  const entries = build(devices, [], { physicalInventory });
  assert.deepEqual(
    entries.map((entry) => [entry.device.uuid, entry.health]),
    [
      ['gpu-1-bad', 'unhealthy'],
      ['gpu-2-missing', 'unknown'],
      ['gpu-3-ok', 'healthy'],
      ['gpu-4-910c', 'unhealthy'],
    ],
  );

  // Failing physical inventory must not block allocation loading or treat registration health: false as unhealthy.
  const states = [];
  const loader = createNodeDeviceAllocationLoader({
    getDevices: async () => ({ list: [devices[0]] }),
    getContainers: async () => ({ items: [] }),
    getInventory: async () => { throw new Error('inventory down'); },
    onChange: (state) => states.push(state),
  });
  await loader.load(node);
  assert.equal(states.at(-1).status, 'ready');
  assert.equal(states.at(-1).entries[0].allocationStatus, 'complete');
  assert.equal(states.at(-1).entries[0].health, 'unknown');
  loader.dispose();
});

test('node device allocation publishes before global inventory settles, hydrates health in place, and drops stale replies', async () => {
  const firstInventory = deferred();
  const secondInventory = deferred();
  let inventoryCalls = 0;
  const states = [];
  const nextNode = { uid: 'node-b-uid', name: 'node-b' };

  const loader = createNodeDeviceAllocationLoader({
    getDevices: async (target) => ({
      list: [device({
        uuid: target.uid === node.uid ? 'gpu-a' : 'gpu-b',
        nodeUid: target.uid,
        nodeName: target.name,
        vendor: 'NVIDIA',
        type: 'H100',
        health: false,
        vgpuUsed: 0,
        memoryUsed: 0,
        coreUsed: 0,
      })],
    }),
    getContainers: async () => ({ items: [] }),
    getInventory: () => {
      inventoryCalls += 1;
      return inventoryCalls === 1 ? firstInventory.promise : secondInventory.promise;
    },
    onChange: (state) => states.push(state),
  });

  // First load settles immediately while global physical inventory is still pending.
  await loader.load(node);
  assert.deepEqual(states.map((state) => state.status), ['loading', 'ready']);
  assert.equal(states.at(-1).entries[0].device.uuid, 'gpu-a');
  assert.equal(states.at(-1).entries[0].health, 'unknown');

  // Late inventory on the same generation hydrates health without re-entering loading.
  firstInventory.resolve({
    nodes: [{ name: node.name, uid: node.uid }],
    devices: [{ node: node.name, provider: 'NVIDIA', deviceId: 'gpu-a', healthy: false }],
  });
  await flush();
  assert.deepEqual(states.map((state) => state.status), ['loading', 'ready', 'ready']);
  assert.equal(states.at(-1).entries[0].health, 'unhealthy');

  // Switching nodes ignores late stale-generation inventory replies.
  const staleInventory = deferred();
  const staleStates = [];
  let staleCalls = 0;
  const staleLoader = createNodeDeviceAllocationLoader({
    getDevices: async (target) => ({
      list: [device({
        uuid: target.uid === node.uid ? 'gpu-a' : 'gpu-b',
        nodeUid: target.uid,
        nodeName: target.name,
        vendor: 'NVIDIA',
        type: 'H100',
        health: false,
        vgpuUsed: 0,
        memoryUsed: 0,
        coreUsed: 0,
      })],
    }),
    getContainers: async () => ({ items: [] }),
    getInventory: () => {
      staleCalls += 1;
      return staleCalls === 1 ? staleInventory.promise : secondInventory.promise;
    },
    onChange: (state) => staleStates.push(state),
  });
  await staleLoader.load(node);
  await staleLoader.load(nextNode);
  assert.equal(staleStates.at(-1).entries[0].device.uuid, 'gpu-b');
  assert.equal(staleStates.at(-1).entries[0].health, 'unknown');

  staleInventory.resolve({
    nodes: [{ name: nextNode.name, uid: nextNode.uid }],
    devices: [{ node: nextNode.name, provider: 'NVIDIA', deviceId: 'gpu-b', healthy: false }],
  });
  await flush();
  assert.equal(staleStates.at(-1).entries[0].device.uuid, 'gpu-b');
  assert.equal(staleStates.at(-1).entries[0].health, 'unknown');

  secondInventory.resolve({
    nodes: [{ name: nextNode.name, uid: nextNode.uid }],
    devices: [{ node: nextNode.name, provider: 'NVIDIA', deviceId: 'gpu-b', healthy: true }],
  });
  await flush();
  assert.equal(staleStates.at(-1).entries[0].health, 'healthy');

  loader.dispose();
  staleLoader.dispose();
});

test('node allocation shares tight integer core rounding tolerance with device split', () => {
  // Single holder cannot drift: 26% vs 25% stays partial.
  const [singleDrift] = build(
    [device({ vgpuUsed: 1, memoryUsed: 4096, coreUsed: 26 })],
    [container({ devices: [allocation({ allocatedMem: 4096, allocatedCores: 25 })] })],
  );
  assert.equal(singleDrift.allocationStatus, 'partial');

  // Two Ascend910A vir04 holders (13% + 13% = 26%) vs aggregate 27% stay complete.
  const twoHolders = [
    container({ podUid: 'pod-1', devices: [allocation({ allocationShape: 'template', template: 'vir04', allocatedMem: 8192, allocatedCores: 13 })] }),
    container({ podUid: 'pod-2', devices: [allocation({ allocationShape: 'template', template: 'vir04', allocatedMem: 8192, allocatedCores: 13 })] }),
  ];
  const [roundedComplete] = build(
    [device({ mode: 'template', vgpuUsed: 2, memoryTotal: 32768, memoryUsed: 16384, coreUsed: 27 })],
    twoHolders,
  );
  assert.equal(roundedComplete.allocationStatus, 'complete');
  assert.equal(roundedComplete.split.free, 16384);

  const [beyondTolerance] = build(
    [device({ mode: 'template', vgpuUsed: 2, memoryTotal: 32768, memoryUsed: 16384, coreUsed: 40 })],
    twoHolders,
  );
  assert.equal(beyondTolerance.allocationStatus, 'partial');
});

test('Hygon, MetaX, and MLU devices without a split mode reach complete allocation status and preserve compute meters', () => {
  // Production decoder leaves allocationShape empty for HCU, MLU, and MetaX sGPU.
  const [hcu] = build(
    [device({ uuid: 'hcu-0', vendor: 'HCU', mode: '', vgpuTotal: 10, memoryTotal: 65536, coreTotal: 100, memoryUsed: 8192, coreUsed: 25, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'hcu-0', allocationShape: '', allocatedMem: 8192, allocatedCores: 25 })] })],
  );
  assert.equal(hcu.allocationStatus, 'complete');
  assert.equal(hcu.split.kind, 'shared');
  assert.equal(hcu.split.compute.used, 25);
  assert.equal(hcu.split.compute.total, 100);

  const [mlu] = build(
    [device({ uuid: 'mlu-0', vendor: 'MLU', mode: '', vgpuTotal: 10, memoryTotal: 24576, coreTotal: 100, memoryUsed: 4096, coreUsed: 25, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'mlu-0', allocationShape: '', allocatedMem: 4096, allocatedCores: 25 })] })],
  );
  assert.equal(mlu.allocationStatus, 'complete');
  assert.equal(mlu.split.kind, 'shared');
  assert.equal(mlu.split.compute.used, 25);

  const [metaxSgpu] = build(
    [device({ uuid: 'mx-sgpu-0', vendor: 'Metax-SGPU', mode: '', vgpuTotal: 10, memoryTotal: 65536, coreTotal: 100, memoryUsed: 8192, coreUsed: 20, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'mx-sgpu-0', allocationShape: '', allocatedMem: 8192, allocatedCores: 20 })] })],
  );
  assert.equal(metaxSgpu.allocationStatus, 'complete');
  assert.equal(metaxSgpu.split.kind, 'shared');
  assert.equal(metaxSgpu.split.compute.used, 20);

  // Native MetaX intentionally isolates HAMi's 65536 MiB placeholder with memoryTotal=0.
  const [nativeMetaX] = build(
    [device({ uuid: 'mx-0', vendor: 'Metax', mode: '', vgpuTotal: 1, memoryTotal: 0, coreTotal: 100, memoryUsed: 0, coreUsed: 100, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'mx-0', allocationShape: 'whole', allocatedMem: 0, allocatedCores: 100 })] })],
  );
  assert.equal(nativeMetaX.allocationStatus, 'complete');
  assert.equal(nativeMetaX.split.kind, 'memory');

  // Explicit vendor-sharing and whole-card modes reuse the shared SPLIT_MODES allowlist.
  const [explicitSgpu] = build(
    [device({ uuid: 'mx-sgpu-1', vendor: 'Metax', mode: 'sgpu', vgpuTotal: 10, memoryTotal: 65536, coreTotal: 100, memoryUsed: 8192, coreUsed: 20, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'mx-sgpu-1', allocationShape: '', allocatedMem: 8192, allocatedCores: 20 })] })],
  );
  assert.equal(explicitSgpu.allocationStatus, 'complete');
  assert.equal(explicitSgpu.split.kind, 'shared');
  const [explicitWhole] = build(
    [device({ uuid: 'mx-whole-1', vendor: 'Metax', mode: 'whole', vgpuTotal: 1, memoryTotal: 0, coreTotal: 100, memoryUsed: 0, coreUsed: 100, vgpuUsed: 1 })],
    [container({ devices: [allocation({ id: 'mx-whole-1', allocationShape: 'whole', allocatedMem: 0, allocatedCores: 100 })] })],
  );
  assert.equal(explicitWhole.allocationStatus, 'complete');
  assert.equal(explicitWhole.split.kind, 'memory');

  // Mode-bearing vendors with empty or unrecognized modes still remain partial.
  const [nvidiaMissingMode] = build([device({ vendor: 'NVIDIA', mode: '' })], [container()]);
  assert.equal(nvidiaMissingMode.allocationStatus, 'partial');
  const [unknownMode] = build([device({ vendor: 'HCU', mode: 'bogus' })], [container()]);
  assert.equal(unknownMode.allocationStatus, 'partial');
});

test('MIG cards on node detail do not depend on soft compute reconciliation and suppress fits when unschedulable or unhealthy', () => {
  const migDev = device({
    uuid: 'gpu-mig', vendor: 'NVIDIA', mode: 'mig',
    memoryTotal: 81920, memoryUsed: 71680, coreTotal: 100, coreUsed: 105, coreUsedKnown: false, vgpuUsed: 7,
    migProfiles: [{ name: '1g.10gb', placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) }],
  });
  const holders = [0, 1, 2, 3, 4, 5, 6].map((start) => container({
    podUid: `pod-${start}`,
    devices: [allocation({ id: 'gpu-mig', allocationShape: 'mig', template: '1g.10gb', allocatedMem: 10240, allocatedCores: 15, migStart: start, migSize: 1 })],
  }));
  const [fullMig] = build([migDev], holders);
  assert.equal(fullMig.allocationStatus, 'complete');
  assert.equal(fullMig.split.kind, 'mig');
  assert.deepEqual(fullMig.split.fits, []);

  const idleMig = device({
    uuid: 'gpu-mig', vendor: 'NVIDIA', mode: 'mig',
    memoryTotal: 81920, memoryUsed: 0, coreTotal: 0, coreUsed: 0, vgpuUsed: 0,
    migProfiles: [{ name: '1g.10gb', placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) }],
  });
  const [cordoned] = buildNodeDeviceAllocations({
    node: { ...node, schedulable: false, ready: true },
    devices: [idleMig],
    containers: [],
  });
  assert.equal(cordoned.allocationStatus, 'complete');
  assert.equal(cordoned.split.fits, undefined);

  // Unreachable node (schedulable=true, ready=undefined) must not advertise fits.
  const [unreachable] = buildNodeDeviceAllocations({
    node: { uid: node.uid, name: node.name, schedulable: true, ready: undefined },
    devices: [idleMig],
    containers: [],
  });
  assert.equal(unreachable.allocationStatus, 'complete');
  assert.equal(unreachable.split.fits, undefined);
  assert.ok(unreachable.split.cells.every((cell) => cell.state === 'unknown'));

  const [unhealthy] = buildNodeDeviceAllocations({
    node: { ...node, schedulable: true, ready: true },
    devices: [idleMig],
    containers: [],
    physicalInventory: {
      nodes: [{ name: node.name, uid: node.uid }],
      devices: [{ node: node.name, provider: 'NVIDIA', deviceId: 'gpu-mig', healthy: false }],
    },
  });
  assert.equal(unhealthy.allocationStatus, 'complete');
  assert.equal(unhealthy.health, 'unhealthy');
  assert.equal(unhealthy.split.fits, undefined);

  // Mixed placed and unplaced MIG reservations keep the known placement block while suppressing fits.
  const partialMigDev = device({
    uuid: 'gpu-mig-partial', vendor: 'NVIDIA', mode: 'mig',
    memoryTotal: 81920, memoryUsed: 20480, coreTotal: 100, coreUsed: 30, coreUsedKnown: false, vgpuUsed: 2,
    migProfiles: [{ name: '1g.10gb', placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) }],
  });
  const [partialMig] = build([partialMigDev], [
    container({
      podUid: 'pod-placed',
      devices: [allocation({ id: 'gpu-mig-partial', allocationShape: 'mig', template: '1g.10gb', allocatedMem: 10240, allocatedCores: 15, migStart: 0, migSize: 1 })],
    }),
    container({
      podUid: 'pod-unplaced',
      devices: [allocation({ id: 'gpu-mig-partial', allocationShape: 'unknown', allocationShapeReason: 'mig_reservation_missing', allocatedMem: 10240, allocatedCores: 15 })],
    }),
  ]);
  assert.equal(partialMig.allocationStatus, 'partial');
  assert.equal(partialMig.split?.kind, 'mig');
  assert.equal(partialMig.split.blocks.length, 1);
  assert.equal(partialMig.split.blocks[0].placement.start, 0);
  assert.equal(partialMig.split.unplacedCount, 1);
  assert.equal(partialMig.split.fits, undefined);
  assert.ok(partialMig.split.cells.slice(1).every((cell) => cell.state === 'unknown'));
});
