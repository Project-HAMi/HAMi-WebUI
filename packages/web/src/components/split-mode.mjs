// How HAMi divides a device, as its device plugins register it.
export const SPLIT_MODES = ['hami-core', 'enpu', 'mig', 'template', 'sgpu', 'smlu', 'native-sharing', 'whole'];

const VENDOR_SHARING_MODES = new Set(['sgpu', 'smlu', 'native-sharing']);

// Vendors whose device plugins do not publish a HAMi split mode selector.
const MODELESS_VENDORS = new Set(['HCU', 'DCU', 'Hygon', 'Metax', 'Metax-SGPU', 'MLU', 'Cambricon']);

// MIG and Ascend vNPU templates partition the hardware; soft-sharing modes share it.
const ICONS = Object.freeze({
  mig: 'split-partition',
  template: 'split-partition',
  'hami-core': 'split-hami-core',
  enpu: 'split-hami-core',
  sgpu: 'split-hami-core',
  smlu: 'split-hami-core',
  'native-sharing': 'split-hami-core',
  soft: 'split-hami-core',
  whole: 'vgpu-card',
});

export const getSplitModeKey = (mode) => (SPLIT_MODES.includes(mode) ? `card.splitMode.${mode}` : '');

export const isVendorSharingMode = (mode) => VENDOR_SHARING_MODES.has(mode);

export const isModelessVendor = (vendor) => MODELESS_VENDORS.has(vendor);

export const hasSplitChart = (device = {}) => Boolean(
  getSplitModeKey(device?.mode) || (!device?.mode && isModelessVendor(device?.vendor)),
);

export const getSplitIcon = (modeOrShape) => ICONS[modeOrShape] || '';
