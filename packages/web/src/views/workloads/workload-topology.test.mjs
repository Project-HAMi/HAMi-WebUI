import test from 'node:test';
import assert from 'node:assert/strict';
import { createI18n } from 'vue-i18n';

import en from '../../locales/en.js';
import zh from '../../locales/zh.js';
import {
  aggregatePodContainerRequests,
  buildTopologyGraph,
  cardKeyOf,
  classifyCardCoTenancy,
  collectPods,
  COMPACT_POD_THRESHOLD,
  compactUnreadyCount,
  deriveCardAllocationShape,
  formatCardShapePhrase,
  getBarePod,
  groupTitle,
  hasUnknownWholeMemoryDevice,
  isCardMemoryComplete,
  isOwnCardMemoryComplete,
  mergePodRawRequests,
  requestParts,
  requestText,
  selectTopology,
  splitPodDisplayName,
  summarizePodRequestsForPill,
  summarizeRequestForPill,
  summarizeWorkloadCards,
} from './workload-topology.mjs';

const t = (key, params = {}, count) => {
  if (key === 'task.group.revision') return `Revision ${params.name}`;
  if (key === 'task.group.replicaGroup') return `Replica group ${params.index}`;
  if (key === 'task.group.members') return 'Instances';
  if (key === 'task.group.cardsCount') return `${params.count} GPU`;
  if (key === 'task.group.computeEquivalent') return `${params.value} card-equiv compute`;
  if (key === 'task.group.memoryPercent') return `${params.value}% memory`;
  if (key === 'task.group.requestText') return `Requests ${params.value}`;
  if (key === 'task.group.listSeparator') return ', ';
  if (key === 'task.group.cardShape.whole') return 'Whole card';
  if (key === 'task.group.cardShape.softHamiCore') return 'HAMi-core';
  if (key === 'task.group.cardShape.enpu') return 'ENPU';
  if (key === 'task.group.cardShape.soft') return 'Software slice';
  if (key === 'task.group.cardShape.migNamed') return `MIG ${params.profile}`;
  if (key === 'task.group.cardShape.migMultiple') return 'Multiple MIG';
  if (key === 'task.group.cardShape.migUnknown') return 'MIG (profile unknown)';
  if (key === 'task.group.cardShape.migPartialUnknown') return 'MIG (partial)';
  if (key === 'task.group.cardShape.templateNamed') return `vNPU ${params.template}`;
  if (key === 'task.group.cardShape.templateMultiple') return 'Multiple vNPU';
  if (key === 'task.group.cardShape.templateUnknown') return 'vNPU (name unknown)';
  if (key === 'task.group.cardShape.templatePartialUnknown') return 'vNPU (partial)';
  if (key === 'task.group.cardShape.mixed') return 'Mixed shapes';
  if (key === 'task.group.cardShape.partialUnknown') return 'Partial unknown';
  if (key === 'task.group.cardShape.unknown') return 'Shape unknown';
  return key;
};

test('collectPods reads authoritative backend pod peak totals and ignores released init memory', () => {
  const pods = collectPods([
    {
      podUid: 'pod-1',
      name: 'train-0',
      namespace: 'ml',
      nodeUid: 'n1',
      nodeName: 'gpu-1',
      ready: false,
      pending: false,
      status: 'error',
      statusDetail: { reason: 'CrashLoopBackOff' },
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 40, coresKnown: true, memoryMib: '4096' },
      containers: [
        {
          name: 'init-load', kind: 'init', status: 'closed', allocationState: 'released', detailSupported: false,
          devices: [{ id: 'GPU-0', allocatedMem: 8192 }],
        },
        {
          name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
          devices: [{ id: 'GPU-0', allocatedMem: 4096 }],
        },
        {
          name: 'sidecar-log', kind: 'sidecar', status: 'error', allocationState: 'unrequested', detailSupported: false,
          statusDetail: { reason: 'CrashLoopBackOff' },
        },
      ],
    },
  ]);

  const pod = pods.get('pod-1');
  assert.equal(pod.status, 'error');
  assert.equal(pod.memoryMiB, 4096);
  assert.equal(pod.cores, 40);
  assert.equal(pod.coresKnown, true);
  assert.deepEqual(pod.cardKeys, [cardKeyOf('n1', 'gpu-1', 'GPU-0')]);
  assert.equal(pod.containers.length, 3);
});

test('buildTopologyGraph handles multi-revision selection, collapsing, and card ordering', () => {
  const detail = {
    summary: { owner: { uid: 'dep-1', kind: 'Deployment', name: 'vllm' }, namespace: 'prod' },
    pods: [
      {
        podUid: 'p-new', name: 'vllm-new-0', nodeUid: 'n1', nodeName: 'node-1', ready: true, status: 'success',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-B', allocatedMem: 8192 }] }],
      },
      {
        podUid: 'p-old', name: 'vllm-old-0', nodeUid: 'n1', nodeName: 'node-1', ready: false, pending: true, status: 'pending',
        allocated: { hasAllocation: false },
        containers: [{
          name: 'vllm', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
          request: { resources: [{ name: 'nvidia.com/gpu', kind: 'count', value: '1', unit: '' }, { name: 'nvidia.com/gpumem', kind: 'memory', value: '8192', unit: 'MiB' }] },
        }],
      },
    ],
    groups: [
      { key: 'rev-old', kind: 'revision', name: 'vllm-old', imageTag: 'v0.6', newest: false, podUids: ['p-old'], pendingPods: 1 },
      { key: 'rev-new', kind: 'revision', name: 'vllm-new', imageTag: 'v0.7', newest: true, podUids: ['p-new'] },
    ],
    cards: [
      { deviceId: 'GPU-B', nodeUid: 'n1', nodeName: 'node-1', memoryMib: '8192', memoryTotalMib: '40960', cardMemoryMib: '12288', podUids: ['p-new'] },
    ],
  };

  const graph = buildTopologyGraph(detail);
  assert.equal(graph.groups[0].key, 'rev-new');
  assert.equal(graph.groups[0].readyCount, 1);
  assert.equal(graph.groups[1].key, 'rev-old');
  assert.equal(graph.groups[1].readyCount, 0);
  assert.equal(graph.groups[1].issue, true);
  assert.equal(groupTitle(graph.groups[0], 'vllm', t), 'v0.7');
  assert.equal(groupTitle({ kind: 'revision', name: 'vllm-7f8b', singleRevision: true }, 'vllm', t), 'Instances');
  assert.equal(requestText(graph.groups[1].members[0], t), 'Requests 1 GPU, 8 GiB');

  const cardId = `card:${cardKeyOf('n1', 'node-1', 'GPU-B')}`;
  const sel = selectTopology(graph, cardId);
  assert.equal(sel.active, true);
  assert.equal(sel.nodes.has('pod:p-new'), true);
  assert.equal(sel.nodes.has('pod:p-old'), false);
});

