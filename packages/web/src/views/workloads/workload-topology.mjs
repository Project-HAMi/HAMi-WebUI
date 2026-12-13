import { canPairStructuredResources, formatSchedulingResource, getWorkloadRequestTotals } from './scheduling-display.mjs';

export const GROUP_POD_LIMIT = 4;
// Above this many members the middle column shows groups only.
export const COMPACT_POD_THRESHOLD = 40;

const ABNORMAL = new Set(['error', 'failed', 'not_ready', 'unknown', 'abnormal']);
const KNOWN_SHAPES = new Set(['whole', 'soft', 'enpu', 'mig', 'template']);

export const cardKeyOf = (nodeUid, nodeName, deviceId) => `${nodeUid || nodeName || ''}|${deviceId}`;

export const isIssueStatus = (status) => status === 'pending' || ABNORMAL.has(status);

export const containerRestartCount = (container) => {
  const count = Number(container?.statusDetail?.restartCount || 0);
  return Number.isInteger(count) && count > 0 ? count : 0;
};

export const containerLastTerminationReason = (container) => {
  const raw = container?.statusDetail?.lastTerminationReason;
  return typeof raw === 'string' ? raw.trim() : '';
};

export const containerHasAbnormalLastTermination = (container) => {
  const reason = containerLastTerminationReason(container);
  return reason !== '' && reason !== 'Completed';
};

// Strictly distinguishes "" / absent (uninterpreted vendor such as Hygon/MLU/MetaX/AMD -> omit phrase)
// from explicit "unknown" (provider reported unknown shape -> "Allocation shape unknown").
export function deriveCardAllocationShape(deviceRecords = []) {
  const records = Array.isArray(deviceRecords) ? deviceRecords.filter(Boolean) : [];
  if (!records.length) {
    return { kind: 'uninterpreted', profiles: [], templates: [], someMissing: false };
  }
  const known = new Set();
  const migProfiles = new Set();
  const vnpuTemplates = new Set();
  let migMissing = false;
  let templateMissing = false;
  let hasExplicitUnknown = false;
  let hasUninterpreted = false;

  for (const record of records) {
    const shape = typeof record.allocationShape === 'string' ? record.allocationShape.trim() : '';
    if (KNOWN_SHAPES.has(shape)) {
      known.add(shape);
      const tpl = typeof record.template === 'string' ? record.template.trim() : '';
      if (shape === 'mig') {
        if (tpl) migProfiles.add(tpl);
        else migMissing = true;
      } else if (shape === 'template') {
        if (tpl) vnpuTemplates.add(tpl);
        else templateMissing = true;
      }
    } else if (shape === 'unknown') {
      hasExplicitUnknown = true;
    } else {
      hasUninterpreted = true;
    }
  }

  if (known.size === 0) {
    return {
      kind: hasExplicitUnknown ? 'unknown' : 'uninterpreted',
      profiles: [],
      templates: [],
      someMissing: false,
    };
  }
  if (hasExplicitUnknown || hasUninterpreted) {
    return { kind: 'partial_unknown', profiles: [], templates: [], someMissing: false };
  }
  if (known.size > 1) {
    return { kind: 'mixed', profiles: [], templates: [], someMissing: false };
  }
  const [single] = known;
  if (single === 'mig') {
    return { kind: 'mig', profiles: [...migProfiles].sort(), templates: [], someMissing: migMissing };
  }
  if (single === 'template') {
    return { kind: 'template', profiles: [], templates: [...vnpuTemplates].sort(), someMissing: templateMissing };
  }
  return { kind: single, profiles: [], templates: [], someMissing: false };
}

export function formatCardShapePhrase(shapeInfo, cardMode, t) {
  if (!shapeInfo || shapeInfo.kind === 'uninterpreted') return '';
  switch (shapeInfo.kind) {
    case 'whole':
      return t('task.group.cardShape.whole');
    case 'soft':
      return t(cardMode === 'hami-core' ? 'task.group.cardShape.softHamiCore' : 'task.group.cardShape.soft');
    case 'enpu':
      return t('task.group.cardShape.enpu');
    case 'mig': {
      const profiles = shapeInfo.profiles || [];
      if (profiles.length === 1 && !shapeInfo.someMissing) {
        return t('task.group.cardShape.migNamed', { profile: profiles[0] });
      }
      if (profiles.length > 1 && !shapeInfo.someMissing) {
        return t('task.group.cardShape.migMultiple');
      }
      if (profiles.length >= 1 && shapeInfo.someMissing) {
        return t('task.group.cardShape.migPartialUnknown');
      }
      return t('task.group.cardShape.migUnknown');
    }
    case 'template': {
      const templates = shapeInfo.templates || [];
      if (templates.length === 1 && !shapeInfo.someMissing) {
        return t('task.group.cardShape.templateNamed', { template: templates[0] });
      }
      if (templates.length > 1 && !shapeInfo.someMissing) {
        return t('task.group.cardShape.templateMultiple');
      }
      if (templates.length >= 1 && shapeInfo.someMissing) {
        return t('task.group.cardShape.templatePartialUnknown');
      }
      return t('task.group.cardShape.templateUnknown');
    }
    case 'mixed':
      return t('task.group.cardShape.mixed');
    case 'partial_unknown':
      return t('task.group.cardShape.partialUnknown');
    case 'unknown':
      return t('task.group.cardShape.unknown');
    default:
      return '';
  }
}

