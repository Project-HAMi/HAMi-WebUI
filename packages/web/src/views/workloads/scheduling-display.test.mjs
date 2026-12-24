import assert from 'node:assert/strict';
import test from 'node:test';
import english from '../../locales/en.js';
import chinese from '../../locales/zh.js';
import {
  SCHEDULING_REASON_ICONS, describeSchedulingConstraints, formatSchedulingAgo, formatSchedulingDuration,
  formatSchedulingPlainSummary, formatSchedulingRequestEvidence, formatSchedulingResource, formatSchedulingWait,
  formatToleration, getSchedulingBreakdownView, getSchedulingChecks, getSchedulingDetailError,
  getSchedulingDiagnosticStage, getSchedulingNextLink, getSchedulingPrimaryHint, getSchedulingReasons,
  getSchedulingRequestTiles, getSchedulingStageLabelKey, getWorkloadRequestTotals, getSchedulingSummary,
  hasImplicitMemoryRequest, schedulingIdentity, shouldAutoExpandConstraints, shouldAutoExpandRecords, tokenizeJSON,
} from './scheduling-display.mjs';

const en = english.scheduling;
const zh = chinese.scheduling;
let language = zh;
const t = (key, params = {}, plural) => {
  const raw = key.split('.').slice(1).reduce((value, part) => value?.[part], language);
  assert.equal(typeof raw, 'string', `Missing translation: ${key}`);
  let text = raw;
  if (text.includes(' | ')) {
    const parts = text.split(' | ');
    const choice = plural ?? params.count;
    text = choice === 1 ? parts[0] : parts[1];
  }
  return text.replace(/\{(\w+)\}/g, (_, name) => params[name]);
};

test('bound Pod clears historical capacity reasons and suggested capacity actions', () => {
  const pod = { nodeName: 'node-a', stage: 'waiting', reasonCodes: ['CardInsufficientMemory'], allocatedContainers: ['main'] };
  assert.equal(getSchedulingSummary(pod, t), zh.boundSummary);
  assert.deepEqual(getSchedulingChecks(pod, t), []);
});

test('node assignment without the selected container allocation is not successful HAMi allocation', () => {
  const pod = { nodeName: 'node-a', stage: 'bound', schedulerName: 'default-scheduler', allocatedContainers: ['other'], reasonCodes: ['CardInsufficientMemory'] };
  assert.equal(getSchedulingSummary(pod, t, 'main'), zh.noAllocation);
  assert.deepEqual(getSchedulingChecks(pod, t, 'main'), [zh.check.allocation]);
  assert.equal(getSchedulingSummary(pod, t, 'other'), zh.boundSummary);
  assert.deepEqual(getSchedulingChecks(pod, t, 'other'), []);
  assert.equal(getSchedulingSummary({ stage: 'waiting', reasonCodes: ['PVCNotFound'] }, t), zh.reason.pvcMissing);
});

test('gates, terminal and incomplete assignment never become GPU shortage conclusions', () => {
  for (const stage of ['gated', 'terminating', 'finished', 'unknown']) {
    assert.equal(getSchedulingSummary({ stage, reasonCodes: ['CardInsufficientMemory'] }, t), zh.stageSummary[stage]);
  }
  assert.equal(getSchedulingSummary({ stage: 'finished', nodeName: 'node-a' }, t), zh.stageSummary.finished);
  assert.equal(getSchedulingSummary({ stage: 'terminating', nodeName: 'node-a' }, t), zh.stageSummary.terminating);
});

test('known GPU and host memory constraints remain distinct in both languages', () => {
  for (const locale of ['zh', 'en']) {
    language = locale === 'zh' ? zh : en;
    const gpu = getSchedulingSummary({ reasonCodes: ['CardInsufficientMemory'] }, t);
    const host = getSchedulingSummary({ reasonCodes: ['InsufficientHostMemory'] }, t);
    assert.notEqual(gpu, host);
    assert.match(gpu, /GPU/);
    assert.match(host, locale === 'zh' ? /主机内存/ : /host memory/);
  }
  language = zh;
});

test('compute and memory shortages lead to specific per-GPU allocation checks', () => {
  for (const messages of [zh, en]) {
    language = messages;
    const compute = { stage: 'waiting', reasonCodes: ['CardInsufficientCore'] };
    const memory = { stage: 'waiting', reasonCodes: ['CardInsufficientMemory'] };
    assert.equal(getSchedulingSummary(compute, t), messages.reason.core);
    assert.equal(getSchedulingSummary(memory, t), messages.reason.memory);
    assert.deepEqual(getSchedulingChecks(compute, t), [messages.check.compute]);
    assert.deepEqual(getSchedulingChecks(memory, t), [messages.check.memory]);
    assert.deepEqual(getSchedulingChecks({ stage: 'waiting', reasonCodes: ['CardComputeUnitsExhausted'] }, t), [messages.check.compute]);
  }
  language = zh;
});

test('paused scheduling directs the creator to prerequisites instead of old capacity feedback', () => {
  const pod = { stage: 'gated', reasonCodes: ['CardInsufficientMemory'], schedulerName: 'default-scheduler' };
  assert.equal(getSchedulingSummary(pod, t), '调度已暂缓');
  assert.deepEqual(getSchedulingChecks(pod, t), [zh.check.gates]);
  assert.doesNotMatch(getSchedulingChecks(pod, t)[0], /删除|解除|控制器/);
});

test('missing feedback points to the scheduler while unrecognized feedback points to the original records', () => {
  for (const schedulerName of ['default-scheduler', 'hami-scheduler', 'custom-profile']) {
    for (const [reasonCodes, check] of [
      [[], zh.check.scheduler],
      [['NoFeedback'], zh.check.scheduler],
      [['UnknownSchedulingReason'], zh.check.rawFeedback],
      [['FutureReason'], zh.check.rawFeedback],
    ]) {
      const pod = { stage: 'waiting', schedulerName, reasonCodes, reasonSource: 'unknown' };
      assert.deepEqual(getSchedulingChecks(pod, t), [check]);
      assert.doesNotMatch(getSchedulingSummary(pod, t), /未接入|不使用 HAMi/);
    }
  }
  assert.deepEqual(getSchedulingChecks({ stage: 'waiting', reasonCodes: ['NodeAffinity', 'NoFeedback'], schedulerName: 'default-scheduler' }, t), [zh.check.node]);
  assert.deepEqual(getSchedulingChecks({ stage: 'waiting', reasonCodes: ['NoFeedback'], reasonSource: 'hami' }, t), []);
  for (const stage of ['bound', 'finished', 'terminating', 'unknown']) {
    assert.deepEqual(getSchedulingChecks({ stage, reasonCodes: ['NoFeedback'] }, t), []);
  }
});

