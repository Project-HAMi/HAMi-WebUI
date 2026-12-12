<template>
  <section class="device-split" :class="{ 'is-unhealthy': Boolean(deviceHealth) }" :aria-busy="status === 'loading'">
    <header v-if="showDevice || (showSummary && hasSummary)" class="device-split__head" :class="{ 'has-device': showDevice, 'has-stacked-summary': showDevice && stackSummary }">
      <div v-if="showDevice" class="device-split__device">
        <span class="device-split__icon" aria-hidden="true">
          <VendorMark :vendor="device.vendor" :size="18">
            <svg-icon :icon="deviceIcon" />
          </VendorMark>
        </span>
        <div class="device-split__identity">
          <span class="device-split__model" :class="{ 'has-health': Boolean(deviceHealth) }">
            <span class="device-split__name">
              <EllipsisText :text="device.type || '--'" mode="end" tooltip="overflow" focusable />
            </span>
            <t-tag v-if="modeText" class="device-split__mode" size="small" theme="primary" variant="light" max-width="100%" :title="modeText">{{ modeText }}</t-tag>
            <t-tag v-if="deviceHealth" class="device-split__health" size="small" theme="danger" variant="light">
              <span class="device-split__health-content">
                <svg-icon :icon="deviceHealth.icon" aria-hidden="true" />
                <span>{{ deviceHealth.text }}</span>
              </span>
            </t-tag>
          </span>
          <RouterLink v-if="status === 'ready' && !device.missing" class="device-split__uuid" :to="{ name: 'accelerator-detail', params: { uuid: device.uuid }, ...(device.nodeUid ? { query: { nodeUid: device.nodeUid } } : {}) }" :title="device.uuid" :aria-label="$t('card.split.deviceLink', { id: device.uuid })">
            {{ device.uuid }}
          </RouterLink>
          <span v-else class="device-split__uuid device-split__uuid--plain" :title="device.uuid">
            {{ device.uuid }}
          </span>
        </div>
      </div>
      <p v-if="showSummary && hasSummary" class="device-split__summary">
        <span class="device-split__items">
          <span
            v-for="(part, i) in summary"
            :key="i"
            class="device-split__item"
            :class="{ 'is-warning': part.warning }"
          >
            <InlineTooltip v-if="part.tooltip" :content="part.tooltip" :show-arrow="false">{{ part.text }}</InlineTooltip>
            <template v-else>{{ part.text }}</template>
          </span>
          <span v-if="hasStranded" class="device-split__item device-split__legend">
            <i class="device-split__legend-mark" aria-hidden="true" />{{ $t('card.split.strandedLegend') }}
          </span>
        </span>
      </p>
    </header>

    <template v-if="status === 'loading'">
      <t-skeleton animation="gradient" :row-col="skeletonRows" aria-hidden="true" />
      <span class="device-split__sr-only" role="status">{{ $t('common.loading') }}</span>
    </template>

    <div v-else-if="status === 'error'" class="device-split__state" role="status">
      <span>{{ $t('card.split.loadFailed') }}</span>
      <t-button size="small" variant="text" theme="primary" @click="emit('retry')">{{ $t('common.retry') }}</t-button>
    </div>

    <template v-else>
      <slot name="chart">
        <div v-if="showChart && !split.unconfigured && split.kind === 'mig' && split.slots" class="split-mig" aria-hidden="true">
          <div class="split-mig__grid" :style="{ '--slots': split.slots, '--lanes': split.lanes }">
            <span
              v-for="cell in openCells"
              :key="`cell-${cell.slot}`"
              class="split-mig__cell"
              :class="`is-${cell.state}`"
              :style="{ gridColumn: cell.slot + 1 }"
            />
            <span
              v-for="block in split.blocks"
              :key="block.key"
              class="split-part"
              :class="[partClass(block), { 'is-compact': block.placement?.size === 1 }]"
              :style="{ gridColumn: `${block.placement.start + 1} / span ${block.placement.size}`, gridRow: block.lane + 1 }"
              :title="blockTooltip(block)"
              @mouseenter="active = block.key"
              @mouseleave="active = ''"
            >
              <span class="split-part__label">{{ migBlockLabel(block) }}</span>
            </span>
          </div>
          <div class="split-mig__ruler" :style="{ '--slots': split.slots }">
            <span v-for="slot in split.slots" :key="slot">{{ slot - 1 }}</span>
          </div>
        </div>

        <div v-else-if="showChart && !split.unconfigured && split.kind === 'shared' && (split.holders.length || split.incomplete || !showHolders)" class="split-meters">
          <div v-for="row in meters" :key="row.key" class="split-meter">
            <span class="split-meter__name">{{ row.name }}</span>
            <div class="split-meter__track" :class="{ 'is-unlimited': row.unlimited }" aria-hidden="true">
              <span
                v-for="part in row.unlimited ? [] : row.meter.parts"
                :key="part.key"
                class="split-meter__part"
                :class="{ 'is-current': part.current, 'is-active': active === part.key }"
                :style="{ width: `${part.share * 100}%` }"
              />
            </div>
            <span class="split-meter__value" :class="{ 'is-warning': row.meter.over }">
              <InlineTooltip v-if="row.tooltip" :content="row.tooltip" :show-arrow="false">{{ row.value }}</InlineTooltip>
              <template v-else>{{ row.value }}</template>
            </span>
          </div>
        </div>

        <div
          v-else-if="showChart && !split.unconfigured && split.kind === 'memory' && (split.blocks.length || (split.free && split.freeKnown !== false))"
          class="split-strip"
          aria-hidden="true"
          :style="{ '--gaps': `${stripGaps}px` }"
        >
          <span
            v-for="block in split.blocks"
            :key="block.key"
            class="split-part"
            :class="partClass(block)"
            :style="{ width: stripWidth(block.share) }"
            @mouseenter="active = block.key"
            @mouseleave="active = ''"
          >
            <span class="split-part__label">{{ labelOf(block) }}</span>
          </span>
          <span
            v-if="split.free && split.freeKnown !== false"
            class="split-strip__rest"
            :style="{ width: stripWidth(split.free / Math.max(split.total, split.used)) }"
          >
            <span class="split-part__label">{{ $t('card.split.unallocated', { size: memoryText(split.free) }) }}</span>
          </span>
        </div>

        <ul v-if="showChart && !split.unconfigured && !showHolders && split.kind === 'mig' && split.holders.length" class="device-split__sr-only" :aria-label="$t('card.split.partitions')">
          <li v-for="holder in split.holders" :key="holder.key">{{ labelOf(holder) }} {{ placementText(holder) }}</li>
        </ul>
      </slot>

      <ul v-if="showHolders && split.holders.length" class="split-rows" :class="`is-${split.kind}`">
        <li
          v-for="holder in split.holders"
          :key="holder.key"
          class="split-row"
          :class="{ 'is-current': holder.current, 'is-active': active === holder.key }"
          @mouseenter="active = holder.key"
          @mouseleave="active = ''"
        >
          <span class="split-row__swatch" :class="swatchClass(holder)" aria-hidden="true" />
          <span v-if="split.kind === 'mig'" class="split-row__slot">{{ placementText(holder) }}</span>
          <span v-if="split.kind !== 'shared'" class="split-row__part">
            {{ labelOf(holder) }}
            <MetricHelp
              v-if="reasonOf(holder)"
              multiline
              :description="reasonOf(holder)"
              :help-label="$t('task.allocation.shapeReasonLabel')"
            />
          </span>
          <span class="split-row__memory">
            {{ strictValues ? `${$t('card.split.memory')} ${holderMemoryText(holder)}` : holderMemoryText(holder) }}
          </span>
          <span class="split-row__compute">{{ computeLabel(holder) }}</span>
          <span class="split-row__holder">
            <span class="split-row__holder-main">
              <span v-if="holder.current" class="split-row__name" :title="holderTitle(holder.workload)">{{ workloadText(holder.workload) }}</span>
              <RouterLink
                v-else-if="locationOf(holder)"
                class="split-row__link split-row__name"
                :to="locationOf(holder)"
                :title="holderTitle(holder.workload)"
                @focus="active = holder.key"
                @blur="active = ''"
              >{{ workloadText(holder.workload) }}</RouterLink>
              <span v-else class="split-row__name" :title="holderTitle(holder.workload)">{{ workloadText(holder.workload) }}</span>
              <span v-if="holder.current" class="split-row__self">{{ $t('card.split.thisWorkload') }}</span>
            </span>
            <span v-if="holderDetails.get(holder.key)" class="split-row__detail" :title="holderDetails.get(holder.key)">{{ holderDetails.get(holder.key) }}</span>
          </span>
        </li>
      </ul>
      <p v-else-if="showHolders && split.incomplete" class="device-split__empty device-split__empty--incomplete">{{ incompleteEmptyText }}</p>
      <p v-else-if="showHolders" class="device-split__empty">{{ $t('card.split.empty') }}</p>
    </template>
    <footer v-if="$slots.footer" class="device-split__footer"><slot name="footer" /></footer>
  </section>
