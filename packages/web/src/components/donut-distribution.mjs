import { escapeTooltipHtmlText } from '../metrics/tooltip-html.mjs';

export const formatDonutTooltip = (params) => {
  const data = params?.data || {};
  const color = escapeTooltipHtmlText(
    params?.color || data.itemStyle?.color || '#94a3b8',
  );
  const dot = `<span style="display:inline-block;width:8px;height:8px;border-radius:2px;margin-right:6px;background:${color}"></span>`;
  const title = escapeTooltipHtmlText(data.tooltipTitle || params?.name || '');
  const detail = data.tooltipDetail
    ? `<div style="margin-top:2px;color:#526477;font-variant-numeric:tabular-nums;white-space:normal;overflow-wrap:anywhere">${escapeTooltipHtmlText(data.tooltipDetail)}</div>`
    : '';
  const note = data.tooltipNote
    ? `<div style="margin-top:4px;color:#697886;font-size:11px;line-height:1.4;white-space:normal;overflow-wrap:anywhere">${escapeTooltipHtmlText(data.tooltipNote)}</div>`
    : '';
  return `<div>${dot}<strong style="font-weight:600">${title}</strong>${detail}${note}</div>`;
};

export const buildDonutDistributionOption = (data = [], { getContainer } = {}) => {
  const segmented = data.length > 1;
  const tooltip = {
    trigger: 'item',
    appendToBody: true,
    className: 'vgpu-donut-tooltip',
    confine: typeof getContainer !== 'function',
    hideDelay: 0,
    displayTransition: false,
    backgroundColor: '#fff',
    borderColor: '#e6ecf2',
    borderWidth: 1,
    padding: [8, 10],
    textStyle: { color: '#1d2b3a', fontSize: 12 },
    extraCssText: 'max-width: min(260px, calc(100vw - 24px)); white-space: normal; word-break: break-word; overflow-wrap: anywhere; box-sizing: border-box;',
    formatter: formatDonutTooltip,
  };
  if (typeof getContainer === 'function') {
    tooltip.position = (point, _params, dom, _rect, size) => {
      const [contentW, contentH] = size?.contentSize || [dom?.offsetWidth || 0, dom?.offsetHeight || 0];
      const [viewW, viewH] = size?.viewSize || [0, 0];
      let x = point[0] + 12;
      let y = point[1] + 12;
      const el = getContainer();
      if (el && typeof window !== 'undefined') {
        const rect = el.getBoundingClientRect();
        const pad = 12;
        const maxAbsX = Math.max(pad, window.innerWidth - contentW - pad);
        const clampedAbsX = Math.min(Math.max(rect.left + x, pad), maxAbsX);
        x = clampedAbsX - rect.left;
        const maxAbsY = Math.max(pad, window.innerHeight - contentH - pad);
        const clampedAbsY = Math.min(Math.max(rect.top + y, pad), maxAbsY);
        y = clampedAbsY - rect.top;
      } else {
        x = Math.max(0, Math.min(x, viewW - contentW));
        y = Math.max(0, Math.min(y, viewH - contentH));
      }
      return [x, y];
    };
  }
  return {
    animationDuration: 360,
    animationDurationUpdate: 220,
    tooltip,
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
