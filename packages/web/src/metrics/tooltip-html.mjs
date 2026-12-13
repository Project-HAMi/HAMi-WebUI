import { formatRangeTooltipValue } from './range-vector-state.mjs';
import { formatTimeAxisTooltip } from './time-axis.mjs';

export const escapeTooltipHtmlText = (value) =>
  String(value)
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');

const tooltipRow = (color, name, value, detail = '') => `
  <div style="display:flex;align-items:baseline;font-size:14px;line-height:22px;">
    <span style="display:inline-block;width:10px;height:10px;border-radius:50%;background-color:${escapeTooltipHtmlText(
      color,
    )};margin-right:5px;align-self:center;flex-shrink:0;"></span>
    <span>${escapeTooltipHtmlText(name)}:&nbsp;</span>
    <span style="font-weight:bold;">${escapeTooltipHtmlText(value)}</span>${
      detail
        ? `<span style="margin-left:6px;color:#697886;font-size:12px;font-weight:400;">(${escapeTooltipHtmlText(detail)})</span>`
        : ''
    }
  </div>
`;

export const buildTimeSeriesTooltipFormatter = ({
  digits = 1,
  unit = '%',
  fallbackColor = '#5B8FF9',
  detailForSeries = null,
  extraRows = null,
} = {}) => (params) => {
  if (!Array.isArray(params) || params.length === 0) return '';

  const axisTimestamp = params[0]?.axisValue;
  const title = axisTimestamp !== undefined
    ? formatTimeAxisTooltip(axisTimestamp) ?? '-'
    : params[0]?.axisValueLabel ?? params[0]?.name ?? '';
  let result = `<div style="margin-bottom:5px;">${escapeTooltipHtmlText(
    title,
  )}</div>`;
  for (const item of params) {
    const raw = Array.isArray(item?.value)
      ? item.value[item.value.length - 1]
      : item?.value;
    const detail = typeof detailForSeries === 'function'
      ? detailForSeries(item?.seriesName, axisTimestamp, raw) || ''
      : '';
    result += tooltipRow(
      item?.color || fallbackColor,
      item?.seriesName || '-',
      formatRangeTooltipValue(raw, { digits, unit, separator: ' ' }),
      detail,
    );
  }
  if (typeof extraRows === 'function') {
    const rows = extraRows(axisTimestamp) || [];
    for (const row of rows) {
      if (!row || !row.name) continue;
      result += tooltipRow(row.color || '#697886', row.name, row.value ?? '-');
    }
  }
  return result;
};