</template>

<script setup>
import { computed, ref } from 'vue';
import { RouterLink } from 'vue-router';
import { useI18n } from 'vue-i18n';
import EllipsisText from '@/components/EllipsisText.vue';
import {
  buildDeviceSplit,
  collectHolders,
  compactMigLabel,
  hasIncompleteOccupancy,
  holderSecondaryIdentity,
  splitKind,
} from './device-split.mjs';
import { getSplitIcon, getSplitModeKey, isModelessVendor } from './split-mode.mjs';
import VendorMark from './VendorMark.vue';
import InlineTooltip from './InlineTooltip.vue';
import MetricHelp from './MetricHelp.vue';
import { cardHealthDisplay } from '@/views/accelerators/card-health.mjs';
import { getShapeUnknownReasonKey } from '@/views/workloads/allocation-display.mjs';
import { buildWorkloadDetailLocation, formatWorkloadName } from '@/views/workloads/workload-identity.mjs';
import { buildWorkloadGroupLocation } from '@/views/workloads/workload-group-display.mjs';

const props = defineProps({
  device: { type: Object, required: true },
  containers: { type: Array, default: () => [] },
  totalContainers: { type: Number, default: undefined },
  truncated: { type: Boolean, default: false },
  highlight: { type: Object, default: undefined },
  status: { type: String, default: 'ready' },
  showDevice: { type: Boolean, default: false },
  healthStatus: { type: String, default: '' },
  nodeSchedulable: { type: Boolean, default: undefined },
  stackSummary: { type: Boolean, default: false },
  showSharedCount: { type: Boolean, default: true },
  showSummary: { type: Boolean, default: true },
  showChart: { type: Boolean, default: true },
  showHolders: { type: Boolean, default: true },
  strictValues: { type: Boolean, default: false },
  split: { type: Object, default: undefined },
});
const emit = defineEmits(['retry']);
const { t } = useI18n();
const active = ref('');