test('buildTopologyGraph enters compact mode above COMPACT_POD_THRESHOLD', () => {
  const pods = Array.from({ length: COMPACT_POD_THRESHOLD + 1 }, (_, i) => ({
    podUid: `p-${i}`,
    name: `worker-${i}`,
    nodeUid: 'n1',
    nodeName: 'node-1',
    ready: true,
    status: 'success',
    allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
    containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
  }));
  const graph = buildTopologyGraph({
    summary: { owner: { uid: 'sts-1', kind: 'StatefulSet', name: 'worker' } },
    pods,
    cards: [{ deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', memoryMib: '41984', podUids: pods.map((p) => p.podUid) }],
  });
  assert.equal(graph.compact, true);
  assert.equal(graph.groups[0].pods.length, 0);
  assert.equal(graph.groups[0].total, COMPACT_POD_THRESHOLD + 1);
});

test('collectPods deduplicates multi-card cardKeys across allocated containers and reads authoritative memoryMiB', () => {
  const pods = collectPods([
    {
      podUid: 'pod-multi',
      name: 'multi-0',
      namespace: 'ml',
      nodeUid: 'n1',
      nodeName: 'gpu-1',
      ready: false,
      pending: false,
      status: 'waiting',
      allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 3, computeCores: 60, coresKnown: true, memoryMib: '7168' },
      containers: [
        {
          name: 'sidecar-cache', kind: 'sidecar', status: 'success', allocationState: 'allocated', detailSupported: false,
          devices: [{ id: 'GPU-A', allocatedMem: 2048 }],
        },
        {
          name: 'init-loader', kind: 'init', status: 'waiting', allocationState: 'allocated', detailSupported: false,
          devices: [{ id: 'GPU-A', allocatedMem: 4096 }],
        },
        {
          name: 'main-app', kind: 'regular', status: 'waiting', allocationState: 'allocated', detailSupported: true,
          devices: [{ id: 'GPU-B', allocatedMem: 1024 }, { id: 'GPU-A', allocatedMem: 1024 }],
        },
      ],
    },
  ]);

  const pod = pods.get('pod-multi');
  assert.deepEqual(pod.cardKeys, [
    cardKeyOf('n1', 'gpu-1', 'GPU-A'),
    cardKeyOf('n1', 'gpu-1', 'GPU-B'),
  ]);
  assert.equal(pod.cardCount, 2);
  assert.equal(pod.vgpu, 3);
  assert.equal(pod.memoryMiB, 7168);

  const sharedCardPods = collectPods([
    {
      podUid: 'pod-shared-single',
      name: 'shared-0',
      namespace: 'ml',
      nodeUid: 'n1',
      nodeName: 'gpu-1',
      ready: true,
      pending: false,
      status: 'success',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 2, computeCores: 50, coresKnown: true, memoryMib: '4096' },
      containers: [
        { name: 'a', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 2048 }] },
        { name: 'b', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 2048 }] },
      ],
    },
  ]);
  assert.equal(sharedCardPods.get('pod-shared-single').cardCount, 1);
  assert.equal(sharedCardPods.get('pod-shared-single').vgpu, 2);
});

test('deriveCardAllocationShape strictly distinguishes uninterpreted empty shape from explicit unknown and handles all shapes', () => {
  // Uninterpreted vendor (Hygon/MLU/MetaX/AMD emits "") -> empty phrase so UI shows co-tenancy only.
  assert.equal(deriveCardAllocationShape([{ allocationShape: '' }]).kind, 'uninterpreted');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: '' }]), '', t), '');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([]), 'hami-core', t), '');

  // Explicit "unknown" -> "Shape unknown".
  assert.equal(deriveCardAllocationShape([{ allocationShape: 'unknown' }]).kind, 'unknown');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'unknown' }]), 'mig', t), 'Shape unknown');

  // Ascend ModeTemplate + ShapeWhole -> still "Whole card" regardless of card.mode.
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'whole' }]), 'template', t), 'Whole card');

  // Soft with hami-core vs other mode, plus ENPU.
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'soft' }]), 'hami-core', t), 'HAMi-core');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'soft' }]), '', t), 'Software slice');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'enpu' }]), 'enpu', t), 'ENPU');
  assert.equal(formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'enpu' }]), '', t), 'ENPU');

  // MIG & vNPU template variants.
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'mig', template: '1g.10gb' }]), 'mig', t),
    'MIG 1g.10gb',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([
      { allocationShape: 'mig', template: '1g.10gb' },
      { allocationShape: 'mig', template: '2g.20gb' },
    ]), 'mig', t),
    'Multiple MIG',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'mig', template: '' }]), 'mig', t),
    'MIG (profile unknown)',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([
      { allocationShape: 'mig', template: '1g.10gb' },
      { allocationShape: 'mig', template: '' },
    ]), 'mig', t),
    'MIG (partial)',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'template', template: 'vir04' }]), 'template', t),
    'vNPU vir04',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([
      { allocationShape: 'template', template: 'vir04' },
      { allocationShape: 'template', template: 'vir08' },
    ]), 'template', t),
    'Multiple vNPU',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'template', template: '' }]), 'template', t),
    'vNPU (name unknown)',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([
      { allocationShape: 'template', template: 'vir04' },
      { allocationShape: 'template', template: '' },
    ]), 'template', t),
    'vNPU (partial)',
  );

  // Mixed & partial unknown.
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'soft' }, { allocationShape: 'mig', template: '1g.10gb' }]), 'mig', t),
    'Mixed shapes',
  );
  assert.equal(
    formatCardShapePhrase(deriveCardAllocationShape([{ allocationShape: 'soft' }, { allocationShape: 'unknown' }]), 'hami-core', t),
    'Partial unknown',
  );
});

