<template>
  <BlockBox class="resource-trend" :class="{ 'resource-trend--ratio': showHeaderRatios }" :title="title">
    <template #title-suffix>
      <t-tooltip
        :visible="helpVisible"
        :overlay-inner-style="LONG_TEXT_TOOLTIP_STYLE"
      >
        <template #content>
          <div class="trend-help">
            <div v-for="item in helpItems" :key="item.key" class="trend-help__row">
              <div class="trend-help__head">
                <span class="trend-help__dot" :style="{ backgroundColor: item.color }" aria-hidden="true" />
                <span>{{ item.name }}</span>
              </div>
              <div class="trend-help__desc">{{ item.description }}</div>
            </div>
          </div>
        </template>
        <button
          type="button"
          class="resource-trend__help"
          :aria-label="t('dashboard.metricHelpLabel', { metric: title })"
          :aria-describedby="helpDescriptionId"
          @mouseenter="helpHovered = true"
          @mouseleave="helpHovered = false"
          @focus="helpFocused = true"
          @keydown.esc.stop="helpHovered = helpFocused = false"
          @blur="helpFocused = false"
        >
          <help-circle-icon aria-hidden="true" />
        </button>
      </t-tooltip>
    </template>

    <template v-if="showHeaderRatios" #extra>
      <div class="resource-trend__ratios">
        <div v-for="item in headerReadouts" :key="item.key" class="resource-trend__ratio">
          <span class="resource-trend__ratio-value">{{ item.value }}</span>
          <span class="resource-trend__ratio-label">
            <span class="resource-trend__ratio-dot" :style="{ backgroundColor: item.color }" aria-hidden="true" />
            <span>{{ item.label }}</span>
          </span>
        </div>
      </div>
    </template>

    <span :id="helpDescriptionId" class="resource-trend__sr-only">{{ accessibleHelp }}</span>
    <MetricChart
      :status="summary.status"
      :option="option"
      :note="summary.note"
      note-placement="legend"
      :state-text="t(stateTextKey(summary.status))"
      :refreshing="summary.refreshing"
      :refresh-error="Boolean(summary.refreshError)"
    />
  </BlockBox>
</template>

<script setup>
import { computed, ref, useId } from 'vue';
import { useI18n } from 'vue-i18n';
import { HelpCircleIcon } from 'tdesign-icons-vue-next';
import BlockBox from '@/components/BlockBox.vue';
import { REQUEST_STATUS } from '@/hooks/request-state.mjs';
import MetricChart from './MetricChart.vue';
import { deviceWording } from './device-copy.mjs';
import { LONG_TEXT_TOOLTIP_STYLE } from './tooltip-policy.mjs';
import { buildTrendRatioLookup, latestTrendRatio } from './trend-ratio.mjs';
import { CHART_COLORS } from '../metrics/chart-colors.mjs';
import { buildTimeSeriesOptions } from '../metrics/chart-presets.mjs';
import { stateTextKey, summarizeRangeSeries } from '../metrics/metric-state.mjs';

const props = defineProps({
  kind: { type: String, required: true, validator: value => ['compute', 'memory'].includes(value) },
  // Each page supplies allocation and usage in that order for its own scope.
  series: { type: Array, default: () => [] },
  allocationLabel: { type: String, default: '' },
  vendor: { type: String, default: '' },
  neutral: { type: Boolean, default: false },
  headerMode: { type: String, default: 'help', validator: value => ['help', 'ratio'].includes(value) },
  singleDevice: { type: Boolean, default: false },
});
const { t } = useI18n();
const helpDescriptionId = useId();
const helpHovered = ref(false);
const helpFocused = ref(false);
const helpVisible = computed(() => helpHovered.value || helpFocused.value);

const isMemory = computed(() => props.kind === 'memory');
const title = computed(() => {
  if (props.neutral) {
    return t(isMemory.value ? 'dashboard.acceleratorMemoryTrend' : 'dashboard.acceleratorComputeTrend');
  }
  return deviceWording(t(isMemory.value ? 'dashboard.overviewMemoryTrend' : 'dashboard.overviewComputeTrend'), props.vendor);
});

const allocName = computed(() => props.allocationLabel || t('dashboard.allocRateLegend'));
const usageName = computed(() => t(isMemory.value ? 'dashboard.overviewMemoryOccupancyLegend' : 'dashboard.utilizationRateLegend'));

const helpItems = computed(() => {
  if (isMemory.value) {
    return [
      {
        key: 'allocation',
        color: CHART_COLORS.allocation,
        name: allocName.value,
        description: t('dashboard.trendHelpMemAlloc'),
      },
      {
        key: 'usage',
        color: CHART_COLORS.usage,
        name: usageName.value,
        description: t('dashboard.trendHelpMemUsage'),
      },
    ];
  }
  return [
    {
      key: 'allocation',
      color: CHART_COLORS.allocation,
      name: allocName.value,
      description: t('dashboard.trendHelpComputeAlloc'),
    },
    {
      key: 'usage',
      color: CHART_COLORS.usage,
      name: usageName.value,
      description: t(props.singleDevice ? 'dashboard.trendHelpComputeUsageSingle' : 'dashboard.trendHelpComputeUsage'),
    },
  ];
});

