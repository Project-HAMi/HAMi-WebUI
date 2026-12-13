import { REQUEST_STATUS } from '../../hooks/request-state.mjs';
import { formatAmountPair } from '../../metrics/amount-format.mjs';
import { normalizeRangeValues } from '../../metrics/range-vector-state.mjs';
import { isUnreservedSoftSplit } from './allocation-display.mjs';

const GIB = 1024 ** 3;
const MIB = 1024 ** 2;

const formatPercent = (value) => {
  if (value === null || value === undefined || value === '') return '--';
  const num = Number(value);
  if (!Number.isFinite(num)) return '--';
  const fixed = num.toFixed(1);
  if (num > 0 && fixed === '0.0') return '<0.1%';
  return `${fixed}%`;
};

const formatQuotaValue = (value) => {
  const num = Number(value);
  if (!Number.isFinite(num) || num <= 0) return '';
  return `${Math.round(num * 10) / 10}%`;
};

const formatMemoryBytesPair = (usedBytes, totalBytes) => {
  const used = Number(usedBytes);
  const total = Number(totalBytes);
  if (!Number.isFinite(used) || !Number.isFinite(total) || used < 0 || total <= 0) return '--';
  const useMiB = total < GIB;
  const divisor = useMiB ? MIB : GIB;
  const unit = useMiB ? 'MiB' : 'GiB';
  const pair = formatAmountPair(used / divisor, total / divisor, unit);
  return `${pair.used} / ${pair.total} ${pair.unit}`;
};

const analyzeSeries = (series) => {
  const points = normalizeRangeValues(series?.data);
  let hasFinite = false;
  const byTimestamp = new Map();
  for (let index = 0; index < points.length; index += 1) {
    const point = points[index];
    if (point?.value !== null && point?.value !== undefined && Number.isFinite(point.value)) {
      hasFinite = true;
      if (point.timestamp !== null) {
        byTimestamp.set(point.timestamp, point.value);
      }
    }
  }
  const tail = points.length > 0 ? points[points.length - 1]?.value : undefined;
  const latest = tail !== null && tail !== undefined && Number.isFinite(tail) ? tail : undefined;
  return { series, hasFinite, latest, byTimestamp };
};

const cardCountOf = (detail) => {
  const ids = Array.isArray(detail?.deviceIds) ? detail.deviceIds.filter(Boolean) : [];
  if (ids.length > 0) return new Set(ids).size;
  const allocated = Number(detail?.allocatedDevices);
  return Number.isFinite(allocated) && allocated > 0 ? Math.round(allocated) : 0;
};

const isMigContainer = (detail) => (
  detail?.allocationShape === 'mig'
    || (Array.isArray(detail?.devices) && detail.devices.length > 0 && detail.devices.every((d) => d?.allocationShape === 'mig'))
);

const isMetaxSgpuContainer = (detail) => {
  if (!detail) return false;
  const vendor = String(detail.vendor || '');
  const devices = Array.isArray(detail.devices) ? detail.devices : [];
  if (devices.length > 0) {
    return devices.every((d) => String(d?.type || '') === 'Metax-SGPU');
  }
  return vendor === 'Metax-SGPU' || String(detail.type || '') === 'Metax-SGPU';
};

const isHcuContainer = (detail) => {
  if (!detail) return false;
  const vendor = String(detail.vendor || '');
  const devices = Array.isArray(detail.devices) ? detail.devices : [];
  if (devices.length > 0) {
    return vendor === 'HCU' && devices.every((d) => {
      const type = String(d?.type || '');
      return type === '' || type === 'HCU' || type.startsWith('HCU-');
    });
  }
  return vendor === 'HCU';
};

const isNvidiaSoftContainer = (detail) => {
  if (!detail || isMigContainer(detail)) return false;
  if (String(detail.vendor || '') !== 'NVIDIA') return false;
  if (detail.allocationShape === 'unknown') return false;
  const devices = Array.isArray(detail.devices) ? detail.devices : [];
  return devices.every((d) => {
    const shape = String(d?.allocationShape || '');
    const type = String(d?.type || '');
    return shape !== 'unknown' && shape !== 'mig' && (type === '' || type === 'NVIDIA' || type.startsWith('NVIDIA'));
  });
};

// Returns the current per-card average compute quota percentage for container overview
// display only when total quota and card count are both reliable and positive.
export const resolveCurrentPerCardQuotaPercent = (detail) => {
  if (!detail || isMigContainer(detail) || detail.allocatedCoresKnown === false || isUnreservedSoftSplit(detail)) {
    return '';
  }
  const total = Number(detail.allocatedCores);
  const cardCount = cardCountOf(detail);
  if (!Number.isFinite(total) || total <= 0 || cardCount <= 0) return '';
  return formatQuotaValue(total / cardCount);
};

/**
 * Resolves the single main compute curve, symmetric top summary readouts, and
 * same-timestamp tooltip companion rows for a container detail page without
 * mixing current allocation quota into historical points.
 */
