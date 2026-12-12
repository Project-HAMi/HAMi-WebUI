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

export const computeAllocationPercent = card =>
  card.isExternal || card.unconfigured || card.nodeAllocationComplete === false || card.coreUsedKnown === false
    ? undefined : getAllocationPercent(card.coreUsed, card.coreTotal);

export const memoryAllocationPercent = card =>
  card.isExternal || card.unconfigured || card.nodeAllocationComplete === false
    ? undefined : getAllocationPercent(card.memoryUsed, card.memoryTotal);

export const getRemainingTotalText = ({ total, used, unit = '', divisor = 1, digits = 1 }) => {
  const totalNum = Number(total || 0);
  if (!totalNum) return null;
  const usedNum = Number(used || 0);
  const normalizedDivisor = Number(divisor) > 0 ? Number(divisor) : 1;
  const remaining = Math.max(0, totalNum - usedNum);
  const unitText = unit ? ` ${unit}` : '';
  return {
    remaining: roundToDecimal(remaining / normalizedDivisor, digits),
    total: roundToDecimal(totalNum / normalizedDivisor, digits),
    unitText,
  };
};
