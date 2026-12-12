import test from 'node:test';
import assert from 'node:assert/strict';

import {
  buildActiveAlert,
  buildCardModeFact,
  buildContainerDeviceSummary,
  buildContainerResourceDisplay,
  buildContainerRestartTokens,
  buildCoTenancySegments,
  buildHeaderMetaItems,
  buildPlacementNodes,
  hasAcceleratorRequest,
  shortDeviceId,
  shortImage,
} from './workload-inspector.mjs';

const t = (key, params = {}, count) => {
  if (key === 'task.group.createdAt') return `created ${params.time}`;
  if (key === 'task.group.readyRatio') return `${params.ready}/${params.total} ready`;
  if (key === 'task.group.pendingCount') return `${params.count} pending`;
  if (key === 'task.group.abnormalCount') return `${params.count} abnormal`;
  if (key === 'task.group.cardsCount') return `${params.count} GPU`;
  if (key === 'task.group.computeEquivalent') return `${params.value} card-equiv compute`;
  if (key === 'task.group.memoryPercent') return `${params.value}% memory`;
  if (key === 'task.group.resourceSummaryCards') return count === 1 ? `${params.count} card` : `${params.count} cards`;
  if (key === 'task.group.resourceSummaryComputeUnknown') return 'compute unknown';
  if (key === 'task.group.resourceSummaryComputeUnlimited') return 'compute unlimited';
  if (key === 'common.notLimited') return 'Not limited';
  if (key === 'task.group.resourceSummaryMemory') return `${params.value} memory`;
  if (key === 'task.group.resourceSummaryMemoryUnknown') return 'memory unknown';
  if (key === 'task.group.resourceSummaryRequested') return `Requested: ${params.value}`;
  if (key === 'task.group.listSeparator') return ', ';
  if (key === 'task.group.deviceModeSuffix') return 'mode';
  if (key === 'card.splitMode.hami-core') return 'HAMi-core';
  if (key === 'card.splitMode.mig') return 'MIG';
  if (key === 'card.splitMode.template') return 'Template split';
  if (key === 'task.group.cardShape.softHamiCore') return 'HAMi-core';
  if (key === 'task.group.cardShape.migNamed') return `MIG ${params.profile}`;
  if (key === 'task.group.cardShape.whole') return 'Whole card';
  if (key === 'task.group.coTenancySole') return 'Sole';
  if (key === 'task.group.coTenancyShared') return 'Shared';
  if (key === 'task.group.coTenancyVerify') return 'Verify';
  if (key === 'task.group.coTenancyUnknown') return 'Unknown';
  if (key === 'task.group.coTenancyOtherCount') return `(${params.count} other)`;
  if (key === 'task.group.coTenancyOtherAtLeast') return `(${params.count} confirmed other)`;
  if (key === 'task.group.coTenancyOtherMoreHint') return 'additional workloads may share this GPU';
  if (key === 'task.group.inspectScheduling') return 'Check scheduling';
  if (key === 'task.group.inspectPending') return 'Locate pending';
  if (key === 'task.group.schedulingResourceNamesHint') return 'Configure Helm scheduling.resourceNames for accelerator feedback.';
  if (key === 'task.group.inspectAbnormal') return 'Locate issue';
  if (key === 'task.group.locateMember') return 'Locate member';
  if (key === 'task.group.openContainer') return 'Container details';
  if (key === 'task.group.runningRestartsHeadline') return `${params.members} running restarted`;
  if (key === 'task.group.totalRestartsShort') return `${params.count} total`;
  if (key === 'task.group.runningRestartsOomSuffix') return `${params.count} OOMKilled`;
  if (key === 'task.group.podRecoveredHeadline') return 'Running container restarted';
  if (key === 'task.group.restartsShort') return `${params.count} restarts`;
  if (key === 'task.group.inlineExitCode') return `exit ${params.code}`;
  if (key === 'task.group.moreContainers') return `+${params.count} more`;
  if (key === 'task.group.oomCgroupNote') return 'cgroup OOM note';
  if (key === 'task.group.allocationState.released') return 'Released';
  if (key === 'task.group.noGpu') return 'No accelerator';
  if (key === 'scheduling.containerKind.init') return 'init';
  if (key === 'scheduling.containerKind.sidecar') return 'sidecar';
  if (key === 'scheduling.waitedFor') return `waited ${params.duration}`;
  if (key === 'scheduling.duration.minutes') return `${params.count}m`;
  if (key === 'scheduling.reason.memory') return 'Insufficient GPU memory';
  if (key === 'task.statusInfo.reason.crashLoop') return 'CrashLooping';
  if (key === 'task.statusInfo.restartCount') return 'Restart count';
  if (key === 'task.statusInfo.lastExitCode') return 'Last exit code';
  return key;
};

