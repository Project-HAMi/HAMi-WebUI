import { isModelessVendor, isVendorSharingMode } from './split-mode.mjs';
import { formatWorkloadName } from '../views/workloads/workload-identity.mjs';

const positive = (value) => {
  const number = Number(value);
  return Number.isFinite(number) && number > 0 ? number : 0;
};

const index = (value) => {
  const number = Number(value);
  return Number.isInteger(number) && number >= 0 ? number : undefined;
};

// Far beyond any GPU's placement space; a larger extent is a corrupt record, not a layout.
const MAX_SLOTS = 32;
const placementOf = (start, size) => (size > 0 && start !== undefined && start + size <= MAX_SLOTS
  ? { start, size }
  : undefined);

const workloadOf = (container) => ({
  podUid: container.podUid,
  container: container.name,
  appName: container.appName,
  namespace: container.namespace,
  owner: container.owner?.uid && container.owner?.name ? container.owner : null,
});

// Concise Pod / container disambiguator when multiple holders share an owning workload.
export const holderSecondaryIdentity = (workload = {}) => {
  if (!workload?.owner?.name) return '';
  const ownerName = String(workload.owner.name).trim();
  const pod = typeof workload.appName === 'string' ? workload.appName.trim() : '';
  const container = typeof workload.container === 'string' ? workload.container.trim() : '';
  if (pod && pod !== ownerName) {
    return formatWorkloadName({ appName: pod, name: container });
  }
  if (container && container !== ownerName) return container;
  return '';
};

const isCurrent = (workload, highlight) => {
  if (!workload?.podUid) return false;
  if (Array.isArray(highlight?.podUids) && highlight.podUids.length > 0) {
    return highlight.podUids.includes(workload.podUid);
  }
  return Boolean(
    highlight?.podUid && highlight?.container
      && workload.podUid === highlight.podUid
      && workload.container === highlight.container,
  );
};

// One entry per allocation on the device; a container can hold two MIG
// instances of one GPU.
export const collectHolders = (device = {}, containers = [], highlight) => {
  const holders = [];
  for (const container of containers) {
    (container?.devices || []).forEach((allocated, position) => {
      if (!allocated?.id || allocated.id !== device.uuid) return;
      const workload = workloadOf(container);
      const start = index(allocated.migStart);
      const size = positive(allocated.migSize);
      holders.push({
        key: `${workload.podUid}/${workload.container}/${position}`,
        shape: allocated.allocationShape || '',
        name: allocated.template || '',
        memoryMiB: positive(allocated.allocatedMem),
        cores: positive(allocated.allocatedCores),
        coresKnown: allocated.allocatedCoresKnown !== false,
        shapeReason: allocated.allocationShapeReason || '',
        coresReason: allocated.allocatedCoresReason || '',
        placement: placementOf(start, size),
        workload,
        current: isCurrent(workload, highlight),
      });
    });
  }
  return holders;
};

const migProfiles = (device) => (device.migProfiles || [])
  .map((profile) => ({
    name: profile?.name || '',
    placements: (profile?.placements || [])
      .map((placement) => placementOf(index(placement?.start), positive(placement?.size)))
      .filter(Boolean),
  }))
  .filter((profile) => profile.name && profile.placements.length);

const covers = (placement) => Array.from({ length: placement.size }, (_, offset) => placement.start + offset);

// How many more instances of each profile fit: the most non-overlapping
// allowed placements that avoid every used slot.
const fitting = (profiles, occupied) => profiles.map((profile) => {
  const open = profile.placements
    .filter((placement) => covers(placement).every((slot) => !occupied[slot]))
    .sort((left, right) => (left.start + left.size) - (right.start + right.size));
  let end = 0;
  let count = 0;
  for (const placement of open) {
    if (placement.start >= end) {
      count += 1;
      end = placement.start + placement.size;
    }
  }
  return { name: profile.name, count, open };
});