test('Kubernetes extended resource failure stays distinct from HAMi compute or GPU memory shortage', () => {
  const pod = { stage: 'waiting', reasonCodes: ['ExtendedResourceUnavailable'], reasonSource: 'kubernetes' };
  for (const messages of [zh, en]) {
    language = messages;
    const summary = getSchedulingSummary(pod, t);
    assert.equal(summary, messages.reason.extendedResource);
    assert.notEqual(summary, messages.reason.core);
    assert.notEqual(summary, messages.reason.memory);
    assert.notEqual(summary, messages.reason.hostMemory);
    assert.deepEqual(getSchedulingChecks(pod, t), [messages.check.extendedResource]);
  }
  language = zh;
});

test('multiple constraints keep primary reason visible and separate NodeInsufficientDevice from fragmentation', () => {
  const both = { reasonCodes: ['NodeInsufficientDevice', 'AllocatedCardsInsufficientRequest'] };
  assert.notEqual(
    getSchedulingSummary({ reasonCodes: ['NodeInsufficientDevice'] }, t),
    getSchedulingSummary({ reasonCodes: ['AllocatedCardsInsufficientRequest'] }, t),
  );
  assert.notEqual(getSchedulingSummary(both, t), zh.multipleReasons);
  const mixed = getSchedulingSummary({ reasonCodes: ['CardInsufficientMemory', 'NodeAffinity'] }, t);
  assert.notEqual(mixed, zh.multipleReasons);
  assert.match(mixed, /GPU 可分配显存不足/);
  assert.equal(getSchedulingSummary({ reasonCodes: ['unrecognized'], condition: { message: '<script>alert(1)</script>' } }, t), zh.reason.unknown);
  assert.equal(getSchedulingReasons({ reasonCodes: ['NoFeedback'] }, t)[0].label, zh.reason.noFeedback);
});

test('GPULinkNotFit explains interconnect constraints alone and alongside card count limits in both languages', () => {
  for (const messages of [zh, en]) {
    language = messages;
    const solo = { stage: 'waiting', reasonCodes: ['GPULinkNotFit'], reasonSource: 'hami' };
    assert.equal(getSchedulingSummary(solo, t), messages.reason.gpuLink);
    assert.deepEqual(getSchedulingReasons(solo, t), [{ key: 'gpuLink', label: messages.reason.gpuLink }]);
    assert.deepEqual(getSchedulingChecks(solo, t), [messages.check.gpuLink]);

    const combined = { stage: 'waiting', reasonCodes: ['AllocatedCardsInsufficientRequest', 'GPULinkNotFit'], reasonSource: 'hami' };
    const combinedSummary = getSchedulingSummary(combined, t);
    assert.notEqual(combinedSummary, messages.multipleReasons);
    assert.ok(combinedSummary.includes(messages.reason.gpuLink));
    assert.deepEqual(getSchedulingReasons(combined, t), [
      { key: 'fragmented', label: messages.reason.fragmented },
      { key: 'gpuLink', label: messages.reason.gpuLink },
    ]);
    assert.deepEqual(getSchedulingChecks(combined, t), [messages.check.fragmented, messages.check.gpuLink]);
  }
  assert.equal(SCHEDULING_REASON_ICONS.gpuLink, 'vgpu-card');
  for (const key of Object.keys(en.reason)) {
    if (['gated', 'noFeedback', 'unknown'].includes(key)) continue;
    assert.ok(SCHEDULING_REASON_ICONS[key], `Missing SchedulingDrawer icon mapping for reason key: ${key}`);
  }
  assert.doesNotMatch(en.check.gpuLink, /\bpairs\b/i);
  assert.match(en.check.gpuLink, /requested count/i);
  assert.match(zh.check.gpuLink, /申请数量/);
  language = zh;
});