test('shortImage strips registry host only when three or more segments start with a host', () => {
  assert.equal(shortImage('nvcr.io/nvidia/vllm:v0.7'), 'nvidia/vllm:v0.7');
  assert.equal(shortImage('localhost:5000/team/app:1'), 'team/app:1');
  assert.equal(shortImage('nginx:1.27'), 'nginx:1.27');
  assert.equal(shortImage('library/ubuntu:24.04'), 'library/ubuntu:24.04');
  assert.equal(shortImage(''), '');
});

test('shortDeviceId truncates long UUIDs cleanly while preserving short IDs', () => {
  assert.equal(shortDeviceId('GPU-12345678-abcd-ef01'), 'GPU-1234\u2026d-ef01');
  assert.equal(shortDeviceId('GPU-0'), 'GPU-0');
});

test('buildHeaderMetaItems builds metadata for root, revision group, and pod', () => {
  const rootMeta = buildHeaderMetaItems({
    kind: 'root',
    summary: { owner: { kind: 'Deployment' }, namespace: 'ml', createTime: '2026-04-01T08:00:00Z' },
  }, t);
  assert.equal(rootMeta[0].text, 'Deployment / ml');
  assert.match(rootMeta[1].text, /^created \d{4}-\d{2}-\d{2}/);

  const groupMeta = buildHeaderMetaItems({
    kind: 'group',
    kindLabel: 'Revision',
    group: { kind: 'revision', singleRevision: false, name: 'vllm-7f8b', readyCount: 1, total: 3, pendingCount: 1, abnormalCount: 1 },
  }, t);
  assert.deepEqual(groupMeta.map((i) => [i.key, i.tone]), [
    ['kind', undefined],
    ['rev', undefined],
    ['ready', undefined],
    ['pending', 'warning'],
    ['abnormal', 'danger'],
  ]);

  const podMeta = buildHeaderMetaItems({
    kind: 'pod',
    kindLabel: 'Pod',
    pod: { createTime: '' },
  }, t);
  assert.deepEqual(podMeta, [{ key: 'kind', text: 'Pod' }]);
});

test('buildCardModeFact suppresses redundant mode suffix while keeping distinct secondary mode', () => {
  assert.deepEqual(
    buildCardModeFact({ mode: 'hami-core', shapeInfo: { kind: 'soft' } }, null, t),
    { primary: 'HAMi-core', secondary: '', icon: 'split-hami-core' },
  );
  assert.deepEqual(
    buildCardModeFact({ mode: 'mig', shapeInfo: { kind: 'mig', profiles: ['1g.10gb'], someMissing: false } }, null, t),
    { primary: 'MIG 1g.10gb', secondary: '', icon: 'split-partition' },
  );
  assert.deepEqual(
    buildCardModeFact({ mode: 'template', shapeInfo: { kind: 'whole' } }, null, t),
    { primary: 'Whole card', secondary: 'Template split', icon: 'split-partition' },
  );
});

