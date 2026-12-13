import test from 'node:test';
import assert from 'node:assert/strict';
import { createI18n } from 'vue-i18n';

import en from '../../locales/en.js';
import zh from '../../locales/zh.js';
import {
  buildOptionListWithCounts,
  buildResourcePillData,
  buildWorkloadGroupLocation,
  decodeCardFacetValue,
  describePodResourceSummary,
  encodeCardFacetValue,
  formatComputeEquivalent,
  formatCreateTime,
  formatDeviceModeDisplay,
  formatMemoryGiB,
  getActiveAllocated,
  getAllocationStateKey,
  getResolutionNoteKey,
  memberIssueHint,
  partitionPodContainers,
  projectNamespaceAllocation,
  readClusterCapacity,
  renderResourceSummaryPill,
  resolveCardFacetActiveValue,
  resolveGroupDeviceNodeUid,
  workloadKindIcon,
} from './workload-group-display.mjs';

const tEnReal = createI18n({ legacy: false, locale: 'en', messages: { en, zh } }).global.t;
const tZhReal = createI18n({ legacy: false, locale: 'zh', messages: { en, zh } }).global.t;

const t = (key, params = {}, count) => {
  if (key === 'dashboard.acceleratorEquivalentUnit') return 'cards';
  if (key === 'task.group.pendingCount') return `${params.count} pending`;
  if (key === 'task.group.abnormalCount') return `${params.count} abnormal`;
  return tEnReal(key, params, count);
};

test('buildWorkloadGroupLocation includes optional deviceId and nodeUid scope', () => {
  assert.equal(buildWorkloadGroupLocation({ owner: { uid: '' } }), null);
  assert.deepEqual(
    buildWorkloadGroupLocation({ owner: { uid: 'dep-1' } }),
    { name: 'workload-group-detail', params: { uid: 'dep-1' } },
  );
  assert.deepEqual(
    buildWorkloadGroupLocation({ owner: { uid: 'dep-1' } }, { deviceId: 'GPU-0', nodeUid: 'n-1' }),
    { name: 'workload-group-detail', params: { uid: 'dep-1' }, query: { deviceId: 'GPU-0', nodeUid: 'n-1' } },
  );
});

test('formatMemoryGiB and formatComputeEquivalent handle protojson strings and unknown cores', () => {
  assert.equal(formatMemoryGiB('8192'), '8 GiB');
  assert.equal(formatMemoryGiB(0), '0 GiB');
  assert.equal(formatComputeEquivalent(50, true, t), '0.5 cards');
  assert.equal(formatComputeEquivalent(undefined, true, t), '0 cards');
  assert.equal(formatComputeEquivalent(undefined, false, t), '--');
});

test('formatCreateTime returns -- for empty or invalid timestamps without fabricating now', () => {
  assert.equal(formatCreateTime(''), '--');
  assert.equal(formatCreateTime(undefined), '--');
  assert.equal(formatCreateTime('not-a-timestamp'), '--');
  assert.match(formatCreateTime('2026-04-01T08:00:00Z'), /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/);
});

test('getActiveAllocated prefers scopedAllocated when deviceId filter is active', () => {
  const group = {
    allocated: { hasAllocation: true, cardCount: 2, memoryMib: '16384', coresKnown: true, computeCores: 100 },
    scopedAllocated: { hasAllocation: true, cardCount: 1, memoryMib: '8192', coresKnown: true, computeCores: 50 },
  };
  assert.equal(getActiveAllocated(group, { deviceId: 'GPU-0' }).memoryMib, '8192');
  assert.equal(getActiveAllocated(group, {}).memoryMib, '16384');
});

