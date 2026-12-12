<template>
  <ul class="preview">
    <li class="preview-item preview-item--legend" v-if="!hidePie">
      <block-box
        :title="type === 'node' ? t('chart.nodeVendorDist') : t('chart.cardTypeDist')"
        class="nodeCard"
      >
        <div v-if="pieDataWithPercent.length" class="nodeCard-body">
          <div class="pie">
            <VChart
              ref="pieChartRef"
              class="pie__canvas"
              :option="donutOption"
              :autoresize="true"
              @click="onPieClick"
              @mouseover="onChartMouseOver"
              @mousemove="onChartMouseOver"
              @mouseout="onChartMouseOut"
              @globalout="onChartMouseOut"
              @showtip="onChartShowTip"
              @hidetip="onChartHideTip"
            />
            <div class="pie__center">
              <strong class="pie__center-main">{{ centerPrimary }}</strong>
              <span class="pie__center-sub" :title="centerSecondary">{{ centerSecondary }}</span>
            </div>
          </div>

          <ul class="nodeCard-legend">
            <li
              v-for="({ name, value, color, percent, filterable }, index) in pieDataWithPercent"
              :key="name"
              :role="filterable ? 'button' : undefined"
              :tabindex="filterable ? 0 : undefined"
              :aria-pressed="filterable ? currentName === name : undefined"
              :class="{
                'is-interactive': filterable,
                'is-current': currentName === name,
                'is-hovered': hoveredName === name,
                'is-dimmed': highlightedName && highlightedName !== name,
              }"
              @mouseenter="onRowEnter(name)"
              @mouseleave="onRowLeave(name)"
              @focusin="onRowEnter(name)"
              @focusout="onRowFocusOut($event, name)"
              @click="onRowClick(name, filterable, index)"
              @keydown.enter.prevent="onRowClick(name, filterable, index)"
              @keydown.space.prevent="onRowClick(name, filterable, index)"
            >
              <span class="legend-label">
                <span class="color-box" :style="{ backgroundColor: color }" aria-hidden="true"></span>
                <span class="legend-name"><EllipsisText :text="name" focusable placement="bottom" tooltip-class="vgpu-long-text-tooltip preview-legend-tooltip" /></span>
              </span>
              <span class="legend-count">{{ formatCount(value) }} ({{ percent }}%)</span>
            </li>
          </ul>
        </div>
        <div v-else-if="rankingStatus === 'loading'" class="nodeCard-skeleton" aria-busy="true">
          <t-skeleton animation="gradient" :row-col="skeletonRows" aria-hidden="true" />
        </div>
        <div v-else class="nodeCard-empty">
          {{ rankingStatus === 'error' ? t('dashboard.metricQueryFailed') : t('common.noData') }}
        </div>
      </block-box>
    </li>
    <li v-for="chart in rankingCharts" :key="chart.key" class="preview-item">
      <TabTop :title="chart.title" :config="chart.config" :onClick="handleClick" class="node-top" />
    </li>
  </ul>
</template>