test('buildPlacementNodes shows table only for multi-node, GPU+CPU split, or intra-workload shared cards', () => {
  const singleNodeUnshared = buildPlacementNodes(
    { nodes: [{ uid: 'n1', name: 'gpu-1' }] },
    {
      cards: [{ nodeUid: 'n1', nodeName: 'gpu-1', memoryMib: '8192', podUids: ['p1'] }],
      groups: [{ members: [{ uid: 'p1', nodeUid: 'n1', nodeName: 'gpu-1', cardKeys: ['n1|GPU-0'] }] }],
    },
  );
  assert.deepEqual(singleNodeUnshared, []);

  const sharedSingleNode = buildPlacementNodes(
    { nodes: [{ uid: 'n1', name: 'gpu-1' }] },
    {
      cards: [{ nodeUid: 'n1', nodeName: 'gpu-1', memoryMib: '16384', podUids: ['p1', 'p2'] }],
      groups: [{
        members: [
          { uid: 'p1', nodeUid: 'n1', nodeName: 'gpu-1', cardKeys: ['n1|GPU-0'] },
          { uid: 'p2', nodeUid: 'n1', nodeName: 'gpu-1', cardKeys: ['n1|GPU-0'] },
        ],
      }],
    },
  );
  assert.equal(sharedSingleNode.length, 1);
  assert.equal(sharedSingleNode[0].sharedByOwnPods, true);
  assert.equal(sharedSingleNode[0].memMiB, 16384);

  const gpuPlusCpuSplit = buildPlacementNodes(
    { nodes: [{ uid: 'n1', name: 'gpu-1' }, { uid: 'n2', name: 'cpu-1' }] },
    {
      cards: [{ nodeUid: 'n1', nodeName: 'gpu-1', memoryMib: '8192', podUids: ['p1'] }],
      groups: [{
        members: [
          { uid: 'p1', nodeUid: 'n1', nodeName: 'gpu-1', cardKeys: ['n1|GPU-0'] },
          { uid: 'p2', nodeUid: 'n2', nodeName: 'cpu-1', cardKeys: [] },
        ],
      }],
    },
  );
  assert.equal(gpuPlusCpuSplit.length, 2);
  assert.equal(gpuPlusCpuSplit[1].cardCount, 0);
  assert.equal(gpuPlusCpuSplit[1].podCount, 1);

  const mixedCompleteness = buildPlacementNodes(
    {
      nodes: [
        { uid: 'mx-0', name: 'mx-node-0' },
        { uid: 'nv-1', name: 'nv-node-1' },
        { uid: 'soft-2', name: 'soft-node-2' },
        { uid: 'shared-3', name: 'shared-node-3' },
      ],
    },
    {
      cards: [
        { nodeUid: 'mx-0', nodeName: 'mx-node-0', memoryMib: '0', ownMemoryComplete: false, cardMemoryComplete: false, podUids: ['p0'] },
        { nodeUid: 'nv-1', nodeName: 'nv-node-1', memoryMib: '16384', ownMemoryComplete: true, cardMemoryComplete: true, podUids: ['p1'] },
        { nodeUid: 'soft-2', nodeName: 'soft-node-2', memoryMib: '0', ownMemoryComplete: true, cardMemoryComplete: true, podUids: ['p2'] },
        { nodeUid: 'shared-3', nodeName: 'shared-node-3', memoryMib: '16384', ownMemoryComplete: true, cardMemoryComplete: false, podUids: ['p3'] },
      ],
      groups: [{
        members: [
          { uid: 'p0', nodeUid: 'mx-0', nodeName: 'mx-node-0', cardKeys: ['mx-0|mx-0'] },
          { uid: 'p1', nodeUid: 'nv-1', nodeName: 'nv-node-1', cardKeys: ['nv-1|gpu-1'] },
          { uid: 'p2', nodeUid: 'soft-2', nodeName: 'soft-node-2', cardKeys: ['soft-2|gpu-2'] },
          { uid: 'p3', nodeUid: 'shared-3', nodeName: 'shared-node-3', cardKeys: ['shared-3|gpu-3'] },
        ],
      }],
    },
  );
  assert.deepEqual(
    mixedCompleteness.map((n) => [n.name, n.memMiB, n.ownMemoryComplete]),
    [
      ['mx-node-0', 0, false],
      ['nv-node-1', 16384, true],
      ['soft-node-2', 0, true],
      ['shared-node-3', 16384, true],
    ],
  );
});

