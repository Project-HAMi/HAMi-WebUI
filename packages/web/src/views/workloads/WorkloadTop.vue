<template>
  <div class="workload-top">
    <block-box class="workload-top__item workload-ns-card" :title="$t('task.group.topNamespace')">
      <template #title-suffix>
        <MetricHelp
          :description="$t('task.group.topNamespaceHelp')"
          :help-label="$t('dashboard.metricHelpLabel', { metric: $t('task.group.topNamespace') })"
          multiline
        />
      </template>
      <template #extra>
        <SegmentedControl
          v-model="nsMetric"
          size="small"
          :options="nsMetricOptions"
          :aria-label="$t('task.group.topNamespace')"
        />
      </template>

      <div class="ns-dist" :aria-busy="rankStatus === 'loading'">
        <template v-if="rankStatus === 'loading'">
          <div class="ns-dist__skeleton" aria-hidden="true">
            <t-skeleton animation="gradient" :row-col="skeletonRows" />
          </div>
        </template>
        <template v-else-if="nsRows.length">
          <p v-if="rankStatus === 'error'" class="ns-dist__error" role="alert">
            {{ $t('dashboard.metricQueryFailed') }}
          </p>
          <div class="ns-dist__content">
            <div class="ns-dist__chart">
              <VChart
                ref="chartRef"
                class="ns-dist__canvas"
                :option="donutOption"
                :autoresize="true"
                @click="onChartClick"
                @mouseover="onChartMouseOver"
                @mousemove="onChartMouseOver"
                @mouseout="onChartMouseOut"
                @globalout="onChartMouseOut"
              />
              <div class="ns-dist__center">
                <strong class="ns-dist__center-main" :class="{ 'is-over': isOvercommitted }" :title="summaryHeadline">{{ centerPrimary }}</strong>
                <span class="ns-dist__center-sub" :title="summaryHeadline">{{ centerSecondary }}</span>
              </div>
            </div>

            <div class="ns-dist__side">
              <div class="ns-dist__list" role="list">
                <div
                  v-for="row in nsRows"
                  :key="row.namespace"
                  role="listitem"
                  class="ns-dist__item"
                >
                  <button
                    type="button"
                    class="ns-dist__row"
                    :class="{
                      'is-active': selectedNamespace === row.namespace,
                      'is-hovered': hoveredNs === row.namespace,
                      'is-dimmed': highlightedNs && highlightedNs !== row.namespace,
                    }"
                    :aria-pressed="selectedNamespace === row.namespace"
                    @mouseenter="onRowEnter(row)"
                    @mouseleave="onRowLeave(row)"
                    @click="toggleNamespace(row.namespace)"
                  >
                    <span class="ns-dist__swatch" :style="{ backgroundColor: row.color }" aria-hidden="true" />
                    <span class="ns-dist__identity">
                      <span class="ns-dist__ns" :title="row.namespace">{{ row.namespace }}</span>
                      <span class="ns-dist__count">{{ $t('task.workloadCount', { count: row.workloads }, row.workloads) }}</span>
                    </span>
                    <t-tooltip v-if="row.partial" :content="partialNote">
                      <span class="ns-dist__value">{{ row.valueDisplay }}</span>
                    </t-tooltip>
                    <span v-else class="ns-dist__value">{{ row.valueDisplay }}</span>
                    <span class="ns-dist__share">{{ row.shareDisplay }}</span>
                  </button>
                </div>
              </div>

              <div v-if="footerState" class="ns-dist__foot">
                <div
                  v-if="footerState.kind === 'free'"
                  class="ns-dist__foot-row ns-dist__free"
                  :class="{ 'is-hovered': hoveredSlice === '__unallocated__' }"
                  :title="unallocatedTooltip"
                  @mouseenter="onSpecialEnter('__unallocated__')"
                  @mouseleave="onSpecialLeave('__unallocated__')"
                >
                  <span class="ns-dist__swatch ns-dist__swatch--free" aria-hidden="true" />
                  <span class="ns-dist__foot-label">{{ unallocatedText }}</span>
                  <span class="ns-dist__share">{{ unallocatedShareDisplay }}</span>
                </div>
                <div
                  v-else-if="footerState.kind === 'unknown'"
                  class="ns-dist__foot-row ns-dist__unknown"
                  :class="{ 'is-hovered': hoveredSlice === '__unknown__' }"
                  :title="partialNote"
                  @mouseenter="onSpecialEnter('__unknown__')"
                  @mouseleave="onSpecialLeave('__unknown__')"
                >
                  <span class="ns-dist__swatch ns-dist__swatch--unknown" aria-hidden="true" />
                  <span class="ns-dist__foot-label">{{ partialNote }}</span>
                </div>
                <div v-else-if="footerState.kind === 'over'" class="ns-dist__foot-row is-over">
                  <span class="ns-dist__foot-label">{{ overcommittedText }}</span>
                </div>
                <div v-else-if="footerState.kind === 'fallback'" class="ns-dist__foot-row">
                  <span class="ns-dist__foot-label">{{ $t('task.group.capacityFallbackNote') }}</span>
                </div>
              </div>
            </div>
          </div>
        </template>
        <div v-else class="ns-dist__empty">
          {{ rankStatus === 'error' ? $t('dashboard.metricQueryFailed') : $t('task.group.noAllocation') }}
        </div>
      </div>
    </block-box>

    <TabTop
      class="workload-top__item"
      :title="$t('task.group.topAllocation')"
      :config="allocationConfig"
      :on-click="openDetail"
      @tab-change="onAllocationTabChange"
    >
      <template #item-name="{ item }">
        <RouterLink
          v-if="groupLocation(item)"
          class="workload-top__name workload-top__link"
          :to="groupLocation(item)"
          :title="item.label"
          @click.stop
        >
          <strong>{{ item.label }}</strong>
          <span>{{ item.namespace }}</span>
        </RouterLink>
        <span v-else class="workload-top__name" :title="item.label">
          <strong>{{ item.label }}</strong>
          <span>{{ item.namespace }}</span>
        </span>
      </template>
    </TabTop>
  </div>
