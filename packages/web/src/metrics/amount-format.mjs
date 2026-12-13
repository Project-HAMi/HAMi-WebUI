const NUMBER = new Intl.NumberFormat('en-US', { maximumFractionDigits: 1 });
const MIB = 1024 ** 2;
const GIB = 1024 ** 3;

const formatAmount = (value) => {
  if (value > 0 && value < 0.1) return '<0.1';
  return NUMBER.format(value);
};

// Both sides share the unit the total picks, so the pair reads as one quantity.
export const formatAmountPair = (used, total, unit = '') => {
  const scale = unit === 'GiB' && Math.abs(total) >= 1024 ? 1024 : 1;
  return {
    used: formatAmount(used / scale),
    total: formatAmount(total / scale),
    unit: scale === 1024 ? 'TiB' : unit,
  };
};

const toValidatedNumber = (value) => {
  if (value === null || value === undefined || value === '') return null;
  const num = Number(value);
  return Number.isFinite(num) ? num : null;
};

// Validates and formats a (usedBytes, totalBytes) pair using MiB below 1 GiB
// and GiB/TiB at or above 1 GiB. Rejects null, empty strings, negatives, and
// non-positive totals while preserving true zero numerators.
export const formatValidatedBytePair = (usedBytes, totalBytes, fallback = '') => {
  const used = toValidatedNumber(usedBytes);
  const total = toValidatedNumber(totalBytes);
  if (used === null || total === null || used < 0 || total <= 0) return fallback;
  const useMiB = total < GIB;
  const divisor = useMiB ? MIB : GIB;
  const unit = useMiB ? 'MiB' : 'GiB';
  const pair = formatAmountPair(used / divisor, total / divisor, unit);
  return `${pair.used} / ${pair.total} ${pair.unit}`;
};