test('classifyCardCoTenancy covers all states accurately', () => {
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 0, otherWorkloadCountComplete: true, memoryMib: '8192', cardMemoryMib: '8192' }),
    { state: 'sole', count: 0 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 0, otherWorkloadCountComplete: true, memoryMib: '8192', cardMemoryMib: '16384' }),
    { state: 'verify', count: 0 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 1, otherWorkloadCountComplete: true, memoryMib: '8192', cardMemoryMib: '16384' }),
    { state: 'shared', count: 1 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 3, otherWorkloadCountComplete: true, memoryMib: '8192', cardMemoryMib: '32768' }),
    { state: 'shared', count: 3 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 1, otherWorkloadCountComplete: false, memoryMib: '8192', cardMemoryMib: '16384' }),
    { state: 'shared_at_least', count: 1 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ otherWorkloadCount: 0, otherWorkloadCountComplete: false, memoryMib: '8192', cardMemoryMib: '8192' }),
    { state: 'unknown', count: 0 },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ memoryMib: '8192', cardMemoryMib: '16384' }),
    { state: 'shared_memory', count: null },
  );
  assert.deepEqual(
    classifyCardCoTenancy({ memoryMib: '8192', cardMemoryMib: '8192' }),
    { state: 'unknown', count: null },
  );
});

