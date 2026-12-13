export const ALLOCATION_SHAPES = ['whole', 'template', 'soft', 'enpu', 'mig', 'unknown'];
export const CORES_UNKNOWN_REASONS = [
  'catalog_unavailable',
  'model_not_configured',
  'template_not_configured',
  'compute_not_configured',
  'mode_ambiguous',
  'node_mode_unknown',
];

// undefined for allocations the server does not interpret.
export const getAllocationShapeCopy = ({ allocationShape, template } = {}) => {
  if (!ALLOCATION_SHAPES.includes(allocationShape)) return undefined;
  if (template && (allocationShape === 'template' || allocationShape === 'mig')) {
    return { key: `task.allocation.shape.${allocationShape}Named`, params: { template } };
  }
  return { key: `task.allocation.shape.${allocationShape}`, params: {} };
};

// A soft-split share of 0 reserves nothing; the runtime then shares the NPU by default priority.
export const isUnreservedSoftSplit = ({ allocationShape, allocatedCores, allocatedCoresKnown } = {}) => (
  allocationShape === 'soft' && allocatedCoresKnown !== false && !Number(allocatedCores)
);

export const SHAPE_UNKNOWN_REASONS = [
  'mig_reservation_invalid',
  'mig_reservation_missing',
  'mig_reservation_mismatch',
  'device_mode_unknown',
];

// Why the shape is unknown: the server's own reason, or for Ascend the
// compute-share reason, since there both come from the same mode question.
export const getShapeUnknownReasonKey = (row = {}) => {
  if (row.allocationShape !== 'unknown') return '';
  if (SHAPE_UNKNOWN_REASONS.includes(row.allocationShapeReason)) {
    return `task.allocation.shapeReason.${row.allocationShapeReason}`;
  }
  return getCoresUnknownReasonKey(row);
};

export const getCoresUnknownReasonKey = ({ allocatedCoresKnown, allocatedCoresReason } = {}) => (
  allocatedCoresKnown === false && CORES_UNKNOWN_REASONS.includes(allocatedCoresReason)
    ? `task.allocation.reason.${allocatedCoresReason}`
    : ''
);

// Beside the split, the compute reason is left out when it is the reason the split already shows.
export const getCoresOnlyReasonKey = (row = {}) => {
  const key = getCoresUnknownReasonKey(row);
  return key && key === getShapeUnknownReasonKey(row) ? '' : key;
};

const readText = (value) => (typeof value === 'string' ? value.trim() : '');
const readNonNegativeNumber = (value) => {
  if (value === null || value === undefined || value === '') return undefined;
  const number = Number(value);
  return Number.isFinite(number) && number >= 0 ? number : undefined;
};
const formatGiB = (mib) => `${Math.round((mib / 1024) * 100) / 100} GiB`;

// Scope device inventory models to the container's node so duplicate IDs on other nodes never leak across.
export const buildContainerCardTypeMap = (cards = [], { nodeUid = '', nodeName = '' } = {}) => {
  const targetNodeUid = readText(nodeUid);
  const targetNodeName = readText(nodeName);
  const scoped = {};
  const fallback = {};
  for (const item of (Array.isArray(cards) ? cards : [])) {
    const type = readText(item?.type);
    if (!type) continue;
    const keys = [readText(item?.uuid), readText(item?.id)].filter(Boolean);
    if (!keys.length) continue;
    const itemNodeUid = readText(item?.nodeUid || item?.node_uid);
    const itemNodeName = readText(item?.nodeName || item?.node_name);
    if (targetNodeUid && itemNodeUid) {
      if (itemNodeUid === targetNodeUid) keys.forEach((key) => { scoped[key] = type; });
      continue;
    }
    if (targetNodeName && itemNodeName) {
      if (itemNodeName === targetNodeName) keys.forEach((key) => { scoped[key] = type; });
      continue;
    }
    if (!targetNodeUid && !targetNodeName) {
      keys.forEach((key) => { fallback[key] = type; });
    }
  }
  return { ...fallback, ...scoped };
};

// Prefer node-scoped inventory models once loaded, falling back to each device's own reported type before container.type.
export const resolveContainerDeviceModels = (detail = {}, cardTypeById = {}) => {
  const deviceIds = Array.isArray(detail?.deviceIds) ? detail.deviceIds : [];
  const devices = Array.isArray(detail?.devices) ? detail.devices : [];
  const perDeviceType = new Map();
  for (const device of devices) {
    const id = readText(device?.id);
    const type = readText(device?.type);
    if (id && type && !perDeviceType.has(id)) {
      perDeviceType.set(id, type);
    }
  }
  const distinctIds = [];
  const seen = new Set();
  for (const raw of deviceIds) {
    const id = readText(raw);
    if (id && !seen.has(id)) {
      seen.add(id);
      distinctIds.push(id);
    }
  }
  const fallbackType = readText(detail?.type);
  const byId = {};
  const grouped = new Map();
  for (const id of distinctIds) {
    const model = readText(cardTypeById?.[id]) || perDeviceType.get(id) || fallbackType || '--';
    byId[id] = model;
    grouped.set(model, (grouped.get(model) || 0) + 1);
  }
  return {
    byId,
    grouped: Array.from(grouped.entries()).map(([model, count]) => ({ model, count })),
  };
};

