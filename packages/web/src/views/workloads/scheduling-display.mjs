const REASONS = Object.freeze({
  CardInsufficientMemory: 'memory',
  CardInsufficientCore: 'core',
  CardComputeUnitsExhausted: 'coreExhausted',
  CardTimeSlicingExhausted: 'slots',
  NodeInsufficientDevice: 'nodeDevices',
  AllocatedCardsInsufficientRequest: 'fragmented',
  CardTypeMismatch: 'model',
  CardUuidMismatch: 'uuid',
  CardNotHealth: 'health',
  CardUnhealthy: 'cardUnhealthy',
  CardCordoned: 'cordoned',
  ExclusiveDeviceAllocateConflict: 'exclusive',
  NumaNotFit: 'numa',
  CardMigTopologyInfeasible: 'mig',
  ResourceQuotaNotFit: 'quota',
  CardNotFoundCustomFilterRule: 'customFilter',
  ModeNotFit: 'mode',
  GPULinkNotFit: 'gpuLink',
  CardAppClassMismatch: 'appClass',
  CardQosPolicyMismatch: 'qosPolicy',
  CoreLimitOutOfRange: 'coreLimitOutOfRange',
  NodeUnregistered: 'nodeUnregistered',
  NodeUsageUnavailable: 'nodeUsageUnavailable',
  DeviceTypeNotFound: 'deviceTypeNotFound',
  ExtenderUnavailable: 'extenderUnavailable',
  UnexpectedAdmissionError: 'unexpectedAdmission',
  NoNodesAvailable: 'noNodesAvailable',
  InsufficientCPU: 'cpu',
  InsufficientHostMemory: 'hostMemory',
  InsufficientEphemeralStorage: 'ephemeralStorage',
  ExtendedResourceUnavailable: 'extendedResource',
  UntoleratedTaint: 'taint',
  NodeAffinity: 'affinity',
  TopologySpread: 'topologySpread',
  UnboundPVC: 'pvc',
  PVCNotFound: 'pvcMissing',
  VolumeNodeAffinity: 'volumeAffinity',
  NodeUnschedulable: 'nodeUnschedulable',
  NodeNotReady: 'nodeNotReady',
  PodAffinity: 'podAffinity',
  TooManyPods: 'podCapacity',
  HostPortConflict: 'hostPort',
  SchedulingGated: 'gated',
  NoFeedback: 'noFeedback',
  UnknownSchedulingReason: 'unknown',
});

export const SCHEDULING_REASON_ICONS = Object.freeze({
  memory: 'node-memory-total', hostMemory: 'node-memory-total', cpu: 'node-cpu-total',
  core: 'vgpu-core', coreExhausted: 'vgpu-core', coreLimitOutOfRange: 'vgpu-core',
  slots: 'vgpu-card', devices: 'vgpu-card', nodeDevices: 'vgpu-card', fragmented: 'vgpu-card',
  model: 'vgpu-card', uuid: 'vgpu-card', health: 'vgpu-card', cardUnhealthy: 'vgpu-card', cordoned: 'vgpu-card',
  exclusive: 'vgpu-card', numa: 'vgpu-card', mig: 'vgpu-card', customFilter: 'vgpu-card', mode: 'vgpu-card', gpuLink: 'vgpu-card',
  appClass: 'vgpu-card', qosPolicy: 'vgpu-card', deviceTypeNotFound: 'vgpu-card', unexpectedAdmission: 'vgpu-card',
  quota: 'vgpu-resource', extendedResource: 'vgpu-resource', ephemeralStorage: 'vgpu-resource', pvc: 'vgpu-resource', pvcMissing: 'vgpu-resource', volumeAffinity: 'vgpu-resource',
  taint: 'vgpu-node', affinity: 'vgpu-node', topologySpread: 'vgpu-node', nodeUnschedulable: 'vgpu-node', nodeNotReady: 'vgpu-node',
  noNodesAvailable: 'vgpu-node', podAffinity: 'vgpu-node', podCapacity: 'vgpu-node', hostPort: 'vgpu-node',
  nodeUnregistered: 'vgpu-node', nodeUsageUnavailable: 'vgpu-node', extenderUnavailable: 'vgpu-node', extenderUnavailableHami: 'vgpu-node',
});

const CARD_CAUSE_KEYS = new Set([
  'memory', 'core', 'coreExhausted', 'slots', 'model', 'uuid', 'health', 'cardUnhealthy',
  'cordoned', 'exclusive', 'numa', 'mig', 'customFilter', 'mode', 'gpuLink', 'appClass', 'qosPolicy',
]);

const DIAGNOSTIC_STAGES = new Set([
  'waiting', 'gated', 'preallocated', 'bind_failed', 'allocating',
  'allocation_failed', 'node_admission_failed', 'bound_unobserved',
  'bound', 'terminating', 'finished', 'unknown',
]);

const hasContainerAllocation = (pod, containerName) => containerName
  ? (pod.allocatedContainers || []).includes(containerName) : (pod.allocatedContainers || []).length > 0;

export const getSchedulingDiagnosticStage = (pod = {}, containerName) => {
  let stage = DIAGNOSTIC_STAGES.has(pod.diagnosticStage) ? pod.diagnosticStage : '';
  if (!stage) {
    if (['terminating', 'finished', 'gated', 'unknown'].includes(pod.stage)) return pod.stage;
    stage = pod.nodeName
      ? (pod.bindPhase === 'success' || hasContainerAllocation(pod, containerName) ? 'bound' : 'bound_unobserved')
      : (pod.stage || 'waiting');
  }
  if (containerName && stage === 'bound' && pod.nodeName && pod.bindPhase !== 'success' && !hasContainerAllocation(pod, containerName)) {
    return 'bound_unobserved';
  }
  return stage;
};