export function classifyCardCoTenancy(card = {}) {
  const rawCount = card.otherWorkloadCount;
  const hasCount = rawCount !== undefined && rawCount !== null && rawCount !== '' && Number.isFinite(Number(rawCount));
  const count = hasCount ? Math.max(0, Math.trunc(Number(rawCount))) : null;
  const complete = card.otherWorkloadCountComplete === true;
  const ownMem = Number(card.memoryMib || 0);
  const cardMem = Number(card.cardMemoryMib || 0);
  const memShared = Number.isFinite(cardMem) && Number.isFinite(ownMem) && cardMem > ownMem;

  if (hasCount) {
    if (complete && count === 0 && !memShared) return { state: 'sole', count: 0 };
    if (complete && count === 0 && memShared) return { state: 'verify', count: 0 };
    if (complete && count > 0) return { state: 'shared', count };
    if (!complete && count > 0) return { state: 'shared_at_least', count };
    return { state: 'unknown', count: 0 };
  }
  if (memShared) return { state: 'shared_memory', count: null };
  return { state: 'unknown', count: null };
}

export const isCardMemoryComplete = (card) => (
  card?.cardMemoryComplete !== undefined && card?.cardMemoryComplete !== null
    ? Boolean(card.cardMemoryComplete)
    : card?.otherWorkloadCountComplete !== false
);

// Matches backend whole-card unknown memory rule (e.g. native MetaX whole card with placeholder stripped to 0).
export const hasUnknownWholeMemoryDevice = (devices = []) => (
  Array.isArray(devices) && devices.some((d) => d?.allocationShape === 'whole' && Number(d?.allocatedMem || 0) === 0)
);

export const isOwnCardMemoryComplete = (card) => {
  if (card?.ownMemoryComplete !== undefined && card?.ownMemoryComplete !== null) {
    return Boolean(card.ownMemoryComplete);
  }
  return !(card?.shapeInfo?.kind === 'whole' && Number(card?.memoryMib || 0) === 0 && !isCardMemoryComplete(card));
};

// Summarizes a workload's occupied cards for graphical capacity & co-tenancy bars.
export function summarizeWorkloadCards(cards = []) {
  const list = Array.isArray(cards) ? cards.filter(Boolean) : [];
  const modelMap = new Map();
  let ownMiB = 0;
  let cardMiB = 0;
  let otherMiB = 0;
  let totalMiB = 0;
  let freeMiB = 0;
  let allCapacityKnown = list.length > 0;
  let allAllocationsComplete = list.length > 0;
  let allMemoryComplete = list.length > 0;
  let allOwnMemoryComplete = list.length > 0;
  const sole = [];
  const shared = [];
  const verify = [];
  const unknown = [];

  for (const card of list) {
    const model = typeof card.model === 'string' ? card.model.trim() : '';
    const vendor = typeof card.vendor === 'string' ? card.vendor.trim() : '';
    const modelKey = `${vendor}|${model}`;
    const existing = modelMap.get(modelKey);
    if (existing) existing.count += 1;
    else modelMap.set(modelKey, { model, vendor, count: 1 });

    const own = Math.max(0, Number(card.memoryMib || 0));
    const whole = Math.max(Number(card.cardMemoryMib || 0), own);
    const total = Number(card.memoryTotalMib || 0);
    ownMiB += own;
    cardMiB += whole;
    otherMiB += Math.max(0, whole - own);
    if (Number.isFinite(total) && total > 0) {
      totalMiB += total;
      freeMiB += Math.max(0, total - whole);
    } else {
      allCapacityKnown = false;
    }
    if (card.otherWorkloadCountComplete !== true) allAllocationsComplete = false;
    if (!isCardMemoryComplete(card)) allMemoryComplete = false;
    if (!isOwnCardMemoryComplete(card)) allOwnMemoryComplete = false;

    const ct = card.coTenancy || classifyCardCoTenancy(card);
    if (ct.state === 'sole') sole.push(card);
    else if (ct.state === 'shared' || ct.state === 'shared_at_least' || ct.state === 'shared_memory') shared.push(card);
    else if (ct.state === 'verify') verify.push(card);
    else unknown.push(card);
  }

  const scaleMiB = allCapacityKnown ? Math.max(totalMiB, cardMiB + freeMiB) : 0;
  const toPct = (v) => (scaleMiB > 0 ? Math.min(100, Math.round((v / scaleMiB) * 1000) / 10) : 0);
  const ownPct = toPct(ownMiB);
  const otherPct = Math.max(0, toPct(cardMiB) - ownPct);

  return {
    cardCount: list.length,
    models: [...modelMap.values()].sort((a, b) => b.count - a.count || a.model.localeCompare(b.model)),
    memory: {
      ownMiB,
      otherMiB,
      cardMiB,
      totalMiB: allCapacityKnown ? totalMiB : 0,
      freeMiB: allCapacityKnown ? freeMiB : 0,
      allCapacityKnown,
      allAllocationsComplete,
      allMemoryComplete,
      allOwnMemoryComplete,
      overAllocated: allCapacityKnown && cardMiB > totalMiB,
      ownPct,
      otherPct,
    },
    coTenancy: { sole, shared, verify, unknown },
  };
}

