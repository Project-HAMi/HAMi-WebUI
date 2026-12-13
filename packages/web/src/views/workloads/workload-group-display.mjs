import { h, resolveComponent } from 'vue';
import { formatRankingValue } from '../../components/tab-top-state.mjs';
import { timeParse } from '../../utils/index.js';

const round2 = (value) => {
  if (!Number.isFinite(value)) return 0;
  return Math.round(value * 100) / 100;
};

export const buildWorkloadGroupLocation = (group, query = {}) => {
  const uid = typeof group?.owner?.uid === 'string' ? group.owner.uid.trim() : '';
  if (!uid) return null;
  const cleanQuery = {};
  if (typeof query?.deviceId === 'string' && query.deviceId.trim()) {
    cleanQuery.deviceId = query.deviceId.trim();
  }
  if (typeof query?.nodeUid === 'string' && query.nodeUid.trim()) {
    cleanQuery.nodeUid = query.nodeUid.trim();
  }
  return Object.keys(cleanQuery).length
    ? { name: 'workload-group-detail', params: { uid }, query: cleanQuery }
    : { name: 'workload-group-detail', params: { uid } };
};

export const resolveGroupDeviceNodeUid = (
  group,
  { deviceId, nodeName, rawCards = [], rawNodes = [] } = {},
) => {
  const cleanDeviceId = typeof deviceId === 'string' ? deviceId.trim() : '';
  if (!cleanDeviceId) return '';
  const cleanNodeName = typeof nodeName === 'string' ? nodeName.trim() : '';
  const groupNodes = Array.isArray(group?.nodes) ? group.nodes : [];
  const cards = Array.isArray(rawCards) ? rawCards : [];
  const nodes = Array.isArray(rawNodes) ? rawNodes : [];

  if (cleanNodeName) {
    const groupMatch = groupNodes.find((n) => n?.name === cleanNodeName && n?.uid);
    if (groupMatch) return String(groupMatch.uid).trim();
    const cardMatch = cards.find((c) => c?.uuid === cleanDeviceId && c?.nodeName === cleanNodeName && c?.nodeUid);
    if (cardMatch) return String(cardMatch.nodeUid).trim();
    const nodeMatch = nodes.find((n) => n?.name === cleanNodeName && n?.uid);
    return nodeMatch ? String(nodeMatch.uid).trim() : '';
  }

  // Without an explicit node filter (legacy bare deviceId URL), keep cross-node scope
  // unless the workload itself only runs on a single node; never infer uniqueness from registered cards.
  const uniqueGroupUids = [...new Set(groupNodes.map((n) => String(n?.uid || '').trim()).filter(Boolean))];
  return uniqueGroupUids.length === 1 ? uniqueGroupUids[0] : '';
};

export const formatMemoryGiB = (memoryMib) => {
  const mib = Number(memoryMib || 0);
  if (!Number.isFinite(mib) || mib <= 0) return '0 GiB';
  return `${round2(mib / 1024)} GiB`;
};

export const formatCreateTime = (value) => {
  if (typeof value !== 'string' || !value.trim()) return '--';
  const parsed = new Date(value);
  if (Number.isNaN(parsed.getTime())) return '--';
  return timeParse(parsed);
};

const CARD_FACET_SEP = '\u0000';

// Encode a node-scoped card filter option value so identical device IDs on
// different nodes (for example NPU-0 on node-a and node-b) remain distinct.
export const encodeCardFacetValue = (nodeName, uuid) => {
  const cleanUuid = typeof uuid === 'string' ? uuid.trim() : '';
  if (!cleanUuid) return '';
  const cleanNode = typeof nodeName === 'string' ? nodeName.trim() : '';
  return cleanNode ? `${cleanNode}${CARD_FACET_SEP}${cleanUuid}` : cleanUuid;
};

export const decodeCardFacetValue = (raw) => {
  if (typeof raw !== 'string' || !raw) return { nodeName: '', uuid: '' };
  const idx = raw.indexOf(CARD_FACET_SEP);
  if (idx < 0) return { nodeName: '', uuid: raw.trim() };
  return {
    nodeName: raw.slice(0, idx).trim(),
    uuid: raw.slice(idx + 1).trim(),
  };
};