test('buildCoTenancySegments maps sole, shared, verify, and unknown buckets with clickable cardIds', () => {
  const segs = buildCoTenancySegments({
    coTenancy: {
      sole: [{ id: 'card:0' }],
      shared: [{ id: 'card:1', coTenancy: { state: 'shared', count: 2 } }],
      verify: [{ id: 'card:2' }],
      unknown: [{ id: 'card:3' }],
    },
  }, t);
  assert.deepEqual(segs.map((s) => [s.key, s.count, s.extra, s.cardId, s.tooltip]), [
    ['sole', 1, '', '', 'Sole 1'],
    ['shared', 1, '(2 other)', 'card:1', 'Shared 1 (2 other)'],
    ['verify', 1, '', 'card:2', 'Verify 1'],
    ['unknown', 1, '', '', 'Unknown 1'],
  ]);

  const partialShared = buildCoTenancySegments({
    coTenancy: {
      sole: [],
      shared: [{ id: 'card:9', coTenancy: { state: 'shared_at_least', count: 2 } }],
      verify: [],
      unknown: [],
    },
  }, t);
  assert.equal(partialShared[0].extra, '(2 confirmed other)');
  assert.equal(partialShared[0].tooltip, 'Shared 1 (2 confirmed other), additional workloads may share this GPU');

  const multiCardShared = buildCoTenancySegments({
    coTenancy: {
      sole: [],
      shared: [
        { id: 'card:1', coTenancy: { state: 'shared', count: 2 } },
        { id: 'card:2', coTenancy: { state: 'shared_at_least', count: 1 } },
      ],
      verify: [],
      unknown: [],
    },
  }, t);
  assert.equal(multiCardShared[0].count, 2);
  assert.equal(multiCardShared[0].extra, '');
  assert.equal(multiCardShared[0].tooltip, 'Shared 2');
});