</template>

<script setup>
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { RouterLink, useRouter } from 'vue-router';
import { useI18n } from 'vue-i18n';
import VChart from 'vue-echarts';
import apiClient from '@/api/client.mjs';
import BlockBox from '@/components/BlockBox.vue';
import MetricHelp from '@/components/MetricHelp.vue';
import SegmentedControl from '@/components/SegmentedControl/index.vue';
import TabTop from '@/components/TabTop.vue';
import { buildDonutDistributionOption, syncDonutHighlight } from '@/components/donut-distribution.mjs';
import { formatRankingValue } from '@/components/tab-top-state.mjs';
import { REQUEST_STATUS } from '@/hooks/request-state.mjs';
import { buildWorkloadGroupLocation, readClusterCapacity } from './workload-group-display.mjs';

const props = defineProps({
  selectedNamespace: { type: String, default: '' },
  refreshKey: { type: Number, default: 0 },
});
const emit = defineEmits(['select-namespace']);

const { t, locale } = useI18n();
const router = useRouter();
const chartRef = ref(null);
const byMemory = ref([]);
const byCompute = ref([]);
const namespaceAllocations = ref([]);
const clusterCapacity = ref({ memoryGiB: null, compute: null });
const rankStatus = ref(REQUEST_STATUS.LOADING);
const computeStatus = ref(REQUEST_STATUS.LOADING);
const activeAllocationTab = ref('memory');
const computeLoaded = ref(false);
const nsMetric = ref('memory');
const rowHoveredNs = ref('');
const chartHoveredNs = ref('');
const rowHoveredSlice = ref('');
const chartHoveredSlice = ref('');
const hoveredNs = computed(() => chartHoveredNs.value || rowHoveredNs.value);
const hoveredSlice = computed(() => chartHoveredSlice.value || rowHoveredSlice.value);
let memoryController = null;
let computeController = null;

// Balanced palette aligned with WebUI 2.0's primary allocation blue & usage green.
const NS_PALETTE = ['#5b8ff9', '#42c090', '#f59e0b', '#8b7ce8', '#38bdf8', '#94a3b8'];

const toRows = (items, value, predicate = () => true) => items
  .filter((item) => item.allocated?.hasAllocation && predicate(item))
  .map((item) => ({ name: item.owner.uid, label: item.owner.name, namespace: item.namespace, value: value(item), group: item }));