export const resolveCardFacetActiveValue = (nodeName, deviceId) => {
  const cleanUuid = typeof deviceId === 'string' ? deviceId.trim() : '';
  if (!cleanUuid) return undefined;
  const cleanNode = typeof nodeName === 'string' ? nodeName.trim() : '';
  if (cleanNode) return encodeCardFacetValue(cleanNode, cleanUuid);
  // Keep legacy bare deviceId URLs cross-node without inferring uniqueness from registered cards.
  return cleanUuid;
};

export const getActiveAllocated = (group, { deviceId } = {}) => {
  if (typeof deviceId === 'string' && deviceId.trim() && group?.scopedAllocated) {
    return group.scopedAllocated;
  }
  return group?.allocated || {
    hasAllocation: false,
    hasUnconfirmed: false,
    cardCount: 0,
    vgpuCount: 0,
    coresKnown: true,
    memoryMib: 0,
  };
};

const RESOLUTION_NOTE_KEYS = Object.freeze({
  lookup_disabled: 'task.group.resolutionNote.lookupDisabled',
  forbidden: 'task.group.resolutionNote.forbidden',
  timeout: 'task.group.resolutionNote.timeout',
  not_found: 'task.group.resolutionNote.notFound',
  uid_mismatch: 'task.group.resolutionNote.notFound',
  error: 'task.group.resolutionNote.failed',
  ray_lookup_off: 'task.group.resolutionNote.rayLookupOff',
  jobset_lookup_off: 'task.group.resolutionNote.jobsetLookupOff',
});

export const getResolutionNoteKey = (note) => {
  if (typeof note !== 'string' || !note.trim()) return '';
  return RESOLUTION_NOTE_KEYS[note] || 'task.group.resolutionNote.generic';
};

export const buildOptionListWithCounts = (counts, activeValue, allLabel) => {
  const entries = counts && typeof counts === 'object'
    ? Object.entries(counts)
      .filter(([key, count]) => key && Number.isInteger(count) && count >= 0)
      .sort(([left], [right]) => left.localeCompare(right))
    : [];
  const options = [{ label: allLabel, value: '' }];
  const seen = new Set();
  for (const [name, count] of entries) {
    seen.add(name);
    options.push({ label: name, value: name, count });
  }
  if (typeof activeValue === 'string' && activeValue && !seen.has(activeValue)) {
    options.push({ label: activeValue, value: activeValue, count: 0 });
  }
  return options;
};

// Member problems while the workload as a whole runs, such as "1 pending, 1 abnormal".
export const memberIssueHint = (summary, translate) => {
  const parts = [];
  const pending = Number(summary?.pendingPods || 0);
  const abnormal = Number(summary?.abnormalPods || 0);
  if (pending > 0 && summary?.status !== 'pending') parts.push(translate('task.group.pendingCount', { count: pending }, pending));
  if (abnormal > 0 && !['error', 'failed', 'not_ready', 'unknown'].includes(summary?.status)) {
    parts.push(translate('task.group.abnormalCount', { count: abnormal }, abnormal));
  }
  return parts.join(translate('task.group.listSeparator'));
};

// Official marks only for controllers identified by API group and kind.
const FRAMEWORK_ICONS = Object.freeze({
  'kubeflow.org/PyTorchJob': 'logo-pytorch',
  'kubeflow.org/TFJob': 'logo-kubeflow',
  'kubeflow.org/MPIJob': 'logo-kubeflow',
  'kubeflow.org/XGBoostJob': 'logo-kubeflow',
  'kubeflow.org/PaddleJob': 'logo-kubeflow',
  'kubeflow.org/Notebook': 'logo-kubeflow',
  'trainer.kubeflow.org/TrainJob': 'logo-kubeflow',
  'ray.io/RayCluster': 'logo-ray',
  'ray.io/RayJob': 'logo-ray',
  'ray.io/RayService': 'logo-ray',
  'serving.kserve.io/InferenceService': 'logo-kserve',
  'batch.volcano.sh/Job': 'logo-volcano',
  'argoproj.io/Workflow': 'logo-argo',
});