test('breakdown reads fragmentation numerator as matched cards, folds background noise, omits mismatched MIG ratios, and keeps bare NodeInsufficientDevice primary', () => {
  for (const messages of [zh, en]) {
    language = messages;
    const fragPod = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardInsufficientMemory', 'AllocatedCardsInsufficientRequest', 'NodeUnregistered'],
      reasonBreakdown: [
        { code: 'NodeUnregistered', source: 'hami', nodeCount: 48, background: true },
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 2, cardNumerator: 1, cardDenominator: 8, clauseGroup: 1, background: false },
        { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 7, cardDenominator: 8, clauseGroup: 1, background: false },
      ],
    };
    const summary = getSchedulingSummary(fragPod, t);
    assert.notEqual(summary, messages.multipleReasons);
    assert.match(summary, /2/);
    assert.ok(summary.includes(messages.reason.memory));
    const view = getSchedulingBreakdownView(fragPod, t);
    assert.equal(view.backgroundNodeCount, 48);
    assert.equal(view.primary.length, 1);
    assert.equal(view.primary[0].label, summary);
    assert.match(view.primary[0].label, messages === zh ? /每台仅 1 张卡满足条件（其余 7 张/ : /matched only 1 of 8 cards.*other 7/i);
    assert.equal(shouldAutoExpandRecords(fragPod), false);
    assert.equal(getSchedulingPrimaryHint(fragPod, t), '');

    const allCardsOomPod = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardInsufficientMemory'],
      reasonBreakdown: [
        { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 8, cardDenominator: 8, background: false },
      ],
    };
    const allCardsSummary = getSchedulingSummary(allCardsOomPod, t);
    assert.doesNotMatch(allCardsSummary, /8\/8|8 of 8|共 8 卡/);
    const nodeShortRatioPod = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['NodeInsufficientDevice'],
      reasonBreakdown: [
        { code: 'NodeInsufficientDevice', source: 'hami', nodeCount: 2, cardNumerator: 2, cardDenominator: 4, background: false },
      ],
    };
    assert.match(
      getSchedulingSummary(nodeShortRatioPod, t),
      messages === zh ? /每台仅 2 张卡，不足申请的 4 张/ : /only 2 cards each, fewer than the 4 requested/i,
    );

    const shortPod = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['NodeInsufficientDevice', 'CardInsufficientMemory'],
      reasonBreakdown: [
        { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 8, cardDenominator: 8, background: false },
        { code: 'NodeInsufficientDevice', source: 'hami', nodeCount: 4, cardNumerator: 0, cardDenominator: 0, background: false },
      ],
    };
    const shortView = getSchedulingBreakdownView(shortPod, t);
    assert.equal(shortView.backgroundNodeCount, 0);
    assert.deepEqual(shortView.primary.map((item) => item.code), ['NodeInsufficientDevice', 'CardInsufficientMemory']);
    const shortSummary = getSchedulingSummary(shortPod, t);
    assert.match(shortSummary, /4/);
    assert.ok(shortSummary.includes(messages.reason.nodeDevices));
    assert.deepEqual(getSchedulingChecks(shortPod, t), [messages.check.nodeDevices, messages.check.memory]);

    // When MIG fit counts MIG instances against physical card totals (e.g. 3/2 or 2/4 with 4/4 CardMigTopologyInfeasible),
    // omit the k/n physical-card ratio rather than displaying misleading card counts.
    const migMismatchPod = {
      stage: 'waiting',
      diagnosticStage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardMigTopologyInfeasible', 'AllocatedCardsInsufficientRequest'],
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 2, cardNumerator: 3, cardDenominator: 2, clauseGroup: 1, background: false },
        { code: 'CardMigTopologyInfeasible', source: 'hami', nodeCount: 2, cardNumerator: 2, cardDenominator: 2, clauseGroup: 1, background: false },
      ],
    };
    const migSummary = getSchedulingSummary(migMismatchPod, t);
    assert.doesNotMatch(migSummary, /3\/2/);
    assert.ok(migSummary.includes(messages.reason.mig));

    const migUnderDenomPod = {
      stage: 'waiting',
      diagnosticStage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardMigTopologyInfeasible', 'AllocatedCardsInsufficientRequest'],
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 1, cardNumerator: 2, cardDenominator: 4, clauseGroup: 1, background: false },
        { code: 'CardMigTopologyInfeasible', source: 'hami', nodeCount: 1, cardNumerator: 4, cardDenominator: 4, clauseGroup: 1, background: false },
      ],
    };
    const migUnderSummary = getSchedulingSummary(migUnderDenomPod, t);
    assert.doesNotMatch(migUnderSummary, /2\/4/);
    assert.ok(migUnderSummary.includes(messages.reason.mig));

    const migMultiCausePod = {
      stage: 'waiting',
      diagnosticStage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['AllocatedCardsInsufficientRequest', 'CardMigTopologyInfeasible', 'NumaNotFit'],
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 1, cardNumerator: 1, cardDenominator: 2, clauseGroup: 1, background: false },
        { code: 'CardMigTopologyInfeasible', source: 'hami', nodeCount: 1, cardNumerator: 2, cardDenominator: 2, clauseGroup: 1, background: false },
        { code: 'NumaNotFit', source: 'hami', nodeCount: 1, cardNumerator: 2, cardDenominator: 2, clauseGroup: 1, background: false },
      ],
    };
    const migMultiView = getSchedulingBreakdownView(migMultiCausePod, t);
    const migMultiSummary = getSchedulingSummary(migMultiCausePod, t);
    assert.doesNotMatch(migMultiSummary, /1\/2|2\/2/);
    assert.equal(migMultiView.primary.length, 3);
    for (const row of migMultiView.primary) {
      assert.doesNotMatch(row.label, /1\/2|2\/2/);
    }
    assert.ok(migMultiView.primary.some((row) => row.code === 'NumaNotFit' && row.label.includes(messages.reason.numa)));
  }
  language = zh;
});