export const buildContainerComputeView = ({
  detail = null,
  seriesByMetric = {},
  missingAllocation = false,
  t,
  dt = t,
}) => {
  const emptySeries = { status: REQUEST_STATUS.MISSING, data: [], refreshing: false, refreshError: null };
  const get = (metric) => analyzeSeries(missingAllocation ? emptySeries : (seriesByMetric[metric] || emptySeries));

  const quota = get('compute_quota_utilization_percent');
  const board = get('compute_board_activity_percent');
  const migInstance = get('compute_instance_activity_percent');
  const vdev = get('compute_utilization_percent');

  const cardCount = cardCountOf(detail);
  const multiCard = cardCount > 1;
  const mig = Boolean(detail && isMigContainer(detail));
  const unlimited = Boolean(detail && isUnreservedSoftSplit(detail));
  const metaxSgpu = Boolean(detail && isMetaxSgpuContainer(detail));
  const hcu = Boolean(detail && isHcuContainer(detail));
  const nvidiaSoft = Boolean(detail && isNvidiaSoftContainer(detail));
  const usageLabelKey = multiCard ? 'task.compute.avgComputeUsage' : 'task.compute.computeUsage';
  const activityLabelKey = multiCard ? 'task.compute.avgBoardActivity' : 'task.compute.boardActivity';
  const title = dt('task.compute.cardTitle');

  // Pick one consistent perspective from actual series availability and allocation contract.
  let mode = 'neutral';
  if (migInstance.hasFinite || (mig && !quota.hasFinite && !board.hasFinite && !vdev.hasFinite)) {
    mode = 'migInstance';
  } else if (vdev.hasFinite || (!quota.hasFinite && !board.hasFinite && (metaxSgpu || hcu))) {
    mode = 'vdev';
  } else if ((unlimited && nvidiaSoft) || (!quota.hasFinite && board.hasFinite)) {
    mode = 'board';
  } else if (quota.hasFinite || nvidiaSoft) {
    mode = 'quota';
  }

  const singleViewSpecs = {
    migInstance: {
      legendName: t('task.compute.migInstanceActivity'),
      series: migInstance.series,
      readouts: [{
        key: 'mig-instance',
        emphasis: 'primary',
        label: t('task.compute.migInstanceActivity'),
        value: formatPercent(migInstance.latest),
      }],
    },
    vdev: {
      legendName: t('task.compute.neutralLabel'),
      series: vdev.series,
      readouts: [{ key: 'vdev', emphasis: 'primary', label: t('task.compute.neutralLabel'), value: formatPercent(vdev.latest) }],
    },
    board: {
      legendName: t(usageLabelKey),
      series: board.series,
      readouts: [
        { key: 'board', emphasis: 'primary', label: t(usageLabelKey), value: formatPercent(board.latest) },
        ...(unlimited
          ? [{ key: 'quota-state', emphasis: 'secondary', label: t('task.compute.computeQuota'), value: t('common.notLimited') }]
          : []),
      ],
    },
    neutral: {
      legendName: t('task.compute.neutralLabel'),
      series: quota.series,
      readouts: [{ key: 'neutral', emphasis: 'primary', label: t('task.compute.neutralLabel'), value: '--' }],
    },
  };

  if (singleViewSpecs[mode]) {
    return {
      mode,
      title,
      referenceLine: null,
      tooltipExtraRows: null,
      ...singleViewSpecs[mode],
    };
  }

  // Default finite-quota NVIDIA dual view: uncapped quota utilization main curve
  // with 100% dashed reference line and same-timestamp board activity readout/tooltip.
  const activityLabel = t(activityLabelKey);
  const readouts = [
    { key: 'quota', emphasis: 'primary', label: t('task.compute.quotaUtilization'), value: formatPercent(quota.latest) },
    { key: 'board-activity', emphasis: 'secondary', label: activityLabel, value: formatPercent(board.latest) },
  ];

  const tooltipExtraRows = (axisTimestamp) => {
    const activityAt = board.byTimestamp.get(axisTimestamp);
    if (activityAt === undefined) return [];
    return [
      {
        color: '#94a3b8',
        name: activityLabel,
        value: formatPercent(activityAt),
      },
    ];
  };

  return {
    mode: 'quota',
    title,
    legendName: t('task.compute.quotaUtilization'),
    series: quota.series,
    referenceLine: { value: 100, label: '100%' },
    readouts,
    tooltipExtraRows,
  };
};

/**
 * Resolves the symmetric memory utilization curve, primary/secondary summary
 * readouts (utilization % + backend-authoritative used / quota bytes), and
 * hover tooltip rows for a container detail page.
 */
export const buildContainerMemoryView = ({
  seriesByMetric = {},
  missingAllocation = false,
  t,
  dt = t,
}) => {
  const emptySeries = { status: REQUEST_STATUS.MISSING, data: [], refreshing: false, refreshError: null };
  const get = (metric) => analyzeSeries(missingAllocation ? emptySeries : (seriesByMetric[metric] || emptySeries));

  const util = get('memory_utilization_percent');
  const usedBytes = get('memory_used_bytes');
  const allocBytes = get('memory_allocated_bytes');

  const tooltipExtraRows = (axisTimestamp) => {
    const pairText = formatMemoryBytesPair(usedBytes.byTimestamp.get(axisTimestamp), allocBytes.byTimestamp.get(axisTimestamp));
    if (pairText === '--') return [];
    return [
      {
        color: '#94a3b8',
        name: t('task.memoryTrend.usedOverQuota'),
        value: pairText,
      },
    ];
  };

  return {
    title: dt('task.memoryTrend.cardTitle'),
    legendName: t('task.memoryTrend.utilization'),
    series: util.series,
    readouts: [
      { key: 'memory-util', emphasis: 'primary', label: t('task.memoryTrend.utilization'), value: formatPercent(util.latest) },
      { key: 'memory-bytes', emphasis: 'secondary', label: t('task.memoryTrend.usedOverQuota'), value: formatMemoryBytesPair(usedBytes.latest, allocBytes.latest) },
    ],
    tooltipExtraRows,
  };
};