export const workloadKindIcon = (owner = {}, available = () => true) => {
  const group = String(owner.apiVersion || '').split('/').slice(0, -1).join('/');
  const icon = FRAMEWORK_ICONS[`${group}/${owner.kind}`];
  return icon && available(icon) ? icon : 'kubernetes';
};

export const formatComputeEquivalent = (cores, coresKnown, translate) => {
  if (coresKnown !== false && (cores === undefined || cores === null)) return `0 ${translate('dashboard.acceleratorEquivalentUnit')}`;
  if (coresKnown === false || cores === undefined || cores === null) return '--';
  const value = Number(cores);
  if (!Number.isFinite(value)) return '--';
  return `${round2(value / 100)} ${translate('dashboard.acceleratorEquivalentUnit')}`;
};

// Cluster allocatable capacity reported by /api/v1/workloads when every
// accelerator node and configured card has complete, known capacity.
export const readClusterCapacity = (reply) => {
  const cap = reply?.clusterCapacity;
  if (!cap || typeof cap !== 'object') {
    return { memoryGiB: null, compute: null };
  }
  const memMiB = cap.memoryMib != null ? Number(cap.memoryMib) : NaN;
  const cores = cap.computeCores != null ? Number(cap.computeCores) : NaN;
  return {
    memoryGiB: Number.isFinite(memMiB) && memMiB > 0 ? memMiB / 1024 : null,
    compute: Number.isFinite(cores) && cores > 0 ? cores / 100 : null,
  };
};

export const formatPartialMetricAmount = (value, unit, partial) => (
  partial && value === 0
    ? '--'
    : formatRankingValue(value, unit)
);

export const projectNamespaceAllocation = ({
  entries = [],
  metric = 'memory',
  capacity = null,
  unit = '',
  formatShare = (share) => `${Math.round(share * 1000) / 10}%`,
  palette = [],
} = {}) => {
  const isMemory = metric === 'memory';
  const hasClusterCapacity = Number.isFinite(capacity) && capacity > 0;
  const rawRows = (Array.isArray(entries) ? entries : [])
    .map((entry) => {
      const rawComputeCores = entry.computeCoresExact != null && Number.isFinite(Number(entry.computeCoresExact))
        ? Number(entry.computeCoresExact)
        : Number(entry.computeCores || 0);
      return {
        namespace: entry.namespace,
        workloads: Number(entry.workloads || 0),
        value: isMemory ? Number(entry.memoryMib || 0) / 1024 : rawComputeCores / 100,
        coresKnown: entry.coresKnown !== false,
        memoryKnown: entry.memoryKnown !== false,
      };
    })
    .filter((entry) => entry.namespace && (
      isMemory ? (entry.value > 0 || !entry.memoryKnown) : (entry.value > 0 || !entry.coresKnown)
    ))
    .sort((a, b) => b.value - a.value || a.namespace.localeCompare(b.namespace));

  const allocatedSum = rawRows.reduce((acc, item) => acc + item.value, 0);
  const hasPartial = isMemory
    ? rawRows.some((row) => !row.memoryKnown)
    : rawRows.some((row) => !row.coresKnown);
  // Percentages are against cluster allocatable capacity when confirmed, never clamped on overcommit;
  // when cluster capacity is unconfirmed, percentages reflect shares of known allocations.
  const denominator = hasClusterCapacity ? capacity : allocatedSum;
  const isOvercommitted = hasClusterCapacity && allocatedSum > capacity + 1e-6;

  const rows = rawRows.map((item, index) => {
    const share = denominator > 0 ? item.value / denominator : 0;
    const partial = isMemory ? !item.memoryKnown : !item.coresKnown;
    const nothingCounted = partial && item.value === 0;
    const showShare = denominator > 0 && !nothingCounted;
    return {
      ...item,
      color: palette.length ? palette[index % palette.length] : '',
      partial,
      nothingCounted,
      share,
      valueDisplay: formatPartialMetricAmount(item.value, unit, partial),
      shareDisplay: showShare ? formatShare(share) : '--',
    };
  });

  const remainingCapacity = hasClusterCapacity && !isOvercommitted
    ? Math.max(0, capacity - allocatedSum)
    : 0;
  const unallocatedValue = !hasPartial ? remainingCapacity : 0;
  const unknownRemainderValue = hasPartial ? remainingCapacity : 0;
  const overcommitAmountDisplay = isOvercommitted
    ? formatPartialMetricAmount(allocatedSum - capacity, unit, hasPartial)
    : '';
  const summaryPercent = hasClusterCapacity && capacity && !(hasPartial && allocatedSum === 0)
    ? formatShare(allocatedSum / capacity)
    : '';
  const centerPrimary = summaryPercent || formatPartialMetricAmount(allocatedSum, '', hasPartial);
  const centerSecondary = hasClusterCapacity
    ? `${formatPartialMetricAmount(allocatedSum, '', hasPartial)} / ${formatRankingValue(capacity, unit)}`
    : unit;

  let footerKind = null;
  if (isOvercommitted) footerKind = 'over';
  else if (hasClusterCapacity && hasPartial) footerKind = 'unknown';
  else if (unallocatedValue > 0.01) footerKind = 'free';
  else if (!hasClusterCapacity && hasPartial && allocatedSum === 0) footerKind = 'unknown';
  else if (!hasClusterCapacity) footerKind = 'fallback';

  const hasNamespaceEntries = Array.isArray(entries) && entries.some((entry) => entry && entry.namespace);
  const emptyReason = rows.length > 0
    ? null
    : (!isMemory && hasNamespaceEntries ? 'no_reportable_compute' : 'no_allocation');

  return {
    rows,
    allocatedSum,
    hasClusterCapacity,
    hasPartial,
    isOvercommitted,
    unallocatedValue,
    unknownRemainderValue,
    overcommitAmountDisplay,
    summaryPercent,
    centerPrimary,
    centerSecondary,
    footerKind,
    emptyReason,
  };
};