test('workloadKindIcon maps known AI frameworks by apiGroup/kind and falls back to kubernetes', () => {
  assert.equal(workloadKindIcon({ apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob' }), 'logo-pytorch');
  assert.equal(workloadKindIcon({ apiVersion: 'ray.io/v1', kind: 'RayService' }), 'logo-ray');
  assert.equal(workloadKindIcon({ apiVersion: 'serving.kserve.io/v1beta1', kind: 'InferenceService' }), 'logo-kserve');
  assert.equal(workloadKindIcon({ apiVersion: 'batch.volcano.sh/v1alpha1', kind: 'Job' }), 'logo-volcano');
  assert.equal(workloadKindIcon({ apiVersion: 'apps/v1', kind: 'Deployment' }), 'kubernetes');
});

test('readClusterCapacity parses protojson int64 strings and withholds invalid or absent dimensions', () => {
  assert.deepEqual(
    readClusterCapacity({ clusterCapacity: { memoryMib: '163840', computeCores: 200 } }),
    { memoryGiB: 160, compute: 2 },
  );
  assert.deepEqual(
    readClusterCapacity({ clusterCapacity: { memoryMib: '81920' } }),
    { memoryGiB: 80, compute: null },
  );
  assert.deepEqual(readClusterCapacity({}), { memoryGiB: null, compute: null });
});

test('partitionPodContainers keeps GPU, abnormal, and restarted CPU containers primary while collapsing clean CPU sidecars', () => {
  const { primary, collapsibleCpu } = partitionPodContainers([
    { name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', devices: [{ id: 'GPU-0' }] },
    { name: 'metrics', kind: 'sidecar', status: 'success', allocationState: 'unrequested', devices: [] },
    {
      name: 'envoy', kind: 'sidecar', status: 'success', allocationState: 'unrequested', devices: [],
      statusDetail: { containerState: 'Running', restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
    },
    { name: 'proxy', kind: 'sidecar', status: 'error', allocationState: 'unrequested', devices: [] },
    { name: 'prep', kind: 'init', status: 'closed', allocationState: 'released', devices: [] },
  ]);
  assert.deepEqual(primary.map((c) => c.name), ['vllm', 'envoy', 'proxy', 'prep']);
  assert.deepEqual(collapsibleCpu.map((c) => c.name), ['metrics']);

  const { primary: normalCompletedPrimary, collapsibleCpu: normalCompletedCpu } = partitionPodContainers([
    { name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', devices: [{ id: 'GPU-0' }] },
    {
      name: 'helper', kind: 'sidecar', status: 'success', allocationState: 'unrequested',
      statusDetail: { containerState: 'Running', restartCount: 0, lastTerminationReason: 'Completed' },
    },
  ]);
  assert.deepEqual(normalCompletedPrimary.map((c) => c.name), ['vllm']);
  assert.deepEqual(normalCompletedCpu.map((c) => c.name), ['helper']);

  const deviceOnly = partitionPodContainers([
    { name: 'edge', kind: 'regular', status: 'success', allocationState: 'unrequested', devices: [{ id: 'GPU-1' }] },
    { name: 'sidecar', kind: 'sidecar', status: 'success', allocationState: 'unrequested' },
  ]);
  assert.deepEqual(deviceOnly.primary.map((c) => c.name), ['edge']);
  assert.deepEqual(deviceOnly.collapsibleCpu.map((c) => c.name), ['sidecar']);

  const cpuOnly = partitionPodContainers([
    { name: 'head', kind: 'regular', status: 'success', allocationState: 'unrequested' },
  ]);
  assert.deepEqual(cpuOnly.primary.map((c) => c.name), ['head']);
  assert.deepEqual(cpuOnly.collapsibleCpu, []);
});

test('describePodResourceSummary handles pending, unallocated, and allocated pods as unified pills', () => {
  assert.deepEqual(
    describePodResourceSummary({ pending: true }, t),
    { kind: 'empty', text: 'Pending' },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: true, requestCount: 1 }, t),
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
    describePodResourceSummary({ pending: false, hasAllocation: false }, t),
    { kind: 'empty', text: 'No accelerator' },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: true, cardCount: 1, vgpu: 2, coresKnown: true, cores: 50, memoryMiB: 8192 }, t),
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
    describePodResourceSummary({ pending: false, hasAllocation: true, cardCount: 2, vgpu: 2, coresKnown: true, cores: 50, memoryMiB: 8192 }, t),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['2', '0.5', '8 GiB'],
        title: '2 cards, 0.5 card-equiv compute, 8 GiB memory',
      },
    },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: true, vgpu: 1, coresKnown: false, cores: null, memoryMiB: 16384 }, t),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', '--', '16 GiB'],
        title: '1 card, compute unknown, 16 GiB memory',
      },
    },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: true, cardCount: 1, coresKnown: true, cores: 100, memoryMiB: 0, memoryComplete: false }, t),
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
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: true, cardCount: 1, coresKnown: true, cores: 0, memoryMiB: 0, memoryComplete: true }, t),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['1', '0', '0 GiB'],
        title: '1 card, 0 card-equiv compute, 0 GiB memory',
      },
    },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: true, cardCount: 2, coresKnown: true, cores: 150, memoryMiB: 16384, memoryComplete: false }, t),
    {
      kind: 'pill',
      pill: {
        requested: false,
        rawOnly: false,
        segments: ['2', '1.5', '16 GiB'],
        title: '2 cards, 1.5 card-equiv compute, 16 GiB memory',
      },
    },
  );
});