const loadCompute = async () => {
  computeController?.abort();
  computeController = new AbortController();
  const { signal } = computeController;
  computeStatus.value = REQUEST_STATUS.LOADING;
  try {
    const compute = await apiClient.listWorkloadGroups({ page: 1, pageSize: 5, sort: 'compute' }, { signal });
    if (signal.aborted) return;
    byCompute.value = toRows(
      compute.items || [],
      (item) => Number(item.allocated.computeCores) / 100,
      (item) => item.allocated.coresKnown !== false && item.allocated.computeCores != null,
    );
    computeLoaded.value = true;
    computeStatus.value = REQUEST_STATUS.READY;
  } catch {
    if (!signal.aborted) computeStatus.value = REQUEST_STATUS.ERROR;
  }
};

const load = async () => {
  memoryController?.abort();
  memoryController = new AbortController();
  const { signal } = memoryController;
  if (rankStatus.value === REQUEST_STATUS.ERROR) rankStatus.value = REQUEST_STATUS.LOADING;
  computeLoaded.value = false;
  if (activeAllocationTab.value === 'compute') {
    loadCompute();
  } else {
    computeController?.abort();
    byCompute.value = [];
    computeStatus.value = REQUEST_STATUS.LOADING;
  }
  try {
    const memory = await apiClient.listWorkloadGroups({ page: 1, pageSize: 5, sort: 'memory' }, { signal });
    if (signal.aborted) return;
    byMemory.value = toRows(memory.items || [], (item) => Number(item.allocated.memoryMib || 0) / 1024);
    namespaceAllocations.value = Array.isArray(memory.namespaceAllocations) ? memory.namespaceAllocations : [];
    clusterCapacity.value = readClusterCapacity(memory);
    rankStatus.value = REQUEST_STATUS.READY;
  } catch {
    if (!signal.aborted) rankStatus.value = REQUEST_STATUS.ERROR;
  }
};
const onAllocationTabChange = (key) => {
  activeAllocationTab.value = key;
  if (key === 'compute' && !computeLoaded.value) {
    loadCompute();
  }
};
onMounted(load);
watch(() => props.refreshKey, () => {
  if (props.refreshKey > 0) load();
});
onBeforeUnmount(() => {
  memoryController?.abort();
  computeController?.abort();
});

const allocationConfig = computed(() => [
  { tab: t('dashboard.memory'), key: 'memory', status: rankStatus.value, data: byMemory.value, unit: 'GiB' },
  { tab: t('dashboard.compute'), key: 'compute', status: computeStatus.value, data: byCompute.value, unit: t('dashboard.acceleratorEquivalentUnit') },
]);
const nsMetricOptions = computed(() => [
  { value: 'memory', label: t('dashboard.memory') },
  { value: 'compute', label: t('dashboard.compute') },
]);

const shareFormat = computed(() => new Intl.NumberFormat(locale.value, {
  style: 'percent',
  maximumFractionDigits: 1,
}));

const activeUnit = computed(() => (nsMetric.value === 'memory' ? 'GiB' : t('dashboard.acceleratorEquivalentUnit')));
const activeCapacity = computed(() => (nsMetric.value === 'memory' ? clusterCapacity.value.memoryGiB : clusterCapacity.value.compute));
const hasClusterCapacity = computed(() => Number.isFinite(activeCapacity.value) && activeCapacity.value > 0);

const rawRows = computed(() => {
  const isMemory = nsMetric.value === 'memory';
  return namespaceAllocations.value
    .map((entry) => ({
      namespace: entry.namespace,
      workloads: Number(entry.workloads || 0),
      value: isMemory ? Number(entry.memoryMib || 0) / 1024 : Number(entry.computeCores || 0) / 100,
      coresKnown: entry.coresKnown !== false,
      memoryKnown: entry.memoryKnown !== false,
    }))
    .filter((entry) => entry.namespace && (
      isMemory ? (entry.value > 0 || !entry.memoryKnown) : (entry.value > 0 || !entry.coresKnown)
    ))
    .sort((a, b) => b.value - a.value || a.namespace.localeCompare(b.namespace));
});

