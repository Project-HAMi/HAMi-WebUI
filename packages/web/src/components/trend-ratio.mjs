import { formatValidatedBytePair } from '../metrics/amount-format.mjs';
import { normalizeRangeValues } from '../metrics/range-vector-state.mjs';

const SHARE_NUMBER = new Intl.NumberFormat('en-US', { maximumFractionDigits: 2 });

const formatShareAmount = (value) => {
  if (value > 0 && value < 0.01) return '<0.01';
  return SHARE_NUMBER.format(value);
};

const finiteNumber = (value) => {
  if (value === null || value === undefined || value === '') return null;
  const num = Number(value);
  return Number.isFinite(num) ? num : null;
};

/**
 * Formats a TrendPoint's companion numerator / denominator pair according to ratioUnit.
 * Returns '' when the pair is absent, invalid, or omitted for single-device averages.
 */
export function formatTrendRatioText({
  ratioUnit = '',
  numerator,
  denominator,
  singleDevice = false,
  formatDeviceCount = (count) => String(count),
} = {}) {
  const den = finiteNumber(denominator);
  if (den === null || den <= 0) return '';

  if (ratioUnit === 'devices') {
    if (singleDevice) return '';
    return formatDeviceCount(Math.round(den));
  }

  if (ratioUnit === 'bytes') {
    return formatValidatedBytePair(numerator, denominator, '');
  }

  const num = finiteNumber(numerator);
  if (num === null || num < 0) return '';

  if (ratioUnit === 'shares') {
    return `${formatShareAmount(num)} / ${formatShareAmount(den)}`;
  }

  return '';
}

/**
 * Builds an O(1) timestamp -> ratio detail lookup for ECharts hover tooltips.
 */
export function buildTrendRatioLookup(series, { singleDevice = false, formatDeviceCount } = {}) {
  const ratioUnit = series?.ratioUnit || '';
  if (!ratioUnit) return null;
  const byTimestamp = new Map();
  for (const point of normalizeRangeValues(series?.data)) {
    if (point.timestamp === null || point.value === null) continue;
    const text = formatTrendRatioText({
      ratioUnit,
      numerator: point.numerator,
      denominator: point.denominator,
      singleDevice,
      formatDeviceCount,
    });
    if (text) byTimestamp.set(point.timestamp, text);
  }
  if (byTimestamp.size === 0) return null;
  return (axisTimestamp) => byTimestamp.get(axisTimestamp) || '';
}

/**
 * Returns the latest finite point's formatted ratio text for header summary strips.
 */
export function latestTrendRatio(series, { singleDevice = false, formatDeviceCount } = {}) {
  const ratioUnit = series?.ratioUnit || '';
  if (!ratioUnit) return '';
  const points = normalizeRangeValues(series?.data);
  for (let idx = points.length - 1; idx >= 0; idx -= 1) {
    const point = points[idx];
    if (point.value === null) continue;
    return formatTrendRatioText({
      ratioUnit,
      numerator: point.numerator,
      denominator: point.denominator,
      singleDevice,
      formatDeviceCount,
    });
  }
  return '';
}
