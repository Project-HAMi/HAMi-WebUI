<template>
  <div
    class="model-distribution"
    role="region"
    :aria-label="labels.listLabel"
  >
    <div class="model-dist__content">
      <div class="model-dist__chart">
        <VChart
          ref="chartRef"
          class="model-dist__canvas"
          :option="donutOption"
          :autoresize="true"
          @click="onChartClick"
          @mouseover="onChartMouseOver"
          @mousemove="onChartMouseOver"
          @mouseout="onChartMouseOut"
          @globalout="onChartMouseOut"
          @showtip="onChartShowTip"
          @hidetip="onChartHideTip"
        />
        <div class="model-dist__center">
          <strong class="model-dist__center-main">{{ totalCardsDisplay }}</strong>
          <span class="model-dist__center-sub" :title="labels.modelCount">{{ labels.modelCount }}</span>
        </div>
      </div>

      <div class="model-dist__side">
        <div
          class="model-dist__list"
          :class="{ 'model-dist__list--dense': displayRows.length >= 5 }"
          role="list"
          :aria-label="labels.listLabel"
        >
          <div
            v-for="row in displayRows"
            :key="row.key"
            role="listitem"
            class="model-dist__item"
          >
            <div
              class="model-dist__row"
              :class="{
                'is-link': !row.unknown,
                'is-hovered': hoveredKey === row.key,
                'is-dimmed': hoveredKey && hoveredKey !== row.key,
              }"
              @mouseenter="onRowEnter(row)"
              @mouseleave="onRowLeave(row)"
              @focusin="onRowEnter(row)"
              @focusout="onRowFocusOut($event, row)"
              @click="onRowClick($event, row)"
            >
              <span class="model-dist__swatch" :style="{ backgroundColor: row.color }" aria-hidden="true" />
              <span class="model-dist__name">
                <ModelName :row="row" :unknown="labels.unknown" />
              </span>
              <span class="model-dist__metrics">
                <span class="model-dist__value">
                  {{ formatCount(row.count) }}<span v-if="labels.unit" class="model-dist__unit">{{ labels.unit }}</span>
                </span>
                <span class="model-dist__share">
                  {{ formatShare(row.share) }}
                </span>
              </span>
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, nextTick, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { useRouter } from 'vue-router';
import VChart from 'vue-echarts';
import { buildDonutDistributionOption, syncDonutHighlight } from '@/components/donut-distribution.mjs';
import { useChartTooltip } from '@/components/useCoordinatedTooltip.mjs';
import { donutSliceColors } from '@/metrics/vendor-colors.mjs';
import ModelName from './ModelName.vue';

const props = defineProps({
  models: { type: Array, required: true },
  labels: { type: Object, required: true },
});

const { locale } = useI18n();
const router = useRouter();
const chartRef = ref(null);
const {
  onShowTip: onChartShowTip,
  onHideTip: onChartHideTip,
} = useChartTooltip(chartRef);
const rowHoveredKey = ref('');
const chartHoveredKey = ref('');
const hoveredKey = computed(() => chartHoveredKey.value || rowHoveredKey.value);

const displayRows = computed(() => {
  const items = props.models.map((row) => ({
    ...row,
    unknown: row.type === null,
    key: row.type === null ? '__unknown__' : `model:${row.type}`,
    name: row.type === null ? props.labels.unknown : row.type,
  }));
  const colors = donutSliceColors(items);
  return items.map((row) => ({ ...row, color: colors.get(row.name) }));
});

watch(displayRows, (next) => {
  if (rowHoveredKey.value && !next.some((row) => row.key === rowHoveredKey.value)) {
    rowHoveredKey.value = '';
  }
  if (chartHoveredKey.value && !next.some((row) => row.key === chartHoveredKey.value)) {
    chartHoveredKey.value = '';
  }
});

