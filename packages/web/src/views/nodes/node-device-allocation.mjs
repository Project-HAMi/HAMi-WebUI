import { buildDeviceSplit, coreRoundingTolerance } from '../../components/device-split.mjs';
import { isModelessVendor, isVendorSharingMode, SPLIT_MODES } from '../../components/split-mode.mjs';
import { resolveNodeDeviceHealth } from '../../api/physical-inventory.mjs';
import { cardHealth } from '../accelerators/card-health.mjs';

export const readAllocationNumber = (value) => {
  if (typeof value !== 'number' && typeof value !== 'string') return undefined;
  if (typeof value === 'string' && !value.trim()) return undefined;
  const number = Number(value);
  return Number.isFinite(number) && number >= 0 ? number : undefined;
};

const identity = (value) => typeof value === 'string' && value.trim() !== '';
const countOf = (value) => {
  const count = readAllocationNumber(value);
  return Number.isSafeInteger(count) ? count : undefined;
};
const supportedModes = new Set(SPLIT_MODES);
const modeShapes = {
  'hami-core': new Set(['soft', 'whole']),
  enpu: new Set(['enpu', 'soft', 'whole']),
  mig: new Set(['mig']),
  template: new Set(['template', 'whole']),
};
const validInventory = (devices, node) => {
  if (!Array.isArray(devices)) return false;
  const seen = new Set();
  return devices.every((device) => {
    if (!device || !identity(device.uuid) || device.nodeUid !== node.uid || seen.has(device.uuid)) return false;
    seen.add(device.uuid);
    return true;
  });
};
const validPlacement = (allocation) => {
  const start = countOf(allocation.migStart);
  const size = countOf(allocation.migSize);
  return start !== undefined && size > 0 && start + size <= 32;
};
const registeredMigLayout = (device) => Array.isArray(device.migProfiles)
  && device.migProfiles.length > 0
  && device.migProfiles.every((profile) => identity(profile?.name)
    && Array.isArray(profile.placements) && profile.placements.length > 0
    && profile.placements.every((placement) => validPlacement({
      migStart: placement?.start, migSize: placement?.size,
    })));

const completeAllocation = (device, records) => {
  const mode = typeof device.mode === 'string' ? device.mode.trim() : '';
  const vendorNativeMode = isVendorSharingMode(mode) || mode === 'whole' || (!mode && isModelessVendor(device.vendor));
  if (!supportedModes.has(mode) && !vendorNativeMode) return false;
  if (countOf(device.vgpuUsed) !== records.length) return false;

  if (mode === 'mig') {
    if (!(readAllocationNumber(device.memoryTotal) > 0) || !registeredMigLayout(device)) return false;
    let memory = 0;
    for (const record of records) {
      const allocatedMemory = readAllocationNumber(record.allocatedMem);
      if (allocatedMemory === undefined || record.allocationShape !== 'mig' || !validPlacement(record)) return false;
      memory += allocatedMemory;
    }
    return readAllocationNumber(device.memoryUsed) === memory;
  }

  const memoryTotal = readAllocationNumber(device.memoryTotal);
  const coreTotal = readAllocationNumber(device.coreTotal);
  if (vendorNativeMode) {
    if (memoryTotal === undefined && device.memoryTotal !== undefined) return false;
    let memory = 0;
    let cores = 0;
    let knownCoreRecords = 0;
    let hasZeroSoft = false;
    for (const record of records) {
      const allocatedMemory = readAllocationNumber(record.allocatedMem);
      if (allocatedMemory === undefined) return false;
      if (record.allocationShape === 'unknown') return false;
      memory += allocatedMemory;
      if (record.allocatedCoresKnown === true) {
        const allocatedCores = readAllocationNumber(record.allocatedCores);
        if (allocatedCores === undefined) return false;
        if (allocatedCores === 0) hasZeroSoft = true;
        cores += allocatedCores;
        knownCoreRecords += 1;
      }
    }
    const memoryUsed = readAllocationNumber(device.memoryUsed);
    if ((memoryTotal > 0 || memory > 0) && memoryUsed !== memory) return false;
    if (coreTotal > 0 && knownCoreRecords === records.length) {
      const deviceCores = readAllocationNumber(device.coreUsed);
      if (!((device.coreUsedKnown === true || hasZeroSoft)
        && deviceCores !== undefined
        && Math.abs(deviceCores - cores) <= coreRoundingTolerance(records.length))) {
        return false;
      }
    }
    return true;
  }

  if (!(memoryTotal > 0) || !(coreTotal > 0)) return false;

  let memory = 0;
  let cores = 0;
  let hasUnlimitedSoft = false;
  for (const record of records) {
    const allocatedMemory = readAllocationNumber(record.allocatedMem);
    const allocatedCores = readAllocationNumber(record.allocatedCores);
    if (allocatedMemory === undefined || allocatedCores === undefined
      || record.allocatedCoresKnown !== true
      || !modeShapes[mode].has(record.allocationShape)) return false;
    if (record.allocationShape === 'soft' && allocatedCores === 0) hasUnlimitedSoft = true;
    memory += allocatedMemory;
    cores += allocatedCores;
  }
  const deviceCores = readAllocationNumber(device.coreUsed);
  return (device.coreUsedKnown === true || hasUnlimitedSoft)
    && readAllocationNumber(device.memoryUsed) === memory
    && deviceCores !== undefined
    && Math.abs(deviceCores - cores) <= coreRoundingTolerance(records.length);
};