test('buildResourcePillData and renderResourceSummaryPill handle soft-split, memory%, raw, and ZH tooltips', () => {
  const unlimitedPill = buildResourcePillData({
    requested: false,
    cardCount: 1,
    compute: null,
    computeUnlimited: true,
    memoryMiB: 32768,
  }, tZhReal);
  assert.deepEqual(unlimitedPill.segments, ['1', '未限制', '32 GiB']);
  assert.equal(unlimitedPill.title, '1 卡，算力不限制，32 GiB 显存');
  assert.equal(unlimitedPill.title.includes('\u00b7'), false);

  const pctAndRawPill = buildResourcePillData({
    requested: true,
    cardCount: 1,
    compute: 50,
    memoryPercent: 40,
    raw: ['mthreads.com/vgpu-memory: 16Gi'],
  }, tEnReal);
  assert.deepEqual(pctAndRawPill.segments, ['1', '0.5', '40%', 'mthreads.com/vgpu-memory: 16Gi']);
  assert.equal(
    pctAndRawPill.title,
    'Requested: 1 card, 0.5 card-equiv compute, 40% memory, mthreads.com/vgpu-memory: 16Gi',
  );
  const pctVNode = renderResourceSummaryPill(pctAndRawPill);
  assert.equal(pctVNode.props.class, 'task-gpu-cell task-gpu-cell--requested');
  assert.equal(pctVNode.props.title, pctAndRawPill.title);
  assert.equal(pctVNode.children[1].children.length, 4);

  const rawOnlyPill = buildResourcePillData({
    requested: true,
    raw: ['rdma/hca: 1'],
  }, tZhReal);
  assert.equal(rawOnlyPill.rawOnly, true);
  assert.deepEqual(rawOnlyPill.segments, ['rdma/hca: 1']);
  assert.equal(rawOnlyPill.title, '申请：rdma/hca: 1');

  const mixedMemPill = buildResourcePillData({
    requested: true,
    cardCount: 2,
    compute: 25,
    memoryMiB: 90000,
    memoryPercent: 50,
  }, tZhReal);
  assert.deepEqual(mixedMemPill.segments, ['2', '0.25', '87.89 GiB + 50%']);
  assert.equal(mixedMemPill.title, '申请：2 卡，0.25 卡等效算力，87.89 GiB 显存，50% 显存');

  const partialAllocZh = buildResourcePillData({
    requested: false,
    cardCount: 3,
    compute: 120,
    memoryMiB: 49152,
    pendingPods: 1,
  }, tZhReal);
  assert.equal(partialAllocZh.title, '已分配：3 卡，1.2 卡等效算力，48 GiB 显存（另有 1 个待调度 Pod 未计入）');

  const partialAllocEn = buildResourcePillData({
    requested: false,
    cardCount: 3,
    compute: 120,
    memoryMiB: 49152,
    pendingPods: 2,
  }, tEnReal);
  assert.equal(partialAllocEn.title, 'Allocated: 3 cards, 1.2 card-equiv compute, 48 GiB memory (2 pending Pods not included)');
});