const split = computed(() => {
  if (!props.showChart && !props.showSummary) {
    const holders = collectHolders(props.device, props.containers, props.highlight);
    return {
      holders,
      kind: splitKind(props.device, holders),
      unconfigured: Boolean(props.device.unconfigured),
      truncated: props.truncated,
      incomplete: hasIncompleteOccupancy(props.device, holders, props.truncated),
    };
  }
  if (props.split) return props.split;
  return buildDeviceSplit({
    device: props.device,
    containers: props.containers,
    highlight: props.highlight,
    totalContainers: props.totalContainers,
    truncated: props.truncated,
    healthStatus: props.healthStatus,
    nodeSchedulable: props.nodeSchedulable,
  });
});
const openCells = computed(() => (split.value.cells || []).filter((cell) => cell.state !== 'used'));
const deviceHealth = computed(() => (
  props.showDevice && props.healthStatus === 'unhealthy'
    ? cardHealthDisplay({ health: false }, t)
    : null
));
const modeText = computed(() => {
  const key = getSplitModeKey(props.device.mode);
  if (key) return t(key);
  if (!props.device.mode && isModelessVendor(props.device.vendor)) return '';
  return props.strictValues ? t('task.allocation.shape.unknown') : '';
});
const deviceIcon = computed(() => getSplitIcon(props.device.mode) || 'vgpu-card');
const skeletonRows = [
  { width: '100%', height: '36px' },
  { width: '100%', height: '32px', margin: '12px 0 0' },
];

const trimmed = (value) => String(Math.round(value * 10) / 10);
const memoryText = (mib) => `${trimmed(Number(mib || 0) / 1024)} GiB`;
const validAllocationNumber = (value) =>
  (typeof value === 'number' || (typeof value === 'string' && value.trim() !== ''))
    && Number.isFinite(Number(value)) && Number(value) >= 0;
const allocationValues = computed(() => new Map(props.containers.flatMap((container) =>
  (container?.devices || []).map((allocation, index) => [
    `${container.podUid}/${container.name}/${index}`, allocation,
  ]))));