const allocatedSum = computed(() => rawRows.value.reduce((acc, item) => acc + item.value, 0));
const hasPartial = computed(() => (
  nsMetric.value === 'memory'
    ? rawRows.value.some((row) => !row.memoryKnown)
    : rawRows.value.some((row) => !row.coresKnown)
));
const partialNote = computed(() => t(nsMetric.value === 'memory' ? 'task.group.namespacePartialMemory' : 'task.group.namespacePartialCompute'));
// Percentages are against cluster allocatable capacity when confirmed, never clamped on overcommit.
const denominator = computed(() => (hasClusterCapacity.value ? activeCapacity.value : allocatedSum.value));
const isOvercommitted = computed(() => hasClusterCapacity.value && allocatedSum.value > activeCapacity.value + 1e-6);
const formatMetricAmount = (value, unit, partial) => (
  partial && value === 0
    ? '--'
    : `${partial ? '≥' : ''}${formatRankingValue(value, unit)}`
);

const nsRows = computed(() => {
  const isMemory = nsMetric.value === 'memory';
  const unit = activeUnit.value;
  const denom = denominator.value;
  return rawRows.value.map((item, index) => {
    const share = denom > 0 ? item.value / denom : 0;
    const partial = isMemory ? !item.memoryKnown : !item.coresKnown;
    const nothingCounted = partial && item.value === 0;
    const showShare = denom > 0 && !nothingCounted && (hasClusterCapacity.value || !hasPartial.value);
    return {
      ...item,
      color: NS_PALETTE[index % NS_PALETTE.length],
      partial,
      share,
      valueDisplay: formatMetricAmount(item.value, unit, partial),
      shareDisplay: showShare ? `${partial ? '≥' : ''}${shareFormat.value.format(share)}` : '--',
    };
  });
});

const remainingCapacity = computed(() => (
  hasClusterCapacity.value && !isOvercommitted.value
    ? Math.max(0, activeCapacity.value - allocatedSum.value)
    : 0
));
const unallocatedValue = computed(() => (!hasPartial.value ? remainingCapacity.value : 0));
const unknownRemainderValue = computed(() => (hasPartial.value ? remainingCapacity.value : 0));
const unallocatedText = computed(() => (
  unallocatedValue.value > 0.01
    ? t('task.group.unallocatedCapacity', { value: formatRankingValue(unallocatedValue.value, activeUnit.value) })
    : ''
));
const unallocatedShareDisplay = computed(() => (
  unallocatedValue.value > 0.01 && activeCapacity.value > 0
    ? shareFormat.value.format(unallocatedValue.value / activeCapacity.value)
    : ''
));
const unallocatedTooltip = computed(() => (
  unallocatedText.value && unallocatedShareDisplay.value
    ? `${unallocatedText.value} (${unallocatedShareDisplay.value})`
    : unallocatedText.value
));
const overcommittedText = computed(() => (
  isOvercommitted.value
    ? t('task.group.overcommittedCapacity', { value: formatMetricAmount(allocatedSum.value - activeCapacity.value, activeUnit.value, hasPartial.value) })
    : ''
));

const summaryHeadline = computed(() => {
  const unit = activeUnit.value;
  const usedNum = formatMetricAmount(allocatedSum.value, hasClusterCapacity.value ? '' : unit, hasPartial.value);
  if (hasClusterCapacity.value) {
    return t('task.group.allocatedOfCapacity', {
      used: usedNum,
      total: formatRankingValue(activeCapacity.value, unit),
    });
  }
  return t('task.group.allocatedTotalOnly', { value: usedNum });
});
const summaryPercent = computed(() => {
  if (!hasClusterCapacity.value || !activeCapacity.value) return '';
  if (hasPartial.value && allocatedSum.value === 0) return '';
  return `${hasPartial.value ? '≥' : ''}${shareFormat.value.format(allocatedSum.value / activeCapacity.value)}`;
});

const centerPrimary = computed(() => (
  summaryPercent.value || formatMetricAmount(allocatedSum.value, '', hasPartial.value)
));
const centerSecondary = computed(() => {
  if (hasClusterCapacity.value) {
    const used = formatMetricAmount(allocatedSum.value, '', hasPartial.value);
    return `${used} / ${formatRankingValue(activeCapacity.value, activeUnit.value)}`;
  }
  return activeUnit.value;
});