const resolveReasonKey = (entry) => {
  if (entry.code === 'ExtenderUnavailable' && entry.source === 'hami') return 'extenderUnavailableHami';
  return REASONS[entry.code] || 'unknown';
};

const hasMigModeConstraint = (pod = {}) => (pod.constraints || []).some(
  (item) => item?.kind === 'vgpuMode' && String(item.value || '').trim().toLowerCase() === 'mig',
);

// In HAMi NVIDIA MIG Fit, each physical card re-enters the loop per free MIG slice,
// so AllocatedCardsInsufficientRequest counts matched MIG instances rather than physical
// cards and the same physical card can appear in both matched and rejected counts.
const analyzeMatchedCardRatioSafety = (pod = {}, entries = []) => {
  const migPod = hasMigModeConstraint(pod);
  const groupStats = new Map();
  for (const entry of entries) {
    const group = Number(entry.clauseGroup || 0);
    if (group <= 0) continue;
    const stats = groupStats.get(group) || { hasMig: false, numSum: 0, maxDenom: 0 };
    if (entry.code === 'CardMigTopologyInfeasible') stats.hasMig = true;
    const num = Number(entry.cardNumerator || 0);
    const denom = Number(entry.cardDenominator || 0);
    if (denom > 0) {
      stats.numSum += num;
      if (denom > stats.maxDenom) stats.maxDenom = denom;
    }
    groupStats.set(group, stats);
  }
  const unsafeGroups = new Set();
  for (const [group, stats] of groupStats) {
    if (migPod || stats.hasMig || (stats.maxDenom > 0 && stats.numSum > stats.maxDenom)) {
      unsafeGroups.add(group);
    }
  }
  return { migPod, unsafeGroups };
};

const formatBreakdownEntryLabel = (entry, t, unsafeCardRatio = false) => {
  const key = resolveReasonKey(entry);
  const baseLabel = t(`scheduling.reason.${key}`);
  const nodes = Number(entry.nodeCount || 0);
  const num = Number(entry.cardNumerator || 0);
  const denom = Number(entry.cardDenominator || 0);

  if (entry.code === 'NodeInsufficientDevice' && denom > 0 && num < denom && !unsafeCardRatio) {
    return nodes > 0
      ? t('scheduling.summary.nodeDevicesShortWithNodes', { count: nodes, available: num, requested: denom }, nodes)
      : t('scheduling.summary.nodeDevicesShort', { available: num, requested: denom });
  }
  if (entry.code === 'AllocatedCardsInsufficientRequest' && denom > 0 && num <= denom && !unsafeCardRatio) {
    return nodes > 0
      ? t('scheduling.summary.fragmentedMatched', { count: nodes, matched: num, total: denom }, nodes)
      : t('scheduling.summary.fragmentedMatchedNoNodes', { matched: num, total: denom });
  }
  // Omit the card count when every card on the node failed (k === n) since "8/8" or "1/1" adds noise.
  if (entry.code !== 'AllocatedCardsInsufficientRequest' && denom > 0 && num < denom && !unsafeCardRatio && entry.source === 'hami') {
    return nodes > 0
      ? t('scheduling.summary.cardRatioWithNodes', { count: nodes, k: num, n: denom, reason: baseLabel }, nodes)
      : t('scheduling.summary.cardRatio', { k: num, n: denom, reason: baseLabel });
  }
  if (nodes > 0) {
    return t('scheduling.summary.withNodes', { count: nodes, reason: baseLabel }, nodes);
  }
  return baseLabel;
};

const reasonPriorityRank = (entry) => {
  const key = REASONS[entry.code] || 'unknown';
  if (entry.code === 'AllocatedCardsInsufficientRequest') return 1;
  if (CARD_CAUSE_KEYS.has(key)) return 2;
  if (entry.code === 'ResourceQuotaNotFit' || entry.code === 'CoreLimitOutOfRange') return 3;
  if (entry.code === 'NodeInsufficientDevice') return 4;
  if (entry.source === 'hami') return 5;
  if (entry.source === 'kubernetes') return 6;
  return 7;
};

const isHamiTargetRank = (rank) => rank <= 4;