const holderMemoryText = (holder) => {
  if (props.strictValues && !validAllocationNumber(allocationValues.value.get(holder.key)?.allocatedMem)) return '--';
  return memoryText(holder.memoryMiB);
};
const isHygonVendor = computed(() => ['HCU', 'DCU', 'Hygon'].includes(props.device.vendor));
const computeText = (holder) => {
  const raw = props.strictValues ? allocationValues.value.get(holder.key) : undefined;
  if (holder.shape === 'mig') {
    const used = holder.migComputeSlices || positiveNumber(raw?.migComputeSlices);
    const total = holder.migTotalComputeSlices || positiveNumber(raw?.migTotalComputeSlices);
    if (used > 0 && total > 0 && holder.coresKnown) {
      return t('card.split.migSliceFraction', { used, total });
    }
    return t('card.split.computeUnknown');
  }
  if (!holder.coresKnown || (props.strictValues &&
    (raw?.allocatedCoresKnown !== true || !validAllocationNumber(raw?.allocatedCores)))) return t('card.split.computeUnknown');
  if (holder.cores) return `${trimmed(holder.cores)}%`;
  return isHygonVendor.value ? t('card.split.computeNotExplicit') : t('common.notLimited');
};
const labelOf = (holder) => {
  if (holder.shape === 'mig') return holder.name || t('task.allocation.shape.mig');
  if (holder.shape === 'template') return holder.name || t('task.allocation.shape.template');
  if (holder.shape === 'whole') return t('task.allocation.shape.whole');
  if (holder.shape === 'soft') return t('task.allocation.shape.soft');
  if (holder.shape === 'enpu') return t('task.allocation.shape.enpu');
  if (holder.shape === 'unknown') return t('task.allocation.shape.unknown');
  return '--';
};
const migBlockLabel = (block) => (
  block.shape === 'mig' && block.name
    ? compactMigLabel(block.name, block.placement)
    : labelOf(block)
);
const blockTooltip = (block) => {
  const parts = [labelOf(block)];
  if (block.placement) parts.push(slotText(block.placement));
  const holder = workloadText(block.workload);
  if (holder) parts.push(holder);
  return parts.join(' / ');
};
const reasonOf = (holder) => {
  const key = getShapeUnknownReasonKey({
    allocationShape: holder.shape,
    allocationShapeReason: holder.shapeReason,
    allocatedCoresKnown: holder.coresKnown,
    allocatedCoresReason: holder.coresReason,
  });
  return key ? t(key) : '';
};
const slotText = ({ start, size }) => (size > 1
  ? t('card.split.slices', { start, end: start + size - 1 })
  : t('card.split.slice', { start }));
const computeLabel = (holder) => (
  holder.shape === 'mig' && (holder.migComputeSlices > 0 && holder.migTotalComputeSlices > 0 && holder.coresKnown)
    ? computeText(holder)
    : `${t('card.split.compute')} ${computeText(holder)}`
);
const joinParts = (parts) => parts.filter(Boolean).join(t('card.split.separator'));
const placementText = (holder) => {
  if (split.value.kind !== 'mig') return '';
  return holder.placement ? slotText(holder.placement) : t('card.split.placementUnknown');
};
const workloadText = (workload) => {
  if (workload.owner?.name) {
    return workload.namespace ? `${workload.namespace} / ${workload.owner.name}` : workload.owner.name;
  }
  const name = formatWorkloadName({ appName: workload.appName, name: workload.container });
  return workload.namespace ? `${workload.namespace} / ${name}` : name;
};
const holderTitle = (workload) => {
  const containerName = formatWorkloadName({ appName: workload.appName, name: workload.container });
  const base = workload.namespace ? `${workload.namespace} / ${containerName}` : containerName;
  return workload.owner?.name ? `${workload.owner.kind || 'Workload'} ${workload.owner.name} (${base})` : base;
};
const holderDetails = computed(() => {
  const membersByOwner = new Map();
  for (const holder of split.value.holders) {
    const ownerUid = holder.workload.owner?.uid;
    if (!ownerUid) continue;
    const memberKey = `${holder.workload.podUid || holder.workload.appName || ''}/${holder.workload.container || ''}`;
    if (!membersByOwner.has(ownerUid)) membersByOwner.set(ownerUid, new Set());
    membersByOwner.get(ownerUid).add(memberKey);
  }
  const details = new Map();
  for (const holder of split.value.holders) {
    const ownerUid = holder.workload.owner?.uid;
    if (!ownerUid || (membersByOwner.get(ownerUid)?.size ?? 0) <= 1) continue;
    const secondary = holderSecondaryIdentity(holder.workload);
    if (secondary) details.set(holder.key, secondary);
  }
  return details;
});
const positiveNumber = (value) => {
  const number = Number(value);
  return Number.isFinite(number) && number > 0 ? number : 0;
};
const incompleteEmptyText = computed(() => {
  const reportedCount = Math.trunc(positiveNumber(props.device.vgpuUsed));
  if (reportedCount > 0) {
    return t('card.split.unattributedCount', { count: reportedCount }, reportedCount);
  }
  if (
    positiveNumber(props.device.memoryUsed) > 0
    || positiveNumber(props.device.coreUsed) > 0
    || props.device.hasInitReservation === true
  ) {
    return t('card.split.unattributed');
  }
  return t('card.split.attributionUnknown');
});
const hasStranded = computed(() => (split.value.cells || []).some((cell) => cell.state === 'stranded'));
const stripGaps = computed(() => {
  const parts = (split.value.blocks || []).length + (split.value.free ? 1 : 0);
  return Math.max(parts - 1, 0) * 4;
});
const stripWidth = (share) => `calc((100% - var(--gaps)) * ${share})`;
const locationOf = (holder) => {
  if (holder.workload.owner?.uid) {
    return buildWorkloadGroupLocation(
      { owner: holder.workload.owner },
      { deviceId: props.device?.uuid, nodeUid: props.device?.nodeUid },
    );
  }
  return buildWorkloadDetailLocation({ podUid: holder.workload.podUid, name: holder.workload.container });
};
const partClass = (holder) => ({
  'is-current': holder.current,
  'is-active': active.value === holder.key,
  'is-unknown': holder.shape === 'unknown',
});
const swatchClass = (holder) => ({
  'is-current': holder.current,
  'is-unknown': holder.shape === 'unknown',
});