const footerState = computed(() => {
  if (unallocatedValue.value > 0.01) return { kind: 'free' };
  if (unknownRemainderValue.value > 0.01) return { kind: 'unknown' };
  if (overcommittedText.value) return { kind: 'over' };
  if (!hasClusterCapacity.value) return { kind: 'fallback' };
  return null;
});

const highlightedNs = computed(() => hoveredNs.value || props.selectedNamespace);
const activeHighlight = computed(() => hoveredSlice.value || props.selectedNamespace || '');

const remainderSlice = (name, value, tooltipTitle, tooltipDetail, color, hoverColor) => ({
  name,
  value,
  namespace: '',
  tooltipTitle,
  tooltipDetail,
  itemStyle: {
    color,
    opacity: highlightedNs.value ? 0.55 : 1,
  },
  emphasis: {
    scale: true,
    scaleSize: 3,
    itemStyle: {
      color: hoverColor,
      opacity: 1,
    },
  },
});

const donutData = computed(() => {
  const items = nsRows.value
    .filter((row) => row.value > 0)
    .map((row) => ({
      name: row.namespace,
      value: row.value,
      namespace: row.namespace,
      tooltipTitle: row.namespace,
      tooltipDetail: [
        `${row.valueDisplay} (${row.shareDisplay})`,
        t('task.workloadCount', { count: row.workloads }, row.workloads),
      ].join(t('task.group.listSeparator')),
      itemStyle: {
        color: row.color,
        opacity: highlightedNs.value && highlightedNs.value !== row.namespace ? 0.35 : 1,
      },
    }));
  if (unallocatedValue.value > 0.01) {
    items.push(remainderSlice('__unallocated__', unallocatedValue.value, unallocatedText.value, unallocatedShareDisplay.value, '#e5ebf2', '#cfd9e5'));
  } else if (unknownRemainderValue.value > 0.01) {
    items.push(remainderSlice('__unknown__', unknownRemainderValue.value, partialNote.value, '', '#dbe4ee', '#c3d0e0'));
  }
  return items;
});

const donutOption = computed(() => buildDonutDistributionOption(donutData.value));

const toggleNamespace = (ns) => {
  if (!ns) return;
  emit('select-namespace', props.selectedNamespace === ns ? '' : ns);
};

const onChartClick = (params) => {
  const ns = params?.data?.namespace;
  if (ns) toggleNamespace(ns);
};
const onChartMouseOver = (params) => {
  const ns = params?.data?.namespace || '';
  const slice = params?.name || '';
  if (chartHoveredNs.value !== ns) chartHoveredNs.value = ns;
  if (chartHoveredSlice.value !== slice) chartHoveredSlice.value = slice;
};
const onChartMouseOut = () => {
  if (chartHoveredNs.value) chartHoveredNs.value = '';
  if (chartHoveredSlice.value) chartHoveredSlice.value = '';
};
const onRowEnter = (row) => {
  rowHoveredNs.value = row.namespace;
  rowHoveredSlice.value = row.namespace;
};
const onRowLeave = (row) => {
  if (rowHoveredNs.value === row.namespace) rowHoveredNs.value = '';
  if (rowHoveredSlice.value === row.namespace) rowHoveredSlice.value = '';
};
const onSpecialEnter = (name) => {
  rowHoveredSlice.value = name;
};
const onSpecialLeave = (name) => {
  if (rowHoveredSlice.value === name) rowHoveredSlice.value = '';
};

watch(
  [activeHighlight, chartHoveredSlice, donutData, chartRef],
  () => {
    nextTick(() => {
      syncDonutHighlight(chartRef.value, activeHighlight.value);
    });
  },
  { flush: 'post' },
);

watch(nsRows, (next) => {
  if (rowHoveredNs.value && !next.some((row) => row.namespace === rowHoveredNs.value)) {
    rowHoveredNs.value = '';
  }
  if (chartHoveredNs.value && !next.some((row) => row.namespace === chartHoveredNs.value)) {
    chartHoveredNs.value = '';
  }
});
watch(donutData, (next) => {
  if (rowHoveredSlice.value && !next.some((item) => item.name === rowHoveredSlice.value)) {
    rowHoveredSlice.value = '';
  }
  if (chartHoveredSlice.value && !next.some((item) => item.name === chartHoveredSlice.value)) {
    chartHoveredSlice.value = '';
  }
});