test('summarizeWorkloadCards computes memory bars, unknown-capacity guard, over-allocation, and co-tenancy buckets', () => {
  const mixed = summarizeWorkloadCards([
    {
      id: 'card:0', model: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA',
      memoryMib: '49152', cardMemoryMib: '49152', memoryTotalMib: '81920',
      otherWorkloadCount: 0, otherWorkloadCountComplete: true,
    },
    {
      id: 'card:1', model: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA',
      memoryMib: '24576', cardMemoryMib: '57344', memoryTotalMib: '81920',
      otherWorkloadCount: 1, otherWorkloadCountComplete: true,
    },
  ]);
  assert.equal(mixed.cardCount, 2);
  assert.deepEqual(mixed.models, [{ model: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', count: 2 }]);
  assert.equal(mixed.memory.allCapacityKnown, true);
  assert.equal(mixed.memory.allAllocationsComplete, true);
  assert.equal(mixed.memory.allMemoryComplete, true);
  assert.equal(mixed.memory.overAllocated, false);
  assert.equal(mixed.memory.ownMiB, 73728);
  assert.equal(mixed.memory.otherMiB, 32768);
  assert.equal(mixed.memory.freeMiB, 57344);
  assert.equal(mixed.memory.ownPct, 45);
  assert.equal(mixed.memory.otherPct, 20);
  assert.equal(mixed.coTenancy.sole.length, 1);
  assert.equal(mixed.coTenancy.shared.length, 1);

  // Unknown capacity on any card suppresses misleading percentage bars.
  const partialCap = summarizeWorkloadCards([
    { id: 'c:0', model: 'Ascend 910B2', vendor: 'Ascend', memoryMib: '32768', cardMemoryMib: '32768', memoryTotalMib: '65536', otherWorkloadCount: 0, otherWorkloadCountComplete: true },
    { id: 'c:1', model: '', vendor: 'Hygon', memoryMib: '8192', cardMemoryMib: '8192', memoryTotalMib: '0', otherWorkloadCount: 0, otherWorkloadCountComplete: false },
  ]);
  assert.equal(partialCap.memory.allCapacityKnown, false);
  assert.equal(partialCap.memory.allAllocationsComplete, false);
  assert.equal(partialCap.memory.allMemoryComplete, false);

  // RBAC-limited co-tenancy (cardMemoryComplete: true, otherWorkloadCountComplete: false) keeps allMemoryComplete true.
  const rbacOnly = summarizeWorkloadCards([
    {
      id: 'c:rbac',
      model: 'A100',
      vendor: 'NVIDIA',
      memoryMib: '8192',
      cardMemoryMib: '24576',
      memoryTotalMib: '81920',
      otherWorkloadCount: 0,
      otherWorkloadCountComplete: false,
      cardMemoryComplete: true,
    },
  ]);
  assert.equal(rbacOnly.memory.allAllocationsComplete, false);
  assert.equal(rbacOnly.memory.allMemoryComplete, true);
  assert.equal(rbacOnly.memory.freeMiB, 57344);
  assert.equal(partialCap.memory.ownPct, 0);
  assert.deepEqual(partialCap.models.map((m) => m.model), ['', 'Ascend 910B2']);
  assert.equal(partialCap.coTenancy.sole.length, 1);
  assert.equal(partialCap.coTenancy.unknown.length, 1);

  // Over-allocation clamps bar scale to cardMiB and flags overAllocated.
  const over = summarizeWorkloadCards([
    { id: 'c:over', model: 'A100', vendor: 'NVIDIA', memoryMib: '32768', cardMemoryMib: '98304', memoryTotalMib: '81920', otherWorkloadCount: 0, otherWorkloadCountComplete: true },
  ]);
  assert.equal(over.memory.overAllocated, true);
  assert.equal(over.memory.freeMiB, 0);
  assert.ok(over.memory.ownPct + over.memory.otherPct <= 100);
  assert.equal(over.coTenancy.verify.length, 1);

  // Per-card free memory: one overcommitted card must not eat another card's free memory.
  const mixedOver = summarizeWorkloadCards([
    { id: 'c:over1', model: 'L4', vendor: 'NVIDIA', memoryMib: '20480', cardMemoryMib: '20480', memoryTotalMib: '16384', otherWorkloadCount: 0, otherWorkloadCountComplete: true },
    { id: 'c:free2', model: 'L4', vendor: 'NVIDIA', memoryMib: '8192', cardMemoryMib: '8192', memoryTotalMib: '16384', otherWorkloadCount: 0, otherWorkloadCountComplete: true },
  ]);
  assert.equal(mixedOver.memory.freeMiB, 8192);
  assert.ok(mixedOver.memory.ownPct + mixedOver.memory.otherPct < 100);
});

test('collectPods aggregates container restarts strictly from containers[].statusDetail even when pod.statusDetail is null', () => {
  const pods = collectPods([
    {
      podUid: 'rag-0',
      name: 'rag-0',
      namespace: 'ml',
      nodeUid: 'n1',
      nodeName: 'a100-1',
      ready: true,
      pending: false,
      status: 'success',
      statusDetail: null,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 30, coresKnown: true, memoryMib: '8192' },
      containers: [
        {
          name: 'retriever', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
          statusDetail: { containerState: 'Running', restartCount: 1, lastExitCode: 1 },
          devices: [{ id: 'GPU-0', allocationShape: 'soft', allocatedMem: 8192 }],
        },
        {
          name: 'envoy', kind: 'sidecar', status: 'success', allocationState: 'unrequested', detailSupported: false,
          statusDetail: { containerState: 'Running', restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
          devices: [],
        },
      ],
    },
  ]);

  const pod = pods.get('rag-0');
  assert.equal(pod.totalRestarts, 4);
  assert.equal(pod.hasOomRestart, true);
  assert.deepEqual(pod.restartedContainers.map((c) => c.name), ['envoy', 'retriever']);
});

test('summarizeRequestForPill and requestParts preserve memory_percentage, standalone core, and mixed raw resources', () => {
  assert.deepEqual(
    summarizeRequestForPill({
      resources: [
        { kind: 'count', value: 1 },
        { kind: 'core', value: 50, unit: '%' },
        { kind: 'memory_percentage', value: 40, unit: '%' },
      ],
    }),
    { cardCount: 1, compute: 50, memoryMiB: null, memoryPercent: 40, raw: [] },
  );
  assert.deepEqual(
    summarizeRequestForPill({
      resources: [
        { kind: 'count', value: 1 },
        { kind: 'raw', name: 'mthreads.com/vgpu-memory', value: '16Gi' },
      ],
    }),
    { cardCount: 1, compute: null, memoryMiB: null, memoryPercent: null, raw: ['mthreads.com/vgpu-memory: 16Gi'] },
  );
  assert.deepEqual(
    summarizeRequestForPill({ resources: [{ kind: 'core', value: 30, unit: '%' }] }),
    { cardCount: null, compute: 30, memoryMiB: null, memoryPercent: null, raw: [] },
  );
  assert.deepEqual(
    summarizeRequestForPill(null),
    { cardCount: null, compute: null, memoryMiB: null, memoryPercent: null, raw: [] },
  );
  assert.deepEqual(
    summarizeRequestForPill({ resources: [] }),
    { cardCount: null, compute: null, memoryMiB: null, memoryPercent: null, raw: [] },
  );

  assert.deepEqual(
    requestParts({ requestCount: 1, requestCores: 50, requestMemoryPercent: 40 }, t),
    ['1 GPU', '0.5 card-equiv compute', '40% memory'],
  );
  assert.deepEqual(
    requestParts({ requestCount: 1, requestRaw: ['mthreads.com/vgpu-memory: 16Gi'] }, t),
    ['1 GPU', 'mthreads.com/vgpu-memory: 16Gi'],
  );
  assert.deepEqual(requestParts({ requestCount: 1, requestCores: 50, requestMemoryMiB: 24576 }, t), ['1 GPU', '0.5 card-equiv compute', '24 GiB']);
  assert.deepEqual(requestParts({ requestCores: 30 }, t), ['0.3 card-equiv compute']);
  assert.deepEqual(requestParts(null, t), []);

  assert.deepEqual(
    summarizeRequestForPill({
      resources: [
        { kind: 'count', value: '2', unit: '' },
        { kind: 'core', value: '50', unit: '%' },
        { kind: 'memory', value: '4096', unit: 'MiB' },
      ],
    }),
    { cardCount: 2, compute: 100, memoryMiB: 8192, memoryPercent: null, raw: [] },
  );
  assert.deepEqual(
    summarizeRequestForPill({
      resources: [
        { kind: 'count', value: '1', unit: '' },
        { kind: 'core', value: '0', unit: '%' },
        { kind: 'memory_percentage', value: '25', unit: '%' },
      ],
    }),
    { cardCount: 1, compute: 0, memoryMiB: null, memoryPercent: 25, raw: [] },
  );
  assert.deepEqual(
    summarizeRequestForPill({
      resources: [{ kind: 'raw', name: 'rdma/hca', value: '1', unit: '' }],
    }),
    { cardCount: null, compute: null, memoryMiB: null, memoryPercent: null, raw: ['rdma/hca: 1'] },
  );
  // Multi-vendor heterogeneous container requests cannot be collapsed into one card/memory tuple,
  // so every resource degrades into explicit key-value entries instead of empty placeholders.
  assert.deepEqual(
    summarizeRequestForPill({
      resources: [
        { kind: 'memory', name: 'hygon.com/dcumem', value: '4096', unit: 'MiB', vendor: 'DCU' },
        { kind: 'count', name: 'hygon.com/dcunum', value: '1', unit: '', vendor: 'DCU' },
        { kind: 'count', name: 'nvidia.com/gpu', value: '2', unit: '', vendor: 'NVIDIA' },
        { kind: 'memory', name: 'nvidia.com/gpumem', value: '8192', unit: 'MiB', vendor: 'NVIDIA' },
      ],
    }),
    {
      cardCount: null,
      compute: null,
      memoryMiB: null,
      memoryPercent: null,
      raw: [
        'hygon.com/dcumem: 4 GiB',
        'hygon.com/dcunum: 1',
        'nvidia.com/gpu: 2',
        'nvidia.com/gpumem: 8 GiB',
      ],
    },
  );
});

test('getBarePod detects single-Pod workloads only', () => {
  const bare = buildTopologyGraph({
    summary: { owner: { uid: 'p1', kind: 'Pod', name: 'infer-0' } },
    pods: [{ podUid: 'p1', name: 'infer-0', ready: true, status: 'success', allocated: { hasAllocation: false }, containers: [] }],
  });
  assert.equal(getBarePod(bare)?.uid, 'p1');

  const deployment = buildTopologyGraph({
    summary: { owner: { uid: 'd1', kind: 'Deployment', name: 'infer' } },
    pods: [{ podUid: 'p1', name: 'infer-0', ready: true, status: 'success', allocated: { hasAllocation: false }, containers: [] }],
  });
  assert.equal(getBarePod(deployment), null);
});

test('collectPods takes peak across sequential init containers and sums concurrent regular/sidecar requests', () => {
  const pods = collectPods([
    {
      podUid: 'pending-init',
      name: 'pending-init-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        {
          name: 'init-prep',
          kind: 'init',
          status: 'pending',
          request: {
            resources: [
              { kind: 'count', value: '1', unit: '' },
              { kind: 'memory', value: '8192', unit: 'MiB' },
            ],
          },
        },
        {
          name: 'train',
          kind: 'regular',
          status: 'pending',
          request: {
            resources: [
              { kind: 'count', value: '1', unit: '' },
              { kind: 'memory', value: '4096', unit: 'MiB' },
            ],
          },
        },
      ],
    },
    {
      podUid: 'pending-sidecar',
      name: 'pending-sidecar-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        {
          name: 'sidecar',
          kind: 'sidecar',
          status: 'pending',
          request: {
            resources: [
              { kind: 'count', value: '1', unit: '' },
              { kind: 'memory', value: '2048', unit: 'MiB' },
            ],
          },
        },
        {
          name: 'serve',
          kind: 'regular',
          status: 'pending',
          request: {
            resources: [
              { kind: 'count', value: '1', unit: '' },
              { kind: 'memory', value: '4096', unit: 'MiB' },
            ],
          },
        },
      ],
    },
  ]);

  const initPod = pods.get('pending-init');
  assert.equal(initPod.requestCount, 1);
  assert.equal(initPod.requestMemoryMiB, 8192);
  assert.equal(requestText(initPod, t), 'Requests 1 GPU, 8 GiB');

  const sidecarPod = pods.get('pending-sidecar');
  assert.equal(sidecarPod.requestCount, 2);
  assert.equal(sidecarPod.requestMemoryMiB, 6144);
  assert.equal(requestText(sidecarPod, t), 'Requests 2 GPU, 6 GiB');
});