const meters = computed(() => {
  const { memory, compute, unlimited, incomplete } = split.value;
  if (split.value.kind !== 'shared') return [];
  const memoryUsed = incomplete ? Math.max(memory.used, positiveNumber(props.device.memoryUsed)) : memory.used;
  const computeUsed = incomplete && props.device.coreUsedKnown !== false
    ? Math.max(compute.used, positiveNumber(props.device.coreUsed))
    : compute.used;
  const memoryUsedText = incomplete && memoryUsed === 0 ? '--' : memoryText(memoryUsed);
  const memoryValue = memory.total
    ? `${memoryUsedText} / ${memoryText(memory.total)}`
    : joinParts([memoryUsedText, t('card.split.memoryUnknown')]);
  const unlimitedOnly = unlimited > 0 && compute.parts.length === 0 && computeUsed === 0;
  const computePartial = incomplete || props.device.coreUsedKnown === false;
  const computeNothingCounted = !unlimitedOnly && computePartial && computeUsed === 0 && compute.parts.length === 0;
  const computeValue = [computeNothingCounted ? `-- / ${trimmed(compute.total)}%` : `${trimmed(computeUsed)}% / ${trimmed(compute.total)}%`];
  if (unlimited) {
    computeValue.push(t(isHygonVendor.value ? 'card.split.notExplicitCount' : 'card.split.unlimitedCount', { count: unlimited }));
  }
  const incompleteTip = t('card.split.incompleteAllocationTooltip');
  const computeTooltip = (() => {
    if (unlimitedOnly || !computePartial) return '';
    if (incomplete) return incompleteTip;
    if (unlimited > 0) return t('card.split.computeQuotaOnlyTooltip');
    return t('card.split.computeUnknownShareTooltip');
  })();
  return [
    {
      key: 'memory',
      name: t('card.split.memory'),
      meter: memory,
      value: memoryValue,
      tooltip: incomplete ? incompleteTip : '',
    },
    {
      key: 'compute',
      name: t('card.split.compute'),
      meter: compute,
      unlimited: unlimitedOnly,
      value: unlimitedOnly
        ? t(isHygonVendor.value ? 'card.split.computeNotExplicit' : 'common.notLimited')
        : joinParts(computeValue),
      tooltip: computeTooltip,
    },
  ];
});