// MIG devices are drawn in the placement space the plugin registered, one
// lane per set of instances that do not overlap.
export const buildMigSplit = (device, holders, { truncated = false, incomplete = false } = {}) => {
  const profiles = migProfiles(device);
  const registered = profiles.reduce((widest, profile) => profile.placements.reduce(
    (edge, placement) => Math.max(edge, placement.start + placement.size), widest,
  ), 0);
  const reach = holders.reduce((edge, holder) => Math.max(edge, holder.placement.start + holder.placement.size), 0);
  const slots = Math.max(registered, reach);
  const laneEnds = [];
  const blocks = [...holders]
    .sort((left, right) => left.placement.start - right.placement.start)
    .map((holder) => {
      let lane = laneEnds.findIndex((end) => end <= holder.placement.start);
      if (lane < 0) {
        lane = laneEnds.length;
        laneEnds.push(0);
      }
      laneEnds[lane] = holder.placement.start + holder.placement.size;
      return { ...holder, lane };
    });
  const occupied = Array(slots).fill(false);
  blocks.forEach((block) => covers(block.placement).forEach((slot) => { occupied[slot] = true; }));
  const unconfigured = Boolean(device.unconfigured);
  const overlapping = laneEnds.length > 1;
  const beyondRegistered = registered > 0 && reach > registered;
  const completeProfiles = !unconfigured && profiles.length > 0 && !truncated && !incomplete && !overlapping && !beyondRegistered;
  const fits = completeProfiles ? fitting(profiles, occupied) : [];
  const usable = Array(slots).fill(false);
  fits.forEach((fit) => fit.open.forEach((placement) => covers(placement).forEach((slot) => { usable[slot] = true; })));
  return {
    kind: 'mig',
    unconfigured,
    slots,
    lanes: Math.max(laneEnds.length, 1),
    blocks,
    // The rows read in the order the slices are drawn.
    holders: blocks,
    // Without registered profiles, full container visibility, or valid placement, open slots remain unknown.
    cells: occupied.map((used, slot) => {
      if (used) return { slot, state: 'used' };
      if (!completeProfiles) return { slot, state: 'unknown' };
      return { slot, state: usable[slot] ? 'open' : 'stranded' };
    }),
    fits: completeProfiles
      ? fits.filter((fit) => fit.count > 0).map(({ name, count }) => ({ name, count }))
      : undefined,
    overlapping,
    beyondRegistered,
    truncated,
  };
};

// Templates and whole cards are fixed parts of the device memory.
export const buildMemorySplit = (device, holders, { truncated = false, incomplete = false } = {}) => {
  const unconfigured = Boolean(device.unconfigured);
  const total = unconfigured ? 0 : positive(device.memoryTotal);
  const used = holders.reduce((sum, holder) => sum + holder.memoryMiB, 0);
  const scale = Math.max(total, used);
  const freeKnown = !unconfigured && !truncated && !incomplete && total > 0;
  return {
    kind: 'memory',
    unconfigured,
    total,
    used,
    free: freeKnown ? Math.max(total - used, 0) : 0,
    freeKnown,
    over: total ? Math.max(used - total, 0) : 0,
    truncated,
    blocks: holders.map((holder) => ({ ...holder, share: scale ? holder.memoryMiB / scale : 0 })),
  };
};

const meter = (total, parts) => {
  const used = parts.reduce((sum, part) => sum + part.value, 0);
  const scale = Math.max(total, used);
  return {
    total,
    used,
    over: total ? Math.max(used - total, 0) : 0,
    parts: parts.map((part) => ({ ...part, share: scale ? part.value / scale : 0 })),
  };
};

// HAMi-core shares the whole device: each holder has a memory and a compute
// quota, and nothing is carved out.
export const buildSharedSplit = (device, holders, { truncated = false, incomplete = false } = {}) => {
  const unconfigured = Boolean(device.unconfigured);
  return {
    kind: 'shared',
    unconfigured,
    memory: meter(unconfigured ? 0 : positive(device.memoryTotal), holders.map((holder) => ({
      key: holder.key, value: holder.memoryMiB, current: holder.current,
    }))),
    compute: meter(unconfigured ? 0 : (positive(device.coreTotal) || 100), holders
      .filter((holder) => holder.coresKnown && holder.cores > 0)
      .map((holder) => ({ key: holder.key, value: holder.cores, current: holder.current }))),
    unlimited: holders.filter((holder) => holder.coresKnown && holder.cores === 0).length,
    holderCount: holders.length,
    limit: unconfigured ? 0 : positive(device.vgpuTotal),
    truncated,
    incomplete,
  };
};