const countFormat = computed(() => new Intl.NumberFormat(locale.value));
// Significant digits keep a nonzero small category from displaying as 0%.
const shareFormat = computed(() => new Intl.NumberFormat(locale.value, {
  style: 'percent',
  maximumSignificantDigits: 3,
}));
const formatCount = (value) => countFormat.value.format(value);
const formatShare = (value) => (Number.isFinite(value) ? shareFormat.value.format(value) : '—');

const totalCards = computed(() => displayRows.value.reduce((sum, row) => sum + row.count, 0));
const totalCardsDisplay = computed(() => formatCount(totalCards.value));

const donutData = computed(() =>
  displayRows.value.map((row) => {
    const countText = props.labels.unit
      ? `${formatCount(row.count)} ${props.labels.unit}`
      : formatCount(row.count);
    return {
      name: row.name,
      value: row.count,
      rowKey: row.key,
      modelType: row.type,
      cursor: row.unknown ? 'default' : 'pointer',
      tooltipTitle: row.name,
      tooltipDetail: `${countText} (${formatShare(row.share)})`,
      itemStyle: {
        color: row.color,
        opacity: hoveredKey.value && hoveredKey.value !== row.key ? 0.35 : 1,
      },
    };
  }),
);

const donutOption = computed(() => buildDonutDistributionOption(donutData.value));

const navigateToModel = (modelType) => {
  if (modelType === null || modelType === undefined) return;
  router.push({ path: '/accelerators', query: { type: modelType } });
};

const onChartClick = (params) => {
  navigateToModel(params?.data?.modelType);
};

const activeHighlightIndex = computed(() => (
  hoveredKey.value
    ? displayRows.value.findIndex((row) => row.key === hoveredKey.value)
    : -1
));

const onChartMouseOver = (params) => {
  const key = params?.data?.rowKey || '';
  if (chartHoveredKey.value !== key) chartHoveredKey.value = key;
};

const onChartMouseOut = () => {
  if (chartHoveredKey.value) chartHoveredKey.value = '';
};

const onRowEnter = (row) => {
  rowHoveredKey.value = row.key;
};

const onRowLeave = (row) => {
  if (rowHoveredKey.value === row.key) rowHoveredKey.value = '';
};

const onRowFocusOut = (event, row) => {
  if (!event.currentTarget?.contains(event.relatedTarget)) {
    onRowLeave(row);
  }
};

watch(
  [activeHighlightIndex, chartHoveredKey, donutData, chartRef],
  () => {
    nextTick(() => {
      syncDonutHighlight(chartRef.value, activeHighlightIndex.value);
    });
  },
  { flush: 'post' },
);

const onRowClick = (event, row) => {
  if (row.unknown || event.target?.closest?.('a')) return;
  navigateToModel(row.type);
};
</script>

<style scoped lang="scss">
.model-distribution {
  container-type: inline-size;
  display: flex;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  height: var(--model-list-height, auto);
}