test('resolution notes, allocation states, option lists, and member hints stay consistent', () => {
  assert.equal(getResolutionNoteKey('ray_lookup_off'), 'task.group.resolutionNote.rayLookupOff');
  assert.equal(getResolutionNoteKey('unexpected_note'), 'task.group.resolutionNote.generic');
  assert.equal(getAllocationStateKey('released'), 'task.group.allocationState.released');
  assert.equal(memberIssueHint({ status: 'degraded', pendingPods: 1, abnormalPods: 2 }, t), '1 pending, 2 abnormal');
  const opts = buildOptionListWithCounts({ prod: 3, dev: 1 }, 'staging', 'All');
  assert.deepEqual(opts.map((o) => [o.value, o.count]), [['', undefined], ['dev', 1], ['prod', 3], ['staging', 0]]);
});

test('formatDeviceModeDisplay strips redundant trailing mode suffix while keeping other modes intact', () => {
  assert.equal(formatDeviceModeDisplay(zh.card.splitMode['hami-core'], zh.task.group.deviceModeSuffix), 'HAMi-core');
  assert.equal(formatDeviceModeDisplay(zh.card.splitMode.mig, zh.task.group.deviceModeSuffix), 'MIG');
  assert.equal(formatDeviceModeDisplay(zh.card.splitMode.template, zh.task.group.deviceModeSuffix), '模板切分');

  assert.equal(formatDeviceModeDisplay(en.card.splitMode['hami-core'], en.task.group.deviceModeSuffix), 'HAMi-core');
  assert.equal(formatDeviceModeDisplay(en.card.splitMode.mig, en.task.group.deviceModeSuffix), 'MIG');
  assert.equal(formatDeviceModeDisplay(en.card.splitMode.template, en.task.group.deviceModeSuffix), 'Template split');

  // Shared card.splitMode.* keys remain untouched for standalone badges.
  assert.equal(zh.card.splitMode['hami-core'], 'HAMi-core');
  assert.equal(en.card.splitMode['hami-core'], 'HAMi-core');

  // Edge cases: empty input, standalone suffix, case-insensitivity, and word-boundary safety.
  assert.equal(formatDeviceModeDisplay('', zh.task.group.deviceModeSuffix), '');
  assert.equal(formatDeviceModeDisplay('模式', zh.task.group.deviceModeSuffix), '模式');
  assert.equal(formatDeviceModeDisplay('HAMi-core MODE', en.task.group.deviceModeSuffix), 'HAMi-core');
  assert.equal(formatDeviceModeDisplay('Commode', en.task.group.deviceModeSuffix), 'Commode');
});

test('workload group pluralization keys render cleanly with real vue-i18n', () => {
  const tZh = createI18n({ legacy: false, locale: 'zh', messages: { zh, en } }).global.t;
  const tEn = createI18n({ legacy: false, locale: 'en', messages: { zh, en } }).global.t;

  assert.equal(tEn('task.group.membersCount', { count: 1 }, 1), '1 member');
  assert.equal(tEn('task.group.membersCount', { count: 2 }, 2), '2 members');
  assert.equal(tZh('task.group.membersCount', { count: 2 }, 2), '2 成员');
  assert.equal(tEn('task.group.runningRestartsHeadline', { members: 1 }, 1), '1 running member restarted');
  assert.equal(tEn('task.group.runningRestartsHeadline', { members: 2 }, 2), '2 running members restarted');
  assert.equal(tZh('task.group.runningRestartsHeadline', { members: 1 }, 1), '1 个运行中成员曾重启');
});

