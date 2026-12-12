export const LONG_TEXT_TOOLTIP_STYLE = Object.freeze({
  maxWidth: 'min(320px, calc(100vw - 32px))',
  whiteSpace: 'normal',
  overflowWrap: 'anywhere',
  lineHeight: '20px',
});

export const GPU_UUID_TOOLTIP_STYLE = Object.freeze({
  maxWidth: 'none',
  whiteSpace: 'nowrap',
  overflowWrap: 'normal',
});

// Coordinate hover and keyboard tooltips so at most one stays open and Escape
// always dismisses the visible tooltip even when DOM focus sits elsewhere.
let activeTooltip = null;
let keydownBound = false;

const onDocumentKeydown = (event) => {
  if (event.key !== 'Escape' || !activeTooltip) return;
  const current = activeTooltip;
  activeTooltip = null;
  unbindKeydown();
  event.stopPropagation();
  event.stopImmediatePropagation?.();
  current.dismiss();
};

const bindKeydown = () => {
  if (keydownBound || typeof document === 'undefined') return;
  document.addEventListener('keydown', onDocumentKeydown, true);
  keydownBound = true;
};

const unbindKeydown = () => {
  if (!keydownBound || typeof document === 'undefined') return;
  document.removeEventListener('keydown', onDocumentKeydown, true);
  keydownBound = false;
};

export const activateTooltip = (id, dismiss) => {
  if (activeTooltip && activeTooltip.id !== id) {
    const prev = activeTooltip;
    activeTooltip = null;
    prev.dismiss();
  }
  activeTooltip = { id, dismiss };
  bindKeydown();
};

export const deactivateTooltip = (id) => {
  if (!activeTooltip || activeTooltip.id !== id) return;
  activeTooltip = null;
  unbindKeydown();
};