test('collectPods mirrors declaration-order sidecar + init request peak conservation', () => {
  const gpuReq = (count, mem) => ({
    resources: [
      { kind: 'count', value: String(count), unit: '' },
      { kind: 'memory', value: String(mem), unit: 'MiB' },
    ],
  });
  const pods = collectPods([
    {
      podUid: 'init-then-sidecar',
      name: 'init-then-sidecar-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'init-load', kind: 'init', status: 'pending', request: gpuReq(1, 8192) },
        { name: 'sidecar', kind: 'sidecar', status: 'pending', request: gpuReq(1, 2048) },
        { name: 'regular', kind: 'regular', status: 'pending', request: null },
      ],
    },
    {
      podUid: 'sidecar-then-init',
      name: 'sidecar-then-init-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'sidecar', kind: 'sidecar', status: 'pending', request: gpuReq(1, 2048) },
        { name: 'init-load', kind: 'init', status: 'pending', request: gpuReq(1, 8192) },
        { name: 'regular', kind: 'regular', status: 'pending', request: null },
      ],
    },
  ]);

  const initFirst = pods.get('init-then-sidecar');
  assert.equal(initFirst.requestCount, 1);
  assert.equal(initFirst.requestMemoryMiB, 8192);

  const sidecarFirst = pods.get('sidecar-then-init');
  assert.equal(sidecarFirst.requestCount, 2);
  assert.equal(sidecarFirst.requestMemoryMiB, 10240);
});

test('collectPods applies phase-peak max and concurrent sum to raw GPU resources per resource name', () => {
  const rawReq = (name, value) => ({
    resources: [{ kind: 'raw', name, value: String(value), unit: '' }],
  });
  const pods = collectPods([
    {
      podUid: 'raw-init-regular',
      name: 'raw-init-regular-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'init-prep', kind: 'init', status: 'pending', request: rawReq('amd.com/gpu', 8) },
        { name: 'main', kind: 'regular', status: 'pending', request: rawReq('amd.com/gpu', 1) },
      ],
    },
    {
      podUid: 'raw-sidecar-init',
      name: 'raw-sidecar-init-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'sidecar', kind: 'sidecar', status: 'pending', request: rawReq('amd.com/gpu', 2) },
        { name: 'init-prep', kind: 'init', status: 'pending', request: rawReq('amd.com/gpu', 4) },
        { name: 'main', kind: 'regular', status: 'pending', request: rawReq('amd.com/gpu', 1) },
      ],
    },
  ]);

  assert.deepEqual(pods.get('raw-init-regular').requestRaw, ['amd.com/gpu: 8']);
  assert.deepEqual(pods.get('raw-sidecar-init').requestRaw, ['amd.com/gpu: 6']);
});

test('isCardMemoryComplete prioritizes cardMemoryComplete over otherWorkloadCountComplete', () => {
  assert.equal(isCardMemoryComplete({ cardMemoryComplete: true, otherWorkloadCountComplete: false }), true);
  assert.equal(isCardMemoryComplete({ cardMemoryComplete: false, otherWorkloadCountComplete: true }), false);
  assert.equal(isCardMemoryComplete({ otherWorkloadCountComplete: false }), false);
  assert.equal(isCardMemoryComplete({ otherWorkloadCountComplete: true }), true);
  assert.equal(isCardMemoryComplete({}), true);
});

