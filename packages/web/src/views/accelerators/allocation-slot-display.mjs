const readSlotCount = (value) => {
  if (typeof value !== 'number' && typeof value !== 'string') return undefined;
  if (typeof value === 'string' && value.trim() === '') return undefined;
  const count = Number(value);
  return Number.isSafeInteger(count) && count >= 0 ? count : undefined;
};

const hasVerifiedSlotQuota = (device) => {
  if (!device) return false;
  if (['NVIDIA', 'Ascend'].includes(device.vendor)) {
    return device.mode === 'hami-core' || (device.vendor === 'Ascend' && device.mode === 'enpu');
  }
  if (['HCU', 'DCU', 'Hygon'].includes(device.vendor)) {
    return device.mode === 'native-sharing' || !device.mode;
  }
  if (['Metax', 'Metax-SGPU'].includes(device.vendor)) {
    return device.mode === 'sgpu';
  }
  return false;
};

export const getAllocationSlotDisplay = (device = {}) => {
  // Partition profiles and whole-card/sentinel caps are not equal-sized sharing quotas.
  if (!hasVerifiedSlotQuota(device)
    || device.unconfigured
    || device.nodeAllocationComplete === false) return undefined;

  const used = readSlotCount(device.vgpuUsed);
  const limit = readSlotCount(device.vgpuTotal);
  return {
    used,
    limit,
    percent: used !== undefined && limit > 0 ? (used / limit) * 100 : undefined,
  };
};