test('buildActiveAlert returns purely declarative action descriptors for root and pod alerts', () => {
  const pendingPod = {
    id: 'pod:p1',
    uid: 'p1',
    name: 'vllm-0',
    pending: true,
    status: 'pending',
    requestCount: 1,
    requestMemoryMiB: 8192,
    scheduling: { createdAt: '2026-04-01T08:00:00Z', schedulerName: 'hami-scheduler', reasonCodes: ['CardInsufficientMemory'] },
    containers: [],
  };
  const runningPod = {
    id: 'pod:p2',
    uid: 'p2',
    name: 'vllm-1',
    pending: false,
    status: 'success',
    totalRestarts: 2,
    hasOomRestart: true,
    restartedContainers: [{
      name: 'envoy', kind: 'sidecar', status: 'success',
      statusDetail: { containerState: 'Running', restartCount: 2, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
    }],
    containers: [{ name: 'main' }, { name: 'envoy' }],
  };

  const rootPending = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'vllm' } }, groups: [{ kind: 'all', members: [pendingPod, runningPod] }] },
  }, t);
  assert.deepEqual(rootPending.action, { kind: 'open-scheduling', pod: pendingPod });
  assert.equal(rootPending.actionLabel, 'Check scheduling');
  assert.deepEqual(rootPending.target, { prefix: '', name: 'vllm-0', selectId: 'pod:p1' });

  const rootRecovery = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'vllm' } }, groups: [{ kind: 'all', members: [runningPod] }] },
  }, t);
  assert.equal(rootRecovery.kind, 'recovery');
  assert.deepEqual(rootRecovery.action, { kind: 'select', selectId: 'pod:p2' });
  assert.equal(rootRecovery.facts[1].tone, 'danger');

  const singleAbnormalPod = {
    id: 'pod:err',
    uid: 'err',
    name: 'job-0',
    pending: false,
    status: 'error',
    representativeContainer: 'trainer',
    containers: [{
      name: 'trainer',
      kind: 'regular',
      status: 'error',
      detailSupported: true,
      statusDetail: { reason: 'CrashLoopBackOff', lastTerminationReason: 'OOMKilled', lastExitCode: 137, restartCount: 3 },
    }],
  };
  const rootAbnormal = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'job' } }, groups: [{ kind: 'all', members: [singleAbnormalPod] }] },
  }, t);
  assert.equal(rootAbnormal.kind, 'abnormal');
  assert.equal(rootAbnormal.note, 'cgroup OOM note');
  assert.deepEqual(rootAbnormal.action, {
    kind: 'route',
    to: { name: 'workload-detail', params: { podUid: 'err', container: 'trainer' } },
  });

  const podPending = buildActiveAlert({ kind: 'pod' }, {
    graph: { groups: [] },
    pod: pendingPod,
    now: Date.parse('2026-04-01T08:05:00Z'),
  }, t);
  assert.deepEqual(podPending.action, { kind: 'open-scheduling', pod: pendingPod });
  assert.equal(podPending.facts[0].text, 'waited 5m');

  const podRecovered = buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: runningPod }, t);
  assert.equal(podRecovered.kind, 'recovery');
  assert.equal(podRecovered.tone, 'danger');
  assert.equal(podRecovered.containerLabel, 'envoy (sidecar)');
  assert.equal(podRecovered.note, 'cgroup OOM note');
  assert.equal(podRecovered.action, null);

  const closedPodWithRestarts = { ...runningPod, status: 'closed' };
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'job' }, status: 'closed' }, groups: [{ kind: 'all', members: [runningPod] }] },
    }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'job' }, status: 'success' }, groups: [{ kind: 'all', members: [closedPodWithRestarts] }] },
    }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: closedPodWithRestarts }, t),
    null,
  );

  const waitingPod = {
    ...runningPod,
    status: 'waiting',
    restartedContainers: [{
      name: 'envoy', kind: 'sidecar', status: 'waiting',
      statusDetail: { containerState: 'Waiting', reason: 'ContainerCreating', restartCount: 1 },
    }],
  };
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'dep' }, status: 'waiting' }, groups: [{ kind: 'all', members: [waitingPod] }] },
    }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: waitingPod }, t),
    null,
  );

  const terminatingPod = {
    ...runningPod,
    status: 'terminating',
    restartedContainers: [{
      name: 'envoy', kind: 'sidecar', status: 'terminating',
      statusDetail: { containerState: 'Terminated', restartCount: 2, lastTerminationReason: 'OOMKilled' },
    }],
  };
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'dep' }, status: 'terminating' }, groups: [{ kind: 'all', members: [terminatingPod] }] },
    }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: terminatingPod }, t),
    null,
  );

  // A running Pod whose restarted container is currently Waiting or Terminated (not Running) also suppresses the running-restart alert.
  const podWithNonRunningRestartedCtr = {
    ...runningPod,
    status: 'success',
    restartedContainers: [{
      name: 'init-prep', kind: 'init', status: 'closed',
      statusDetail: { containerState: 'Terminated', restartCount: 1, lastTerminationReason: 'Error' },
    }],
  };
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'dep' }, status: 'success' }, groups: [{ kind: 'all', members: [podWithNonRunningRestartedCtr] }] },
    }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: podWithNonRunningRestartedCtr }, t),
    null,
  );
});