test('bind phases, BindingFailed, native GPU shortage, first-screen helpers, heterogeneous containers, and auto-expand rules behave deterministically', () => {
  for (const messages of [zh, en]) {
    language = messages;
    const preallocated = {
      stage: 'waiting',
      diagnosticStage: 'preallocated',
      failureCode: '',
      preallocated: true,
      preallocatedNode: 'gpu-02',
      bindPhase: 'allocating',
      reasonCodes: ['UnknownSchedulingReason'],
    };
    assert.equal(getSchedulingDiagnosticStage(preallocated), 'preallocated');
    assert.equal(getSchedulingStageLabelKey(preallocated), 'scheduling.stage.preallocated');
    assert.match(getSchedulingSummary(preallocated, t), /gpu-02/);
    assert.deepEqual(getSchedulingChecks(preallocated, t), [messages.check.preallocated]);
    assert.equal(getSchedulingPrimaryHint(preallocated, t), messages.check.preallocated);
    assert.doesNotMatch(getSchedulingPrimaryHint(preallocated, t), /bind failed|绑定失败/i);
    assert.equal(shouldAutoExpandRecords(preallocated), false);

    const bindFailed = {
      stage: 'waiting',
      diagnosticStage: 'bind_failed',
      failureCode: 'bind_failed',
      preallocated: true,
      preallocatedNode: 'gpu-02',
      bindPhase: 'allocating',
      bindFailureAt: '2026-12-07T10:00:12Z',
      bindFailureMessage: 'node gpu-02 lock conflict',
      reasonCodes: ['UnknownSchedulingReason'],
    };
    assert.equal(getSchedulingDiagnosticStage(bindFailed), 'bind_failed');
    assert.equal(getSchedulingStageLabelKey(bindFailed), 'scheduling.stage.bindFailed');
    assert.match(getSchedulingSummary(bindFailed, t), /gpu-02/);
    assert.deepEqual(getSchedulingChecks(bindFailed, t), [messages.check.bindFailed]);
    assert.equal(getSchedulingPrimaryHint(bindFailed, t), messages.check.bindFailed);
    assert.equal(shouldAutoExpandRecords(bindFailed), true);

    const allocating = { stage: 'bound', diagnosticStage: 'allocating', nodeName: 'gpu-02', bindPhase: 'allocating', allocatedContainers: ['main'] };
    assert.equal(getSchedulingDiagnosticStage(allocating, 'main'), 'allocating');
    assert.equal(getSchedulingStageLabelKey(allocating, 'main'), 'scheduling.stage.allocating');
    assert.match(getSchedulingSummary(allocating, t, 'main'), /gpu-02/);
    assert.equal(shouldAutoExpandRecords(allocating, 'main'), false);

    const allocFailed = { stage: 'bound', diagnosticStage: 'allocation_failed', failureCode: 'allocation_failed', nodeName: 'gpu-02', bindPhase: 'failed', allocatedContainers: ['main'] };
    assert.equal(getSchedulingDiagnosticStage(allocFailed, 'main'), 'allocation_failed');
    assert.equal(shouldAutoExpandRecords(allocFailed, 'main'), true);

    // Distinct node groups must never cross-pair fragmentation with another node group's failure.
    const crossGroup = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardInsufficientMemory', 'AllocatedCardsInsufficientRequest', 'CardTypeMismatch'],
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 1, cardNumerator: 1, cardDenominator: 8, clauseGroup: 1, background: false },
        { code: 'CardTypeMismatch', source: 'hami', nodeCount: 1, cardNumerator: 7, cardDenominator: 8, clauseGroup: 1, background: false },
        { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 8, cardDenominator: 8, clauseGroup: 2, background: false },
      ],
    };
    const crossSummary = getSchedulingSummary(crossGroup, t);
    assert.doesNotMatch(crossSummary, messages === zh ? /1 台节点单台凑不齐.*显存/ : /1 node cannot fit.*memory/i);
    assert.match(crossSummary, messages === zh ? /2 台节点：GPU 可分配显存不足/ : /2 nodes: Insufficient allocatable GPU memory/i);

    // Singleton clauseGroup=0 breakdown entries from separate node groups must NEVER cross-pair.
    const separateSingletons = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 1, clauseGroup: 0, background: false },
        { code: 'GPULinkNotFit', source: 'hami', nodeCount: 1, cardNumerator: 1, cardDenominator: 2, clauseGroup: 0, background: false },
      ],
    };
    const singletonSummary = getSchedulingSummary(separateSingletons, t);
    assert.doesNotMatch(singletonSummary, messages === zh ? /凑不齐申请卡数（.*互联/ : /cannot fit requested cards.*link/i);
    assert.match(singletonSummary, messages === zh ? /另有 1 项/ : /\+1 more/);

    // Native GPU shortage without HAMi annotations must never escalate to a platform fault.
    const nativeShortage = {
      stage: 'waiting',
      schedulerName: 'default-scheduler',
      reasonSource: 'kubernetes',
      reasonCodes: ['ExtendedResourceUnavailable'],
      zeroRegisteredVendor: true,
    };
    assert.equal(getSchedulingDiagnosticStage(nativeShortage), 'waiting');
    assert.equal(getSchedulingSummary(nativeShortage, t), messages.reason.extendedResource);
    assert.deepEqual(getSchedulingChecks(nativeShortage, t), [messages.check.extendedResource]);
    assert.equal(shouldAutoExpandRecords(nativeShortage), false);

    const unknownTail = { stage: 'waiting', reasonCodes: ['CardInsufficientMemory'], hasUnrecognizedClauses: true };
    assert.equal(shouldAutoExpandRecords(unknownTail), true);

    const vgpuModeMismatch = {
      stage: 'waiting',
      diagnosticStage: 'waiting',
      reasonCodes: ['CardTypeMismatch'],
      constraints: [{ name: 'nvidia.com/vgpu-mode', value: 'mig', kind: 'vgpuMode' }],
    };
    assert.equal(getSchedulingBreakdownView(vgpuModeMismatch, t).hasVgpuModeMismatchHint, true);

    // First-screen helpers: evidence line, % memory check, heterogeneous multi-vendor retention, direct next link, copy summary.
    const fragRequestPod = {
      name: 'llama-0',
      namespace: 'ml',
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['AllocatedCardsInsufficientRequest', 'CardInsufficientMemory'],
      reasonBreakdown: [
        { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 2, cardNumerator: 1, cardDenominator: 2, clauseGroup: 1 },
        { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 1, cardDenominator: 2, clauseGroup: 1 },
      ],
      requests: [{
        container: 'trainer',
        containerKind: 'regular',
        resources: [
          { name: 'nvidia.com/gpu', kind: 'count', value: '2' },
          { name: 'nvidia.com/gpumem', kind: 'memory', value: '24576', unit: 'MiB' },
        ],
      }],
    };
    const evLine = formatSchedulingRequestEvidence(fragRequestPod, t);
    assert.match(evLine, /2/);
    assert.match(evLine, /24 GiB/);
    assert.equal(getSchedulingNextLink(fragRequestPod, {}, t)?.to?.path, '/nodes');
    assert.equal(shouldAutoExpandConstraints(fragRequestPod), false);

    const pctMemPod = {
      stage: 'waiting',
      diagnosticStage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['CardInsufficientMemory'],
      constraints: [{ name: 'nvidia.com/use-gputype', value: 'NVIDIA-A100', kind: 'useGpuType' }],
      requests: [{
        container: 'serve',
        containerKind: 'regular',
        resources: [
          { name: 'nvidia.com/gpu', kind: 'count', value: '1' },
          { name: 'nvidia.com/gpumem-percentage', kind: 'memory_percentage', value: '50', unit: '%' },
        ],
      }],
    };
    const pctLine = formatSchedulingRequestEvidence(pctMemPod, t);
    assert.match(pctLine, /50%/);
    assert.doesNotMatch(pctLine, /GiB|MiB/);
    assert.deepEqual(getSchedulingChecks(pctMemPod, t), [messages.check.memoryPercentage]);
    const pctLink = getSchedulingNextLink(pctMemPod, {}, t);
    assert.deepEqual(pctLink?.to, { path: '/accelerators', query: { q: 'NVIDIA-A100' } });
    assert.equal(pctLink?.label, messages === zh ? '搜索 NVIDIA-A100' : 'Search NVIDIA-A100');

    const bindLink = getSchedulingNextLink(bindFailed, { targetNodeUid: 'node-uid-2' }, t);
    assert.deepEqual(bindLink?.to, { path: '/nodes/node-uid-2', query: { nodeName: 'gpu-02' } });
    assert.equal(shouldAutoExpandConstraints({ stage: 'waiting', reasonCodes: ['GPULinkNotFit'] }), true);

    const plain = formatSchedulingPlainSummary({
      pod: fragRequestPod,
      stageLabel: messages.stage.hamiFilter,
      headline: getSchedulingSummary(fragRequestPod, t),
      evidence: evLine,
      feedback: '2m ago',
      nextStep: getSchedulingChecks(fragRequestPod, t)[0],
    });
    assert.match(plain, /ml\/llama-0/);
    assert.doesNotMatch(plain, /·/);

    // Heterogeneous requests inside one container preserve every vendor key without dropping the second vendor.
    const heteroReq = {
      container: 'hybrid',
      containerKind: 'regular',
      resources: [
        { name: 'hygon.com/dcunum', kind: 'count', value: '1', vendor: 'DCU' },
        { name: 'hygon.com/dcumem', kind: 'memory', value: '4096', unit: 'MiB', vendor: 'DCU' },
        { name: 'nvidia.com/gpu', kind: 'count', value: '2', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem', kind: 'memory', value: '8192', unit: 'MiB', vendor: 'NVIDIA' },
      ],
    };
    const heteroEvidence = formatSchedulingRequestEvidence({ stage: 'waiting', reasonSource: 'hami', requests: [heteroReq] }, t);
    assert.match(heteroEvidence, /hygon\.com\/dcunum=1/);
    assert.match(heteroEvidence, /hygon\.com\/dcumem=4 GiB/);
    assert.match(heteroEvidence, /nvidia\.com\/gpu=2/);
    assert.match(heteroEvidence, /nvidia\.com\/gpumem=8 GiB/);
    assert.deepEqual(
      getSchedulingRequestTiles(heteroReq).map((tile) => `${tile.name}=${tile.value}`),
      ['hygon.com/dcunum=1', 'hygon.com/dcumem=4 GiB', 'nvidia.com/gpu=2', 'nvidia.com/gpumem=8 GiB'],
    );
    assert.deepEqual(getWorkloadRequestTotals(heteroReq), { count: null, cores: null, memoryMiB: null });

    // A declared raw memory resource (e.g. scaled memoryFactor > 1) alongside GPU count must
    // neither claim "uses scheduler default policy" nor emit contradictory "Not set" memory tiles.
    const scaledMemPod = {
      stage: 'waiting',
      reasonSource: 'hami',
      requests: [{
        container: 'train',
        containerKind: 'regular',
        resources: [
          { name: 'nvidia.com/gpu', kind: 'count', value: '1', vendor: 'NVIDIA' },
          { name: 'nvidia.com/gpumem', kind: 'raw', value: '2048' },
        ],
      }],
    };
    const scaledEvidence = formatSchedulingRequestEvidence(scaledMemPod, t);
    assert.match(scaledEvidence, /nvidia\.com\/gpumem=2048/);
    assert.ok(!scaledEvidence.includes(messages.evidence.defaultMemoryPolicy));
    assert.equal(hasImplicitMemoryRequest(scaledMemPod), false);
    assert.deepEqual(getSchedulingRequestTiles(scaledMemPod.requests[0]), [
      { kind: 'count', value: '1', vendor: 'NVIDIA' },
      { kind: 'raw', name: 'nvidia.com/gpumem', value: '2048' },
    ]);
  }
  language = zh;
});

