// Helpers for partial allocation totals where some allocations have unknown compute shares.
export const hasUncounted = (uncounted) => uncounted === null || uncounted > 0;

// Nothing measured while allocations are left out: show `--` instead of a misleading 0%.
export const isNothingCounted = (measured, uncounted) => hasUncounted(uncounted) && Number(measured) === 0;

export const partialCountedMessage = (t, uncounted) => (uncounted === null
  ? t('dashboard.metricPartialUnknown')
  : t('dashboard.metricPartialCounted', { count: uncounted }, uncounted));

export const nothingCountedMessage = (t, uncounted) => (uncounted === null
  ? t('dashboard.metricNothingCountedUnknown')
  : t('dashboard.metricNothingCounted', { count: uncounted }, uncounted));
