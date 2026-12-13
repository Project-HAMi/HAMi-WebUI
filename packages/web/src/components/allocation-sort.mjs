/**
 * Cycles an allocation sort state through: default -> desc -> asc -> default.
 * Switching to another field always begins in descending order (highest first).
 */
export const nextAllocationSort = (current, field) => {
  if (!field) return { field: '', direction: '' };
  if (current?.field !== field) return { field, direction: 'desc' };
  if (current.direction === 'desc') return { field, direction: 'asc' };
  return { field: '', direction: '' };
};

const comparableValue = (value) => {
  if (value === null || value === undefined || value === '') return undefined;
  const num = Number(value);
  return Number.isFinite(num) && num >= 0 ? num : undefined;
};

/**
 * Stably sorts items by a numeric allocation percentage while always keeping
 * missing/unavailable ("--") rows at the bottom in both asc and desc modes.
 */
export const sortByAllocationValue = (items, sort, getValue) => {
  if (!Array.isArray(items) || items.length < 2 || !sort?.field || !sort?.direction) {
    return items;
  }
  const factor = sort.direction === 'asc' ? 1 : -1;
  return items
    .map((item, index) => ({ item, index, value: comparableValue(getValue(item, sort.field)) }))
    .sort((a, b) => {
      const aKnown = a.value !== undefined;
      const bKnown = b.value !== undefined;
      if (aKnown !== bKnown) return aKnown ? -1 : 1;
      if (aKnown && bKnown && a.value !== b.value) return (a.value - b.value) * factor;
      return a.index - b.index;
    })
    .map((entry) => entry.item);
};