test('multi-vendor constraints including vgpu-mode, vnpu-mode, MetaX QoS, and dynamic Ascend UUIDs map cleanly', () => {
  const view = describeSchedulingConstraints([
    { name: 'nvidia.com/vgpu-mode', value: 'mig', kind: 'vgpuMode' },
    { name: 'huawei.com/vnpu-mode', value: 'hami-core', kind: 'vnpuMode' },
    { name: 'cambricon.com/use-mlutype', value: 'MLU370', kind: 'useGpuType' },
    { name: 'metax-tech.com/sgpu-qos-policy', value: 'best-effort', kind: 'sgpuQosPolicy' },
    { name: 'metax-tech.com/sgpu-app-class', value: 'online', kind: 'sgpuAppClass' },
    { name: 'hami.io/use-Ascend910B3-uuid', value: 'npu-0,npu-1', kind: 'useGpuUuid' },
    { name: 'hami.io/no-use-Ascend910B3-uuid', value: 'npu-2', kind: 'noUseGpuUuid' },
    { name: 'hami.io/numa-alignment', value: 'true', kind: 'numaAlignment' },
  ]);
  assert.deepEqual(view.device, [
    { key: 'vgpuMode', name: 'nvidia.com/vgpu-mode', values: ['mig'] },
    { key: 'vnpuMode', name: 'huawei.com/vnpu-mode', values: ['hami-core'] },
    { key: 'useGpuType', name: 'cambricon.com/use-mlutype', values: ['MLU370'] },
    { key: 'sgpuQosPolicy', name: 'metax-tech.com/sgpu-qos-policy', values: ['best-effort'] },
    { key: 'sgpuAppClass', name: 'metax-tech.com/sgpu-app-class', values: ['online'] },
    { key: 'useGpuUuid', name: 'hami.io/use-Ascend910B3-uuid', values: ['npu-0', 'npu-1'] },
    { key: 'noUseGpuUuid', name: 'hami.io/no-use-Ascend910B3-uuid', values: ['npu-2'] },
    { key: 'numaAlignment', name: 'hami.io/numa-alignment', values: ['true'] },
  ]);
});

test('container requests use the same total resource basis as allocated rows', () => {
  const request = { container: 'main', containerKind: 'regular', resources: [
    { name: 'nvidia.com/gpu', kind: 'count', value: '2' },
    { name: 'nvidia.com/gpucores', kind: 'core', value: '20', unit: '%' },
    { name: 'nvidia.com/gpumem', kind: 'memory', value: '8192', unit: 'MiB' },
  ] };
  const expected = { count: 2, cores: 40, memoryMiB: 16384 };
  assert.deepEqual(getWorkloadRequestTotals(request), expected);
  assert.deepEqual(getWorkloadRequestTotals({ ...request, containerKind: 'init' }), expected);
  assert.deepEqual(getWorkloadRequestTotals({ ...request, containerKind: 'sidecar' }), expected);
  assert.equal(formatSchedulingResource({ kind: 'memory', value: '1536', unit: 'MiB' }), '1536 MiB');
  assert.equal(formatSchedulingResource({ kind: 'core', value: '0', unit: '%' }), '0%');
});

test('request totals never invent count, defaults, physical memory or vendor units', () => {
  const count = { kind: 'count', value: '2' };
  const core = { kind: 'core', value: '0', unit: '%' };
  const memoryPercentage = { kind: 'memory_percentage', value: '50', unit: '%' };
  const totals = (resources) => getWorkloadRequestTotals({ resources });
  const unknown = { count: null, cores: null, memoryMiB: null };
  assert.deepEqual(getWorkloadRequestTotals(null), unknown);
  assert.deepEqual(totals([core]), unknown);
  assert.deepEqual(totals([{ ...count, value: '0' }, core]), unknown);
  assert.deepEqual(totals([{ ...count, value: '1.5' }, core]), unknown);
  assert.deepEqual(totals([count]), { count: 2, cores: null, memoryMiB: null });
  assert.deepEqual(totals([count, core, memoryPercentage]), { count: 2, cores: 0, memoryMiB: null });
  assert.deepEqual(totals([count, { kind: 'memory', value: '0', unit: 'MiB' }]), { count: 2, cores: null, memoryMiB: null });
  assert.deepEqual(totals([count, memoryPercentage, { kind: 'memory', value: '512', unit: 'MiB' }]), { count: 2, cores: null, memoryMiB: 1024 });
  assert.deepEqual(totals([count, core, { name: 'vendor/card', value: '1', kind: 'raw' }]), unknown);
});