test('container helpers build restart tokens, device summaries, and resource display', () => {
  assert.deepEqual(
    buildContainerRestartTokens({
      statusDetail: { restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
    }, t),
    [
      { key: 'restarts', text: '3 restarts', tone: 'warning' },
      { key: 'reason', text: 'OOMKilled', tone: 'danger' },
      { key: 'exit', text: 'exit 137', tone: 'muted' },
    ],
  );

  assert.deepEqual(
    buildContainerDeviceSummary({
      allocationState: 'allocated',
      devices: [{ id: 'GPU-12345678-abcd-ef01' }, { id: 'GPU-12345678-abcd-ef01' }],
    }, 2, 2, t),
    { label: 'GPU-1234\u2026d-ef01', title: 'GPU-12345678-abcd-ef01' },
  );
  assert.equal(
    buildContainerDeviceSummary({ allocationState: 'allocated', devices: [{ id: 'GPU-0' }] }, 1, 2, t),
    null,
  );

  assert.deepEqual(
    buildContainerResourceDisplay(
      { allocationState: 'allocated', detailSupported: true, allocatedCores: 50, allocatedMem: 8192 },
      { containers: [{}] },
      true,
      t,
    ),
    { kind: 'action', text: 'Container details' },
  );
  assert.deepEqual(
    buildContainerResourceDisplay(
      {
        allocationState: 'allocated',
        detailSupported: false,
        devices: [{ id: 'GPU-0' }, { id: 'GPU-0' }],
        allocatedCoresKnown: true,
        allocatedCores: 50,
        allocatedMem: 8192,
      },
      { containers: [{}, {}] },
      false,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', '0.5', '8 GiB'],
        title: '1 card, 0.5 card-equiv compute, 8 GiB memory',
      },
    },
  );
  assert.deepEqual(
    buildContainerResourceDisplay(
      { allocationState: 'allocated', detailSupported: false, allocatedCoresKnown: false, allocatedCores: 0, allocatedMem: 16384 },
      { containers: [{}, {}] },
      false,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['--', '--', '16 GiB'],
        title: 'compute unknown, 16 GiB memory',
      },
    },
  );
  assert.deepEqual(
    buildContainerResourceDisplay(
      { allocationState: 'requested_unobserved', request: { resources: [{ kind: 'count', value: '1' }] } },
      { pending: true, containers: [{}] },
      true,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: true,
        rawOnly: false,
        segments: ['1', '--', '--'],
        title: 'Requested: 1 card, compute unknown, memory unknown',
      },
    },
  );
  assert.deepEqual(
    buildContainerResourceDisplay(
      { allocationState: 'requested_unobserved', request: { resources: [{ kind: 'raw', name: 'rdma/hca', value: '1' }] } },
      { pending: true, containers: [{}] },
      true,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: true,
        rawOnly: true,
        segments: ['rdma/hca: 1'],
        title: 'Requested: rdma/hca: 1',
      },
    },
  );
  assert.deepEqual(
    buildContainerResourceDisplay({ allocationState: 'released' }, { containers: [{}, {}] }, false, t),
    { kind: 'muted', text: 'Released' },
  );
  // Known-zero soft allocation renders "Not limited" instead of 0 compute.
  assert.deepEqual(
    buildContainerResourceDisplay(
      {
        allocationState: 'allocated',
        allocatedCoresKnown: true,
        allocatedCores: 0,
        allocatedMem: 8192,
        devices: [
          { id: 'GPU-0', allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: true, allocatedMem: 8192 },
        ],
      },
      { containers: [{}, {}] },
      false,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', 'Not limited', '8 GiB'],
        title: '1 card, compute unlimited, 8 GiB memory',
      },
    },
  );
  // Unknown compute on soft allocation stays unknown ("--"), never "Not limited".
  assert.deepEqual(
    buildContainerResourceDisplay(
      {
        allocationState: 'allocated',
        allocatedCoresKnown: false,
        allocatedCores: 0,
        allocatedMem: 8192,
        devices: [
          { id: 'GPU-0', allocationShape: 'soft', allocatedCores: 0, allocatedCoresKnown: false, allocatedMem: 8192 },
        ],
      },
      { containers: [{}, {}] },
      false,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', '--', '8 GiB'],
        title: '1 card, compute unknown, 8 GiB memory',
      },
    },
  );
  // Whole-card native allocations with isolated placeholder memory display "--" instead of "0 GiB".
  assert.deepEqual(
    buildContainerResourceDisplay(
      {
        allocationState: 'allocated',
        allocatedCoresKnown: true,
        allocatedCores: 100,
        allocatedMem: 0,
        devices: [
          { id: 'mx-node-metax-0', allocationShape: 'whole', allocatedCores: 100, allocatedCoresKnown: true, allocatedMem: 0 },
        ],
      },
      { containers: [{}, {}] },
      false,
      t,
    ),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', '1', '--'],
        title: '1 card, 1 card-equiv compute, memory unknown',
      },
    },
  );
});