test('resolveGroupDeviceNodeUid resolves nodeUid only when deviceId is active and unambiguous', () => {
  const cards = [
    { uuid: 'GPU-1', nodeName: 'node-1', nodeUid: 'uid-n1' },
    { uuid: 'GPU-shared', nodeName: 'node-1', nodeUid: 'uid-n1' },
    { uuid: 'GPU-shared', nodeName: 'node-2', nodeUid: 'uid-n2' },
  ];
  const nodes = [
    { name: 'node-1', uid: 'uid-n1' },
    { name: 'node-2', uid: 'uid-n2' },
    { name: 'node-3', uid: 'uid-n3' },
  ];
  const groupTwoNodes = { nodes: [{ name: 'node-1', uid: 'uid-n1' }, { name: 'node-2', uid: 'uid-n2' }] };
  const groupOneNode = { nodes: [{ name: 'node-2', uid: 'uid-n2' }] };

  // Inactive deviceId omits nodeUid even when nodeName is present.
  assert.equal(
    resolveGroupDeviceNodeUid(groupOneNode, { deviceId: '', nodeName: 'node-2', rawCards: cards, rawNodes: nodes }),
    '',
  );

  // Active deviceId + nodeName resolves from group.nodes, rawCards, or rawNodes.
  assert.equal(
    resolveGroupDeviceNodeUid(groupTwoNodes, { deviceId: 'GPU-shared', nodeName: 'node-2', rawCards: cards, rawNodes: nodes }),
    'uid-n2',
  );
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [] }, { deviceId: 'GPU-1', nodeName: 'node-1', rawCards: cards, rawNodes: nodes }),
    'uid-n1',
  );
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [] }, { deviceId: 'GPU-unknown', nodeName: 'node-3', rawCards: cards, rawNodes: nodes }),
    'uid-n3',
  );

  // Active deviceId without nodeName uses only unambiguous group.nodes (never infers uniqueness from rawCards).
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [] }, { deviceId: 'GPU-1', rawCards: cards, rawNodes: nodes }),
    '',
  );
  assert.equal(
    resolveGroupDeviceNodeUid(groupOneNode, { deviceId: 'GPU-shared', rawCards: cards, rawNodes: nodes }),
    'uid-n2',
  );
  assert.equal(
    resolveGroupDeviceNodeUid(groupTwoNodes, { deviceId: 'GPU-shared', rawCards: cards, rawNodes: nodes }),
    '',
  );
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [] }, { deviceId: 'GPU-shared', rawCards: cards, rawNodes: nodes }),
    '',
  );
});