test('stable identity separates same-name Pod replacement and errors preserve that boundary', () => {
  assert.notEqual(schedulingIdentity({ namespace: 'dev', name: 'app', uid: 'old' }), schedulingIdentity({ namespace: 'dev', name: 'app', uid: 'new' }));
  assert.equal(getSchedulingDetailError({ response: { status: 409, data: { reason: 'POD_RECREATED' } } }), 'recreated');
  assert.equal(getSchedulingDetailError({ response: { status: 404, data: { reason: 'POD_NOT_FOUND' } } }), 'gone');
  assert.equal(getSchedulingDetailError({ status: 409, reason: 'POD_RECREATED' }), 'recreated');
  assert.equal(getSchedulingDetailError({ status: 404, reason: 'POD_NOT_FOUND' }), 'gone');
  assert.equal(getSchedulingDetailError({ status: 404, reason: 'GPU_POD_NOT_FOUND' }), 'notConfigured');
  assert.equal(getSchedulingDetailError({ response: { status: 404, data: { reason: 'GPU_POD_NOT_FOUND' } } }), 'notConfigured');
  assert.equal(getSchedulingDetailError({ status: 404, reason: 'INVALID_JSON' }), 'loadFailed');
  assert.equal(getSchedulingDetailError({ status: 404 }), 'loadFailed');
  assert.equal(getSchedulingDetailError({ status: 409, reason: 'HTTP_ERROR' }), 'loadFailed');
  assert.equal(getSchedulingDetailError({ status: 409 }), 'loadFailed');
  assert.equal(getSchedulingDetailError(new Error()), 'loadFailed');
});

test('all scheduling translations have matching keys', () => {
  const paths = (object, prefix = '') => Object.entries(object).flatMap(([key, value]) => (
    typeof value === 'object' ? paths(value, `${prefix}${key}.`) : [`${prefix}${key}`]
  ));
  assert.deepEqual(paths(zh), paths(en));
});

test('GPU requests compose fixed tiles and mark unset values', () => {
  const r = (name, value, kind, unit = '') => ({ name, value, kind, unit });
  assert.deepEqual(getSchedulingRequestTiles({ resources: [
    r('nvidia.com/gpu', '2', 'count'), r('nvidia.com/gpucores', '50', 'core', '%'), r('nvidia.com/gpumem', '40960', 'memory', 'MiB'),
  ] }), [{ kind: 'count', value: '2' }, { kind: 'core', value: '50%' }, { kind: 'memory', value: '40 GiB' }]);
  assert.deepEqual(getSchedulingRequestTiles({ resources: [r('nvidia.com/gpu', '1', 'count'), r('nvidia.com/gpumem-percentage', '25', 'memory_percentage', '%')] }), [
    { kind: 'count', value: '1' }, { kind: 'core', value: null }, { kind: 'memory_percentage', value: '25%' },
  ]);
  assert.deepEqual(getSchedulingRequestTiles({ resources: [r('example.com/vgpu', '3', 'raw')] }), [
    { kind: 'raw', name: 'example.com/vgpu', value: '3' },
  ]);
  const ascend = { resources: [
    { ...r('huawei.com/Ascend910B3', '1', 'count'), vendor: 'Ascend' },
    { ...r('huawei.com/Ascend910B3-memory', '16384', 'memory', 'MiB'), vendor: 'Ascend' },
  ] };
  assert.deepEqual(getSchedulingRequestTiles(ascend), [
    { kind: 'count', value: '1', vendor: 'Ascend' }, { kind: 'core', value: null }, { kind: 'memory', value: '16 GiB', vendor: 'Ascend' },
  ]);
  assert.deepEqual(getWorkloadRequestTotals(ascend), { count: 1, cores: null, memoryMiB: 16384 });
});

