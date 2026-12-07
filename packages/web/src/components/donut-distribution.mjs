import { escapeTooltipHtmlText } from '../metrics/tooltip-html.mjs';

export const formatDonutTooltip = (params) => {
  const data = params?.data || {};
  const color = escapeTooltipHtmlText(
    params?.color || data.itemStyle?.color || '#94a3b8',
  );
  const dot = `<span style="display:inline-block;width:8px;height:8px;border-radius:2px;margin-right:6px;background:${color}"></span>`;
  const title = escapeTooltipHtmlText(data.tooltipTitle || params?.name || '');
  const detail = data.tooltipDetail
    ? `<div style="margin-top:2px;color:#526477;font-variant-numeric:tabular-nums">${escapeTooltipHtmlText(data.tooltipDetail)}</div>`
    : '';
  return `<div>${dot}<strong style="font-weight:600">${title}</strong>${detail}</div>`;
};

export const buildDonutDistributionOption = (data = []) => {
  const segmented = data.length > 1;
  return {
    animationDuration: 360,
    animationDurationUpdate: 220,
    tooltip: {
      trigger: 'item',
      appendToBody: true,
      confine: true,
      backgroundColor: '#fff',
      borderColor: '#e6ecf2',
      borderWidth: 1,
      padding: [8, 10],
      textStyle: { color: '#1d2b3a', fontSize: 12 },
      formatter: formatDonutTooltip,
    },
    series: [
      {
        type: 'pie',
        radius: ['66%', '88%'],
        center: ['50%', '50%'],
        minAngle: 3,
        avoidLabelOverlap: false,
        label: { show: false },
        labelLine: { show: false },
        itemStyle: {
          borderRadius: segmented ? 4 : 0,
          borderColor: '#fff',
          borderWidth: segmented ? 2 : 0,
        },
        emphasis: {
          scale: true,
          scaleSize: 4,
        },
        data,
      },
    ],
  };
};

export const formatKnownModelLabel = (knownCount, { formatCount, unknown }) => (
  knownCount > 0 ? formatCount(knownCount) : unknown
);

export const syncDonutHighlight = (chart, target) => {
  if (!chart?.dispatchAction || chart.isDisposed?.()) return;
  chart.dispatchAction({ type: 'downplay', seriesIndex: 0 });
  if (typeof target === 'number') {
    if (Number.isInteger(target) && target >= 0) {
      chart.dispatchAction({ type: 'highlight', seriesIndex: 0, dataIndex: target });
    }
    return;
  }
  if (target) {
    chart.dispatchAction({ type: 'highlight', seriesIndex: 0, name: target });
  }
};