// Keep every allocated device in detail.devices, including plugins that report an empty allocationShape.
export const resolveContainerSplitDeviceIds = (detail = {}) => {
  const devices = Array.isArray(detail?.devices) ? detail.devices : [];
  if (!devices.length) return [];
  const deviceIds = new Set(devices.map((device) => readText(device?.id)).filter(Boolean));
  if (!deviceIds.size) return [];
  const ordered = [];
  const seen = new Set();
  for (const raw of (Array.isArray(detail?.deviceIds) ? detail.deviceIds : [])) {
    const id = readText(raw);
    if (id && deviceIds.has(id) && !seen.has(id)) {
      seen.add(id);
      ordered.push(id);
    }
  }
  for (const id of deviceIds) {
    if (!seen.has(id)) {
      seen.add(id);
      ordered.push(id);
    }
  }
  return ordered;
};

// Whole-card allocations without registered memory capacity serialize allocatedMem as 0
// over protobuf JSON; treat that as unknown rather than 0 GiB while preserving true 0 on soft splits.
export const resolveAllocatedMemoryMiB = (row = {}) => {
  const mem = readNonNegativeNumber(row?.allocatedMem);
  if (mem === undefined) return null;
  if (mem > 0) return mem;
  const devices = Array.isArray(row?.devices) ? row.devices : [];
  if (devices.length > 0) {
    return devices.every((d) => d?.allocationShape === 'whole') ? null : mem;
  }
  return row?.allocationShape === 'whole' ? null : mem;
};

// Show per-card memory only when each entry maps to a distinct physical card with identical memory; otherwise show total.
export const resolveContainerMemoryDisplay = (detail) => {
  if (!detail || typeof detail !== 'object') {
    return { value: '--', labelKey: 'task.singleCardMemory' };
  }
  const allocatedDevices = readNonNegativeNumber(detail.allocatedDevices);
  const allocatedMem = readNonNegativeNumber(detail.allocatedMem);
  const devices = Array.isArray(detail.devices) ? detail.devices : [];
  if (detail.allocationShape === 'whole' && resolveAllocatedMemoryMiB(detail) === null) {
    return { value: '--', labelKey: 'task.singleCardMemory' };
  }
  const deviceMemories = devices.map((device) => readNonNegativeNumber(device?.allocatedMem));

  if (devices.length > 1) {
    const seenIds = new Set();
    let hasMissingId = false;
    let hasRepeatedPhysicalId = false;
    let allKnown = true;
    for (let index = 0; index < devices.length; index += 1) {
      const id = readText(devices[index]?.id);
      if (deviceMemories[index] === undefined) allKnown = false;
      if (!id) {
        hasMissingId = true;
        continue;
      }
      if (seenIds.has(id)) hasRepeatedPhysicalId = true;
      else seenIds.add(id);
    }
    const uniformDistinctCards = !hasMissingId
      && !hasRepeatedPhysicalId
      && allKnown
      && deviceMemories.every((mem) => mem === deviceMemories[0])
      && (allocatedDevices === undefined || allocatedDevices === devices.length)
      && (allocatedMem === undefined || Math.abs(deviceMemories[0] * devices.length - allocatedMem) <= 1);
    if (uniformDistinctCards) {
      return { value: formatGiB(deviceMemories[0]), labelKey: 'task.singleCardMemory' };
    }
    const totalMiB = allocatedMem !== undefined
      ? allocatedMem
      : (allKnown ? deviceMemories.reduce((sum, mem) => sum + mem, 0) : undefined);
    return {
      value: totalMiB !== undefined ? formatGiB(totalMiB) : '--',
      labelKey: 'task.totalCardMemory',
    };
  }

  if (devices.length === 1) {
    if (deviceMemories[0] !== undefined && (!(allocatedDevices > 1) || (allocatedMem !== undefined && Math.abs(deviceMemories[0] * allocatedDevices - allocatedMem) <= 1))) {
      return { value: formatGiB(deviceMemories[0]), labelKey: 'task.singleCardMemory' };
    }
    if (allocatedDevices > 1 && allocatedMem !== undefined) {
      return { value: formatGiB(allocatedMem), labelKey: 'task.totalCardMemory' };
    }
  }

  if (allocatedDevices > 0 && allocatedMem !== undefined) {
    const rawIds = Array.isArray(detail.deviceIds) ? detail.deviceIds.map(readText).filter(Boolean) : [];
    if (rawIds.length > 1 && new Set(rawIds).size < rawIds.length) {
      return { value: formatGiB(allocatedMem), labelKey: 'task.totalCardMemory' };
    }
    return { value: formatGiB(allocatedMem / allocatedDevices), labelKey: 'task.singleCardMemory' };
  }
  return { value: '--', labelKey: 'task.singleCardMemory' };
};