test('own card memory distinguishes whole-card zero placeholder from real soft-quota zero and partial co-tenants', () => {
  assert.equal(hasUnknownWholeMemoryDevice([{ allocationShape: 'whole', allocatedMem: 0 }]), true);
  assert.equal(hasUnknownWholeMemoryDevice([{ allocationShape: 'soft', allocatedMem: 0 }]), false);
  assert.equal(hasUnknownWholeMemoryDevice([{ allocationShape: 'whole', allocatedMem: 8192 }]), false);

  const graph = buildTopologyGraph({
    summary: { owner: { uid: 'pod-mx', kind: 'Pod', name: 'mx-native' } },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['p-mx', 'p-soft0', 'p-partial-other'] }],
    pods: [
      {
        podUid: 'p-mx',
        name: 'mx-native',
        nodeUid: 'n1',
        nodeName: 'metax-0',
        ready: true,
        pending: false,
        status: 'success',
        allocated: { hasAllocation: true, cardCount: 1, memoryMib: '0', coresKnown: true, computeCores: 100 },
        containers: [{ name: 'w', allocationState: 'allocated', devices: [{ id: 'MX-0', allocationShape: 'whole', allocatedMem: 0 }] }],
      },
      {
        podUid: 'p-soft0',
        name: 'soft-zero',
        nodeUid: 'n2',
        nodeName: 'gpu-0',
        ready: true,
        pending: false,
        status: 'success',
        allocated: { hasAllocation: true, cardCount: 1, memoryMib: '0', coresKnown: true, computeCores: 20 },
        containers: [{ name: 'w', allocationState: 'allocated', devices: [{ id: 'GPU-0', allocationShape: 'soft', allocatedMem: 0 }] }],
      },
      {
        podUid: 'p-partial-other',
        name: 'partial-other',
        nodeUid: 'n3',
        nodeName: 'gpu-1',
        ready: true,
        pending: false,
        status: 'success',
        allocated: { hasAllocation: true, cardCount: 1, memoryMib: '8192', coresKnown: true, computeCores: 20 },
        containers: [{ name: 'w', allocationState: 'allocated', devices: [{ id: 'GPU-1', allocationShape: 'soft', allocatedMem: 8192 }] }],
      },
    ],
    cards: [
      { deviceId: 'MX-0', nodeUid: 'n1', nodeName: 'metax-0', memoryMib: '0', cardMemoryMib: '0', memoryTotalMib: '65536', cardMemoryComplete: false },
      { deviceId: 'GPU-0', nodeUid: 'n2', nodeName: 'gpu-0', memoryMib: '0', cardMemoryMib: '0', memoryTotalMib: '65536', cardMemoryComplete: true },
      { deviceId: 'GPU-1', nodeUid: 'n3', nodeName: 'gpu-1', memoryMib: '8192', cardMemoryMib: '8192', memoryTotalMib: '65536', cardMemoryComplete: false },
    ],
  });
  const byId = Object.fromEntries(graph.cards.map((c) => [c.deviceId, c]));
  assert.equal(isOwnCardMemoryComplete(byId['MX-0']), false);
  assert.equal(isOwnCardMemoryComplete(byId['GPU-0']), true);
  assert.equal(isOwnCardMemoryComplete(byId['GPU-1']), true);
  assert.equal(summarizeWorkloadCards([byId['MX-0']]).memory.allOwnMemoryComplete, false);
  assert.equal(summarizeWorkloadCards([byId['GPU-0']]).memory.allOwnMemoryComplete, true);
  assert.equal(summarizeWorkloadCards([byId['GPU-1']]).memory.allOwnMemoryComplete, true);
  assert.equal(summarizeWorkloadCards([byId['GPU-1']]).memory.allMemoryComplete, false);
});

test('collectPods parses Kubernetes resource.Quantity strings in raw requests for phase max and concurrent sum', () => {
  const rawReq = (name, value) => ({
    resources: [{ kind: 'raw', name, value: String(value), unit: '' }],
  });
  const pods = collectPods([
    {
      podUid: 'qty-init-regular',
      name: 'qty-init-regular-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'init-prep', kind: 'init', status: 'pending', request: rawReq('example.com/gpu-memory', '1Gi') },
        { name: 'main', kind: 'regular', status: 'pending', request: rawReq('example.com/gpu-memory', '8Gi') },
      ],
    },
    {
      podUid: 'qty-concurrent',
      name: 'qty-concurrent-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        { name: 'a', kind: 'regular', status: 'pending', request: rawReq('example.com/gpu-memory', '2Gi') },
        { name: 'b', kind: 'regular', status: 'pending', request: rawReq('example.com/gpu-memory', '8Gi') },
      ],
    },
    {
      podUid: 'qty-mixed-binary-and-milli',
      name: 'qty-mixed-0',
      ready: false,
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [
        {
          name: 'a',
          kind: 'regular',
          status: 'pending',
          request: {
            resources: [
              { kind: 'raw', name: 'example.com/gpu-memory', value: '512Mi', unit: '' },
              { kind: 'raw', name: 'example.com/shares', value: '500m', unit: '' },
            ],
          },
        },
        {
          name: 'b',
          kind: 'regular',
          status: 'pending',
          request: {
            resources: [
              { kind: 'raw', name: 'example.com/gpu-memory', value: '1Gi', unit: '' },
              { kind: 'raw', name: 'example.com/shares', value: '500m', unit: '' },
            ],
          },
        },
      ],
    },
  ]);

  assert.deepEqual(pods.get('qty-init-regular').requestRaw, ['example.com/gpu-memory: 8Gi']);
  assert.deepEqual(pods.get('qty-concurrent').requestRaw, ['example.com/gpu-memory: 10Gi']);
  assert.deepEqual(pods.get('qty-mixed-binary-and-milli').requestRaw, [
    'example.com/gpu-memory: 1536Mi',
    'example.com/shares: 1000m',
  ]);
});

test('compactUnreadyCount computes unready running members in compact topology', () => {
  assert.equal(compactUnreadyCount({ total: 41, readyCount: 40, pendingCount: 0, abnormalCount: 0 }), 1);
  assert.equal(compactUnreadyCount({ total: 41, readyCount: 41, pendingCount: 0, abnormalCount: 0 }), 0);
  assert.equal(compactUnreadyCount({ total: 41, readyCount: 38, pendingCount: 2, abnormalCount: 1 }), 0);
  assert.equal(compactUnreadyCount({ total: 41, readyCount: 36, pendingCount: 2, abnormalCount: 1 }), 2);
  assert.equal(compactUnreadyCount({ total: 10, readyCount: 12, pendingCount: 0, abnormalCount: 0 }), 0);
});