test('buildActiveAlert preserves and merges raw resource requests across multiple pending Pods', () => {
  const p1 = {
    id: 'pod:p1',
    uid: 'p1',
    name: 'amd-worker-0',
    pending: true,
    status: 'pending',
    requestCount: 0,
    requestMemoryMiB: 0,
    requestCores: 0,
    requestMemoryPercent: 0,
    requestRaw: ['amd.com/gpu: 2', 'vendor.io/slice: 1 slices'],
    scheduling: null,
    containers: [],
  };
  const p2 = {
    id: 'pod:p2',
    uid: 'p2',
    name: 'amd-worker-1',
    pending: true,
    status: 'pending',
    requestCount: 0,
    requestMemoryMiB: 0,
    requestCores: 0,
    requestMemoryPercent: 0,
    requestRaw: ['amd.com/gpu: 2', 'vendor.io/slice: 50%'],
    scheduling: null,
    containers: [],
  };
  const alert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'amd-job' } }, groups: [{ kind: 'all', members: [p1, p2] }] },
  }, t);
  assert.deepEqual(alert.chips, ['amd.com/gpu: 4', 'vendor.io/slice: 1 slices', 'vendor.io/slice: 50%']);
});

test('hasAcceleratorRequest detects count, memory, cores, requestHasCores, memoryPercent, and raw requests', () => {
  assert.equal(hasAcceleratorRequest(null), false);
  assert.equal(hasAcceleratorRequest({}), false);
  assert.equal(hasAcceleratorRequest({ requestCount: 0, requestMemoryMiB: 0, requestHasCores: false, requestCores: 0, requestMemoryPercent: 0, requestRaw: [] }), false);
  assert.equal(hasAcceleratorRequest({ requestCount: 1 }), true);
  assert.equal(hasAcceleratorRequest({ requestMemoryMiB: 8192 }), true);
  assert.equal(hasAcceleratorRequest({ requestHasCores: true, requestCores: 0 }), true);
  assert.equal(hasAcceleratorRequest({ requestCores: 25 }), true);
  assert.equal(hasAcceleratorRequest({ requestMemoryPercent: 40 }), true);
  assert.equal(hasAcceleratorRequest({ requestRaw: ['huawei.com/Ascend910: 1'] }), true);
});

test('buildActiveAlert attaches scheduling.resourceNames hint only when accelerator-requesting pending Pod lacks scheduling', () => {
  const npuPendingNoSched = {
    id: 'pod:npu',
    uid: 'npu',
    name: 'ascend-train-0',
    pending: true,
    status: 'pending',
    requestHasCores: true,
    requestRaw: ['huawei.com/Ascend910: 1'],
    scheduling: null,
    containers: [],
  };
  const cpuPendingNoSched = {
    id: 'pod:cpu',
    uid: 'cpu',
    name: 'mpi-launcher-0',
    pending: true,
    status: 'pending',
    requestCount: 0,
    requestMemoryMiB: 0,
    requestHasCores: false,
    requestCores: 0,
    requestMemoryPercent: 0,
    requestRaw: [],
    scheduling: null,
    containers: [],
  };

  const podNpuAlert = buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: npuPendingNoSched }, t);
  assert.equal(podNpuAlert.note, 'Configure Helm scheduling.resourceNames for accelerator feedback.');
  assert.equal(podNpuAlert.action, null);

  const rootNpuAlert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'ascend-train' } }, groups: [{ kind: 'all', members: [npuPendingNoSched] }] },
  }, t);
  assert.equal(rootNpuAlert.note, 'Configure Helm scheduling.resourceNames for accelerator feedback.');

  const rootMixedPendingAlert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'mixed' } }, groups: [{ kind: 'all', members: [cpuPendingNoSched, npuPendingNoSched] }] },
  }, t);
  assert.equal(rootMixedPendingAlert.note, 'Configure Helm scheduling.resourceNames for accelerator feedback.');

  const podCpuAlert = buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: cpuPendingNoSched }, t);
  assert.equal(podCpuAlert.note, '');

  const rootCpuAlert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'mpi-allreduce' } }, groups: [{ kind: 'all', members: [cpuPendingNoSched] }] },
  }, t);
  assert.equal(rootCpuAlert.note, '');
});