test('projectNamespaceAllocation handles unconfirmed memory, unknown compute, missing capacity, and partial overcommit', () => {
  const shareFormat = new Intl.NumberFormat('en', { style: 'percent', maximumFractionDigits: 1 });
  const formatShare = (share) => shareFormat.format(share);

  // Unconfirmed memory with cluster capacity keeps unknown remainder without inequality symbols.
  const partialMem = projectNamespaceAllocation({
    entries: [
      { namespace: 'research', workloads: 2, memoryMib: '32768', memoryKnown: false },
      { namespace: 'zero-unknown', workloads: 1, memoryMib: '0', memoryKnown: false },
    ],
    metric: 'memory',
    capacity: 128,
    unit: 'GiB',
    formatShare,
  });
  assert.equal(partialMem.hasPartial, true);
  assert.equal(partialMem.unallocatedValue, 0);
  assert.equal(partialMem.unknownRemainderValue, 96);
  assert.equal(partialMem.footerKind, 'unknown');
  assert.equal(partialMem.centerPrimary, '25%');
  assert.equal(partialMem.centerSecondary, '32 / 128 GiB');
  assert.equal(partialMem.rows[0].valueDisplay, '32 GiB');
  assert.equal(partialMem.rows[0].shareDisplay, '25%');
  assert.equal(partialMem.rows[1].valueDisplay, '--');
  assert.equal(partialMem.rows[1].shareDisplay, '--');

  // Unknown compute hides unallocated free bar and exposes unknown remainder.
  const partialCompute = projectNamespaceAllocation({
    entries: [{ namespace: 'train', workloads: 1, computeCores: 100, coresKnown: false }],
    metric: 'compute',
    capacity: 4,
    unit: 'cards',
    formatShare,
  });
  assert.equal(partialCompute.footerKind, 'unknown');
  assert.equal(partialCompute.unallocatedValue, 0);
  assert.equal(partialCompute.unknownRemainderValue, 3);
  assert.equal(partialCompute.rows[0].valueDisplay, '1 cards');
  assert.equal(partialCompute.rows[0].shareDisplay, '25%');

  // Partial allocations hitting exact cluster capacity still signal unknown footer without a free slice.
  const fullPartial = projectNamespaceAllocation({
    entries: [{ namespace: 'full', workloads: 2, memoryMib: '131072', memoryKnown: false }],
    metric: 'memory',
    capacity: 128,
    unit: 'GiB',
    formatShare,
  });
  assert.equal(fullPartial.footerKind, 'unknown');
  assert.equal(fullPartial.unknownRemainderValue, 0);
  assert.equal(fullPartial.centerPrimary, '100%');

  // Missing cluster capacity with partial entries reports shares of known allocations for counted rows.
  const noCapacity = projectNamespaceAllocation({
    entries: [
      { namespace: 'research', workloads: 2, memoryMib: '32768', memoryKnown: true },
      { namespace: 'partial-ns', workloads: 1, memoryMib: '16384', memoryKnown: false },
      { namespace: 'zero-unknown', workloads: 1, memoryMib: '0', memoryKnown: false },
    ],
    metric: 'memory',
    capacity: null,
    unit: 'GiB',
    formatShare,
  });
  assert.equal(noCapacity.footerKind, 'fallback');
  assert.equal(noCapacity.hasPartial, true);
  assert.equal(noCapacity.centerPrimary, '48');
  assert.equal(noCapacity.centerSecondary, 'GiB');
  assert.equal(noCapacity.rows[0].shareDisplay, '66.7%');
  assert.equal(noCapacity.rows[1].shareDisplay, '33.3%');
  assert.equal(noCapacity.rows[2].valueDisplay, '--');
  assert.equal(noCapacity.rows[2].shareDisplay, '--');

  // Missing cluster capacity where nothing is counted keeps `--` and avoids fallback-share wording.
  const allUnknown = projectNamespaceAllocation({
    entries: [{ namespace: 'unknown-only', workloads: 1, computeCores: 0, coresKnown: false }],
    metric: 'compute',
    capacity: null,
    unit: 'cards',
    formatShare,
  });
  assert.equal(allUnknown.footerKind, 'unknown');
  assert.equal(allUnknown.centerPrimary, '--');
  assert.equal(allUnknown.rows[0].valueDisplay, '--');
  assert.equal(allUnknown.rows[0].shareDisplay, '--');

  // Partial overcommit reports clean excess and capacity-based row shares without clamping.
  const overcommitted = projectNamespaceAllocation({
    entries: [
      { namespace: 'burst', workloads: 2, memoryMib: '98304', memoryKnown: false },
      { namespace: 'serve', workloads: 1, memoryMib: '65536', memoryKnown: true },
    ],
    metric: 'memory',
    capacity: 128,
    unit: 'GiB',
    formatShare,
  });
  assert.equal(overcommitted.isOvercommitted, true);
  assert.equal(overcommitted.footerKind, 'over');
  assert.equal(overcommitted.overcommitAmountDisplay, '32 GiB');
  assert.equal(overcommitted.centerPrimary, '125%');
  assert.equal(overcommitted.rows[0].shareDisplay, '75%');
  assert.equal(overcommitted.rows[1].shareDisplay, '50%');
});