const groupLocation = (item) => (item?.group ? buildWorkloadGroupLocation(item.group) : null);
const openDetail = ({ data }) => {
  const to = groupLocation(data);
  if (to) router.push(to);
};

const skeletonRows = [
  { width: '100%', height: '160px', marginTop: '8px' },
];
</script>

<style scoped lang="scss">
.workload-top {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;

  &__item {
    min-width: 0;
    margin-bottom: 0;
  }

  &__name {
    display: flex;
    align-items: baseline;
    gap: 8px;
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;

    strong {
      overflow: hidden;
      color: #324558;
      font-weight: 400;
      text-overflow: ellipsis;
    }

    span {
      flex: none;
      color: #939ea9;
      font-size: 12px;
    }
  }

  &__link {
    color: inherit;
    text-decoration: none;
    border-radius: 4px;
    outline: none;

    &:focus-visible {
      box-shadow: 0 0 0 2px rgb(37 99 235 / 28%);

      strong {
        color: var(--td-brand-color, #2563eb);
        text-decoration: underline;
        text-decoration-skip-ink: none;
        text-underline-offset: 4px;
      }
    }
  }

  :deep(.tab-top-item:not(.is-static):hover) &__name strong {
    color: var(--td-brand-color, #2563eb);
    text-decoration: underline;
    text-decoration-skip-ink: none;
    text-underline-offset: 4px;
  }
}

.workload-ns-card {
  display: flex;
  flex-direction: column;

  :deep(.home-block-header) {
    padding-bottom: 10px;
    flex-wrap: wrap;
    gap: 8px 12px;
  }

  :deep(.home-block-content) {
    flex: 1;
    display: flex;
    flex-direction: column;
  }
}

.ns-dist {
  container-type: inline-size;
  flex: 1;
  display: flex;
  flex-direction: column;
  justify-content: center;
  min-width: 0;
  min-height: 230px;

  &__skeleton {
    padding: 4px 2px;
  }

  &__content {
    display: grid;
    grid-template-columns: 172px minmax(0, 1fr);
    align-items: center;
    gap: 16px;
    width: 100%;
  }

  &__chart {
    position: relative;
    width: 172px;
    height: 172px;
    margin: 0 auto;
  }

  &__canvas {
    width: 100%;
    height: 100%;
  }

  &__center {
    position: absolute;
    inset: 0;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 2px;
    padding: 0 34px;
    text-align: center;
    pointer-events: none;
  }

  &__center-main {
    max-width: 100%;
    overflow: hidden;
    color: #1d2b3a;
    font-size: 18px;
    font-weight: 600;
    line-height: 22px;
    letter-spacing: -0.02em;
    font-variant-numeric: tabular-nums;
    text-overflow: ellipsis;
    white-space: nowrap;

    &.is-over {
      color: #d54941;
    }
  }

  &__center-sub {
    max-width: 100%;
    overflow: hidden;
    color: #697886;
    font-size: 11px;
    line-height: 16px;
    font-variant-numeric: tabular-nums;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__side {
    display: flex;
    flex-direction: column;
    gap: 8px;
    min-width: 0;
  }

  &__list {
    display: flex;
    flex-direction: column;
    gap: 2px;
    max-height: 176px;
    overflow-y: auto;
    scrollbar-width: thin;
    scrollbar-color: var(--app-scrollbar-thumb, #cbd5e1) transparent;
  }

  &__row {
    display: grid;
    grid-template-columns: 8px minmax(0, 1fr) auto 46px;
    align-items: center;
    gap: 10px;
    width: 100%;
    padding: 7px 10px;
    border: 0;
    border-radius: 6px;
    background: transparent;
    color: inherit;
    font: inherit;
    text-align: left;
    outline: none;
    cursor: pointer;
    transition: background-color 140ms ease, opacity 140ms ease, box-shadow 140ms ease;

    &:hover,
    &.is-hovered {
      background: #f5f8fc;

      .ns-dist__ns {
        color: var(--td-brand-color, #2563eb);
      }
    }

    &.is-active {
      background: #eef4ff;
      box-shadow: inset 0 0 0 1px #c7ddfd;
    }

    &.is-dimmed {
      opacity: 0.52;
    }

    &:focus-visible {
      box-shadow: inset 0 0 0 2px rgb(37 99 235 / 26%);
    }
  }

  &__swatch {
    width: 8px;
    height: 8px;
    border-radius: 2px;

    &--free {
      background: #e2e8f0;
    }

    &--unknown {
      background: repeating-linear-gradient(135deg, #cbd5e1 0 3px, #edf2f7 3px 6px);
    }
  }

  &__identity {
    display: flex;
    align-items: baseline;
    gap: 6px;
    min-width: 0;
  }

  &__ns {
    min-width: 0;
    overflow: hidden;
    color: #324558;
    font-size: 13px;
    font-weight: 400;
    line-height: 20px;
    text-overflow: ellipsis;
    white-space: nowrap;
    transition: color 140ms ease;

    .is-active & {
      color: #2563eb;
      font-weight: 500;
    }
  }

  &__count {
    flex: none;
    color: #939ea9;
    font-size: 12px;
    white-space: nowrap;
  }

  &__value {
    color: #1d2b3a;
    font-size: 13px;
    font-weight: 500;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }

  &__share {
    color: #697886;
    font-size: 12px;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }

  &__foot {
    padding-top: 8px;
    border-top: 1px solid #eef2f6;
  }

  &__foot-row {
    display: flex;
    align-items: flex-start;
    gap: 8px 10px;
    padding: 5px 10px;
    border-radius: 6px;
    color: #697886;
    font-size: 12px;
    line-height: 1.4;
    transition: background-color 140ms ease, color 140ms ease;

    .ns-dist__swatch {
      flex: none;
      margin-top: 4px;
    }

    .ns-dist__share {
      flex: none;
    }

    &.is-hovered {
      background: #f5f8fc;
      color: #324558;
    }

    &.is-over {
      color: #d54941;
      font-weight: 500;
    }
  }

  &__foot-label {
    flex: 1;
    min-width: 0;
    white-space: normal;
    line-height: 1.4;
    overflow-wrap: break-word;
  }

  &__error {
    margin: 0 0 8px;
    padding: 6px 10px;
    border: 1px solid #f7d6d4;
    border-radius: 6px;
    background: #fef0ef;
    color: #d54941;
    font-size: 12px;
    line-height: 18px;
  }

  &__empty {
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
    color: #9ca3af;
    font-size: 12px;
  }
}

@container (max-width: 559px) {
  .ns-dist__content {
    grid-template-columns: 140px minmax(0, 1fr);
    gap: 12px;
  }

  .ns-dist__chart {
    width: 140px;
    height: 140px;
  }

  .ns-dist__center {
    padding: 0 28px;
  }

  .ns-dist__center-main {
    font-size: 16px;
    line-height: 20px;
  }

  .ns-dist__list {
    max-height: 196px;
  }

  .ns-dist__row {
    grid-template-columns: 8px minmax(0, 1fr) auto 46px;
    gap: 8px;
    padding: 6px 8px;
  }

  .ns-dist__identity {
    flex-direction: column;
    align-items: flex-start;
    gap: 1px;
  }

  .ns-dist__ns {
    max-width: 100%;
    line-height: 18px;
  }

  .ns-dist__count {
    font-size: 11px;
    line-height: 14px;
  }

  .ns-dist__foot-row {
    padding: 5px 8px;
    gap: 8px;
  }
}

@container (max-width: 360px) {
  .ns-dist__content {
    grid-template-columns: minmax(0, 1fr);
    gap: 12px;
  }

  .ns-dist__chart {
    width: min(140px, 100%);
    height: auto;
    aspect-ratio: 1;
  }

  .ns-dist__row {
    grid-template-columns: 8px minmax(0, 1fr) auto;
    row-gap: 2px;
    column-gap: 8px;
    padding: 6px 8px;
  }

  .ns-dist__swatch {
    grid-column: 1;
    grid-row: 1;
  }

  .ns-dist__identity {
    display: contents;
  }

  .ns-dist__ns {
    grid-column: 2;
    grid-row: 1;
    max-width: 100%;
  }

  .ns-dist__share {
    grid-column: 3;
    grid-row: 1;
  }

  .ns-dist__count {
    grid-column: 2;
    grid-row: 2;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .ns-dist__value {
    grid-column: 3;
    grid-row: 2;
    font-size: 12px;
  }
}

@media (max-width: 960px) {
  .workload-top {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