export const getSchedulingBreakdownView = (pod = {}, t) => {
  const hasBreakdown = Array.isArray(pod.reasonBreakdown) && pod.reasonBreakdown.length > 0;
  const rawList = hasBreakdown
    ? pod.reasonBreakdown
    : (pod.reasonCodes || []).map((code) => ({ code, source: pod.reasonSource }));

  const { migPod, unsafeGroups } = analyzeMatchedCardRatioSafety(pod, rawList);
  const toItem = (entry, index) => {
    const key = resolveReasonKey(entry);
    const group = Number(entry.clauseGroup || 0);
    const unsafeRatio = migPod || entry.code === 'CardMigTopologyInfeasible' || (group > 0 && unsafeGroups.has(group));
    const num = Number(entry.cardNumerator || 0);
    const denom = Number(entry.cardDenominator || 0);
    const hasCardRatio = !unsafeRatio && denom > 0 && (
      (entry.code === 'AllocatedCardsInsufficientRequest' && num <= denom)
      || (entry.source === 'hami' && num < denom)
    );
    return {
      id: `${entry.code}-${num}-${denom}-${entry.resourceName || ''}-${group}-${index}`,
      code: entry.code,
      key,
      source: entry.source || 'unknown',
      icon: SCHEDULING_REASON_ICONS[key] || 'help-circle',
      baseLabel: t(`scheduling.reason.${key}`),
      label: formatBreakdownEntryLabel(entry, t, unsafeRatio),
      nodeCount: Number(entry.nodeCount || 0),
      cardNumerator: num,
      cardDenominator: denom,
      hasCardRatio,
      clauseGroup: group,
      resourceName: entry.resourceName || '',
      background: Boolean(entry.background),
    };
  };

  const primary = [];
  const background = [];
  const seenNoBreakdown = new Set();
  const singleCauseByGroup = new Map();
  for (let i = 0; i < rawList.length; i += 1) {
    const entry = rawList[i];
    const item = toItem(entry, i);
    // Legacy payloads without reasonBreakdown deduplicate by reason key.
    if (!hasBreakdown) {
      if (seenNoBreakdown.has(item.key)) continue;
      seenNoBreakdown.add(item.key);
    }
    if (item.background) {
      background.push(item);
      continue;
    }
    primary.push(item);
    // Legacy reasons share group zero. Structured entries need an explicit group to pair.
    const group = item.clauseGroup;
    if ((!hasBreakdown || group > 0) && CARD_CAUSE_KEYS.has(item.key)) {
      singleCauseByGroup.set(group, singleCauseByGroup.has(group) ? null : item);
    }
  }

  // Within HAMi target-pool reasons, rank by affected node count first so a larger node group
  // leads, then tie-break by reason priority (putting AllocatedCardsInsufficientRequest first in
  // its own group). Non-target HAMi and K8s reasons follow after target HAMi reasons.
  primary.sort((a, b) => {
    const ra = reasonPriorityRank(a);
    const rb = reasonPriorityRank(b);
    const ta = isHamiTargetRank(ra);
    const tb = isHamiTargetRank(rb);
    if (ta !== tb) return ta ? -1 : 1;
    if (ta && tb && a.nodeCount !== b.nodeCount) return b.nodeCount - a.nodeCount;
    return ra - rb || b.nodeCount - a.nodeCount;
  });

  // Merge a same-group fragmentation pair (AllocatedCardsInsufficientRequest + single card cause)
  // into one concise entry so the drawer headline and reason list never repeat the same node group.
  const mergedPrimary = [];
  const consumed = new Set();
  for (const item of primary) {
    if (consumed.has(item)) continue;
    const cause = item.code === 'AllocatedCardsInsufficientRequest' && singleCauseByGroup.get(item.clauseGroup);
    if (!cause || consumed.has(cause)) {
      mergedPrimary.push(item);
      continue;
    }
    consumed.add(cause);
    const nodes = item.nodeCount || cause.nodeCount;
    // MIG fit can report matched instances alongside physical card totals.
    const ratioSameUnit = !migPod
      && cause.code !== 'CardMigTopologyInfeasible'
      && !(item.clauseGroup > 0 && unsafeGroups.has(item.clauseGroup))
      && item.cardDenominator > 0 && item.cardNumerator <= item.cardDenominator
      && cause.cardDenominator > 0 && cause.cardNumerator <= cause.cardDenominator
      && item.cardNumerator + cause.cardNumerator <= item.cardDenominator;
    const pairKey = item.cardNumerator + cause.cardNumerator === item.cardDenominator
      ? 'scheduling.summary.fragmentedPairRemaining'
      : 'scheduling.summary.fragmentedPairRatio';
    const label = nodes > 0 && ratioSameUnit
      ? t(pairKey, {
        count: nodes,
        matched: item.cardNumerator,
        total: item.cardDenominator,
        failed: cause.cardNumerator,
        failedTotal: cause.cardDenominator,
        cause: cause.baseLabel,
      }, nodes)
      : (nodes > 0
        ? t('scheduling.summary.fragmentedPair', { count: nodes, cause: cause.baseLabel }, nodes)
        : t('scheduling.summary.fragmentedPairNoNodes', { cause: cause.baseLabel }));
    mergedPrimary.push({
      ...item,
      nodeCount: nodes,
      label,
      causeKey: cause.key,
      causeCode: cause.code,
      causeBaseLabel: cause.baseLabel,
    });
  }

  const backgroundNodeCount = background.reduce((acc, item) => acc + (item.nodeCount > 0 ? item.nodeCount : 0), 0);
  const hasVgpuModeConstraint = (pod.constraints || []).some((item) => item?.kind === 'vgpuMode' && item?.value);
  const hasModelReason = mergedPrimary.some((item) => item.key === 'model' || item.causeKey === 'model');

  return {
    primary: mergedPrimary,
    background,
    backgroundNodeCount,
    hasVgpuModeMismatchHint: hasVgpuModeConstraint && hasModelReason,
  };
};

export const getSchedulingReasons = (pod = {}, t) => {
  const { primary } = getSchedulingBreakdownView(pod, t);
  const seen = new Set();
  const out = [];
  const push = (key, label) => {
    if (!key || seen.has(key)) return;
    seen.add(key);
    out.push({ key, label });
  };
  for (const item of primary) {
    push(item.key, item.baseLabel);
    if (item.causeKey) push(item.causeKey, item.causeBaseLabel);
  }
  return out;
};

export const getSchedulingStageLabelKey = (pod = {}, containerName) => {
  const diag = getSchedulingDiagnosticStage(pod, containerName);
  switch (diag) {
    case 'terminating':
    case 'finished':
    case 'gated':
    case 'unknown':
    case 'bound':
      return `scheduling.stage.${diag}`;
    case 'bound_unobserved':
      return 'scheduling.stage.bound';
    case 'allocating':
      return 'scheduling.stage.allocating';
    case 'allocation_failed':
      return 'scheduling.stage.allocationFailed';
    case 'node_admission_failed':
      return 'scheduling.stage.nodeAdmissionFailed';
    case 'bind_failed':
      return 'scheduling.stage.bindFailed';
    case 'preallocated':
      return 'scheduling.stage.preallocated';
    default: {
      const breakdown = Array.isArray(pod.reasonBreakdown) ? pod.reasonBreakdown.filter((item) => !item.background) : [];
      const codes = breakdown.length ? breakdown.map((item) => item.code) : (pod.reasonCodes || []);
      if (codes.includes('ExtenderUnavailable')) return 'scheduling.stage.extenderUnavailable';
      const hasHami = breakdown.some((item) => item.source === 'hami') || (!breakdown.length && pod.reasonSource === 'hami');
      const hasKube = breakdown.some((item) => item.source === 'kubernetes') || (!breakdown.length && pod.reasonSource === 'kubernetes');
      if (hasHami && !hasKube) return 'scheduling.stage.hamiFilter';
      if (hasKube && !hasHami) return 'scheduling.stage.k8sPrefilter';
      return 'scheduling.stage.waiting';
    }
  }
};