const ABNORMAL_CONTAINER_STATUSES = new Set(['error', 'failed', 'not_ready', 'unknown', 'abnormal']);

const ALLOCATION_STATE_KEYS = Object.freeze({
  allocated: 'task.group.allocationState.allocated',
  released: 'task.group.allocationState.released',
  requested_unobserved: 'task.group.allocationState.requestedUnobserved',
  unrequested: 'task.group.allocationState.unrequested',
});

export const getAllocationStateKey = (state) => ALLOCATION_STATE_KEYS[state] || '';

// GPU-bearing containers stay visible first; healthy CPU-only containers collapse behind a toggle
// unless one is abnormal or has restart/termination history, so failures and recoveries are never hidden.
export const partitionPodContainers = (containers = []) => {
  const list = Array.isArray(containers) ? containers : [];
  const primary = [];
  const collapsibleCpu = [];
  for (const container of list) {
    if (!container?.name) continue;
    const isGpu = container.allocationState !== 'unrequested'
      || (Array.isArray(container.devices) && container.devices.length > 0);
    const isAbnormal = ABNORMAL_CONTAINER_STATUSES.has(container.status);
    const restartCount = Number(container.statusDetail?.restartCount || 0);
    const lastReason = typeof container.statusDetail?.lastTerminationReason === 'string'
      ? container.statusDetail.lastTerminationReason.trim()
      : '';
    const hasRestartHistory = (Number.isInteger(restartCount) && restartCount > 0)
      || (lastReason !== '' && lastReason !== 'Completed');
    if (isGpu || isAbnormal || hasRestartHistory) {
      primary.push(container);
    } else {
      collapsibleCpu.push(container);
    }
  }
  // If every container in the Pod is healthy CPU-only, show them directly rather than hiding everything.
  if (!primary.length && collapsibleCpu.length) {
    return { primary: collapsibleCpu, collapsibleCpu: [] };
  }
  return { primary, collapsibleCpu };
};