const partialMigAllocation = (device, records) => {
  const mode = typeof device.mode === 'string' ? device.mode.trim() : '';
  if (mode !== 'mig' || !(readAllocationNumber(device.memoryTotal) > 0) || !registeredMigLayout(device)) {
    return false;
  }
  if (countOf(device.vgpuUsed) !== records.length) return false;
  let memory = 0;
  let hasPlaced = false;
  for (const record of records) {
    const allocatedMemory = readAllocationNumber(record.allocatedMem);
    if (allocatedMemory === undefined) return false;
    memory += allocatedMemory;
    if (record.allocationShape === 'mig' && validPlacement(record)) {
      hasPlaced = true;
    }
  }
  return hasPlaced && readAllocationNumber(device.memoryUsed) === memory;
};

export const resolveNodeSchedulable = (node) => {
  if (node?.schedulable === true && node?.ready === true) return true;
  if (node?.schedulable !== undefined || node?.ready !== undefined) return false;
  return undefined;
};

export const buildNodeDeviceAllocations = ({
  node,
  devices = [],
  containers = [],
  containersAvailable = true,
  physicalInventory = null,
}) => {
  const byDevice = new Map();
  let incompleteIdentity = false;
  for (const container of containers) {
    if (!container || container.nodeUid !== node.uid) continue;
    if (!identity(container.podUid) || !identity(container.name) || !Array.isArray(container.devices)) {
      incompleteIdentity = true;
      continue;
    }
    if (container.devices.some((device) => !identity(device?.id))) incompleteIdentity = true;
    const ids = new Set(container.devices.map((device) => device?.id).filter(identity));
    for (const id of ids) {
      if (!byDevice.has(id)) byDevice.set(id, []);
      byDevice.get(id).push(container);
    }
  }

  const nodeDevices = devices
    .filter((device) => device && identity(device.uuid) && device.nodeUid === node.uid)
    .sort((left, right) => left.uuid.localeCompare(right.uuid));
  const confirmedHealth = resolveNodeDeviceHealth(nodeDevices, physicalInventory);

  return nodeDevices
    .map((device) => {
      const deviceContainers = byDevice.get(device.uuid) || [];
      const records = deviceContainers.flatMap((container) => container.devices.filter((record) => record?.id === device.uuid));
      const containerCount = containersAvailable && (device.nodeAllocationComplete !== false || deviceContainers.length > 0)
        ? new Set(deviceContainers.map((container) => `${container.podUid}/${container.name}`)).size
        : undefined;
      let allocationStatus = 'partial';
      if (device.unconfigured) allocationStatus = 'unconfigured';
      else if (!containersAvailable) allocationStatus = 'unavailable';
      else if (device.hasInitReservation === true && device.nodeAllocationComplete !== false) allocationStatus = 'initReservation';
      else if (device.nodeAllocationComplete !== false && !incompleteIdentity && completeAllocation(device, records)) allocationStatus = 'complete';

      const health = cardHealth({
        health: confirmedHealth.has(device.uuid) ? confirmedHealth.get(device.uuid) : undefined,
      });
      const nodeSchedulable = resolveNodeSchedulable(node);
      const canRenderPartialMig = allocationStatus === 'partial'
        && device.nodeAllocationComplete !== false
        && !incompleteIdentity
        && partialMigAllocation(device, records);
      let split = (allocationStatus === 'complete' || canRenderPartialMig)
        ? buildDeviceSplit({ device, containers: deviceContainers, healthStatus: health, nodeSchedulable })
        : undefined;
      if (split?.overlapping || split?.beyondRegistered) {
        allocationStatus = 'partial';
        split = undefined;
      }
      return { device, containers: deviceContainers, allocationStatus, containerCount, split, health };
    });
};