export const splitKind = (device, holders) => {
  const placed = holders.every((holder) => holder.placement);
  if ((device.mode === 'mig' || holders.some((holder) => holder.shape === 'mig')) && placed) return 'mig';
  if (device.mode === 'whole') return 'memory';
  const shared = holders.every((holder) => holder.shape === 'soft');
  if (shared && (holders.length > 0 || device.mode === 'hami-core')) return 'shared';
  const vendorShared = isVendorSharingMode(device.mode)
    && holders.every((holder) => holder.shape === 'soft' || holder.shape === '')
    && positive(device.coreTotal) > 0;
  if (vendorShared) return 'shared';
  const modelessShared = !device.mode
    && isModelessVendor(device.vendor)
    && holders.every((holder) => holder.shape === 'soft' || holder.shape === '')
    && positive(device.coreTotal) > 0
    && (holders.length > 0
      ? holders.some((holder) => holder.coresKnown && holder.cores > 0) || positive(device.vgpuTotal) > 1
      : positive(device.vgpuTotal) > 1);
  if (modelessShared) return 'shared';
  return 'memory';
};

export const parseDeviceSplitPage = (result, pageSize = 100) => {
  if (!result || typeof result !== 'object' || Array.isArray(result) || !Array.isArray(result.items)) {
    throw new TypeError('Invalid container split payload');
  }
  const items = result.items;
  const hasTotalField = result.total !== undefined && result.total !== null && result.total !== '';
  const parsedTotal = hasTotalField ? Number(result.total) : NaN;
  const hasValidTotal = Number.isFinite(parsedTotal) && parsedTotal >= items.length;
  const totalContainers = hasValidTotal ? parsedTotal : undefined;
  const truncated = hasValidTotal ? parsedTotal > items.length : items.length >= pageSize;
  return { items, totalContainers, truncated };
};

// Backend integer core percentages use half-up rounding, so k shares can differ from the aggregate by at most floor(k / 2).
export const coreRoundingTolerance = (count) => Math.floor(Math.max(0, Number(count) || 0) / 2);

export const hasIncompleteOccupancy = (device = {}, holders = [], truncated = false) => {
  const holderMemory = holders.reduce((sum, holder) => sum + positive(holder.memoryMiB), 0);
  let holderCores = 0;
  let knownCoreCount = 0;
  for (const holder of holders) {
    if (!holder.coresKnown) continue;
    holderCores += positive(holder.cores);
    knownCoreCount += 1;
  }
  const coreTolerance = coreRoundingTolerance(knownCoreCount);
  return Boolean(
    truncated
      || device.hasInitReservation === true
      || device.nodeAllocationComplete === false
      || positive(device.vgpuUsed) > holders.length
      || positive(device.memoryUsed) > holderMemory
      || ((device.coreUsedKnown !== false || holders.length === 0)
        && positive(device.coreUsed) > holderCores + coreTolerance),
  );
};

export const buildDeviceSplit = ({
  device = {},
  containers = [],
  highlight,
  totalContainers,
  truncated = false,
} = {}) => {
  const parsedTotal = Number(totalContainers);
  const hasKnownTotal = Number.isFinite(parsedTotal) && parsedTotal >= containers.length;
  const isTruncated = Boolean(truncated || (Number.isFinite(parsedTotal) && parsedTotal > containers.length));
  const holders = collectHolders(device, containers, highlight);
  const incomplete = hasIncompleteOccupancy(device, holders, isTruncated);
  const kind = splitKind(device, holders);
  const split = {
    mig: buildMigSplit,
    shared: buildSharedSplit,
    memory: buildMemorySplit,
  }[kind](device, holders, { truncated: isTruncated, incomplete });
  return {
    holders,
    ...split,
    unconfigured: Boolean(device.unconfigured),
    incomplete,
    truncated: isTruncated,
    totalContainers: hasKnownTotal ? parsedTotal : undefined,
  };
};