.model-dist {
  &__content {
    flex: 1;
    min-height: 0;
    display: grid;
    grid-template-columns: 164px minmax(0, 1fr);
    grid-template-rows: minmax(0, 1fr);
    align-items: center;
    gap: 20px;
    width: 100%;
  }

  &__chart {
    position: relative;
    width: 164px;
    height: 164px;
    align-self: center;
    justify-self: center;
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
    padding: 0 28px;
    text-align: center;
    pointer-events: none;
  }

  &__center-main {
    max-width: 100%;
    overflow: hidden;
    color: #1d2b3a;
    font-size: 22px;
    font-weight: 600;
    line-height: 26px;
    letter-spacing: -0.02em;
    font-variant-numeric: tabular-nums;
    text-overflow: ellipsis;
    white-space: nowrap;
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
    justify-content: safe center;
    gap: 6px;
    min-width: 0;
    min-height: 0;
    max-height: 100%;
    align-self: stretch;
  }

  &__list {
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-height: 0;
    max-height: var(--model-list-max-height, none);
    overflow-y: auto;
    scrollbar-width: thin;
    scrollbar-color: var(--app-scrollbar-thumb, #cbd5e1) transparent;

    @supports selector(::-webkit-scrollbar) {
      scrollbar-width: auto;
      scrollbar-color: auto;

      &::-webkit-scrollbar {
        width: 4px;
        height: 4px;
      }

      &::-webkit-scrollbar-track { background: transparent; }

      &::-webkit-scrollbar-thumb {
        border: 0;
        background: var(--app-scrollbar-thumb, #cbd5e1);
        border-radius: 999px;
      }
    }

    &--dense {
      gap: 2px;

      .model-dist__row {
        padding: 5px 10px;
      }
    }
  }

  &__item {
    min-width: 0;
  }

  &__row {
    display: grid;
    grid-template-columns: 8px minmax(0, 1fr) auto 46px;
    align-items: center;
    gap: 10px;
    padding: 7px 10px;
    border-radius: 6px;
    color: #324558;
    font-size: 13px;
    line-height: 20px;
    transition: background-color 140ms ease, opacity 140ms ease;

    &.is-link {
      cursor: pointer;

      &:hover,
      &.is-hovered {
        background: #f5f8fc;

        :deep(a.model-name) {
          color: var(--td-brand-color, #2563eb);
        }
      }
    }

    &:not(.is-link):hover,
    &:not(.is-link).is-hovered {
      background: #f5f8fc;
    }

    &:has(:focus-visible) {
      background: #f5f8fc;
    }

    &.is-dimmed {
      opacity: 0.52;
    }
  }

  &__swatch {
    width: 8px;
    height: 8px;
    border-radius: 2px;
  }

  &__name {
    display: flex;
    align-items: center;
    min-width: 0;
  }

  &__metrics {
    display: contents;
  }

  &__value {
    color: #1d2b3a;
    font-size: 13px;
    font-weight: 500;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }

  &__unit {
    margin-left: 3px;
    color: #697886;
    font-size: 12px;
    font-weight: 400;
  }

  &__share {
    color: #697886;
    font-size: 12px;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
}

@container (max-width: 480px) {
  .model-dist__content {
    grid-template-columns: 136px minmax(0, 1fr);
    gap: 12px;
  }

  .model-dist__chart {
    width: 136px;
    height: 136px;
  }

  .model-dist__center {
    padding: 0 24px;
  }

  .model-dist__center-main {
    font-size: 18px;
    line-height: 22px;
  }

  .model-dist__row {
    grid-template-columns: 8px minmax(0, 1fr) auto 42px;
    gap: 8px;
    padding: 6px 8px;
  }

  .model-dist__list--dense .model-dist__row {
    padding: 5px 8px;
  }
}

@container (max-width: 360px) {
  .model-dist__content {
    grid-template-columns: minmax(0, 1fr);
    grid-template-rows: auto minmax(0, 1fr);
    gap: 12px;
  }

  .model-dist__chart {
    width: min(136px, 100%);
    height: auto;
    aspect-ratio: 1;
  }

  .model-dist__side {
    width: 100%;
    justify-content: flex-start;
  }
}

@container (max-width: 300px) {
  .model-dist__center {
    padding: 0 16px;
  }

  .model-dist__center-main {
    font-size: 16px;
    line-height: 20px;
  }

  .model-dist__row {
    grid-template-columns: 8px minmax(0, 1fr);
    row-gap: 2px;
    column-gap: 6px;
    padding: 6px;
  }

  .model-dist__list--dense .model-dist__row {
    padding: 5px 6px;
  }

  .model-dist__swatch {
    grid-column: 1;
    grid-row: 1;
  }

  .model-dist__name {
    grid-column: 2;
    grid-row: 1;
  }

  .model-dist__metrics {
    grid-column: 2;
    grid-row: 2;
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 8px;
    min-width: 0;
  }

  .model-dist__value {
    font-size: 12px;
    text-align: left;
  }

  .model-dist__share {
    font-size: 11px;
  }
}
</style>