const accessibleHelp = computed(() => (
  helpItems.value.map((item) => `${item.name}: ${item.description}`).join('; ')
));

const formatTooltipDevices = (count) => {
  const text = t('dashboard.trendRatioTooltipAvg', { count }, count);
  return props.neutral ? text : deviceWording(text, props.vendor);
};
const formatHeaderDevices = (count) => {
  const text = t('dashboard.trendRatioDeviceCount', { count }, count);
  return props.neutral ? text : deviceWording(text, props.vendor);
};

function chartLine(state, name, color) {
  const status = state?.status ?? REQUEST_STATUS.LOADING;
  const stateLabel = status === REQUEST_STATUS.READY || status === REQUEST_STATUS.LOADING
    ? '' : t(status === REQUEST_STATUS.MISSING ? 'common.noData' : stateTextKey(status));
  const legendLabel = stateLabel ? t('dashboard.trendSeriesState', { name, state: stateLabel }) : '';
  const tooltipDetail = buildTrendRatioLookup(state, {
    singleDevice: props.singleDevice,
    formatDeviceCount: formatTooltipDevices,
  });
  return { ...state, name, color, status, legendLabel, tooltipDetail };
}

const lines = computed(() => [
  chartLine(props.series[0], allocName.value, CHART_COLORS.allocation),
  chartLine(props.series[1], usageName.value, CHART_COLORS.usage),
]);

const headerReadouts = computed(() => {
  if (props.headerMode !== 'ratio') return [];
  const items = [];
  const allocRatio = latestTrendRatio(props.series[0], { singleDevice: props.singleDevice });
  if (allocRatio) {
    items.push({
      key: 'allocation',
      color: CHART_COLORS.allocation,
      value: allocRatio,
      label: t(isMemory.value ? 'dashboard.trendRatioMemAlloc' : 'dashboard.trendRatioComputeAlloc'),
    });
  }
  const usageRatio = latestTrendRatio(props.series[1], {
    singleDevice: props.singleDevice,
    formatDeviceCount: formatHeaderDevices,
  });
  if (usageRatio) {
    items.push({
      key: 'usage',
      color: CHART_COLORS.usage,
      value: usageRatio,
      label: t(isMemory.value ? 'dashboard.trendRatioMemUsed' : 'dashboard.trendRatioUtilSamples'),
    });
  }
  return items;
});

const showHeaderRatios = computed(() => headerReadouts.value.length > 0);
const summary = computed(() => summarizeRangeSeries(lines.value, t));
const option = computed(() => buildTimeSeriesOptions({ series: lines.value }));
</script>

<style lang="scss" scoped>
.resource-trend {
  display: flex;
  flex-direction: column;
  padding-top: 12px;
}
.resource-trend > :deep(.home-block-header) {
  box-sizing: content-box;
  min-height: 36px;
  padding-bottom: 12px;
  gap: 8px 16px;
  flex-wrap: wrap;
}
.resource-trend > :deep(.home-block-header .title) {
  flex-shrink: 0;
  white-space: nowrap;
}
.resource-trend > :deep(.home-block-header .extra) {
  margin-left: auto;
}
.resource-trend > :deep(.home-block-content) {
  flex: 1;
  display: flex;
  flex-direction: column;
}
.resource-trend > :deep(.home-block-content .metric-chart) {
  margin-top: auto;
}

.resource-trend__help {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
  padding: 0;
  border: 0;
  color: #939ea9;
  background: transparent;
  cursor: help;
  flex-shrink: 0;

  svg {
    width: 14px;
    height: 14px;
  }

  &:hover {
    color: var(--td-brand-color);
  }

  &:focus-visible {
    border-radius: 4px;
    outline: 2px solid var(--td-brand-color);
    outline-offset: 1px;
  }
}

.resource-trend__sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}

.resource-trend__ratios {
  display: flex;
  align-items: center;
}

.resource-trend__ratio {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  white-space: nowrap;

  & + & {
    margin-left: 14px;
    padding-left: 14px;
    border-left: 1px solid #e4ebf1;
  }
}

.resource-trend__ratio-value {
  color: #324558;
  font-size: 14px;
  font-weight: 500;
  line-height: 20px;
  font-variant-numeric: tabular-nums;
}

.resource-trend__ratio-label {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  margin-top: 1px;
  color: #8693a0;
  font-size: 11px;
  font-weight: 400;
  line-height: 15px;
}

.resource-trend__ratio-dot {
  display: inline-block;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  flex-shrink: 0;
}

:global(.trend-help__row + .trend-help__row) {
  margin-top: 8px;
  padding-top: 8px;
  border-top: 1px solid rgba(255, 255, 255, 0.14);
}

:global(.trend-help__head) {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  font-weight: 500;
  line-height: 18px;
  color: #fff;
  margin-bottom: 2px;
}

:global(.trend-help__dot) {
  display: inline-block;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex-shrink: 0;
}

:global(.trend-help__desc) {
  font-size: 12px;
  line-height: 18px;
  color: rgba(255, 255, 255, 0.82);
}
</style>