test('Round 1.5/2 resourceNames hint handles memory-only Ascend, terminating unbound, and active amd/nvidia unbound requests', () => {
  // 1. Memory-only Ascend request (no count) -> triggers hint.
  const ascendMemoryOnlyPod = {
    id: 'pod:ascend-mem',
    uid: 'ascend-mem',
    name: 'ascend-mem-0',
    pending: true,
    status: 'pending',
    requestMemoryMiB: 16384,
    scheduling: null,
    containers: [{
      name: 'worker',
      kind: 'regular',
      status: 'pending',
      request: {
        resources: [{ name: 'huawei.com/Ascend910B3-memory', kind: 'memory', value: '16384', unit: 'MiB' }],
      },
    }],
  };
  assert.equal(hasAcceleratorRequest(ascendMemoryOnlyPod), true);
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: ascendMemoryOnlyPod }, t).note,
    'Configure Helm scheduling.resourceNames for accelerator feedback.',
  );
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'ascend-mem' } }, groups: [{ kind: 'all', members: [ascendMemoryOnlyPod] }] },
    }, t).note,
    'Configure Helm scheduling.resourceNames for accelerator feedback.',
  );

  // 2. Terminating unbound Pod with nvidia.com/gpu -> pod alert is null and root alert has NO hint.
  const terminatingUnboundPod = {
    id: 'pod:term',
    uid: 'term',
    name: 'term-0',
    pending: true,
    status: 'terminating',
    requestCount: 1,
    scheduling: null,
    containers: [{
      name: 'worker',
      kind: 'regular',
      status: 'terminating',
      request: {
        resources: [{ name: 'nvidia.com/gpu', kind: 'count', value: '1', unit: '' }],
      },
    }],
  };
  assert.equal(
    buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: terminatingUnboundPod }, t),
    null,
  );
  assert.equal(
    buildActiveAlert({ kind: 'root' }, {
      graph: { root: { owner: { name: 'term' } }, groups: [{ kind: 'all', members: [terminatingUnboundPod] }] },
    }, t).note,
    '',
  );

  // 3. Active unbound nvidia.com/gpu and amd.com/gpu requests with scheduling: null -> trigger hint.
  for (const resourceName of ['nvidia.com/gpu', 'amd.com/gpu']) {
    const unboundPod = {
      id: `pod:${resourceName}`,
      uid: resourceName,
      name: `unbound-${resourceName}-0`,
      pending: true,
      status: 'pending',
      requestCount: 1,
      scheduling: null,
      containers: [{
        name: 'worker',
        kind: 'regular',
        status: 'pending',
        request: {
          resources: [{ name: resourceName, kind: 'count', value: '1', unit: '' }],
        },
      }],
    };
    assert.equal(hasAcceleratorRequest(unboundPod), true);
    assert.equal(
      buildActiveAlert({ kind: 'pod' }, { graph: { groups: [] }, pod: unboundPod }, t).note,
      'Configure Helm scheduling.resourceNames for accelerator feedback.',
    );
    assert.equal(
      buildActiveAlert({ kind: 'root' }, {
        graph: { root: { owner: { name: 'unbound' } }, groups: [{ kind: 'all', members: [unboundPod] }] },
      }, t).note,
      'Configure Helm scheduling.resourceNames for accelerator feedback.',
    );
  }

  // 4. Multi-Pod heterogeneous pending workload omits cross-Pod chips rather than adding per-card memory.
  const heteroMembers = ['mix-0', 'mix-1'].map((name) => ({
    id: `pod:${name}`,
    uid: name,
    name,
    pending: true,
    status: 'pending',
    requestCount: 0,
    requestMemoryMiB: 0,
    requestCores: 0,
    requestMemoryPercent: 0,
    requestNonSummable: true,
    requestRaw: ['hygon.com/dcumem: 4 GiB', 'hygon.com/dcunum: 1', 'nvidia.com/gpu: 2', 'nvidia.com/gpumem: 8 GiB'],
    containers: [],
  }));
  const heteroRootAlert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'mix' } }, groups: [{ kind: 'all', members: heteroMembers }] },
  }, t);
  assert.deepEqual(heteroRootAlert.chips, []);
  const singleHeteroAlert = buildActiveAlert({ kind: 'root' }, {
    graph: { root: { owner: { name: 'mix' } }, groups: [{ kind: 'all', members: [heteroMembers[0]] }] },
  }, t);
  assert.deepEqual(singleHeteroAlert.chips, heteroMembers[0].requestRaw);
});