test('splitPodDisplayName preserves prefix and distinguishing suffix without mutating full text', () => {
  const shortName = 'infer-0';
  assert.deepEqual(splitPodDisplayName(shortName), { head: shortName, tail: '' });
  assert.deepEqual(splitPodDisplayName('a'.repeat(14)), { head: 'a'.repeat(14), tail: '' });

  const podA = 'my-very-long-inference-deployment-7f8d9c4b6-b6jp5';
  const podB = 'my-very-long-inference-deployment-7f8d9c4b6-lzqdf';
  const splitA = splitPodDisplayName(podA);
  const splitB = splitPodDisplayName(podB);
  assert.equal(splitA.head, 'my-very-long-inference-deployment-7f8d9c4b6');
  assert.equal(splitA.tail, '-b6jp5');
  assert.equal(splitA.head + splitA.tail, podA);
  assert.equal(splitB.head, 'my-very-long-inference-deployment-7f8d9c4b6');
  assert.equal(splitB.tail, '-lzqdf');
  assert.equal(splitB.head + splitB.tail, podB);

  const noDashLong = 'verylongpodnamewithoutanydashes12345';
  const splitNoDash = splitPodDisplayName(noDashLong);
  assert.equal(splitNoDash.tail, 's12345');
  assert.equal(splitNoDash.head + splitNoDash.tail, noDashLong);
});

test('requestParts uses neutral card wording with real EN and ZH locales', () => {
  const tEn = createI18n({ legacy: false, locale: 'en', messages: { en, zh } }).global.t;
  const tZh = createI18n({ legacy: false, locale: 'zh', messages: { en, zh } }).global.t;

  assert.deepEqual(
    requestParts({ requestCount: 1, requestCores: 50, requestMemoryMiB: 8192 }, tEn),
    ['1 card', '0.5 card-equiv compute', '8 GiB'],
  );
  assert.deepEqual(
    requestParts({ requestCount: 2, requestCores: 50, requestMemoryMiB: 8192 }, tZh),
    ['2 卡', '0.5 卡等效算力', '8 GiB'],
  );
});

test('collectPods preserves terminating status even when raw.pending is true', () => {
  const pods = collectPods([
    {
      podUid: 'term-pend',
      name: 'term-pend-0',
      ready: false,
      pending: true,
      status: 'terminating',
      allocated: { hasAllocation: false },
      containers: [],
    },
  ]);
  assert.equal(pods.get('term-pend').status, 'terminating');
  assert.equal(pods.get('term-pend').pending, true);
});

test('buildTopologyGraph and compactUnreadyCount preserve unready Pod alongside ready NodeLost abnormal Pod', () => {
  const pods = [
    ...Array.from({ length: 39 }, (_, i) => ({
      podUid: `ok-${i}`,
      name: `worker-${i}`,
      nodeUid: 'n1',
      nodeName: 'node-1',
      ready: true,
      pending: false,
      status: 'success',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
    })),
    {
      podUid: 'node-lost',
      name: 'worker-39',
      nodeUid: 'n2',
      nodeName: 'node-lost',
      ready: true,
      pending: false,
      status: 'unknown',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'unknown', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-1', allocatedMem: 1024 }] }],
    },
    {
      podUid: 'unready-running',
      name: 'worker-40',
      nodeUid: 'n1',
      nodeName: 'node-1',
      ready: false,
      pending: false,
      status: 'success',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
    },
  ];
  const graph = buildTopologyGraph({
    summary: { owner: { uid: 'sts-nl', kind: 'StatefulSet', name: 'worker' } },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: pods.map((p) => p.podUid), pendingPods: 0, abnormalPods: 1 }],
    pods,
    cards: [{ deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', memoryMib: '40960', podUids: pods.map((p) => p.podUid) }],
  });
  assert.equal(graph.compact, true);
  assert.equal(graph.groups[0].readyCount, 40);
  assert.equal(graph.groups[0].abnormalCount, 1);
  assert.equal(graph.groups[0].unreadyCount, 1);
  assert.equal(compactUnreadyCount(graph.groups[0]), 1);
});

test('mergePodRawRequests sums compatible raw quantities across pods and preserves incompatible units separately', () => {
  const pods = collectPods([
    {
      podUid: 'p1',
      name: 'p1',
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [{
        name: 'worker',
        kind: 'regular',
        status: 'pending',
        request: {
          resources: [
            { kind: 'raw', name: 'amd.com/gpu', value: '2', unit: '' },
            { kind: 'raw', name: 'vendor.io/mem', value: '8', unit: 'GiB' },
          ],
        },
      }],
    },
    {
      podUid: 'p2',
      name: 'p2',
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [{
        name: 'worker',
        kind: 'regular',
        status: 'pending',
        request: {
          resources: [
            { kind: 'raw', name: 'amd.com/gpu', value: '3', unit: '' },
            { kind: 'raw', name: 'vendor.io/mem', value: '25', unit: '%' },
          ],
        },
      }],
    },
  ]);
  assert.deepEqual(mergePodRawRequests([...pods.values()]), [
    'amd.com/gpu: 5',
    'vendor.io/mem: 8 GiB',
    'vendor.io/mem: 25%',
  ]);

  // Multi-vendor heterogeneous pending pods contain per-card memory declarations (e.g. 2 GPUs x 8 GiB),
  // which are preserved per pod but must not be naively added across pods into misleading totals.
  const heteroRequest = {
    resources: [
      { kind: 'memory', name: 'hygon.com/dcumem', value: '4096', unit: 'MiB', vendor: 'DCU' },
      { kind: 'count', name: 'hygon.com/dcunum', value: '1', unit: '', vendor: 'DCU' },
      { kind: 'count', name: 'nvidia.com/gpu', value: '2', unit: '', vendor: 'NVIDIA' },
      { kind: 'memory', name: 'nvidia.com/gpumem', value: '8192', unit: 'MiB', vendor: 'NVIDIA' },
    ],
  };
  const heteroPods = collectPods([
    {
      podUid: 'h1',
      name: 'h1',
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [{ name: 'worker', kind: 'regular', status: 'pending', request: heteroRequest }],
    },
    {
      podUid: 'h2',
      name: 'h2',
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [{ name: 'worker', kind: 'regular', status: 'pending', request: heteroRequest }],
    },
  ]);
  const [h1, h2] = [...heteroPods.values()];
  assert.equal(h1.requestNonSummable, true);
  assert.deepEqual(h1.requestRaw, [
    'hygon.com/dcumem: 4 GiB',
    'hygon.com/dcunum: 1',
    'nvidia.com/gpu: 2',
    'nvidia.com/gpumem: 8 GiB',
  ]);
  assert.deepEqual(mergePodRawRequests([h1]), h1.requestRaw);
  assert.deepEqual(mergePodRawRequests([h1, h2]), []);
});