// Strips a redundant trailing "mode" suffix when composing concise device-mode labels
// without mutating shared card.splitMode.* translations.
export const formatDeviceModeDisplay = (modeText, redundantSuffix = '') => {
  const text = String(modeText || '').trim();
  const suffix = String(redundantSuffix || '').trim();
  if (!text || !suffix) return text;
  const escaped = suffix.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const pattern = /^[A-Za-z]/.test(suffix)
    ? new RegExp(`\\s+${escaped}$`, 'i')
    : new RegExp(`\\s*${escaped}$`);
  const stripped = text.replace(pattern, '').trim();
  return stripped || text;
};

// Build normalized resource pill segments and descriptive hover tooltip for both
// allocated workloads/containers and requested/pending resources.
export const buildResourcePillData = ({
  requested = false,
  cardCount = null,
  compute = null,
  computeUnlimited = false,
  memoryMiB = null,
  memoryPercent = null,
  raw = [],
  pendingPods = 0,
  unconfirmed = false,
} = {}, t) => {
  const rawList = Array.isArray(raw) ? raw.filter(Boolean) : [];
  const hasCardCount = cardCount != null && Number.isFinite(Number(cardCount)) && Number(cardCount) > 0;
  const hasComputeValue = compute != null && Number.isFinite(Number(compute));
  const hasMemoryMiB = memoryMiB != null && Number.isFinite(Number(memoryMiB)) && Number(memoryMiB) >= 0;
  const hasMemoryPercent = memoryPercent != null && Number.isFinite(Number(memoryPercent)) && Number(memoryPercent) > 0;
  const hasStandardDim = hasCardCount || hasComputeValue || computeUnlimited || hasMemoryMiB || hasMemoryPercent;

  const sep = t('task.group.listSeparator');

  if (!hasStandardDim && rawList.length) {
    const joined = rawList.join(sep);
    return {
      requested: Boolean(requested),
      rawOnly: true,
      segments: [...rawList],
      title: requested ? t('task.group.resourceSummaryRequested', { value: joined }) : joined,
    };
  }

  const tooltipParts = [];
  const countNum = hasCardCount ? Number(cardCount) : null;
  const cardsText = countNum !== null ? String(countNum) : '--';
  if (countNum !== null) {
    tooltipParts.push(t('task.group.resourceSummaryCards', { count: countNum }, countNum));
  }

  let computeText = '--';
  if (computeUnlimited) {
    computeText = t('common.notLimited');
    tooltipParts.push(t('task.group.resourceSummaryComputeUnlimited'));
  } else if (hasComputeValue) {
    const equiv = round2(Number(compute) / 100);
    computeText = String(equiv);
    tooltipParts.push(t('task.group.computeEquivalent', { value: equiv }));
  } else {
    tooltipParts.push(t('task.group.resourceSummaryComputeUnknown'));
  }

  let memoryText = '--';
  if (hasMemoryMiB && Number(memoryMiB) > 0 && hasMemoryPercent) {
    const mibText = formatMemoryGiB(Number(memoryMiB));
    const pct = round2(Number(memoryPercent));
    memoryText = `${mibText} + ${pct}%`;
    tooltipParts.push(t('task.group.resourceSummaryMemory', { value: mibText }));
    tooltipParts.push(t('task.group.memoryPercent', { value: pct }));
  } else if (hasMemoryMiB) {
    memoryText = formatMemoryGiB(Number(memoryMiB));
    tooltipParts.push(t('task.group.resourceSummaryMemory', { value: memoryText }));
  } else if (hasMemoryPercent) {
    const pct = round2(Number(memoryPercent));
    memoryText = `${pct}%`;
    tooltipParts.push(t('task.group.memoryPercent', { value: pct }));
  } else {
    tooltipParts.push(t('task.group.resourceSummaryMemoryUnknown'));
  }

  const segments = [cardsText, computeText, memoryText, ...rawList];
  tooltipParts.push(...rawList);
  const joined = tooltipParts.join(sep);
  const unallocatedPending = !requested && Number(pendingPods) > 0 ? Number(pendingPods) : 0;
  const hasUnconfirmedGap = !requested && Boolean(unconfirmed);
  let title = joined;
  if (requested && joined) {
    title = t('task.group.resourceSummaryRequested', { value: joined });
  } else if (hasUnconfirmedGap && joined) {
    title = t('task.group.resourceSummaryAllocatedUnconfirmed', { value: joined });
  } else if (unallocatedPending > 0 && joined) {
    title = t('task.group.resourceSummaryAllocatedPending', { value: joined, count: unallocatedPending }, unallocatedPending);
  }

  return {
    requested: Boolean(requested),
    ...(hasUnconfirmedGap ? { unconfirmed: true } : {}),
    rawOnly: false,
    segments,
    title,
  };
};