export const shouldAutoExpandRecords = (pod = {}, containerName) => {
  const diag = getSchedulingDiagnosticStage(pod, containerName);
  if (['bind_failed', 'allocation_failed', 'node_admission_failed'].includes(diag)) return true;
  if (diag !== 'waiting') return false;
  if (pod.hasUnrecognizedClauses) return true;
  const codes = pod.reasonCodes || [];
  return codes.some((code) => code === 'UnknownSchedulingReason' || code === 'ExtenderUnavailable' || !Object.hasOwn(REASONS, code));
};

export const getSchedulingSummary = (pod = {}, t, containerName, breakdown) => {
  const diag = getSchedulingDiagnosticStage(pod, containerName);
  switch (diag) {
    case 'terminating':
    case 'finished':
    case 'gated':
    case 'unknown':
      return t(`scheduling.stageSummary.${diag}`);
    case 'bound':
      return t('scheduling.boundSummary');
    case 'bound_unobserved':
      return t('scheduling.noAllocation');
    case 'allocating':
      return t('scheduling.stageSummary.allocatingOnNode', { node: pod.nodeName });
    case 'allocation_failed':
      return pod.nodeName
        ? t('scheduling.stageSummary.allocationFailedOnNode', { node: pod.nodeName })
        : t('scheduling.stageSummary.allocationFailed');
    case 'node_admission_failed':
      return pod.nodeName
        ? t('scheduling.stageSummary.nodeAdmissionFailedOnNode', { node: pod.nodeName })
        : t('scheduling.stageSummary.nodeAdmissionFailed');
    case 'bind_failed':
      return pod.preallocatedNode
        ? t('scheduling.stageSummary.bindFailedOnNode', { node: pod.preallocatedNode })
        : t('scheduling.stageSummary.bindFailed');
    case 'preallocated':
      return t('scheduling.stageSummary.preallocatedOnNode', { node: pod.preallocatedNode });
    default:
      break;
  }

  const { primary } = breakdown ?? getSchedulingBreakdownView(pod, t);
  if (!primary.length) return t('scheduling.reason.noFeedback');

  const top = primary[0];
  const distinctPrimaryKeys = [...new Set(primary.map((item) => (
    item.causeKey ? `${item.key}:${item.causeKey}` : item.key
  )))];
  if (distinctPrimaryKeys.length === 1) {
    return top.label;
  }
  const extraCount = distinctPrimaryKeys.length - 1;
  return top.nodeCount > 0 && top.code !== 'AllocatedCardsInsufficientRequest' && !top.hasCardRatio
    ? t('scheduling.summary.withNodesAndMore', { count: top.nodeCount, reason: top.baseLabel, more: extraCount }, top.nodeCount)
    : t('scheduling.summary.withMore', { reason: top.label, more: extraCount });
};

const FAILURE_CODE_CHECK_KEYS = Object.freeze({
  bind_node_lock: 'bindNodeLock',
  bind_failed: 'bindFailed',
  allocation_no_binding_pod: 'allocationNoBindingPod',
  allocation_numa_refit: 'allocationNumaRefit',
  allocation_mig: 'allocationMig',
  allocation_failed: 'allocationFailed',
  node_admission_failed: 'nodeAdmissionFailed',
});

const hasHamiSchedulingEvidence = (pod = {}) => (
  pod.reasonSource === 'hami'
  || pod.reasonSource === 'mixed'
  || (pod.reasonBreakdown || []).some((entry) => entry.source === 'hami')
  || Boolean(pod.preallocated || pod.preallocatedNode || pod.bindPhase)
);

const hasRawResources = (resources = []) => resources.some((item) => item?.kind === 'raw');

// A container only has an implicit memory request when every declared accelerator
// resource is structured for one vendor and memory is omitted (no raw resources
// whose semantics may represent a scaled or custom memory key).
const isImplicitMemoryRequest = (request) => {
  const resources = request?.resources || [];
  if (!canPairStructuredResources(resources) || hasRawResources(resources)) return false;
  const hasCount = resources.some((item) => item?.kind === 'count' && Number(item.value) > 0);
  const hasExplicitMemory = resources.some((item) => ['memory', 'memory_percentage'].includes(item?.kind) && Number(item.value) > 0);
  return hasCount && !hasExplicitMemory;
};

export const hasImplicitMemoryRequest = (pod = {}) => (
  hasHamiSchedulingEvidence(pod) && (pod.requests || []).some(isImplicitMemoryRequest)
);

export const hasMemoryPercentageRequest = (pod = {}) => (pod.requests || []).some((request) => (
  (request?.resources || []).some((item) => item?.kind === 'memory_percentage' && Number(item.value) > 0)
));