test('summarizePodRequestsForPill aggregates Pod scheduling requests with init/sidecar peak and raw resources', () => {
  assert.equal(summarizePodRequestsForPill([]), null);

  // Regular containers precede init/sidecar in SchedulingPod.requests, matching Kubernetes peak math.
  const peakPill = summarizePodRequestsForPill([
    {
      container: 'worker',
      containerKind: 'regular',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpucores', value: '25', unit: '%', kind: 'core', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem-percentage', value: '50', unit: '%', kind: 'memory_percentage', vendor: 'NVIDIA' },
      ],
    },
    {
      container: 'validator',
      containerKind: 'regular',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem', value: '8192', unit: 'MiB', kind: 'memory', vendor: 'NVIDIA' },
      ],
    },
    {
      container: 'sidecar-proxy',
      containerKind: 'sidecar',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem', value: '2048', unit: 'MiB', kind: 'memory', vendor: 'NVIDIA' },
      ],
    },
    {
      container: 'heavy-init',
      containerKind: 'init',
      resources: [
        { name: 'nvidia.com/gpu', value: '3', kind: 'count', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem', value: '4096', unit: 'MiB', kind: 'memory', vendor: 'NVIDIA' },
      ],
    },
  ]);
  assert.deepEqual(peakPill, {
    cardCount: 4, // max(init 3 + sidecar 1, regular 2 + sidecar 1)
    compute: 25,
    memoryMiB: 14336, // max(init 3*4096 + sidecar 2048 = 14336, regular 8192 + sidecar 2048 = 10240)
    memoryPercent: 50,
    raw: [],
  });

  // Raw-only custom vendor resources preserve exact keys and values without fabricating units.
  const rawOnly = summarizePodRequestsForPill([
    {
      container: 'worker-0',
      containerKind: 'regular',
      resources: [
        { name: 'metax-tech.com/sgpu', value: '1', unit: '', kind: 'raw' },
        { name: 'metax-tech.com/vmemory', value: '65', unit: '', kind: 'raw' },
      ],
    },
  ]);
  assert.deepEqual(rawOnly, {
    cardCount: null,
    compute: null,
    memoryMiB: null,
    memoryPercent: null,
    raw: ['metax-tech.com/sgpu: 1', 'metax-tech.com/vmemory: 65'],
  });

  // Single sidecar with structured card count + non-summable raw resource must not duplicate across peak and steady maps.
  const sidecarMixed = summarizePodRequestsForPill([
    {
      container: 'proxy',
      containerKind: 'sidecar',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'custom.io/accelerator', value: '2', unit: '', kind: 'raw' },
      ],
    },
  ]);
  assert.deepEqual(sidecarMixed, {
    cardCount: 1,
    compute: null,
    memoryMiB: null,
    memoryPercent: null,
    raw: ['custom.io/accelerator: 2'],
  });

  // Multiple regular containers with non-summable raw resources retain container-qualified declarations
  // alongside unrelated summable raw resources, while cross-Pod merge still refuses unsafe sums.
  const multiContainer = aggregatePodContainerRequests([
    {
      container: 'trainer-a',
      containerKind: 'regular',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'custom.io/accelerator', value: '2', unit: '', kind: 'raw' },
      ],
    },
    {
      container: 'trainer-b',
      containerKind: 'regular',
      resources: [
        { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
        { name: 'custom.io/accelerator', value: '2', unit: '', kind: 'raw' },
      ],
    },
    {
      container: 'helper',
      containerKind: 'regular',
      resources: [
        { name: 'custom.io/fpga', value: '1', unit: '', kind: 'raw' },
      ],
    },
  ]);
  assert.equal(multiContainer.requestCount, 2);
  assert.equal(multiContainer.requestNonSummable, true);
  assert.deepEqual(multiContainer.requestRaw, [
    'custom.io/fpga: 1',
    'trainer-a: custom.io/accelerator: 2',
    'trainer-b: custom.io/accelerator: 2',
  ]);
  assert.deepEqual(mergePodRawRequests([multiContainer]), multiContainer.requestRaw);
  assert.deepEqual(mergePodRawRequests([multiContainer, multiContainer]), []);
});

test('collectPods preserves backend hasUnconfirmed and falls back to bound requested_unobserved containers', () => {
  const pods = collectPods([
    {
      podUid: 'p-unconf',
      name: 'p-unconf',
      pending: false,
      status: 'success',
      allocated: { hasAllocation: false, hasUnconfirmed: true },
      containers: [{ name: 'app', kind: 'regular', allocationState: 'requested_unobserved' }],
    },
    {
      podUid: 'p-legacy-unconf',
      name: 'p-legacy-unconf',
      pending: false,
      status: 'success',
      allocated: { hasAllocation: false },
      containers: [{ name: 'app', kind: 'regular', allocationState: 'requested_unobserved' }],
    },
    {
      podUid: 'p-cpu',
      name: 'p-cpu',
      pending: false,
      status: 'success',
      allocated: { hasAllocation: false, hasUnconfirmed: false },
      containers: [{ name: 'app', kind: 'regular', allocationState: 'unrequested' }],
    },
    {
      podUid: 'p-pending',
      name: 'p-pending',
      pending: true,
      status: 'pending',
      allocated: { hasAllocation: false },
      containers: [{ name: 'app', kind: 'regular', allocationState: 'requested_unobserved' }],
    },
  ]);
  assert.equal(pods.get('p-unconf').hasUnconfirmed, true);
  assert.equal(pods.get('p-legacy-unconf').hasUnconfirmed, true);
  assert.equal(pods.get('p-cpu').hasUnconfirmed, false);
  assert.equal(pods.get('p-pending').hasUnconfirmed, false);
});
