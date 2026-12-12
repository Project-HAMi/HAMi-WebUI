import { layoutTimeSeriesOptions } from './time-axis.mjs';
import {
  buildRangeDataZoom,
  buildRangeLineSeries,
  normalizeRangeValues,
} from './range-vector-state.mjs';
import {
  buildTimeSeriesTooltipFormatter,
} from './tooltip-html.mjs';
import { CHART_COLORS } from './chart-colors.mjs';

export { CHART_COLORS };

const AXIS_POINTER = Object.freeze({
  type: 'line',
  lineStyle: { type: 'dashed', color: '#8A8A8A' },
});

const LINE_WIDTH = 2;

/**
 * Options for a metric over time. `series` is `[{ name, data, color }]`, where
 * data is a range vector's points; the legend appears once there are two.
 * `digits` applies to the tooltip only; the lines keep the values as read.
 */
export const buildTimeSeriesOptions = ({
  series = [],
  unit = '%',
  digits = 2,
  animation = false,
  referenceLine = null,
  tooltipExtraRows = null,
} = {}) => {
  const normalized = series.map((item) => ({
    ...item,
    data: normalizeRangeValues(item?.data).map((point) =>
      point.timestamp !== null && Number.isFinite(new Date(point.timestamp).getTime())
        ? point
        : { ...point, timestamp: null, value: null },
    ),
  }));
  const timestamps = normalized.flatMap((item) => item.data.map((point) => point.timestamp)).filter((timestamp) => timestamp !== null);
  const extent = timestamps.reduce((range, timestamp) => [Math.min(range[0], timestamp), Math.max(range[1], timestamp)], [Infinity, -Infinity]);
  const showLegend = normalized.length > 1;
  const referenceValue = referenceLine && Number.isFinite(Number(referenceLine.value))
    ? Number(referenceLine.value)
    : null;
  const states = new Map(normalized.filter((item) => item.legendLabel).map((item) => [item.name, item.legendLabel]));
  const detailLookups = new Map(
    normalized
      .filter((item) => typeof item.tooltipDetail === 'function')
      .map((item) => [item.name, item.tooltipDetail]),
  );
  const detailForSeries = detailLookups.size
    ? (seriesName, axisTimestamp, rawValue) => detailLookups.get(seriesName)?.(axisTimestamp, rawValue) || ''
    : null;
  // A lone report has no duration; keep a small window around that instant.
  if (timestamps.length && extent[0] === extent[1]) {
    extent[0] -= 30_000;
    extent[1] += 30_000;
  }

  return layoutTimeSeriesOptions({
    animation,
    // The legend sits at the bottom edge, right under the axis labels.
    legend: showLegend ? {
      bottom: 0, left: 'center',
      ...(states.size ? {
        formatter: (name) => states.get(name) ?? name,
        data: normalized.map((item) => ({
          name: item.name,
          ...(item.legendLabel ? {
            textStyle: { color: '#697886' },
            itemStyle: { color: '#aab5c0', borderColor: '#aab5c0' },
            lineStyle: { color: '#aab5c0' },
          } : {}),
        })),
      } : {}),
    } : { show: false },
    tooltip: {
      trigger: 'axis',
      axisPointer: AXIS_POINTER,
      confine: true,
      formatter: buildTimeSeriesTooltipFormatter({
        digits,
        unit,
        fallbackColor: CHART_COLORS.single,
        detailForSeries,
        extraRows: tooltipExtraRows,
      }),
    },
    grid: {
      top: 12,
      bottom: showLegend ? 50 : 30,
      left: '7%',
      right: 10,
    },
    dataZoom: buildRangeDataZoom().map((zoom) => ({
      ...zoom,
      minValueSpan: timestamps.length ? Math.min(10_000, extent[1] - extent[0]) : 10_000,
    })),
    xAxis: {
      type: 'time',
      ...(timestamps.length ? { min: extent[0], max: extent[1] } : {}),
      axisLabel: {
        hideOverlap: true,
        lineHeight: 16,
      },
    },
    yAxis: {
      type: 'value',
      ...(referenceValue !== null ? {
        max: (axisExtent) => (Number.isFinite(axisExtent?.max) && axisExtent.max > referenceValue ? null : referenceValue),
      } : {}),
      axisLabel: {
        formatter: (value) => (unit ? `${value} ${unit}` : `${value}`),
      },
    },
    series: normalized.map((item, idx) => ({
      ...buildRangeLineSeries({
        name: item.name,
        data: item.data,
        itemStyle: {
          color: item.color || CHART_COLORS.single,
          borderColor: item.color || CHART_COLORS.single,
        },
        lineStyle: {
          width: LINE_WIDTH,
          color: item.color || CHART_COLORS.single,
        },
      }),
      ...(idx === 0 && referenceValue !== null ? {
        markLine: {
          silent: true,
          symbol: ['none', 'none'],
          lineStyle: { type: 'dashed', color: '#94a3b8', width: 1 },
          label: {
            show: Boolean(referenceLine.label),
            formatter: referenceLine.label || '',
            position: 'insideEndBottom',
            distance: 3,
            color: '#697886',
            fontSize: 11,
          },
          data: [{ yAxis: referenceValue }],
        },
      } : {}),
      // Each series keeps its own timestamps, including missing-value gaps.
      data: item.data.map(({ timestamp, value }) => [timestamp, value]),
    })),
  });
};