test('projectNamespaceAllocation uses exact fractional MIG compute totals without rounding drift or clamping real overcommit', () => {
  const shareFormat = new Intl.NumberFormat('en', { style: 'percent', maximumFractionDigits: 1 });
  const formatShare = (share) => shareFormat.format(share);

  // Two full 2g+2g+3g MIG cards across 6 namespaces: rounded ints sum to 202/200, exact sum is 2.0/2.0 (100%).
  const full223 = projectNamespaceAllocation({
    entries: [
      { namespace: 'ns-0a', workloads: 1, computeCores: 29, computeCoresExact: 200 / 7, coresKnown: true },
      { namespace: 'ns-0b', workloads: 1, computeCores: 29, computeCoresExact: 200 / 7, coresKnown: true },
      { namespace: 'ns-0c', workloads: 1, computeCores: 43, computeCoresExact: 300 / 7, coresKnown: true },
      { namespace: 'ns-1a', workloads: 1, computeCores: 29, computeCoresExact: 200 / 7, coresKnown: true },
      { namespace: 'ns-1b', workloads: 1, computeCores: 29, computeCoresExact: 200 / 7, coresKnown: true },
      { namespace: 'ns-1c', workloads: 1, computeCores: 43, computeCoresExact: 300 / 7, coresKnown: true },
    ],
    metric: 'compute',
    capacity: 2,
    unit: 'GPU',
    formatShare,
  });
  assert.equal(full223.isOvercommitted, false);
  assert.equal(full223.footerKind, null);
  assert.equal(full223.centerPrimary, '100%');
  assert.equal(full223.centerSecondary, '2 / 2 GPU');

  // Two full 7x1g MIG cards across 14 namespaces: rounded ints sum to 196/200, exact sum is 2.0/2.0 (100%).
  const full7x1 = projectNamespaceAllocation({
    entries: Array.from({ length: 14 }, (_, idx) => ({
      namespace: `ns-${idx}`,
      workloads: 1,
      computeCores: 14,
      computeCoresExact: 100 / 7,
      coresKnown: true,
    })),
    metric: 'compute',
    capacity: 2,
    unit: 'GPU',
    formatShare,
  });
  assert.equal(full7x1.isOvercommitted, false);
  assert.equal(full7x1.footerKind, null);
  assert.equal(full7x1.centerPrimary, '100%');
  assert.equal(full7x1.centerSecondary, '2 / 2 GPU');

  // Genuine overcommit remains unclamped.
  const realOver = projectNamespaceAllocation({
    entries: [
      { namespace: 'ns-a', workloads: 1, computeCores: 120, computeCoresExact: 120, coresKnown: true },
      { namespace: 'ns-b', workloads: 1, computeCores: 85, computeCoresExact: 85, coresKnown: true },
    ],
    metric: 'compute',
    capacity: 2,
    unit: 'GPU',
    formatShare,
  });
  assert.equal(realOver.isOvercommitted, true);
  assert.equal(realOver.footerKind, 'over');
  assert.equal(realOver.centerPrimary, '102.5%');

  // Allocated namespaces with no reportable compute (e.g. excluded MIG cards or unlimited soft quota)
  // report no_reportable_compute instead of claiming no accelerators are allocated.
  const noCompute = projectNamespaceAllocation({
    entries: [{ namespace: 'ml', workloads: 4, memoryMib: '39813', computeCores: 0, coresKnown: true, memoryKnown: true }],
    metric: 'compute',
    capacity: null,
    unit: 'GPU',
    formatShare,
  });
  assert.equal(noCompute.rows.length, 0);
  assert.equal(noCompute.emptyReason, 'no_reportable_compute');

  const trulyEmpty = projectNamespaceAllocation({
    entries: [],
    metric: 'compute',
    capacity: 2,
    unit: 'GPU',
    formatShare,
  });
  assert.equal(trulyEmpty.rows.length, 0);
  assert.equal(trulyEmpty.emptyReason, 'no_allocation');
});

test('describePodResourceSummary and resource pills distinguish unconfirmed allocations from no accelerator', () => {
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: false, hasUnconfirmed: true }, tEnReal),
    { kind: 'empty', text: 'Allocation unconfirmed' },
  );
  assert.deepEqual(
    describePodResourceSummary({ pending: false, hasAllocation: false, hasUnconfirmed: true }, tZhReal),
    { kind: 'empty', text: '分配未确认' },
  );

  const partialRes = describePodResourceSummary(
    { pending: false, hasAllocation: true, hasUnconfirmed: true, cardCount: 1, coresKnown: true, cores: 20, memoryMiB: 4096 },
    tEnReal,
  );
  assert.equal(partialRes.kind, 'pill');
  assert.equal(partialRes.pill.unconfirmed, true);
  assert.equal(
    partialRes.pill.title,
    'Allocated: 1 card, 0.2 card-equiv compute, 4 GiB memory (confirmed only; unconfirmed allocations exist)',
  );
  const partialVNode = renderResourceSummaryPill(partialRes.pill);
  assert.equal(partialVNode.props.class, 'task-gpu-cell task-gpu-cell--partial');
});