// Shared `.task-gpu-cell` pill renderer used across Workloads tables and inspector drawers.
export const renderResourceSummaryPill = (pill, { helpNode = null } = {}) => {
  const segments = Array.isArray(pill?.segments) ? pill.segments : [];
  if (!segments.length) return null;
  const infoChildren = segments.map((seg, idx) => {
    const isComputeSlot = !pill.rawOnly && idx === 1;
    const children = isComputeSlot && helpNode ? [seg, helpNode] : [seg];
    return h('span', idx === 0 ? null : { class: 'task-gpu-cell-segment' }, children);
  });
  const classes = ['task-gpu-cell'];
  if (pill.requested) classes.push('task-gpu-cell--requested');
  if (pill.unconfirmed) classes.push('task-gpu-cell--partial');
  return h('div', {
    class: classes.join(' '),
    title: pill.title || undefined,
  }, [
    h('span', { class: 'task-gpu-cell-icon', 'aria-hidden': 'true' }, [
      h(resolveComponent('svg-icon'), { icon: 'vgpu-card', style: { fontSize: '14px' } }),
    ]),
    h('span', { class: 'task-gpu-cell-info' }, infoChildren),
  ]);
};

export const describePodResourceSummary = (row, t) => {
  if (row?.pending) {
    const hasExplicitCores = Boolean(row.requestHasCores || (row.requestCores != null && Number(row.requestCores) > 0));
    const hasRequestDims = (Number(row.requestCount || 0) > 0)
      || hasExplicitCores
      || (Number(row.requestMemoryMiB || 0) > 0)
      || (Number(row.requestMemoryPercent || 0) > 0)
      || (Array.isArray(row.requestRaw) && row.requestRaw.length > 0);
    if (!hasRequestDims) return { kind: 'empty', text: t('task.statusPending') };
    return {
      kind: 'pill',
      pill: buildResourcePillData({
        requested: true,
        cardCount: Number(row.requestCount || 0) > 0 ? Number(row.requestCount) : null,
        compute: hasExplicitCores ? Number(row.requestCores || 0) : null,
        memoryMiB: Number(row.requestMemoryMiB || 0) > 0 ? Number(row.requestMemoryMiB) : null,
        memoryPercent: Number(row.requestMemoryPercent || 0) > 0 ? Number(row.requestMemoryPercent) : null,
        raw: row.requestRaw,
      }, t),
    };
  }
  if (!row?.hasAllocation) {
    return {
      kind: 'empty',
      text: row?.hasUnconfirmed ? t('task.group.allocationUnconfirmed') : t('task.group.noGpu'),
    };
  }
  const rawCardCount = row.cardCount != null ? row.cardCount : row.vgpu;
  const compute = row.coresKnown !== false && row.cores != null ? Number(row.cores) : null;
  const rawMemoryMiB = row.memoryMiB != null ? Number(row.memoryMiB) : 0;
  const memoryMiB = row.memoryComplete === false && rawMemoryMiB === 0 ? null : rawMemoryMiB;
  return {
    kind: 'pill',
    pill: buildResourcePillData({
      requested: false,
      cardCount: Number(rawCardCount || 0) > 0 ? Number(rawCardCount) : null,
      compute,
      memoryMiB,
      unconfirmed: Boolean(row.hasUnconfirmed),
    }, t),
  };
};

export const renderPodResourceSummary = (row, t, { mutedClass = '' } = {}) => {
  const summary = describePodResourceSummary(row, t);
  if (summary.kind === 'empty') return h('span', { class: mutedClass }, summary.text);
  return renderResourceSummaryPill(summary.pill);
};