const summary = computed(() => {
  const value = split.value;
  const parts = [];
  if (value.unconfigured) {
    parts.push({ text: t('card.split.unconfigured') });
  } else if (value.kind === 'mig') {
    const totalRes = value.totalReservations ?? value.blocks.length;
    if (totalRes === 0 && !value.incomplete) {
      parts.push({ text: t('card.split.idle') });
    } else if (!value.incomplete || totalRes > 0) {
      parts.push({ text: t('card.split.instances', { count: totalRes }, totalRes) });
    }
    const migSlicesTotal = positiveNumber(props.device.migComputeSlicesTotal);
    const migSlicesUsed = props.device.migComputeSlicesUsed !== undefined && props.device.migComputeSlicesUsed !== null
      ? Number(props.device.migComputeSlicesUsed)
      : undefined;
    if (migSlicesTotal > 0 && Number.isFinite(migSlicesUsed) && migSlicesUsed >= 0 && !value.incomplete && !value.overlapping && props.device.coreUsedKnown !== false) {
      parts.push({ text: t('card.split.migComputeSlicesSummary', { used: Math.trunc(migSlicesUsed), total: Math.trunc(migSlicesTotal) }) });
    }
    if (value.unplacedCount > 0) {
      parts.push({
        text: t('card.split.unplacedNotice', { count: value.unplacedCount }, value.unplacedCount),
        warning: true,
      });
    }
    if (value.fits !== undefined && !value.hasUnverifiedFits) {
      if (value.fits.length > 1 && value.maxFitProfile) {
        const fitsTooltip = t('card.split.fitsTooltip', {
          list: value.fits.map((fit) => `${fit.name} ×${fit.count}`).join(t('card.split.fitsSeparator')),
        });
        parts.push({
          text: t('card.split.maxFitProfile', { profile: value.maxFitProfile }),
          tooltip: fitsTooltip,
        });
      } else if (value.fits.length === 1) {
        const [only] = value.fits;
        parts.push({
          text: t('card.split.singleFit', { name: only.name, count: only.count }),
        });
      } else if (value.fits.length === 0) {
        parts.push({ text: t('card.split.full') });
      }
    }
    if (value.overlapping) parts.push({ text: t('card.split.overlapping'), warning: true });
    if (value.beyondRegistered) parts.push({ text: t('card.split.beyondRegistered'), warning: true });
  } else if (value.kind === 'shared') {
    if (props.showSharedCount) {
      parts.push({ text: value.limit
        ? t('card.split.sharedBy', { count: value.holderCount, limit: value.limit })
        : t('card.split.sharedByCount', { count: value.holderCount }) });
    }
    if (value.memory.over) parts.push({ text: t('card.split.memoryOver', { size: memoryText(value.memory.over) }), warning: true });
  } else {
    const reportedUsed = value.incomplete
      ? Math.max(value.used, positiveNumber(props.device.memoryUsed))
      : value.used;
    const isMemoryPartial = value.incomplete
      && (props.device.nodeAllocationComplete === false || value.truncated || reportedUsed === 0);
    const usedText = isMemoryPartial && reportedUsed === 0 ? '--' : memoryText(reportedUsed);
    parts.push({
      text: value.total
        ? t('card.split.memoryUsed', { used: usedText, total: memoryText(value.total) })
        : t('card.split.memoryUnknown'),
      tooltip: isMemoryPartial ? t('card.split.incompleteAllocationTooltip') : '',
    });
    const over = value.total ? Math.max(reportedUsed - value.total, 0) : 0;
    if (over) parts.push({ text: t('card.split.memoryOver', { size: memoryText(over) }), warning: true });
  }
  if (value.truncated) {
    const loaded = value.loadedContainers ?? props.containers.length;
    parts.push({
      text: t('card.split.truncatedNotice', {
        loaded,
        total: value.totalContainers ?? `${loaded}+`,
      }),
      warning: true,
    });
  } else if (value.incomplete && (!props.showHolders || value.holders.length > 0)) {
    parts.push({
      text: t('card.split.incompleteNotice'),
      warning: true,
    });
  }
  return parts;
});
const hasSummary = computed(() => props.status === 'ready' && (summary.value.length > 0 || hasStranded.value));
</script>

<style lang="scss" scoped>
.device-split {
  --split-current: #2563eb;
  --split-current-active: #1d4ed8;
  --split-other: #dbe6fb;
  --split-other-active: #bfd3f8;
  --split-other-text: #1e3a8a;
  --split-line: #c8d3de;
  --split-track: #e5e7eb;

  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px 20px;
  border-radius: 8px;
  background: #f5f7fa;
  container: device-split / inline-size;

  &.is-unhealthy {
    box-shadow: inset 0 0 0 1px rgb(213 73 65 / 32%);
  }
}

.device-split__head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 24px;

  &.has-device {
    justify-content: space-between;
  }

  &.has-stacked-summary {
    flex-direction: column;
    align-items: stretch;
  }
}

.device-split__device {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  max-width: 100%;
}

.device-split__icon {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  flex-shrink: 0;
  border-radius: 8px;
  background: #fff;
  box-shadow: 0 2px 8px 0 rgb(2 5 8 / 4%), 0 6px 20px 0 rgb(2 5 8 / 8%);
  font-size: 18px;
}

.device-split__identity {
  display: flex;
  flex-direction: column;
  min-width: 0;
  line-height: 20px;
}

.device-split__model {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  color: #1d2b3a;
  font-size: 14px;
  font-weight: 500;
}

.device-split__name {
  display: flex;
  flex: 0 1 auto;
  min-width: 0;
}

.device-split__mode {
  flex: 0 0 auto;
  min-width: 0;
  max-width: 50%;
}

.device-split__health {
  flex: 0 0 auto;
}

.device-split__health-content {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  white-space: nowrap;

  :deep(svg) {
    width: 12px;
    height: 12px;
    flex-shrink: 0;
  }
}

.device-split__uuid {
  overflow: hidden;
  color: #697886;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  text-decoration: underline;
  text-decoration-color: transparent;
  text-overflow: ellipsis;
  text-underline-offset: 3px;
  white-space: nowrap;
  transition: color 0.2s ease, text-decoration-color 0.2s ease;

  &:not(.device-split__uuid--plain):hover,
  &:not(.device-split__uuid--plain):focus-visible {
    color: var(--split-current);
    text-decoration-color: currentColor;
  }
}

.device-split__summary {
  overflow: hidden;
  margin: 0;
  color: #697886;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  line-height: 20px;

  .is-warning {
    color: #d54941;
  }
}

// Every item carries a divider on its left; the one that starts a line is clipped.
.device-split__items {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  row-gap: 4px;
  margin-left: -32px;
}