// Checks that explain non-obvious scheduler mechanics (mutex locks, percentage memory
// scaling, extender/plugin failures, unregistered nodes) rather than restating a
// self-evident resource shortage headline.
const NON_OBVIOUS_HINT_KEYS = new Set([
  'allocation', 'allocating', 'preallocated', 'bindNodeLock', 'bindFailed',
  'allocationNoBindingPod', 'allocationNumaRefit', 'allocationMig',
  'allocationFailed', 'nodeAdmissionFailed', 'gates',
  'extenderUnavailable', 'extenderUnavailableHami',
  'nodeUnregistered', 'deviceTypeNotFound', 'memoryPercentage',
  'nodeDevices', 'scheduler', 'rawFeedback', 'extendedResource',
]);

const resolveSchedulingCheckKeys = (pod = {}, containerName, breakdown) => {
  const diag = getSchedulingDiagnosticStage(pod, containerName);
  if (['terminating', 'finished', 'unknown', 'bound'].includes(diag)) return [];
  if (diag === 'bound_unobserved') return ['allocation'];
  if (diag === 'allocating') return ['allocating'];
  if (diag === 'preallocated') {
    return [FAILURE_CODE_CHECK_KEYS[pod.failureCode] || 'preallocated'];
  }
  if (['allocation_failed', 'node_admission_failed', 'bind_failed'].includes(diag)) {
    const checkKey = FAILURE_CODE_CHECK_KEYS[pod.failureCode]
      || (diag === 'node_admission_failed' ? 'nodeAdmissionFailed'
        : (diag === 'allocation_failed' ? 'allocationFailed' : 'bindFailed'));
    return [checkKey];
  }
  if (diag === 'gated') return ['gates'];

  const { primary } = breakdown ?? getSchedulingBreakdownView(pod, (key) => key);
  const items = primary.length
    ? primary.flatMap((item) => (item.causeCode ? [item, { code: item.causeCode, source: item.source }] : [item]))
    : (pod.reasonCodes || []).map((code) => ({ code, source: pod.reasonSource || 'unknown' }));
  const codes = items.map((item) => item.code);
  const pctMemory = hasMemoryPercentageRequest(pod);
  const checks = [...new Set(items.map((item) => {
    const reason = resolveReasonKey(item);
    if (reason === 'fragmented') return 'fragmented';
    if (reason === 'nodeDevices') return 'nodeDevices';
    if (reason === 'memory') return pctMemory ? 'memoryPercentage' : 'memory';
    if (['core', 'coreExhausted'].includes(reason)) return 'compute';
    if (reason === 'coreLimitOutOfRange') return 'coreLimitOutOfRange';
    if (reason === 'slots') return 'resources';
    if (reason === 'gpuLink') return 'gpuLink';
    if (['appClass', 'qosPolicy'].includes(reason)) return 'qosAppClass';
    if (['model', 'uuid', 'exclusive', 'numa', 'mig', 'customFilter', 'mode'].includes(reason)) return 'deviceConstraints';
    if (['health', 'cardUnhealthy', 'cordoned'].includes(reason)) return 'deviceHealth';
    if (reason === 'quota') return 'quota';
    if (reason === 'extenderUnavailableHami') return 'extenderUnavailableHami';
    if (reason === 'extenderUnavailable') return 'extenderUnavailable';
    if (reason === 'nodeUnregistered' || reason === 'nodeUsageUnavailable') return 'nodeUnregistered';
    if (reason === 'deviceTypeNotFound') return 'deviceTypeNotFound';
    if (reason === 'extendedResource') return 'extendedResource';
    if (reason === 'noNodesAvailable') return 'noNodesAvailable';
    if (reason === 'nodeNotReady') return 'nodeNotReady';
    if (reason === 'nodeUnschedulable') return 'nodeUnschedulable';
    if (['cpu', 'hostMemory', 'ephemeralStorage', 'taint', 'affinity', 'topologySpread', 'podAffinity', 'podCapacity', 'hostPort'].includes(reason)) return 'node';
    if (['pvc', 'pvcMissing', 'volumeAffinity'].includes(reason)) return 'storage';
    if (reason === 'gated') return 'gates';
    return null;
  }).filter(Boolean))];
  const lacksExplanation = codes.every((code) => (
    !REASONS[code] || ['noFeedback', 'unknown'].includes(REASONS[code])
  ));
  if (pod.stage === 'waiting' && lacksExplanation && !['hami', 'mixed'].includes(pod.reasonSource)) {
    // Unrecognized feedback still proves the scheduler ran.
    const hasFeedback = codes.some((code) => code !== 'NoFeedback');
    checks.push(hasFeedback ? 'rawFeedback' : 'scheduler');
  }
  return checks.slice(0, 2);
};

export const getSchedulingChecks = (pod = {}, t, containerName, breakdown) => (
  resolveSchedulingCheckKeys(pod, containerName, breakdown).map((key) => t(`scheduling.check.${key}`))
);

export const getSchedulingPrimaryHint = (pod = {}, t, containerName, breakdown) => {
  const keys = resolveSchedulingCheckKeys(pod, containerName, breakdown);
  const first = keys[0];
  if (!first || !NON_OBVIOUS_HINT_KEYS.has(first)) return '';
  return t(`scheduling.check.${first}`);
};

export const formatSchedulingDuration = (from, now, t) => {
  const start = Date.parse(from);
  if (!Number.isFinite(start) || !Number.isFinite(now) || now < start) return '';
  const minutes = Math.floor((now - start) / 60_000);
  if (minutes < 1) return t('scheduling.duration.lessThanMinute');
  if (minutes < 60) return t('scheduling.duration.minutes', { count: minutes });
  if (minutes < 1440) return t('scheduling.duration.hours', { count: Math.floor(minutes / 60) });
  return t('scheduling.duration.days', { count: Math.floor(minutes / 1440) });
};

export const formatSchedulingWait = (createdAt, now, t) => {
  const duration = formatSchedulingDuration(createdAt, now, t);
  return duration ? t('scheduling.waitedFor', { duration }) : '';
};