test('Ascend template detail appears on the memory tile without changing the requested totals', () => {
  const ascendTemplate = { name: 'small', aiCorePercent: 25 };
  const memory = { name: 'example.com/npu-memory', value: '8192', unit: 'MiB', kind: 'memory', vendor: 'Ascend', ascendTemplate };
  const count = { name: 'example.com/npu', value: '1', kind: 'count', vendor: 'Ascend' };
  const request = { resources: [count, memory] };
  assert.deepEqual(getSchedulingRequestTiles(request).find((tile) => tile.kind === 'memory'), {
    kind: 'memory', value: '8 GiB', vendor: 'Ascend', ascendTemplate,
  });
  assert.deepEqual(getWorkloadRequestTotals(request), { count: 1, cores: null, memoryMiB: 8192 });
  const mixed = { resources: [count, memory, { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' }] };
  assert.deepEqual(getSchedulingRequestTiles(mixed).find((tile) => tile.name === memory.name), {
    kind: 'raw', name: memory.name, value: '8 GiB', ascendTemplate,
  });
});

test('scheduling constraints become readable groups and keep unparsed values', () => {
  const affinity = {
    nodeAffinity: { requiredDuringSchedulingIgnoredDuringExecution: { nodeSelectorTerms: [
      { matchExpressions: [{ key: 'zone', operator: 'In', values: ['a', 'b'] }] },
      { matchExpressions: [{ key: 'kubernetes.io/hostname', operator: 'NotIn', values: ['n1'] }] },
    ] } },
    podAntiAffinity: { preferredDuringSchedulingIgnoredDuringExecution: [
      { weight: 100, podAffinityTerm: { labelSelector: { matchLabels: { app: 'x' } }, topologyKey: 'kubernetes.io/hostname' } },
    ] },
  };
  const view = describeSchedulingConstraints([
    { name: 'nodeSelector.pool', value: 'inference' },
    { name: 'nvidia.com/use-gputype', value: 'A100, H100,', kind: 'useGpuType' },
    { name: 'hami.io/gpu-scheduler-policy', value: 'binpack,spread', kind: 'gpuPolicy' },
    { name: 'amd.com/link-bind', value: 'true', kind: 'linkBind' },
    { name: 'priorityClassName', value: 'research-high' },
    { name: 'tolerations', value: JSON.stringify([{ key: 'dedicated', operator: 'Equal', value: 'training', effect: 'NoSchedule' }, { operator: 'Exists' }]) },
    { name: 'affinity', value: JSON.stringify(affinity) },
    { name: 'topologySpreadConstraints', value: 'not json' },
    { name: 'example.com/custom', value: 'x' },
  ], ['example.com/hold']);
  assert.deepEqual(view.nodeSelector, ['pool=inference']);
  assert.deepEqual(view.device, [
    { key: 'useGpuType', name: 'nvidia.com/use-gputype', values: ['A100', 'H100'] },
    { key: 'gpuPolicy', name: 'hami.io/gpu-scheduler-policy', values: ['binpack,spread'] },
    { key: 'linkBind', name: 'amd.com/link-bind', values: ['true'] },
  ]);
  assert.equal(view.priorityClassName, 'research-high');
  assert.deepEqual(view.tolerations, ['dedicated=training:NoSchedule', 'op=Exists']);
  assert.equal(formatToleration({ key: 'nvidia.com/gpu', operator: 'Exists', effect: 'NoSchedule' }), 'nvidia.com/gpu:NoSchedule op=Exists');
  assert.equal(formatToleration({ key: 'node.kubernetes.io/not-ready', operator: 'Exists', effect: 'NoExecute', tolerationSeconds: 300 }), 'node.kubernetes.io/not-ready:NoExecute op=Exists for 300s');
  assert.deepEqual(view.nodeAffinity, [{ mode: 'required', terms: [['zone In a, b'], ['kubernetes.io/hostname NotIn n1']] }]);
  assert.deepEqual(view.podAffinity, [{ kind: 'podAntiAffinity', mode: 'preferred', terms: [
    { selector: ['app=x'], topologyKey: 'kubernetes.io/hostname', namespaces: [], weight: 100 },
  ] }]);
  assert.deepEqual(view.topology, []);
  assert.deepEqual(view.other, [{ name: 'example.com/custom', value: 'x' }]);
  assert.deepEqual(view.gates, ['example.com/hold']);
  assert.deepEqual(view.raw.map((item) => item.name), ['tolerations', 'affinity', 'topologySpreadConstraints']);
  assert.equal(view.raw[2].text, 'not json');
  assert.match(view.raw[1].text, /\n {2}"nodeAffinity"/);
});

test('JSON highlighting keeps every character as text', () => {
  const text = JSON.stringify({ a: 1, b: [true, '<b>x</b>', null] }, null, 2);
  const tokens = tokenizeJSON(text);
  assert.equal(tokens.map((token) => token.text).join(''), text);
  assert.deepEqual(tokens.filter((token) => token.type !== 'plain').map((token) => [token.type, token.text]), [
    ['key', '"a"'], ['number', '1'], ['key', '"b"'], ['literal', 'true'], ['string', '"<b>x</b>"'], ['literal', 'null'],
  ]);
});

test('record times read relative to the last refresh', () => {
  const at = '2026-09-12T08:00:00Z';
  const later = (offset) => Date.parse(at) + offset;
  for (const messages of [zh, en]) {
    language = messages;
    const ago = (duration) => messages.ago.replace('{duration}', duration);
    assert.equal(formatSchedulingDuration(at, later(90 * 60_000), t), messages.duration.hours.replace('{count}', '1'));
    assert.equal(formatSchedulingAgo(at, later(59_000), t), messages.justNow);
    assert.equal(formatSchedulingAgo(at, later(-5_000), t), messages.justNow, 'A slightly ahead server clock reads as just now');
    assert.equal(formatSchedulingAgo(at, later(3 * 60_000), t), ago(messages.duration.minutes.replace('{count}', '3')));
    assert.equal(formatSchedulingAgo(at, later(2 * 86_400_000), t), ago(messages.duration.days.replace('{count}', '2')));
    assert.equal(formatSchedulingAgo('not-a-time', later(0), t), '');
    assert.equal(formatSchedulingAgo(at, later(-5 * 60_000), t), '', 'A timestamp well ahead of the browser clock falls back to the exact time');
  }
  language = zh;
});

test('pending wait time uses one coarse unit and omits invalid or future timestamps', () => {
  const created = '2026-09-12T08:00:00Z';
  const at = (offset) => Date.parse(created) + offset;
  for (const messages of [zh, en]) {
    language = messages;
    const waited = (duration) => messages.waitedFor.replace('{duration}', duration);
    assert.equal(formatSchedulingWait(created, at(30_000), t), waited(messages.duration.lessThanMinute));
    assert.equal(formatSchedulingWait(created, at(25 * 60_000 + 59_000), t), waited(messages.duration.minutes.replace('{count}', '25')));
    assert.equal(formatSchedulingWait(created, at(3 * 3_600_000 + 59 * 60_000), t), waited(messages.duration.hours.replace('{count}', '3')));
    assert.equal(formatSchedulingWait(created, at(2 * 86_400_000), t), waited(messages.duration.days.replace('{count}', '2')));
    for (const [value, now] of [['', at(0)], ['not-a-time', at(0)], [created, at(-1)], [created, Number.NaN]]) {
      assert.equal(formatSchedulingWait(value, now, t), '');
    }
  }
  language = zh;
});

test('admission failures, extender outages, lock contention, implicit memory, and separator hygiene', () => {
  for (const messages of [zh, en]) {
    language = messages;
    // Zero middle dots in scheduling stage summaries and card ratio summaries.
    assert.doesNotMatch(messages.stageSummary.bindFailedOnNode, /·/);
    assert.doesNotMatch(messages.summary.cardRatioWithNodes, /·/);

    // UnexpectedAdmissionError with no binding pod found (webhook bypassed -> HAMi device admission).
    const admitFail = {
      stage: 'allocation_failed',
      diagnosticStage: 'allocation_failed',
      failureCode: 'allocation_no_binding_pod',
      reasonSource: 'hami',
      nodeName: 'gpu-01',
      reasonCodes: ['UnexpectedAdmissionError'],
      bindFailureMessage: 'Allocate failed due to rpc error: code = Unknown desc = no binding pod found on node gpu-01, which is unexpected',
    };
    assert.equal(getSchedulingDiagnosticStage(admitFail), 'allocation_failed');
    assert.equal(getSchedulingStageLabelKey(admitFail), 'scheduling.stage.allocationFailed');
    assert.equal(shouldAutoExpandRecords(admitFail), true);
    assert.deepEqual(getSchedulingChecks(admitFail, t), [messages.check.allocationNoBindingPod]);

    // Generic kubelet UnexpectedAdmissionError ([memorymanager]) stays K8s node admission, never HAMi device plugin.
    const kubeAdmitFail = {
      stage: 'allocation_failed',
      diagnosticStage: 'node_admission_failed',
      failureCode: 'node_admission_failed',
      reasonSource: 'kubernetes',
      nodeName: 'gpu-01',
      reasonCodes: ['UnexpectedAdmissionError'],
      bindFailureMessage: 'Allocate failed due to [memorymanager]: unable to satisfy memory request',
    };
    assert.equal(getSchedulingDiagnosticStage(kubeAdmitFail), 'node_admission_failed');
    assert.equal(getSchedulingStageLabelKey(kubeAdmitFail), 'scheduling.stage.nodeAdmissionFailed');
    assert.equal(shouldAutoExpandRecords(kubeAdmitFail), true);
    assert.deepEqual(getSchedulingChecks(kubeAdmitFail, t), [messages.check.nodeAdmissionFailed]);

    // Strict NUMA refit failure and MIG failure get targeted checks via backend failureCode (no frontend regex).
    assert.deepEqual(
      getSchedulingChecks({ stage: 'allocation_failed', diagnosticStage: 'allocation_failed', failureCode: 'allocation_numa_refit', reasonSource: 'hami', nodeName: 'gpu-02' }, t),
      [messages.check.allocationNumaRefit],
    );
    assert.deepEqual(
      getSchedulingChecks({ stage: 'allocation_failed', diagnosticStage: 'allocation_failed', failureCode: 'allocation_mig', reasonSource: 'hami', nodeName: 'gpu-02' }, t),
      [messages.check.allocationMig],
    );

    // Bind node-lock contention gets targeted node-lock check via backend failureCode.
    const lockFail = {
      stage: 'waiting',
      diagnosticStage: 'bind_failed',
      failureCode: 'bind_node_lock',
      preallocatedNode: 'gpu-02',
      bindFailureAt: '2026-12-07T10:00:00Z',
    };
    assert.deepEqual(getSchedulingChecks(lockFail, t), [messages.check.bindNodeLock]);

    // ExtenderUnavailable distinguishes HAMi extender vs unrelated third-party extender.
    const hamiExtFail = {
      stage: 'waiting',
      reasonSource: 'hami',
      reasonCodes: ['ExtenderUnavailable'],
      reasonBreakdown: [{ code: 'ExtenderUnavailable', source: 'hami', nodeCount: 0, background: false }],
    };
    assert.equal(shouldAutoExpandRecords(hamiExtFail), true);
    assert.deepEqual(getSchedulingChecks(hamiExtFail, t), [messages.check.extenderUnavailableHami]);
    assert.equal(getSchedulingSummary(hamiExtFail, t), messages.reason.extenderUnavailableHami);

    const thirdPartyExtFail = {
      stage: 'waiting',
      reasonSource: 'kubernetes',
      reasonCodes: ['ExtenderUnavailable'],
      reasonBreakdown: [{ code: 'ExtenderUnavailable', source: 'kubernetes', nodeCount: 0, background: false }],
    };
    assert.equal(shouldAutoExpandRecords(thirdPartyExtFail), true);
    assert.deepEqual(getSchedulingChecks(thirdPartyExtFail, t), [messages.check.extenderUnavailable]);
    assert.equal(getSchedulingSummary(thirdPartyExtFail, t), messages.reason.extenderUnavailable);
    assert.doesNotMatch(getSchedulingChecks(thirdPartyExtFail, t)[0], /hami-scheduler/i);

    // New K8s reasons map cleanly.
    const emptyCluster = {
      stage: 'waiting',
      reasonSource: 'kubernetes',
      reasonCodes: ['NoNodesAvailable'],
      reasonBreakdown: [{ code: 'NoNodesAvailable', source: 'kubernetes', nodeCount: 0, background: false }],
    };
    assert.deepEqual(getSchedulingChecks(emptyCluster, t), [messages.check.noNodesAvailable]);

    const notReady = {
      stage: 'waiting',
      reasonSource: 'kubernetes',
      reasonCodes: ['NodeNotReady'],
      reasonBreakdown: [{ code: 'NodeNotReady', source: 'kubernetes', nodeCount: 2, background: false }],
    };
    assert.deepEqual(getSchedulingChecks(notReady, t), [messages.check.nodeNotReady]);
  }

  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'hami', requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'NVIDIA' }] }] }), true);
  assert.equal(hasImplicitMemoryRequest({ preallocated: true, requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'NVIDIA' }] }] }), true);
  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'kubernetes', requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'NVIDIA' }] }] }), false);
  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'unknown', requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'AMD' }] }] }), false);
  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'hami', requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'NVIDIA' }, { kind: 'memory', value: '4096', vendor: 'NVIDIA' }] }] }), false);
  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'hami', requests: [{ resources: [{ kind: 'count', value: '2', vendor: 'NVIDIA' }, { kind: 'memory_percentage', value: '50', vendor: 'NVIDIA' }] }] }), false);
  assert.equal(hasImplicitMemoryRequest({ reasonSource: 'hami', requests: [{ resources: [{ kind: 'count', value: '1', vendor: 'DCU' }, { kind: 'count', value: '2', vendor: 'NVIDIA' }] }] }), false);
  language = zh;
});

test('getSchedulingSummary preserves +1 more when distinct fragmented groups fail for different card causes', () => {
  const multiFragPod = {
    stage: 'waiting',
    reasonSource: 'hami',
    reasonCodes: ['AllocatedCardsInsufficientRequest', 'CardInsufficientMemory', 'CardTypeMismatch'],
    reasonBreakdown: [
      { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 2, cardNumerator: 1, cardDenominator: 8, clauseGroup: 1 },
      { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 7, cardDenominator: 8, clauseGroup: 1 },
      { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 1, cardNumerator: 1, cardDenominator: 8, clauseGroup: 2 },
      { code: 'CardTypeMismatch', source: 'hami', nodeCount: 1, cardNumerator: 7, cardDenominator: 8, clauseGroup: 2 },
    ],
  };
  for (const [messages, pattern] of [[zh, /另有 1 项/], [en, /\+1 more/]]) {
    language = messages;
    const summary = getSchedulingSummary(multiFragPod, t);
    assert.match(summary, pattern);
  }
  language = zh;
});