const applyNodeDeviceHealth = (entries, physicalInventory, node) => {
  const confirmedHealth = resolveNodeDeviceHealth(entries.map((entry) => entry.device), physicalInventory);
  const nodeSchedulable = resolveNodeSchedulable(node);
  let changed = false;
  const next = entries.map((entry) => {
    const health = cardHealth({
      health: confirmedHealth.has(entry.device.uuid) ? confirmedHealth.get(entry.device.uuid) : undefined,
    });
    if (health === entry.health) return entry;
    changed = true;
    const split = entry.split?.kind === 'mig'
      ? buildDeviceSplit({ device: entry.device, containers: entry.containers, healthStatus: health, nodeSchedulable })
      : entry.split;
    return { ...entry, health, split };
  });
  return changed ? next : null;
};

// Inventory and holders are separate snapshots. A missing reservation must not
// turn into a free slice when the node-filtered holder list lags the inventory.
export const createNodeDeviceAllocationLoader = ({ getDevices, getContainers, getInventory, onChange }) => {
  let controller;
  let generation = 0;
  let disposed = false;

  const cancel = () => {
    generation += 1;
    controller?.abort();
  };
  const load = async (source) => {
    cancel();
    if (disposed) return;
    const current = generation;
    if (!source || !identity(source.uid) || !identity(source.name)) {
      onChange({ entries: [], status: 'idle' });
      return;
    }
    const node = { uid: source.uid, name: source.name, schedulable: source.schedulable, ready: source.ready };
    const requestController = new AbortController();
    controller = requestController;
    onChange({ entries: [], status: 'loading' });
    let physicalInventory = null;
    let inventorySettled = !getInventory;
    const inventoryPromise = getInventory
      ? Promise.resolve()
        .then(() => getInventory(requestController.signal))
        .then((value) => { physicalInventory = value ?? null; })
        .catch(() => {})
        .finally(() => { inventorySettled = true; })
      : null;
    const [devicesResult, containersResult] = await Promise.allSettled([
      Promise.resolve().then(() => getDevices(node, requestController.signal)),
      Promise.resolve().then(() => getContainers(node, requestController.signal)),
    ]);
    if (disposed || current !== generation) return;
    if (devicesResult.status !== 'fulfilled' || !validInventory(devicesResult.value?.list, node)) {
      requestController.abort();
      onChange({ entries: [], status: 'error' });
      return;
    }
    const containersAvailable = containersResult.status === 'fulfilled' && Array.isArray(containersResult.value?.items);
    const entries = buildNodeDeviceAllocations({
      node,
      devices: devicesResult.value.list,
      containers: containersAvailable ? containersResult.value.items : [],
      containersAvailable,
      physicalInventory,
    });
    onChange({ entries, status: 'ready' });
    if (inventoryPromise && !inventorySettled) {
      inventoryPromise.then(() => {
        if (disposed || current !== generation || !physicalInventory) return;
        const hydrated = applyNodeDeviceHealth(entries, physicalInventory, node);
        if (hydrated) onChange({ entries: hydrated, status: 'ready' });
      });
    }
  };
  return {
    load,
    dispose: () => { disposed = true; cancel(); },
  };
};