// Tolerate a minute of clock skew; later timestamps return ''.
export const formatSchedulingAgo = (at, now, t) => {
  const time = Date.parse(at);
  if (!Number.isFinite(time) || !Number.isFinite(now) || time - now > 60_000) return '';
  if (now - time < 60_000) return t('scheduling.justNow');
  return t('scheduling.ago', { duration: formatSchedulingDuration(at, now, t) });
};

export const formatSchedulingResource = (resource = {}) => {
  const value = resource.value === undefined || resource.value === '' ? '--' : String(resource.value);
  const number = Number(value);
  const memoryGiB = resource.kind === 'memory' && resource.unit === 'MiB'
    && Number.isFinite(number) && number >= 1024 && number % 1024 === 0;
  const amount = memoryGiB ? `${number / 1024} GiB` : `${value}${resource.unit === '%' ? '' : ' '}${resource.unit || ''}`.trim();
  return amount;
};

export const canPairStructuredResources = (resources = []) => {
  const structured = resources.filter((item) => item && item.kind !== 'raw');
  if (!structured.length) return false;
  const vendors = new Set(structured.map((item) => item.vendor || ''));
  if (vendors.size > 1) return false;
  let counts = 0;
  let cores = 0;
  let mems = 0;
  for (const item of structured) {
    if (item.kind === 'count') counts += 1;
    else if (item.kind === 'core') cores += 1;
    else if (item.kind === 'memory' || item.kind === 'memory_percentage') mems += 1;
    else return false;
  }
  return counts <= 1 && cores <= 1 && mems <= 1;
};

// Missing defaults and memory percentages stay unknown.
export const getWorkloadRequestTotals = (request) => {
  const resources = request?.resources || [];
  if (!resources.length || resources.some((resource) => !['count', 'core', 'memory', 'memory_percentage'].includes(resource.kind))) {
    return { count: null, cores: null, memoryMiB: null };
  }
  const vendors = new Set(resources.map((resource) => resource.vendor || ''));
  if (vendors.size > 1) {
    return { count: null, cores: null, memoryMiB: null };
  }
  const read = (kind, unit) => {
    const matches = resources.filter((resource) => resource.kind === kind);
    if (matches.length !== 1) return null;
    const resource = matches[0];
    if (unit && resource.unit !== unit) return null;
    if (resource.value === undefined || String(resource.value).trim() === '') return null;
    const value = Number(resource.value);
    return Number.isFinite(value) && value >= 0 ? value : null;
  };
  const requestedCount = read('count');
  const count = Number.isSafeInteger(requestedCount) && requestedCount > 0 ? requestedCount : null;
  const perCardCores = read('core', '%');
  const perCardMemory = read('memory', 'MiB');
  return {
    count,
    cores: count !== null && perCardCores !== null ? count * perCardCores : null,
    // HAMi reads a zero memory request as its default, not zero bytes.
    memoryMiB: count !== null && perCardMemory > 0 ? count * perCardMemory : null,
  };
};

export const schedulingIdentity = (pod = {}) => [pod.namespace, pod.name, pod.uid].join('/');

export const getSchedulingDetailError = (error) => {
  const status = error?.status ?? error?.response?.status;
  const reason = error?.reason ?? error?.response?.data?.reason;
  if (status === 404 && reason === 'POD_NOT_FOUND') return 'gone';
  if (status === 409 && reason === 'POD_RECREATED') return 'recreated';
  if (status === 404 && reason === 'GPU_POD_NOT_FOUND') return 'notConfigured';
  return 'loadFailed';
};

const schedulingTemplateDetail = (resource) => resource?.ascendTemplate?.name
  ? { ascendTemplate: resource.ascendTemplate }
  : {};

export const getSchedulingRequestTiles = (request = {}) => {
  const resources = request.resources || [];
  const tiles = [];
  if (canPairStructuredResources(resources)) {
    const hasRaw = hasRawResources(resources);
    const find = (...kinds) => resources.find((resource) => kinds.includes(resource.kind));
    const memory = find('memory', 'memory_percentage');
    for (const [kind, resource] of [['count', find('count')], ['core', find('core')], [memory?.kind || 'memory', memory]]) {
      // When raw resources are also declared (such as scaled memory keys), omit unset
      // structured placeholders so the UI never contradicts a declared raw memory request.
      if (hasRaw && !resource) continue;
      tiles.push({
        kind, value: resource ? formatSchedulingResource(resource) : null,
        ...(resource?.vendor ? { vendor: resource.vendor } : {}),
        ...schedulingTemplateDetail(resource),
      });
    }
    for (const resource of resources.filter((item) => item.kind === 'raw')) {
      tiles.push({ kind: 'raw', name: resource.name, value: formatSchedulingResource(resource) });
    }
    return tiles;
  }
  for (const resource of resources) {
    tiles.push({ kind: 'raw', name: resource.name, value: formatSchedulingResource(resource), ...schedulingTemplateDetail(resource) });
  }
  return tiles;
};

const CONSTRAINT_DRIVEN_REASONS = new Set([
  'model', 'uuid', 'numa', 'mig', 'mode', 'gpuLink', 'appClass', 'qosPolicy', 'customFilter',
  'taint', 'affinity', 'topologySpread', 'podAffinity', 'volumeAffinity',
]);

const NODE_NAVIGATION_REASONS = new Set([
  'taint', 'affinity', 'topologySpread', 'podAffinity', 'podCapacity', 'hostPort',
  'cpu', 'hostMemory', 'ephemeralStorage', 'nodeNotReady', 'noNodesAvailable',
  'nodeUnregistered', 'nodeUsageUnavailable',
]);

