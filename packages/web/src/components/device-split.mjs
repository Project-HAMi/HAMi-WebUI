import { formatWorkloadName } from '../views/workloads/workload-identity.mjs';
import { isModelessVendor, isVendorSharingMode } from './split-mode.mjs';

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
        migComputeSlices: positive(allocated.migComputeSlices),
        migTotalComputeSlices: positive(allocated.migTotalComputeSlices),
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

// Profiles with "+" suffixes (for example "+me" media-engine profiles on A30)
// have hardware instance caps not serialized by HAMi's MigProfile struct; never
// extrapolate a concrete multi-instance fit count from geometric placements alone.
export const hasUnverifiedMigInstanceCap = (name = '') => typeof name === 'string' && name.includes('+');

// Narrow 1-slot blue MIG blocks render a compact prefix ("1g") while wider
// blocks keep the full profile name ("3g.40gb").
export const compactMigLabel = (name = '', placement) => {
  if (!name || placement?.size !== 1) return name;
  const match = /^(\d+g)(?:\.|$)/i.exec(String(name).trim());
  return match ? match[1] : name;
};

const migProfileRank = (fit) => {
  const name = String(fit?.name || '').trim();
  const sliceMatch = /^(\d+)g(?:\.|$)/i.exec(name);
  const memMatch = /\.(\d+)gb/i.exec(name);
  const maxSpan = (fit?.open || []).reduce((max, p) => Math.max(max, p.size || 0), 0);
  return [
    sliceMatch ? Number(sliceMatch[1]) : 0,
    maxSpan,
    memMatch ? Number(memMatch[1]) : 0,
  ];
};

const pickMaxFitProfile = (fits = []) => {
  let best = null;
  let bestRank = null;
  for (const fit of fits) {
    const rank = migProfileRank(fit);
    if (!bestRank
      || rank[0] > bestRank[0]
      || (rank[0] === bestRank[0] && rank[1] > bestRank[1])
      || (rank[0] === bestRank[0] && rank[1] === bestRank[1] && rank[2] > bestRank[2])) {
      best = fit.name;
      bestRank = rank;
    }
  }
  return best || '';
};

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
  return { name: profile.name, count, open, unverifiedCap: hasUnverifiedMigInstanceCap(profile.name) };
});

// MIG devices are drawn in the placement space the plugin registered, one
// lane per set of instances that do not overlap. Mixed reservations with missing
// placements retain all known blocks and suppress remaining-capacity estimates.
export const buildMigSplit = (
  device,
  holders,
  { truncated = false, incomplete = false, unhealthy = false, nodeSchedulable } = {},
) => {
  const profiles = migProfiles(device);
  const placedHolders = holders.filter((holder) => Boolean(holder.placement));
  const unplacedHolders = holders.filter((holder) => !holder.placement);
  const registered = profiles.reduce((widest, profile) => profile.placements.reduce(
    (edge, placement) => Math.max(edge, placement.start + placement.size), widest,
  ), 0);
  const reach = placedHolders.reduce((edge, holder) => Math.max(edge, holder.placement.start + holder.placement.size), 0);
  const slots = Math.max(registered, reach);
  const laneEnds = [];
  const blocks = [...placedHolders]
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
  const unplacedCount = unplacedHolders.length;
  const schedulable = !unhealthy && nodeSchedulable === true;
  const completeProfiles = !unconfigured
    && profiles.length > 0
    && !truncated
    && !incomplete
    && !overlapping
    && !beyondRegistered
    && unplacedCount === 0
    && schedulable;
  const fits = completeProfiles ? fitting(profiles, occupied) : [];
  const verifiedFits = fits.filter((fit) => fit.count > 0 && !fit.unverifiedCap);
  const unverifiedFits = fits.filter((fit) => fit.count > 0 && fit.unverifiedCap);
  const usable = Array(slots).fill(false);
  verifiedFits.forEach((fit) => fit.open.forEach((placement) => covers(placement).forEach((slot) => { usable[slot] = true; })));
  const unverifiedUsable = Array(slots).fill(false);
  unverifiedFits.forEach((fit) => fit.open.forEach((placement) => covers(placement).forEach((slot) => { unverifiedUsable[slot] = true; })));
  const cells = occupied.map((used, slot) => {
    if (used) return { slot, state: 'used' };
    if (!completeProfiles) return { slot, state: 'unknown' };
    if (usable[slot]) return { slot, state: 'open' };
    return { slot, state: unverifiedUsable[slot] ? 'unknown' : 'stranded' };
  });
  const hasUnverifiedFits = completeProfiles && unverifiedFits.length > 0;
  const maxFitProfile = completeProfiles && !hasUnverifiedFits && verifiedFits.length > 0
    ? pickMaxFitProfile(verifiedFits)
    : '';
  return {
    kind: 'mig',
    unconfigured,
    slots,
    lanes: Math.max(laneEnds.length, 1),
    blocks,
    // Placed rows read in the order the slices are drawn, followed by any reservations missing placement.
    holders: [...blocks, ...unplacedHolders],
    totalReservations: holders.length,
    placedCount: blocks.length,
    unplacedCount,
    // Without registered profiles, full container visibility, valid placements, or schedulability, open slots stay unknown.
    cells,
    maxFitProfile,
    hasUnverifiedFits,
    fits: completeProfiles
      ? verifiedFits.map(({ name, count }) => ({ name, count }))
      : undefined,
    overlapping,
    beyondRegistered,
    truncated,
  };
};