<script setup>
import { computed, nextTick, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import VChart from 'vue-echarts';
import BlockBox from '@/components/BlockBox.vue';
import EllipsisText from '@/components/EllipsisText.vue';
import TabTop from '@/components/TabTop.vue';
import {
  buildDonutDistributionOption,
  formatKnownModelLabel,
  syncDonutHighlight,
} from '@/components/donut-distribution.mjs';
import { useChartTooltip } from '@/components/useCoordinatedTooltip.mjs';
import { donutSliceColors } from '@/metrics/vendor-colors.mjs';

const props = defineProps({
  title: {
    default: '',
  },
  type: {
    default: 'node',
  },
  hidePie: Boolean,
  modelDistribution: Array,
  centerTotal: {
    type: Number,
    default: null,
  },
  rankings: Object,
  rankingStatus: String,
  handleClick: Function,
  handlePieClick: Function,
  currentName: String,
});

const { t, locale } = useI18n();
const pieChartRef = ref();
const {
  onShowTip: onChartShowTip,
  onHideTip: onChartHideTip,
} = useChartTooltip(pieChartRef);
const rowHoveredName = ref('');
const chartHoveredName = ref('');
const hoveredName = computed(() => chartHoveredName.value || rowHoveredName.value);

const isNodeType = computed(() => props.type === 'node');
const countFormat = computed(() => new Intl.NumberFormat(locale.value));
const formatCount = (value) => countFormat.value.format(value);

const rankingCharts = computed(() => {
  const series = (metric, key, label) => ({
    key,
    tab: t(label),
    data: props.rankings?.[metric],
    status: props.rankingStatus,
  });
  return [
    {
      key: 'compute',
      title: t(isNodeType.value ? 'dashboard.nodeComputeTop5' : 'dashboard.gpuComputeTop5'),
      config: [
        series('computeAllocation', 'alloc', 'dashboard.allocRate'),
        series('computeUsage', 'usage', 'dashboard.utilizationRateLegend'),
      ],
    },
    {
      key: 'memory',
      title: t(isNodeType.value ? 'dashboard.nodeMemoryTop5' : 'dashboard.gpuMemoryTop5'),
      config: [
        series('memoryAllocation', 'alloc', 'dashboard.allocRate'),
        series('memoryUsage', 'usage', 'dashboard.overviewMemoryOccupancyLegend'),
      ],
    },
  ];
});

const pieData = computed(() => {
  const rows = (props.modelDistribution || [])
    .map((row) => {
      const rawName = row.name || '';
      const name = isNodeType.value ? rawName : (rawName || t('dashboard.unknownModel'));
      return {
        ...row,
        rawName,
        name,
        value: Number(row.value || 0),
        filterable: Boolean(props.handlePieClick && rawName),
      };
    })
    .filter((row) => row.value > 0)
    .sort((a, b) => b.value - a.value);
  const colors = donutSliceColors(rows);
  return rows.map((row) => ({ ...row, color: colors.get(row.name) }));
});

watch(pieData, (next) => {
  if (rowHoveredName.value && !next.some((item) => item.name === rowHoveredName.value)) {
    rowHoveredName.value = '';
  }
  if (chartHoveredName.value && !next.some((item) => item.name === chartHoveredName.value)) {
    chartHoveredName.value = '';
  }
});

const totalCount = computed(() =>
  pieData.value.reduce((sum, item) => sum + item.value, 0),
);

const displayTotal = computed(() =>
  Number.isFinite(props.centerTotal) ? props.centerTotal : totalCount.value,
);

const centerPrimary = computed(() => formatCount(displayTotal.value));
const centerSecondary = computed(() => {
  if (isNodeType.value) {
    const count = pieData.value.length;
    return t('dashboard.vendorCount', { count }, count);
  }
  const knownCount = pieData.value.filter((item) => item.rawName !== '').length;
  return formatKnownModelLabel(knownCount, {
    formatCount: (count) => t('dashboard.modelCount', { count }, count),
    unknown: t('dashboard.unknownModel'),
  });
});

const pieDataWithPercent = computed(() => {
  const total = totalCount.value || 0;
  return pieData.value.map((item) => ({
    ...item,
    percent: total ? Math.round((item.value * 100) / total) : 0,
  }));
});

const highlightedName = computed(() => hoveredName.value || props.currentName || '');

const donutData = computed(() => {
  const unit = t(isNodeType.value ? 'common.unitNode' : 'common.unitSheet');
  return pieDataWithPercent.value.map((item) => {
    const countText = unit
      ? `${formatCount(item.value)} ${unit}`
      : formatCount(item.value);
    return {
      name: item.name,
      value: item.value,
      rawName: item.rawName,
      cursor: item.filterable ? 'pointer' : 'default',
      tooltipTitle: item.name,
      tooltipDetail: `${countText} (${item.percent}%)`,
      itemStyle: {
        color: item.color,
        opacity: highlightedName.value && highlightedName.value !== item.name ? 0.35 : 1,
      },
    };
  });
});

const donutOption = computed(() => buildDonutDistributionOption(donutData.value));

const onPieClick = (params) => {
  if (!props.handlePieClick) return;
  const name = params?.data?.name ?? params?.name;
  if (!name) return;
  const dataIndex = pieDataWithPercent.value.findIndex((item) => item.filterable && item.name === name);
  if (dataIndex === -1) return;
  props.handlePieClick(
    { ...params, name, data: { ...(params?.data || {}), name }, dataIndex },
    pieChartRef.value,
  );
};

const onRowClick = (name, filterable, index) => {
  if (!filterable) return;
  onPieClick({ name, data: { name }, dataIndex: index });
};

const onChartMouseOver = (params) => {
  const name = params?.data?.name || params?.name || '';
  if (chartHoveredName.value !== name) chartHoveredName.value = name;
};

const onChartMouseOut = () => {
  if (chartHoveredName.value) chartHoveredName.value = '';
};

const onRowEnter = (name) => {
  rowHoveredName.value = name;
};

const onRowLeave = (name) => {
  if (rowHoveredName.value === name) rowHoveredName.value = '';
};

const onRowFocusOut = (event, name) => {
  if (!event.currentTarget?.contains(event.relatedTarget)) {
    onRowLeave(name);
  }
};

watch(
  [highlightedName, chartHoveredName, donutData, pieChartRef],
  () => {
    nextTick(() => {
      syncDonutHighlight(pieChartRef.value, highlightedName.value);
    });
  },
  { flush: 'post' },
);

const skeletonRows = [
  { width: '100%', height: '160px', marginTop: '8px' },
];
</script>

<style scoped lang="scss">
ul {
  margin: 0;
  padding: 0;
  list-style: none;
}

// The cards share one row while each keeps a usable width, and wrap rather than spill past the page.
.preview {
  width: 100%;
  display: flex;
  flex-wrap: wrap;
  gap: 16px;
  margin-bottom: 20px;

  .preview-item {
    flex: 2 1 360px;
    min-width: 0;
  }

  // Room for a model name beside its count.
  .preview-item--legend {
    flex: 1 1 220px;
    min-width: min(250px, 100%);
  }

  .nodeCard {
    display: flex;
    flex-direction: column;
    height: 100%;

    :deep(.home-block-header) {
      padding-bottom: 10px;
    }

    :deep(.home-block-content) {
      container: preview-donut / inline-size;
      flex: 1;
      display: flex;
      flex-direction: column;
      min-height: 0;
    }

    .nodeCard-body {
      flex: 1;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 6px;
      min-width: 0;
      min-height: 230px;
    }

    .nodeCard-skeleton {
      padding: 4px 2px;
      min-height: 230px;
    }

    .nodeCard-empty {
      flex: 1;
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 230px;
      color: #9ca3af;
      font-size: 12px;
      text-align: center;
    }

    .pie {
      position: relative;
      width: 140px;
      height: 140px;
      flex: none;
      margin: 0 auto;
    }

    .pie__canvas {
      width: 100%;
      height: 100%;
    }

    .pie__center {
      position: absolute;
      inset: 0;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 2px;
      padding: 0 24px;
      text-align: center;
      pointer-events: none;
    }

    .pie__center-main {
      max-width: 100%;
      overflow: hidden;
      color: #1d2b3a;
      font-size: 20px;
      font-weight: 600;
      line-height: 24px;
      letter-spacing: -0.02em;
      font-variant-numeric: tabular-nums;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .pie__center-sub {
      max-width: 100%;
      overflow: hidden;
      color: #697886;
      font-size: 11px;
      line-height: 15px;
      font-variant-numeric: tabular-nums;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .nodeCard-legend {
      width: 100%;
      display: flex;
      flex-direction: column;
      gap: 2px;
      max-height: 104px;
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

      li {
        display: flex;
        align-items: center;
        gap: 6px;
        min-width: 0;
        padding: 3px 8px;
        border-radius: 6px;
        color: #324558;
        font-size: 12px;
        font-weight: 400;
        line-height: 18px;
        outline: none;
        transition: background-color 140ms ease, opacity 140ms ease, box-shadow 140ms ease, color 140ms ease;

        &.is-interactive {
          cursor: pointer;
        }

        &:hover,
        &.is-hovered {
          background: #f5f8fc;
        }

        &.is-interactive:hover,
        &.is-interactive.is-hovered {
          .legend-name {
            color: var(--td-brand-color, #2563eb);
          }
        }

        &.is-current {
          background: #eef4ff;
          box-shadow: inset 0 0 0 1px #c7ddfd;
          font-weight: 700;

          .legend-name {
            color: var(--td-brand-color, #2563eb);
          }
        }

        &.is-dimmed {
          opacity: 0.45;
        }

        &.is-interactive:focus-visible {
          box-shadow: inset 0 0 0 2px rgb(37 99 235 / 26%);
        }
      }

      // One line per model at every width: a long name gives way to an ellipsis, never the count.
      .legend-label {
        display: flex;
        flex: 1 1 auto;
        align-items: center;
        gap: 6px;
        min-width: 0;
      }

      .color-box {
        flex: none;
        width: 8px;
        height: 8px;
        border-radius: 2px;
      }

      // A flex box, so the inline-block name adds no baseline gap below the row.
      .legend-name {
        display: flex;
        min-width: 0;
        transition: color 140ms ease;
      }

      .legend-count {
        flex: none;
        margin-left: 4px;
        color: #697886;
        white-space: nowrap;
        font-variant-numeric: tabular-nums;
      }
    }

    @container preview-donut (min-width: 400px) {
      .nodeCard-body {
        display: grid;
        grid-template-columns: 148px minmax(0, 1fr);
        align-items: center;
        gap: 16px;
      }

      .nodeCard-legend {
        max-height: 176px;
      }
    }

    @container preview-donut (max-width: 180px) {
      .pie {
        width: min(148px, 100%);
        height: auto;
        aspect-ratio: 1;
      }
    }
  }

  .node-top {
    container: top5-card / inline-size;
    display: flex;
    flex-direction: column;
    min-height: 300px;
    height: 100%;

    & > :nth-child(2) {
      flex: 1;
      max-height: 240px;
    }
  }

  // The English titles differ in length, so both switches drop under their titles at one width instead of one by one.
  @container top5-card (max-width: 431px) {
    .node-top:lang(en) :deep(.home-block-header .title) {
      flex-basis: 100%;
    }
  }
}
</style>