const ACCELERATOR_NAVIGATION_REASONS = new Set([
  'memory', 'core', 'coreExhausted', 'slots', 'model', 'uuid', 'health', 'cardUnhealthy',
  'cordoned', 'exclusive', 'numa', 'mig', 'mode', 'gpuLink', 'customFilter', 'appClass',
  'qosPolicy', 'extendedResource',
]);

// Formats a single concise declared-request line for the drawer first screen, keeping
// Pod-declared values distinct from scheduler defaults and never mixing % with GiB.
export const formatSchedulingRequestEvidence = (pod = {}, t) => {
  const requests = Array.isArray(pod.requests) ? pod.requests : [];
  if (!requests.length) return '';
  const sep = t('scheduling.evidence.separator');
  const isHami = hasHamiSchedulingEvidence(pod);
  const lines = [];
  for (const request of requests) {
    const resources = request.resources || [];
    const parts = [];
    if (canPairStructuredResources(resources)) {
      const countRes = resources.find((item) => item.kind === 'count');
      const memPctRes = resources.find((item) => item.kind === 'memory_percentage');
      const memRes = resources.find((item) => item.kind === 'memory');
      const coreRes = resources.find((item) => item.kind === 'core');
      if (countRes && Number(countRes.value) > 0) {
        const count = Number(countRes.value);
        parts.push(t('scheduling.evidence.perNodeCards', { count }, count));
      }
      if (memPctRes && Number(memPctRes.value) > 0) {
        parts.push(t('scheduling.evidence.perCardMemoryPct', { value: formatSchedulingResource(memPctRes) }));
      } else if (memRes && Number(memRes.value) > 0) {
        parts.push(t('scheduling.evidence.perCardMemory', { value: formatSchedulingResource(memRes) }));
      } else if (isHami && isImplicitMemoryRequest(request)) {
        parts.push(t('scheduling.evidence.defaultMemoryPolicy'));
      }
      if (coreRes && Number(coreRes.value) > 0) {
        parts.push(t('scheduling.evidence.perCardCore', { value: formatSchedulingResource(coreRes) }));
      }
      for (const raw of resources.filter((item) => item.kind === 'raw')) {
        parts.push(`${raw.name}=${formatSchedulingResource(raw)}`);
      }
    } else {
      for (const item of resources) {
        parts.push(`${item.name}=${formatSchedulingResource(item)}`);
      }
    }
    if (!parts.length) continue;
    const detail = parts.join(sep);
    if (requests.length > 1 || request.containerKind !== 'regular') {
      lines.push(t('scheduling.evidence.containerPrefix', { name: request.container, detail }));
    } else {
      lines.push(detail);
    }
  }
  return lines.join(sep);
};

export const shouldAutoExpandConstraints = (pod = {}, containerName, breakdown) => {
  if (getSchedulingDiagnosticStage(pod, containerName) !== 'waiting') return false;
  const { primary } = breakdown ?? getSchedulingBreakdownView(pod, (key) => key);
  return primary.some((item) => CONSTRAINT_DRIVEN_REASONS.has(item.key) || CONSTRAINT_DRIVEN_REASONS.has(item.causeKey));
};

export const getSchedulingNextLink = (pod = {}, { targetNodeUid = '' } = {}, t, containerName, breakdown) => {
  const diag = getSchedulingDiagnosticStage(pod, containerName);
  if (['terminating', 'finished', 'unknown', 'bound'].includes(diag)) return null;
  const targetNode = pod.nodeName || pod.preallocatedNode || '';
  if (targetNode && targetNodeUid && ['bind_failed', 'preallocated', 'allocating', 'allocation_failed', 'node_admission_failed', 'bound_unobserved'].includes(diag)) {
    return {
      label: t('scheduling.action.inspectNode', { node: targetNode }),
      to: { path: `/nodes/${encodeURIComponent(targetNodeUid)}`, query: { nodeName: targetNode } },
    };
  }
  if (diag !== 'waiting') return null;

  const { primary } = breakdown ?? getSchedulingBreakdownView(pod, t);
  const topKey = primary[0]?.key || '';
  if (!topKey) return null;
  if (topKey === 'nodeUnschedulable') {
    return {
      label: t('scheduling.action.openUnschedulableNodes'),
      to: { path: '/nodes', query: { schedulingEligibility: 'temporarilyUnschedulable' } },
    };
  }
  if (topKey === 'fragmented' || topKey === 'nodeDevices') {
    return {
      label: t('scheduling.action.openNodesCapacity'),
      to: { path: '/nodes' },
    };
  }
  if (NODE_NAVIGATION_REASONS.has(topKey)) {
    return {
      label: t('scheduling.action.openNodes'),
      to: { path: '/nodes' },
    };
  }
  if (ACCELERATOR_NAVIGATION_REASONS.has(topKey)) {
    const constraints = describeSchedulingConstraints(pod.constraints || [], pod.gates || []);
    const gpuType = constraints.device.find((item) => item.key === 'useGpuType');
    if (gpuType && gpuType.values.length === 1) {
      // HAMi matches use-gputype as a case-insensitive substring; reuse accelerator keyword search
      // instead of exact full-model type equality so partial model patterns do not drop valid cards.
      return {
        label: t('scheduling.action.searchModelAccelerators', { model: gpuType.values[0] }),
        to: { path: '/accelerators', query: { q: gpuType.values[0] } },
      };
    }
    return {
      label: t('scheduling.action.openAccelerators'),
      to: { path: '/accelerators' },
    };
  }
  return null;
};

export const formatSchedulingPlainSummary = ({
  pod = {},
  stageLabel = '',
  headline = '',
  evidence = '',
  feedback = '',
  nextStep = '',
} = {}) => {
  const lines = [];
  if (pod.namespace || pod.name) {
    lines.push(`Pod: ${pod.namespace ? `${pod.namespace}/` : ''}${pod.name || ''}`);
  }
  if (stageLabel) lines.push(`Stage: ${stageLabel}`);
  if (headline) lines.push(`Reason: ${headline}`);
  if (evidence) lines.push(`Evidence: ${evidence}`);
  if (feedback) lines.push(`Latest visible feedback: ${feedback}`);
  if (nextStep) lines.push(`Next step: ${nextStep}`);
  return lines.join('\n');
};