test('card facet option encoding separates identical device IDs across nodes while preserving legacy URLs', () => {
  const valA = encodeCardFacetValue('node-a', 'NPU-0');
  const valB = encodeCardFacetValue('node-b', 'NPU-0');
  assert.notEqual(valA, valB);
  assert.deepEqual(decodeCardFacetValue(valA), { nodeName: 'node-a', uuid: 'NPU-0' });
  assert.deepEqual(decodeCardFacetValue('NPU-0'), { nodeName: '', uuid: 'NPU-0' });

  assert.equal(resolveCardFacetActiveValue('node-a', 'NPU-0'), valA);
  assert.equal(resolveCardFacetActiveValue('node-b', 'NPU-0'), valB);
  // Legacy bare deviceId URL stays cross-node and never infers a single node from registered inventory.
  assert.equal(resolveCardFacetActiveValue('', 'NPU-0'), 'NPU-0');
  assert.notEqual(resolveCardFacetActiveValue('', 'NPU-0'), valA);
  assert.notEqual(resolveCardFacetActiveValue('', 'NPU-0'), valB);
  assert.equal(resolveCardFacetActiveValue('', 'GPU-unique'), 'GPU-unique');

  // Detail nodeUid resolution uses explicit nodeName when present, and keeps legacy bare URLs
  // cross-node when a workload spans multiple nodes even if only one node is currently registered.
  const multiNodeGroup = {
    nodes: [
      { name: 'node-a', uid: 'uid-a' },
      { name: 'node-b', uid: 'uid-b' },
    ],
  };
  const onlyNodeBRegistered = [{ nodeName: 'node-b', nodeUid: 'uid-b', uuid: 'NPU-0' }];
  assert.equal(
    resolveGroupDeviceNodeUid(multiNodeGroup, { deviceId: 'NPU-0', nodeName: 'node-b', rawCards: onlyNodeBRegistered }),
    'uid-b',
  );
  assert.equal(
    resolveGroupDeviceNodeUid(multiNodeGroup, { deviceId: 'NPU-0', nodeName: '', rawCards: onlyNodeBRegistered }),
    '',
  );
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [{ name: 'node-b', uid: 'uid-b' }] }, { deviceId: 'NPU-0', nodeName: '', rawCards: onlyNodeBRegistered }),
    'uid-b',
  );
  assert.equal(
    resolveGroupDeviceNodeUid({ nodes: [{ name: 'node-b', uid: '' }] }, { deviceId: 'NPU-0', nodeName: '', rawCards: onlyNodeBRegistered }),
    '',
  );
  // If a multi-node workload has another node with an unconfirmed/empty UID (e.g. after node recreate),
  // a legacy bare deviceId URL must keep cross-node scope rather than auto-scoping to the remaining UID.
  const multiNodeWithEmptyUid = {
    nodes: [
      { name: 'node-a', uid: 'uid-a' },
      { name: 'node-b', uid: '' },
    ],
  };
  assert.equal(
    resolveGroupDeviceNodeUid(multiNodeWithEmptyUid, { deviceId: 'NPU-0', nodeName: '', rawCards: onlyNodeBRegistered }),
    '',
  );
  assert.equal(
    resolveGroupDeviceNodeUid(multiNodeWithEmptyUid, { deviceId: 'NPU-0', nodeName: 'node-a', rawCards: onlyNodeBRegistered }),
    'uid-a',
  );
  assert.equal(
    resolveGroupDeviceNodeUid(multiNodeWithEmptyUid, { deviceId: 'NPU-0', nodeName: 'node-b', rawCards: onlyNodeBRegistered }),
    'uid-b',
  );
});