// Templates and whole cards are fixed parts of the device memory.
export const buildMemorySplit = (device, holders, { truncated = false, incomplete = false, forceFreeUnknown = false } = {}) => {
  const unconfigured = Boolean(device.unconfigured);
  const total = unconfigured ? 0 : positive(device.memoryTotal);
  const used = holders.reduce((sum, holder) => sum + holder.memoryMiB, 0);
  const scale = Math.max(total, used);
  const freeKnown = !unconfigured && !truncated && !incomplete && !forceFreeUnknown && total > 0;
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
  const isMig = device.mode === 'mig' || holders.some((holder) => holder.shape === 'mig');
  if (isMig) {
    // Keep MIG cards in reservation-layout mode whenever registered geometry or any known placement exists.
    if (migProfiles(device).length > 0 || holders.some((holder) => Boolean(holder.placement))) {
      return 'mig';
    }
    return 'memory';
  }
  if (device.mode === 'whole') return 'memory';
  const shared = holders.every((holder) => holder.shape === 'soft' || holder.shape === 'enpu');
  if (shared && (holders.length > 0 || device.mode === 'hami-core' || device.mode === 'enpu')) return 'shared';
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
  healthStatus = '',
  nodeSchedulable,
} = {}) => {
  const parsedTotal = Number(totalContainers);
  const hasKnownTotal = Number.isFinite(parsedTotal) && parsedTotal >= containers.length;
  const isTruncated = Boolean(truncated || (Number.isFinite(parsedTotal) && parsedTotal > containers.length));
  const holders = collectHolders(device, containers, highlight);
  const incomplete = hasIncompleteOccupancy(device, holders, isTruncated);
  const isMig = device.mode === 'mig' || holders.some((holder) => holder.shape === 'mig');
  const kind = splitKind(device, holders);
  const unhealthy = healthStatus ? healthStatus === 'unhealthy' : device.health === false;
  const effectiveNodeSchedulable = nodeSchedulable !== undefined ? nodeSchedulable : device.nodeSchedulable;
  const split = {
    mig: buildMigSplit,
    shared: buildSharedSplit,
    memory: buildMemorySplit,
  }[kind](device, holders, {
    truncated: isTruncated,
    incomplete,
    unhealthy,
    nodeSchedulable: effectiveNodeSchedulable,
    forceFreeUnknown: isMig && kind === 'memory',
  });
  return {
    holders,
    ...split,
    unconfigured: Boolean(device.unconfigured),
    incomplete,
    truncated: isTruncated,
    loadedContainers: containers.length,
    totalContainers: hasKnownTotal ? parsedTotal : undefined,
  };
};