.device-split__item {
  position: relative;
  margin-left: 16px;
  padding-left: 16px;

  &::before {
    position: absolute;
    top: 50%;
    left: 0;
    width: 1px;
    height: 12px;
    background: #dcdfe4;
    content: '';
    transform: translateY(-50%);
  }
}

.device-split__legend {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.device-split__legend-mark {
  width: 12px;
  height: 12px;
  border-radius: 3px;
  flex-shrink: 0;
  background: repeating-linear-gradient(135deg, #eef2f6 0 4px, #fff 4px 8px);
  box-shadow: inset 0 0 0 1px #dfe5ec;
}

.split-part {
  display: flex;
  align-items: center;
  min-width: 0;
  height: 32px;
  padding: 0 10px;
  overflow: hidden;
  border-radius: 4px;
  background: var(--split-other);
  color: var(--split-other-text);
  font-size: 12px;
  font-weight: 500;
  transition: background-color 0.15s ease, box-shadow 0.15s ease;
  container-type: inline-size;

  box-shadow: inset 0 0 0 1px #b7cbf4;

  &.is-compact {
    justify-content: center;
    padding: 0 2px;
    font-size: 11px;
  }

  &.is-active {
    background: var(--split-other-active);
  }

  &.is-current {
    box-shadow: none;
    background: var(--split-current);
    color: #fff;

    &.is-active {
      background: var(--split-current-active);
    }
  }

  &.is-unknown:not(.is-current) {
    background: repeating-linear-gradient(135deg, var(--split-other) 0 6px, #eaf0fb 6px 12px);
  }
}

.split-part__label {
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
}

// Hide text only when even a compact 2-char label ("1g") cannot fit.
@container (max-width: 22px) {
  .split-part__label {
    display: none;
  }
}

.split-mig__grid {
  display: grid;
  grid-template-columns: repeat(var(--slots), minmax(0, 1fr));
  grid-template-rows: repeat(var(--lanes), 32px);
  gap: 4px;
  padding: 6px;
  border-radius: 10px;
  background: #fff;
}

.split-mig__cell {
  grid-row: 1 / -1;
  border-radius: 4px;

  &.is-open {
    border: 1px dashed var(--split-line);
  }

  &.is-stranded {
    background: repeating-linear-gradient(135deg, #eef2f6 0 4px, #fff 4px 8px);
    box-shadow: inset 0 0 0 1px #dfe5ec;
  }

  &.is-unknown {
    background: #f2f4f7;
  }
}

.split-mig__ruler {
  display: grid;
  grid-template-columns: repeat(var(--slots), minmax(0, 1fr));
  gap: 4px;
  margin-top: 4px;
  padding: 0 6px;
  color: #939ea9;
  font-size: 11px;
  font-variant-numeric: tabular-nums;
  line-height: 14px;
  text-align: center;
}

.split-strip {
  display: flex;
  gap: 4px;
  padding: 6px;
  border-radius: 10px;
  background: #fff;

  .split-part {
    flex: 0 0 auto;
  }
}

.split-strip__rest {
  display: flex;
  align-items: center;
  flex: 0 0 auto;
  min-width: 0;
  height: 32px;
  padding: 0 10px;
  border: 1px dashed var(--split-line);
  border-radius: 4px;
  color: #939ea9;
  font-size: 12px;
  container-type: inline-size;
}

.split-meters {
  display: grid;
  grid-template-columns: max-content minmax(0, 1fr) max-content;
  align-items: center;
  gap: 10px 16px;
  padding: 12px 16px;
  border-radius: 8px;
  background: #fff;
  font-size: 12px;
}

.split-meter {
  display: contents;
}

.split-meter__name {
  color: #697886;
}

.split-meter__track {
  display: flex;
  gap: 2px;
  height: 8px;
  overflow: hidden;
  border-radius: 4px;
  background: var(--split-track);
}

.split-meter__track.is-unlimited {
  background: repeating-linear-gradient(135deg, var(--split-track) 0 3px, #fff 3px 6px);
}

.split-meter__part {
  border-radius: inherit;
  background: #93b4f2;
  transition: background-color 0.15s ease;

  &.is-active {
    background: #6f97e8;
  }

  &.is-current {
    background: var(--split-current);
  }
}

.split-meter__value {
  color: #324558;
  font-variant-numeric: tabular-nums;
  text-align: right;

  &.is-warning {
    color: #d54941;
  }
}

.split-rows {
  display: grid;
  grid-template-columns: 8px repeat(3, max-content) minmax(0, 1fr);
  gap: 6px 16px;
  margin: 0;
  padding: 0;
  list-style: none;

  &.is-mig {
    grid-template-columns: 8px repeat(4, max-content) minmax(0, 1fr);
  }

  &.is-shared {
    grid-template-columns: 8px repeat(2, max-content) minmax(0, 1fr);
  }
}

.split-row {
  display: grid;
  grid-column: 1 / -1;
  grid-template-columns: subgrid;
  align-items: center;
  min-height: 36px;
  padding: 6px 12px;
  border-radius: 6px;
  background: #fff;
  box-shadow: inset 0 0 0 1px transparent;
  color: #697886;
  font-size: 12px;
  transition: background-color 0.15s ease, box-shadow 0.15s ease;

  &.is-active {
    background: #f4f8ff;
  }

  &.is-current {
    background: #f2f7ff;
    box-shadow: inset 0 0 0 1px #cddffb;

    .split-row__slot,
    .split-row__part,
    .split-row__holder {
      color: #1d2b3a;
    }

    &.is-active {
      background: #e9f1ff;
    }
  }
}

.split-row__swatch {
  width: 8px;
  height: 8px;
  border-radius: 2px;
  background: var(--split-other-active);

  &.is-current {
    background: var(--split-current);
  }

  &.is-unknown:not(.is-current) {
    background: repeating-linear-gradient(135deg, var(--split-other-active) 0 2px, #fff 2px 4px);
  }
}

.split-row__slot {
  color: #324558;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}

.split-row__part {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  overflow: hidden;
  color: #1d2b3a;
  font-weight: 500;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.split-row__memory,
.split-row__compute {
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}

.split-row__memory {
  justify-self: end;
}

.split-row__holder {
  display: flex;
  flex-direction: column;
  justify-content: center;
  gap: 2px;
  min-width: 0;
  color: #324558;
}

.split-row__holder-main {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  overflow: hidden;
  white-space: nowrap;
}

.split-row__name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
}

.split-row__detail {
  min-width: 0;
  color: #697886;
  font-size: 11px;
  line-height: 16px;
  white-space: normal;
  overflow-wrap: anywhere;
}

.split-row__link {
  color: inherit;
  text-decoration: underline;
  text-decoration-color: transparent;
  text-underline-offset: 3px;
  transition: color 0.2s ease, text-decoration-color 0.2s ease;

  &:not(.device-split__uuid--plain):hover,
  &:not(.device-split__uuid--plain):focus-visible {
    color: var(--split-current);
    text-decoration-color: currentColor;
  }

  &:focus-visible {
    border-radius: 3px;
    outline: 2px solid var(--split-current);
    outline-offset: 2px;
  }
}

.split-row__self {
  flex-shrink: 0;
  color: var(--split-current);
}

.device-split__state {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 36px;
  color: #697886;
  font-size: 12px;
}

.device-split__footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 6px 12px;
  min-height: 20px;
  margin-top: auto;
  color: #697886;
  font-size: 12px;
  line-height: 20px;
}

.device-split__empty {
  margin: 0;
  color: #939ea9;
  font-size: 12px;

  &.device-split__empty--incomplete {
    color: #697886;
  }
}

.device-split__sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  margin: -1px;
  padding: 0;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}

@media (max-width: 720px) {
  .device-split {
    padding: 12px;
  }
}

@container device-split (max-width: 720px) {
  .split-rows,
  .split-rows.is-mig,
  .split-rows.is-shared {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .split-row {
    display: flex;
    flex-wrap: wrap;
    flex-shrink: 0;
    align-items: center;
    gap: 4px 12px;
    min-height: 0;
    padding: 8px 12px;
    line-height: 18px;
  }

  .split-row__holder {
    flex-basis: 100%;
    gap: 2px;
  }

  .split-row__holder-main {
    flex-wrap: wrap;
    gap: 4px 12px;
    overflow: visible;
    white-space: normal;
  }

  .split-row__name {
    overflow: visible;
    text-overflow: clip;
    white-space: normal;
    overflow-wrap: anywhere;
  }
}

@container device-split (max-width: 340px) {
  .device-split__model.has-health {
    flex-wrap: wrap;
    row-gap: 4px;
  }
}

@container device-split (max-width: 400px) {
  .split-meters {
    grid-template-columns: max-content minmax(0, 1fr);
  }

  .split-meter__value {
    grid-column: 2;
    margin-top: -6px;
    text-align: left;
  }
}
@container device-split (max-width: 240px) {
  .device-split__device {
    flex-wrap: wrap;
  }

  .device-split__identity {
    max-width: 100%;
  }

  .split-meters {
    grid-template-columns: minmax(0, 1fr);
  }

  .split-meter__value {
    grid-column: auto;
    margin-top: 0;
  }

  .split-row__memory,
  .split-row__compute {
    white-space: normal;
    overflow-wrap: anywhere;
  }

  .split-mig__grid,
  .split-mig__ruler {
    gap: 2px;
    padding-inline: 2px;
  }

  .split-part,
  .split-strip__rest {
    padding-inline: 2px;
  }
}
</style>
