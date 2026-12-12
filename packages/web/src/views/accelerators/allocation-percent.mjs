import { roundToDecimal } from '../../utils/index.js';

export const getAllocationPercent = (used, total) => {
  const usedValue = Number(used ?? 0);
  const totalValue = Number(total);

  if (
    !Number.isFinite(usedValue) ||
    !Number.isFinite(totalValue) ||
    totalValue <= 0
  ) {
    return undefined;
  }

  const raw = Math.max(0, (usedValue / totalValue) * 100);
  return {
    raw,
    progress: Math.min(100, raw),
  };
};

export const computeAllocationPercent = (card) => {
  if (card.isExternal || card.unconfigured || card.nodeAllocationComplete === false || card.coreUsedKnown === false) {
    return undefined;
  }
  if (card.mode === 'mig') {
    const totalSlices = Number(card.migComputeSlicesTotal);
    const usedSlices = Number(card.migComputeSlicesUsed);
    if (Number.isFinite(totalSlices) && totalSlices > 0 && Number.isFinite(usedSlices) && usedSlices >= 0) {
      return getAllocationPercent(usedSlices, totalSlices);
    }
    return undefined;
  }
  const used = card.coreUsedExact !== undefined && card.coreUsedExact !== null ? card.coreUsedExact : card.coreUsed;
  return getAllocationPercent(used, card.coreTotal);
};

export const memoryAllocationPercent = card =>
  card.isExternal || card.unconfigured || card.nodeAllocationComplete === false
    ? undefined : getAllocationPercent(card.memoryUsed, card.memoryTotal);

export const getAllocatedTotalText = ({ total, used, unit = '', divisor = 1, digits = 1 }) => {
  const totalNum = Number(total);
  const usedNum = Number(used ?? 0);
  if (!Number.isFinite(totalNum) || totalNum <= 0 || !Number.isFinite(usedNum) || usedNum < 0) return null;
  const normalizedDivisor = Number(divisor) > 0 ? Number(divisor) : 1;
  const unitText = unit ? ` ${unit}` : '';
  return {
    used: roundToDecimal(usedNum / normalizedDivisor, digits),
    total: roundToDecimal(totalNum / normalizedDivisor, digits),
    unitText,
  };
};
