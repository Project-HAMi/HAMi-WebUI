import { computed, onBeforeUnmount, ref, useId, watch } from 'vue';
import { activateTooltip, deactivateTooltip } from './tooltip-policy.mjs';

const resolveFlag = (value) => (typeof value === 'function' ? Boolean(value()) : Boolean(value));

export const useSingleTooltip = ({ enabled = true, focusable = true } = {}) => {
  const id = useId();
  const hovered = ref(false);
  const focused = ref(false);
  const visible = computed(() => resolveFlag(enabled) && (hovered.value || focused.value));

  const dismiss = (event) => {
    if (visible.value) event?.stopPropagation();
    hovered.value = false;
    focused.value = false;
    deactivateTooltip(id);
  };

  const syncActive = () => {
    if (visible.value) activateTooltip(id, () => dismiss());
    else deactivateTooltip(id);
  };

  const onEnter = () => {
    hovered.value = true;
    syncActive();
  };

  const onLeave = () => {
    hovered.value = false;
    syncActive();
  };

  const onFocus = () => {
    if (!resolveFlag(focusable)) return;
    focused.value = true;
    syncActive();
  };

  const onBlur = () => {
    if (!resolveFlag(focusable)) return;
    focused.value = false;
    syncActive();
  };

  if (typeof enabled === 'function') {
    watch(enabled, (active) => {
      if (!active) dismiss();
    });
  }

  onBeforeUnmount(() => {
    deactivateTooltip(id);
  });

  return { id, visible, onEnter, onLeave, onFocus, onBlur, dismiss };
};

export const useKeyedTooltip = () => {
  const id = useId();
  const activeKey = ref('');
  const activeSource = ref('');
  const isVisible = (key) => activeKey.value === key;

  const dismiss = (event) => {
    if (activeKey.value) event?.stopPropagation();
    activeKey.value = '';
    activeSource.value = '';
    deactivateTooltip(id);
  };

  const open = (key, source) => {
    activeKey.value = key;
    activeSource.value = source;
    activateTooltip(id, () => dismiss());
  };

  const close = (key, source) => {
    if (activeKey.value !== key || activeSource.value !== source) return;
    dismiss();
  };

  onBeforeUnmount(() => {
    deactivateTooltip(id);
  });

  return { id, activeKey, isVisible, open, close, dismiss };
};

export const useChartTooltip = (chartRef, { enabled = true } = {}) => {
  const id = useId();

  const dismiss = () => {
    deactivateTooltip(id);
    const target = chartRef.value?.dispatchAction ? chartRef.value : chartRef.value?.chart;
    if (target?.dispatchAction && !target.isDisposed?.()) {
      target.dispatchAction({ type: 'hideTip' });
    }
  };

  const onShowTip = () => {
    if (!resolveFlag(enabled)) return;
    activateTooltip(id, dismiss);
  };

  const onHideTip = () => {
    deactivateTooltip(id);
  };

  if (typeof enabled === 'function') {
    watch(enabled, (active) => {
      if (!active) dismiss();
    });
  }

  onBeforeUnmount(() => {
    deactivateTooltip(id);
  });

  return { id, onShowTip, onHideTip, dismiss };
};