const readSinglePercent = (resources, kind) => {
  const matches = (resources || []).filter((r) => r?.kind === kind);
  if (matches.length !== 1 || matches[0].unit !== '%') return null;
  const value = Number(matches[0].value);
  return Number.isFinite(value) && value > 0 ? value : null;
};

const K8S_QUANTITY_RE = /^([+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)(Ki|Mi|Gi|Ti|Pi|Ei|[numkMGTPE])?$/;
const K8S_QUANTITY_FACTORS = Object.freeze({
  Ki: { factor: 1024, system: 'binary' },
  Mi: { factor: 1024 ** 2, system: 'binary' },
  Gi: { factor: 1024 ** 3, system: 'binary' },
  Ti: { factor: 1024 ** 4, system: 'binary' },
  Pi: { factor: 1024 ** 5, system: 'binary' },
  Ei: { factor: 1024 ** 6, system: 'binary' },
  n: { factor: 1e-9, system: 'decimal' },
  u: { factor: 1e-6, system: 'decimal' },
  m: { factor: 1e-3, system: 'decimal' },
  '': { factor: 1, system: 'decimal' },
  k: { factor: 1e3, system: 'decimal' },
  M: { factor: 1e6, system: 'decimal' },
  G: { factor: 1e9, system: 'decimal' },
  T: { factor: 1e12, system: 'decimal' },
  P: { factor: 1e15, system: 'decimal' },
  E: { factor: 1e18, system: 'decimal' },
});

const parseRawItem = (r) => {
  const display = `${r.name}: ${formatSchedulingResource(r)}`;
  const rawVal = r.value !== undefined ? String(r.value).trim() : '';
  const unit = r.unit ? String(r.unit).trim() : '';
  const qtyText = `${rawVal}${unit}`;
  const match = qtyText ? K8S_QUANTITY_RE.exec(qtyText) : null;
  if (match) {
    const num = Number(match[1]);
    const suffix = match[2] || '';
    const spec = K8S_QUANTITY_FACTORS[suffix];
    if (Number.isFinite(num) && spec) {
      return {
        name: r.name,
        kind: 'quantity',
        base: num * spec.factor,
        factor: spec.factor,
        suffix,
        system: spec.system,
        unit: '',
        raw: r,
        display,
      };
    }
  }
  const numOnly = rawVal !== '' ? Number(rawVal) : NaN;
  if (Number.isFinite(numOnly)) {
    return {
      name: r.name,
      kind: 'unit',
      base: numOnly,
      factor: 1,
      suffix: unit,
      system: 'unit',
      unit,
      raw: r,
      display,
    };
  }
  return {
    name: r.name,
    kind: 'raw',
    base: NaN,
    factor: 1,
    suffix: '',
    system: 'raw',
    unit,
    raw: r,
    display,
  };
};

const isCompatibleRawEntry = (a, b) => (
  a.summable !== false && b.summable !== false && (
    (a.kind === 'quantity' && b.kind === 'quantity')
    || (a.kind === 'unit' && b.kind === 'unit' && a.unit === b.unit)
  )
);

const formatCombinedRawDisplay = (a, b, base) => {
  if (a.kind === 'unit') {
    const scaled = Math.round(base * 1e6) / 1e6;
    return `${a.name}: ${formatSchedulingResource({ ...a.raw, value: String(scaled), unit: a.unit })}`;
  }
  const useSmaller = a.factor <= b.factor ? a : b;
  const sameSystem = a.system === b.system || a.suffix === '' || b.suffix === '';
  const targetFactor = sameSystem ? useSmaller.factor : 1;
  const targetSuffix = sameSystem ? useSmaller.suffix : '';
  const scaled = Math.round((base / targetFactor) * 1e6) / 1e6;
  return `${a.name}: ${scaled}${targetSuffix}`;
};

const extractContainerRequest = (request) => {
  const resources = Array.isArray(request?.resources) ? request.resources : [];
  if (!resources.length) {
    return {
      requestCount: 0,
      requestMemoryMiB: 0,
      requestCores: 0,
      hasCores: false,
      requestMemoryPercent: 0,
      requestRaw: [],
      rawItems: [],
    };
  }
  const nonRaw = resources.filter((r) => r && r.kind !== 'raw');
  const hasRaw = resources.some((r) => r?.kind === 'raw');
  const pairable = canPairStructuredResources(resources);
  const req = pairable && nonRaw.length ? getWorkloadRequestTotals({ resources: nonRaw }) : null;
  const count = Number(req?.count || 0);
  const memoryMiB = Number(req?.memoryMiB || 0);
  let cores = 0;
  let hasCores = false;
  if (req?.cores != null && req.cores >= 0) {
    cores = req.cores;
    hasCores = true;
  } else if (pairable) {
    const perCardCore = readSinglePercent(nonRaw, 'core');
    if (perCardCore !== null) {
      cores = perCardCore;
      hasCores = true;
    }
  }
  let memoryPercent = 0;
  if (pairable) {
    const perCardMemPct = readSinglePercent(nonRaw, 'memory_percentage');
    if (perCardMemPct !== null) {
      memoryPercent = count > 0 ? count * perCardMemPct : perCardMemPct;
    }
  }
  // Degraded multi-vendor structured fields (which carry per-card memory/core values)
  // and raw resources paired with a structured card count cannot be proved additive
  // across containers or Pods, so keep them visible per container/Pod but non-summable.
  const hasNonSummable = (!pairable && nonRaw.length > 0) || (pairable && count > 0 && hasRaw);
  const raw = [];
  const rawItems = [];
  for (const r of resources) {
    if ((r?.kind === 'raw' || !pairable) && r?.name) {
      const item = parseRawItem(r);
      if (hasNonSummable) item.summable = false;
      raw.push(item.display);
      rawItems.push(item);
    }
  }
  return {
    requestCount: count,
    requestMemoryMiB: memoryMiB,
    requestCores: cores,
    hasCores,
    requestMemoryPercent: memoryPercent,
    requestRaw: raw,
    rawItems,
    hasNonSummable,
  };
};

// Summarize one container GPU request into shared pill input dimensions.
export function summarizeRequestForPill(request) {
  const ext = extractContainerRequest(request);
  return {
    cardCount: ext.requestCount > 0 ? ext.requestCount : null,
    compute: ext.hasCores ? ext.requestCores : null,
    memoryMiB: ext.requestMemoryMiB > 0 ? ext.requestMemoryMiB : null,
    memoryPercent: ext.requestMemoryPercent > 0 ? ext.requestMemoryPercent : null,
    raw: ext.requestRaw,
  };
}

// Compute effective Kubernetes Pod-level peak request across init, sidecar, and regular containers:
// max(each init + preceding sidecars, sum(regular + all sidecars)).
// Accepts either WorkloadPodSummary.containers ({ kind, request }) or SchedulingPod.requests ({ containerKind, resources }).
export function aggregatePodContainerRequests(entries = []) {
  let scCount = 0;
  let scMemoryMiB = 0;
  let scCores = 0;
  let scMemoryPercent = 0;
  const scRawMap = new Map();
  let peakCount = 0;
  let peakMemoryMiB = 0;
  let peakCores = 0;
  let peakMemoryPercent = 0;
  let peakRawMap = new Map();
  let appCount = 0;
  let appMemoryMiB = 0;
  let appCores = 0;
  let appMemoryPercent = 0;
  let requestHasCores = false;
  const nonSummableContainers = [];
  const appRawMap = new Map();

  for (const entry of Array.isArray(entries) ? entries : []) {
    const request = entry?.request || (Array.isArray(entry?.resources) ? entry : null);
    if (!request) continue;
    const kind = entry.containerKind || entry.kind || 'regular';
    const extracted = extractContainerRequest(request);
    if (extracted.hasCores) requestHasCores = true;
    const summableRaw = extracted.rawItems.filter((item) => item.summable !== false);
    const nonSummableRaw = extracted.rawItems.filter((item) => item.summable === false);
    if (nonSummableRaw.length) {
      nonSummableContainers.push({
        container: String(entry.container || entry.containerName || entry.name || '').trim(),
        items: nonSummableRaw,
      });
    }
    if (kind === 'sidecar') {
      scCount += extracted.requestCount;
      scMemoryMiB += extracted.requestMemoryMiB;
      scCores += extracted.requestCores;
      scMemoryPercent += extracted.requestMemoryPercent;
      addRawItems(scRawMap, summableRaw);
      peakCount = Math.max(peakCount, scCount);
      peakMemoryMiB = Math.max(peakMemoryMiB, scMemoryMiB);
      peakCores = Math.max(peakCores, scCores);
      peakMemoryPercent = Math.max(peakMemoryPercent, scMemoryPercent);
      peakRawMap = maxRawMaps(peakRawMap, scRawMap);
    } else if (kind === 'init') {
      peakCount = Math.max(peakCount, scCount + extracted.requestCount);
      peakMemoryMiB = Math.max(peakMemoryMiB, scMemoryMiB + extracted.requestMemoryMiB);
      peakCores = Math.max(peakCores, scCores + extracted.requestCores);
      peakMemoryPercent = Math.max(peakMemoryPercent, scMemoryPercent + extracted.requestMemoryPercent);
      peakRawMap = maxRawMaps(peakRawMap, sumRawMaps(scRawMap, summableRaw));
    } else {
      appCount += extracted.requestCount;
      appMemoryMiB += extracted.requestMemoryMiB;
      appCores += extracted.requestCores;
      appMemoryPercent += extracted.requestMemoryPercent;
      addRawItems(appRawMap, summableRaw);
    }
  }

  const steadyCount = scCount + appCount;
  const steadyMemoryMiB = scMemoryMiB + appMemoryMiB;
  const steadyCores = scCores + appCores;
  const steadyMemoryPercent = scMemoryPercent + appMemoryPercent;
  const steadyRawMap = sumRawMaps(scRawMap, appRawMap);

  const requestCount = Math.max(peakCount, steadyCount);
  const requestMemoryMiB = Math.max(peakMemoryMiB, steadyMemoryMiB);
  const requestCores = Math.max(peakCores, steadyCores);
  const requestMemoryPercent = Math.max(peakMemoryPercent, steadyMemoryPercent);
  const summableRawItems = [...maxRawMaps(peakRawMap, steadyRawMap).values()].flat();
  const qualifyContainer = nonSummableContainers.length > 1;
  const nonSummableRawItems = nonSummableContainers.flatMap(({ container, items }) => items.map((item) => (
    qualifyContainer && container
      ? { ...item, display: `${container}: ${item.display}` }
      : item
  )));
  const requestNonSummable = nonSummableContainers.length > 0;
  const requestRawItems = [...summableRawItems, ...nonSummableRawItems];
  const requestRaw = requestRawItems.map((item) => item.display);

  return {
    requestCount,
    requestMemoryMiB,
    requestCores,
    requestHasCores,
    requestMemoryPercent,
    requestRawItems,
    requestRaw,
    requestNonSummable,
  };
}

// Summarize a Pod's container request list into shared pill input dimensions, or null when empty.
export function summarizePodRequestsForPill(requests = []) {
  const list = Array.isArray(requests) ? requests : [];
  if (!list.length) return null;
  const agg = aggregatePodContainerRequests(list);
  const hasAny = agg.requestCount > 0
    || agg.requestHasCores
    || agg.requestMemoryMiB > 0
    || agg.requestMemoryPercent > 0
    || agg.requestRaw.length > 0;
  if (!hasAny) return null;
  return {
    cardCount: agg.requestCount > 0 ? agg.requestCount : null,
    compute: agg.requestHasCores ? agg.requestCores : null,
    memoryMiB: agg.requestMemoryMiB > 0 ? agg.requestMemoryMiB : null,
    memoryPercent: agg.requestMemoryPercent > 0 ? agg.requestMemoryPercent : null,
    raw: agg.requestRaw,
  };
}

const addRawItems = (targetMap, items = []) => {
  for (const item of items) {
    const list = targetMap.get(item.name) ? [...targetMap.get(item.name)] : [];
    if (item.kind === 'raw') {
      if (!list.some((e) => e.display === item.display)) list.push({ ...item });
      targetMap.set(item.name, list);
      continue;
    }
    const idx = list.findIndex((e) => isCompatibleRawEntry(e, item));
    if (idx < 0) {
      list.push({ ...item });
    } else {
      const existing = list[idx];
      const base = existing.base + item.base;
      const useSmaller = existing.factor <= item.factor ? existing : item;
      const sameSystem = existing.system === item.system || existing.suffix === '' || item.suffix === '';
      list[idx] = {
        ...existing,
        base,
        factor: sameSystem ? useSmaller.factor : 1,
        suffix: sameSystem ? useSmaller.suffix : '',
        system: sameSystem ? (existing.suffix ? existing.system : item.system) : 'decimal',
        display: formatCombinedRawDisplay(existing, item, base),
      };
    }
    targetMap.set(item.name, list);
  }
};

const sumRawMaps = (left, rightOrItems) => {
  const out = new Map();
  for (const [name, list] of left) out.set(name, list.map((e) => ({ ...e })));
  const items = rightOrItems instanceof Map ? [...rightOrItems.values()].flat() : rightOrItems;
  addRawItems(out, items);
  return out;
};

const maxRawMaps = (left, right) => {
  const out = new Map();
  for (const [name, list] of left) out.set(name, list.map((e) => ({ ...e })));
  for (const [name, rightList] of right) {
    const list = out.get(name) ? [...out.get(name)] : [];
    for (const b of rightList) {
      if (b.kind === 'raw') {
        if (!list.some((e) => e.display === b.display)) list.push({ ...b });
        continue;
      }
      const idx = list.findIndex((e) => isCompatibleRawEntry(e, b));
      if (idx < 0) {
        list.push({ ...b });
      } else if (b.base > list[idx].base) {
        list[idx] = { ...b };
      }
    }
    out.set(name, list);
  }
  return out;
};

// Map each authoritative WorkloadPodSummary from GET /api/v1/workloads/{uid}
// into a topology Pod node using backend peak totals and spec-complete containers.
export function collectPods(rawPods = []) {
  const pods = new Map();
  for (const raw of Array.isArray(rawPods) ? rawPods : []) {
    if (!raw?.podUid) continue;
    const allocated = raw.allocated || {};
    const containers = Array.isArray(raw.containers) ? raw.containers : [];
    const cardKeys = [];
    const seenCardKeys = new Set();

    const {
      requestCount,
      requestMemoryMiB,
      requestCores,
      requestHasCores,
      requestMemoryPercent,
      requestRawItems,
      requestRaw,
      requestNonSummable,
    } = aggregatePodContainerRequests(raw.pending ? containers : []);

    let podMemoryUnknown = false;
    for (const container of containers) {
      if (raw.pending || container.allocationState !== 'allocated') continue;
      for (const device of Array.isArray(container.devices) ? container.devices : []) {
        if (!device?.id) continue;
        if (device.allocationShape === 'whole' && Number(device.allocatedMem || 0) === 0) {
          podMemoryUnknown = true;
        }
        const key = cardKeyOf(raw.nodeUid, raw.nodeName, device.id);
        if (!seenCardKeys.has(key)) {
          seenCardKeys.add(key);
          cardKeys.push(key);
        }
      }
    }

    const totalMemMiB = Number(allocated.memoryMib || 0);
    const coresKnown = allocated.coresKnown !== false && (!allocated.hasAllocation || allocated.computeCores != null);
    const cores = coresKnown ? Number(allocated.computeCores || 0) : null;
    const cardCount = allocated.cardCount != null
      ? Number(allocated.cardCount)
      : (cardKeys.length || Number(allocated.vgpuCount || 0));

    const restartedContainers = containers
      .filter((c) => containerRestartCount(c) > 0)
      .sort((a, b) => {
        const aOom = containerLastTerminationReason(a) === 'OOMKilled' ? 1 : 0;
        const bOom = containerLastTerminationReason(b) === 'OOMKilled' ? 1 : 0;
        if (aOom !== bOom) return bOom - aOom;
        const rcDiff = containerRestartCount(b) - containerRestartCount(a);
        if (rcDiff !== 0) return rcDiff;
        return String(a.name || '').localeCompare(String(b.name || ''));
      });
    const totalRestarts = restartedContainers.reduce((sum, c) => sum + containerRestartCount(c), 0);
    const hasOomRestart = restartedContainers.some((c) => containerLastTerminationReason(c) === 'OOMKilled');

    const hasUnconfirmed = allocated.hasUnconfirmed !== undefined && allocated.hasUnconfirmed !== null
      ? Boolean(allocated.hasUnconfirmed)
      : (!raw.pending && containers.some((c) => c?.allocationState === 'requested_unobserved'));

    pods.set(raw.podUid, {
      uid: raw.podUid,
      name: raw.name || raw.podUid,
      namespace: raw.namespace || '',
      nodeName: raw.nodeName || '',
      nodeUid: raw.nodeUid || '',
      ready: Boolean(raw.ready),
      pending: Boolean(raw.pending),
      status: raw.status === 'terminating' ? 'terminating' : (raw.pending ? 'pending' : (raw.status || 'unknown')),
      statusDetail: raw.statusDetail || null,
      representativeContainer: raw.representativeContainer || '',
      createTime: raw.createTime || '',
      containers,
      totalRestarts,
      restartedContainers,
      hasOomRestart,
      memoryMiB: totalMemMiB,
      memoryComplete: !podMemoryUnknown,
      cores,
      coresKnown,
      cardCount,
      vgpu: Number(allocated.vgpuCount || 0),
      hasAllocation: Boolean(allocated.hasAllocation),
      hasUnconfirmed,
      requestMemoryMiB,
      requestCount,
      requestCores,
      requestHasCores,
      requestMemoryPercent,
      requestRawItems,
      requestRaw,
      requestNonSummable,
      cardKeys,
      scheduling: raw.scheduling || null,
    });
  }
  return pods;
}

export function mergePodRawRequests(pods = []) {
  const list = Array.isArray(pods) ? pods : [];
  if (list.length > 1 && list.some((pod) => pod?.requestNonSummable || (pod?.requestRawItems || []).some((item) => item?.summable === false))) {
    return [];
  }
  const merged = new Map();
  for (const pod of list) {
    if (Array.isArray(pod?.requestRawItems) && pod.requestRawItems.length) {
      addRawItems(merged, pod.requestRawItems);
    } else if (Array.isArray(pod?.requestRaw) && pod.requestRaw.length) {
      addRawItems(merged, pod.requestRaw.map((entry) => {
        const text = String(entry || '');
        const idx = text.indexOf(':');
        if (idx <= 0) return { kind: 'raw', name: text, display: text };
        return parseRawItem({
          name: text.slice(0, idx).trim(),
          value: text.slice(idx + 1).trim(),
        });
      }));
    }
  }
  return [...merged.values()].flat().map((item) => item.display);
}

const groupRank = (group) => (group.newest ? 0 : 1);

export function buildTopologyGraph(detail = {}, { expandedGroups = new Set(), limit = GROUP_POD_LIMIT } = {}) {
  const summary = detail.summary || {};
  const pods = collectPods(detail.pods);
  const rootId = `root:${summary.owner?.uid || 'workload'}`;
  const cardDeviceRecords = new Map();
  for (const pod of pods.values()) {
    if (pod.pending) continue;
    for (const container of pod.containers) {
      if (container.allocationState !== 'allocated') continue;
      for (const device of Array.isArray(container.devices) ? container.devices : []) {
        if (!device?.id) continue;
        const key = cardKeyOf(pod.nodeUid, pod.nodeName, device.id);
        if (!cardDeviceRecords.has(key)) cardDeviceRecords.set(key, []);
        cardDeviceRecords.get(key).push(device);
      }
    }
  }
  const cards = new Map(
    (Array.isArray(detail.cards) ? detail.cards : []).map((card) => {
      const key = cardKeyOf(card.nodeUid, card.nodeName, card.deviceId);
      const devices = cardDeviceRecords.get(key);
      return [key, {
        ...card,
        key,
        id: `card:${key}`,
        shapeInfo: deriveCardAllocationShape(devices),
        ownMemoryComplete: !hasUnknownWholeMemoryDevice(devices),
        coTenancy: classifyCardCoTenancy(card),
      }];
    }),
  );
  const compact = pods.size > COMPACT_POD_THRESHOLD;
  const rawGroups = Array.isArray(detail.groups) && detail.groups.length
    ? detail.groups
    : [{ key: 'all', kind: 'all', name: '', podUids: [...pods.keys()] }];

  const edges = [];
  const cardAnchors = new Map();
  const anchor = (cardKey, position) => {
    if (!cardAnchors.has(cardKey)) cardAnchors.set(cardKey, []);
    cardAnchors.get(cardKey).push(position);
  };
  let cursor = 0;

  const revisionGroupCount = rawGroups.filter((g) => g.kind === 'revision').length;
  const groups = [...rawGroups].sort((a, b) => groupRank(a) - groupRank(b)).map((group) => {
    const id = `group:${group.key}`;
    const members = (group.podUids || []).map((uid) => pods.get(uid)).filter(Boolean)
      .map((pod) => ({
        ...pod,
        id: `pod:${pod.uid}`,
        cardIds: pod.cardKeys.filter((k) => cards.has(k)).map((k) => `card:${k}`),
      }));
    const issue = members.some((pod) => isIssueStatus(pod.status));
    const hasAbnormal = members.some((pod) => isIssueStatus(pod.status) && pod.status !== 'pending');
    const expanded = expandedGroups.has(group.key);
    const visible = compact ? [] : (expanded || members.length <= limit ? members : members.slice(0, limit));
    const groupCardKeys = [...new Set(members.flatMap((pod) => pod.cardKeys))].filter((k) => cards.has(k));

    const groupTone = hasAbnormal ? 'danger' : (issue ? 'warning' : 'normal');
    edges.push({ key: `${rootId}->${id}`, from: rootId, to: id, tone: groupTone });
    if (compact) {
      for (const key of groupCardKeys) {
        edges.push({ key: `${id}->card:${key}`, from: id, to: `card:${key}`, tone: 'normal' });
        anchor(key, cursor);
      }
      cursor += 1;
    } else {
      for (const pod of visible) {
        const podTone = isIssueStatus(pod.status) ? (pod.status === 'pending' ? 'warning' : 'danger') : 'normal';
        for (const key of pod.cardKeys) {
          if (!cards.has(key)) continue;
          edges.push({ key: `${pod.id}->card:${key}`, from: pod.id, to: `card:${key}`, tone: podTone });
          anchor(key, cursor);
        }
        cursor += 1;
      }
      // Cards held only by collapsed members hang off the group header.
      const shown = new Set(visible.flatMap((pod) => pod.cardKeys));
      for (const key of groupCardKeys.filter((k) => !shown.has(k))) {
        edges.push({ key: `${id}->card:${key}`, from: id, to: `card:${key}`, tone: 'normal', muted: true });
        anchor(key, cursor);
      }
      cursor += 0.5;
    }

    return {
      ...group,
      id,
      singleRevision: group.kind === 'revision' && revisionGroupCount === 1,
      issue,
      expanded,
      members,
      pods: visible,
      hiddenCount: members.length - visible.length,
      total: members.length,
      readyCount: members.filter((pod) => pod.ready).length,
      unreadyCount: members.filter((pod) => !pod.ready && !pod.pending && !isIssueStatus(pod.status) && pod.status !== 'closed' && pod.status !== 'terminating').length,
      pendingCount: Number(group.pendingPods || 0),
      abnormalCount: Number(group.abnormalPods || 0),
      cardIds: groupCardKeys.map((k) => `card:${k}`),
    };
  });

  // Order cards by where their holders sit to keep edges from crossing.
  const center = (key) => {
    const list = cardAnchors.get(key);
    return list?.length ? list.reduce((sum, v) => sum + v, 0) / list.length : Number.POSITIVE_INFINITY;
  };
  const orderedCards = [...cards.values()].sort((a, b) => center(a.key) - center(b.key) || a.key.localeCompare(b.key));

  return { root: { ...summary, id: rootId }, groups, cards: orderedCards, edges, compact };
}

// Nodes and edges related to the selection stay highlighted; everything else dims.
export function selectTopology(graph, selectedId) {
  const nodes = new Set();
  const edges = new Set();
  if (!graph || !selectedId) return { active: false, nodes, edges };
  nodes.add(selectedId);
  nodes.add(graph.root.id);
  if (selectedId === graph.root.id) {
    graph.groups.forEach((g) => { nodes.add(g.id); g.pods.forEach((p) => nodes.add(p.id)); });
    graph.cards.forEach((c) => nodes.add(c.id));
  } else if (selectedId.startsWith('group:')) {
    const group = graph.groups.find((g) => g.id === selectedId);
    group?.pods.forEach((p) => nodes.add(p.id));
    group?.cardIds.forEach((id) => nodes.add(id));
  } else if (selectedId.startsWith('pod:')) {
    for (const group of graph.groups) {
      const pod = group.members.find((p) => p.id === selectedId);
      if (pod) {
        nodes.add(group.id);
        pod.cardIds.forEach((id) => nodes.add(id));
      }
    }
  } else if (selectedId.startsWith('card:')) {
    for (const group of graph.groups) {
      if (!group.cardIds.includes(selectedId)) continue;
      nodes.add(group.id);
      group.pods.filter((p) => p.cardIds.includes(selectedId)).forEach((p) => nodes.add(p.id));
    }
  }
  for (const edge of graph.edges) {
    if (nodes.has(edge.from) && nodes.has(edge.to)) edges.add(edge.key);
  }
  return { active: true, nodes, edges };
}

export const getBarePod = (graph) => (
  graph?.root?.owner?.kind === 'Pod'
  && graph?.groups?.length === 1
  && graph.groups[0].members.length === 1
    ? graph.groups[0].members[0]
    : null
);

// Revision groups read as image tags when they differ, otherwise as the ReplicaSet suffix.
export function groupTitle(group, ownerName, t) {
  if (group.kind === 'revision') {
    if (group.singleRevision) return t('task.group.members');
    if (group.imageTag) return group.imageTag;
    const name = String(group.name || '');
    const suffix = ownerName && name.startsWith(`${ownerName}-`) ? name.slice(ownerName.length + 1) : name;
    return t('task.group.revision', { name: suffix });
  }
  if (group.kind === 'replica_group') return t('task.group.replicaGroup', { index: group.name });
  if (group.kind === 'role') return group.name;
  return t('task.group.members');
}

// Individual resource tokens for a pending request: GPU count, compute %, memory (MiB and/or %), then raw.
export function requestParts(pod, t) {
  if (!pod) return [];
  const parts = [];
  if (pod.requestCount > 0) parts.push(t('task.group.cardsCount', { count: pod.requestCount }, pod.requestCount));
  if (pod.requestCores > 0) parts.push(t('task.group.computeEquivalent', { value: Math.round((pod.requestCores / 100) * 100) / 100 }));
  if (pod.requestMemoryMiB > 0) parts.push(`${Math.round((pod.requestMemoryMiB / 1024) * 100) / 100} GiB`);
  if (pod.requestMemoryPercent > 0) parts.push(t('task.group.memoryPercent', { value: Math.round(pod.requestMemoryPercent * 100) / 100 }));
  if (Array.isArray(pod.requestRaw) && pod.requestRaw.length) parts.push(...pod.requestRaw);
  return parts;
}

// A pending request in the units it declares: GPU count, compute %, memory (MiB and/or %), then raw.
export function requestText(pod, t) {
  const parts = requestParts(pod, t);
  return parts.length ? t('task.group.requestText', { value: parts.join(t('task.group.listSeparator')) }) : t('task.statusPending');
}

// Split long Pod names into a shrinkable head and non-shrinking distinguishing tail
// so horizontal CSS ellipsis preserves both prefix and trailing suffix without mutating textContent.
export function splitPodDisplayName(name) {
  const raw = String(name || '');
  if (raw.length <= 14) return { head: raw, tail: '' };
  const dashIdx = raw.lastIndexOf('-');
  if (dashIdx >= 6 && raw.length - dashIdx >= 2 && raw.length - dashIdx <= 10) {
    return { head: raw.slice(0, dashIdx), tail: raw.slice(dashIdx) };
  }
  return { head: raw.slice(0, -6), tail: raw.slice(-6) };
}

export const compactUnreadyCount = (group) => {
  if (!group) return 0;
  if (Number.isFinite(group.unreadyCount)) {
    return Math.max(0, Number(group.unreadyCount));
  }
  if (Array.isArray(group.members)) {
    return group.members.filter(
      (pod) => pod && !pod.ready && !pod.pending && !isIssueStatus(pod.status) && pod.status !== 'closed' && pod.status !== 'terminating',
    ).length;
  }
  return Math.max(
    0,
    Number(group.total || 0) - Number(group.readyCount || 0) - Number(group.pendingCount || 0) - Number(group.abnormalCount || 0),
  );
};