const DEVICE_LIST_CONSTRAINTS = new Set(['useGpuType', 'noUseGpuType', 'useGpuUuid', 'noUseGpuUuid']);

const parseJSON = (value) => {
  try {
    return JSON.parse(value);
  } catch {
    return undefined;
  }
};

const formatExpression = ({ key = '', operator = '', values = [] } = {}) => (
  Array.isArray(values) && values.length ? `${key} ${operator} ${values.join(', ')}` : `${key} ${operator}`
).trim();

const formatLabelSelector = (selector = {}) => [
  ...Object.entries(selector.matchLabels || {}).map(([key, value]) => `${key}=${value}`),
  ...(selector.matchExpressions || []).map(formatExpression),
];

// Same notation as kubectl describe.
export const formatToleration = ({ key, operator, value, effect, tolerationSeconds } = {}) => {
  let text = `${key || ''}${value ? `=${value}` : ''}${effect ? `:${effect}` : ''}`;
  if (operator === 'Exists' && !value) text = text ? `${text} op=Exists` : 'op=Exists';
  return tolerationSeconds !== undefined && tolerationSeconds !== null ? `${text} for ${tolerationSeconds}s` : text;
};

const describeAffinityTerms = (terms = [], weighted) => terms.map((term) => {
  const podTerm = weighted ? term.podAffinityTerm || {} : term;
  return {
    selector: formatLabelSelector(podTerm.labelSelector),
    topologyKey: podTerm.topologyKey || '',
    namespaces: podTerm.namespaces || [],
    weight: weighted ? term.weight : undefined,
  };
});

export const describeSchedulingConstraints = (constraints = [], gates = []) => {
  const result = {
    nodeSelector: [], device: [], priorityClassName: '', tolerations: [], nodeAffinity: [], podAffinity: [],
    topology: [], other: [], raw: [], gates: [...gates],
  };
  for (const { name = '', value = '', kind = '' } of constraints) {
    if (name.startsWith('nodeSelector.')) {
      result.nodeSelector.push(`${name.slice('nodeSelector.'.length)}=${value}`);
    } else if (kind) {
      // HAMi reads GPU types and UUIDs as comma-separated lists.
      const values = DEVICE_LIST_CONSTRAINTS.has(kind) ? value.split(',').map((item) => item.trim()).filter(Boolean) : [value];
      result.device.push({ key: kind, name, values: values.length ? values : [value] });
    } else if (name === 'priorityClassName') {
      result.priorityClassName = value;
    } else if (['affinity', 'tolerations', 'topologySpreadConstraints'].includes(name)) {
      const parsed = parseJSON(value);
      result.raw.push({ name, text: parsed === undefined ? value : JSON.stringify(parsed, null, 2) });
      if (name === 'tolerations' && Array.isArray(parsed)) {
        result.tolerations = parsed.map(formatToleration);
      } else if (name === 'topologySpreadConstraints' && Array.isArray(parsed)) {
        result.topology = parsed.map((item) => ({
          topologyKey: item.topologyKey || '', maxSkew: item.maxSkew, whenUnsatisfiable: item.whenUnsatisfiable || '',
        }));
      } else if (name === 'affinity' && parsed && typeof parsed === 'object') {
        const node = parsed.nodeAffinity || {};
        const required = node.requiredDuringSchedulingIgnoredDuringExecution?.nodeSelectorTerms || [];
        if (required.length) {
          result.nodeAffinity.push({ mode: 'required', terms: required.map((term) => [
            ...(term.matchExpressions || []), ...(term.matchFields || []),
          ].map(formatExpression)) });
        }
        const preferred = node.preferredDuringSchedulingIgnoredDuringExecution || [];
        if (preferred.length) {
          result.nodeAffinity.push({ mode: 'preferred', terms: preferred.map((item) => [
            ...(item.preference?.matchExpressions || []), ...(item.preference?.matchFields || []),
          ].map(formatExpression)), weights: preferred.map((item) => item.weight) });
        }
        for (const kind of ['podAffinity', 'podAntiAffinity']) {
          const rules = parsed[kind] || {};
          const requiredTerms = describeAffinityTerms(rules.requiredDuringSchedulingIgnoredDuringExecution, false);
          const preferredTerms = describeAffinityTerms(rules.preferredDuringSchedulingIgnoredDuringExecution, true);
          if (requiredTerms.length) result.podAffinity.push({ kind, mode: 'required', terms: requiredTerms });
          if (preferredTerms.length) result.podAffinity.push({ kind, mode: 'preferred', terms: preferredTerms });
        }
      }
    } else {
      result.other.push({ name, value });
    }
  }
  return result;
};

const JSON_TOKEN = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g;

// Rendered as text nodes, so values never become markup.
export const tokenizeJSON = (text = '') => {
  const segments = [];
  let last = 0;
  for (const match of text.matchAll(JSON_TOKEN)) {
    if (match.index > last) segments.push({ text: text.slice(last, match.index), type: 'plain' });
    if (match[1] !== undefined) {
      segments.push({ text: match[1], type: match[2] ? 'key' : 'string' });
      if (match[2]) segments.push({ text: match[2], type: 'plain' });
    } else {
      segments.push({ text: match[0], type: match[3] ? 'literal' : 'number' });
    }
    last = match.index + match[0].length;
  }
  if (last < text.length) segments.push({ text: text.slice(last), type: 'plain' });
  return segments;
};
