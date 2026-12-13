<template>
  <t-tooltip
    v-if="tooltipEnabled"
    v-model:visible="tooltipVisible"
    theme="default"
    :placement="placement"
    :delay="300"
    :attach="tooltipAppendTo || 'body'"
    :overlay-class-name="popupOverlayClass"
    trigger="hover"
  >
    <template #content>
      <span role="tooltip" :class="tooltipClass" class="ellipsis-tooltip-body">{{ text }}</span>
    </template>
    <span
      ref="textRef"
      class="ellipsis-text"
      :class="linesClass"
      :style="clampStyle"
      :tabindex="focusable ? 0 : undefined"
      @focus="focusable && (tooltipVisible = true)"
      @blur="tooltipVisible = false"
      @keydown.esc="tooltipVisible = false"
    >
      {{ displayText }}
    </span>
  </t-tooltip>

  <span
    v-else
    ref="textRef"
    class="ellipsis-text"
    :class="linesClass"
    :style="clampStyle"
  >
    {{ displayText }}
  </span>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue';
import { activateTooltip, deactivateTooltip } from './tooltip-policy.mjs';

const props = defineProps({
  text: {
    type: String,
    default: '',
  },
  mode: {
    type: String,
    default: 'end', // 'end' | 'middle'
  },
  head: {
    type: Number,
    default: 8,
  },
  tail: {
    type: Number,
    default: 6,
  },
  tooltip: {
    type: String,
    default: 'overflow', // 'none' | 'always' | 'overflow'
  },
  tooltipAppendTo: [String, Object],
  tooltipClass: {
    type: String,
    default: 'vgpu-long-text-tooltip',
  },
  placement: {
    type: String,
    default: 'top',
  },
  lines: {
    type: Number,
    default: 1,
  },
  // Opt-in: a text that is cut becomes focusable so keyboard users can read it in the tooltip.
  focusable: {
    type: Boolean,
    default: false,
  },
});

const textRef = ref(null);
const tooltipId = useId();
const tooltipVisible = ref(false);
const isOverflow = ref(false);

const linesClass = computed(() => (props.lines > 1 ? 'is-multiline' : 'is-singleline'));
const popupOverlayClass = computed(() => `${props.tooltipClass} ellipsis-tooltip-popup`.trim());
const clampStyle = computed(() => ({
  '--ellipsis-lines': String(Math.max(1, props.lines)),
}));

const displayText = computed(() => {
  const text = props.text || '';
  if (!text) return '';
  if (props.mode !== 'middle') return text;
  const head = Math.max(0, props.head);
  const tail = Math.max(0, props.tail);
  if (head + tail + 1 >= text.length) return text;
  return `${text.slice(0, head)}…${text.slice(text.length - tail)}`;
});

const tooltipEnabled = computed(() => {
  if (!props.text) return false;
  if (props.tooltip === 'none') return false;
  if (props.tooltip === 'always') return true;
  return displayText.value !== props.text || isOverflow.value;
});

watch(tooltipEnabled, (enabled) => {
  if (!enabled) tooltipVisible.value = false;
});

watch(tooltipVisible, (open) => {
  if (open) activateTooltip(tooltipId, () => { tooltipVisible.value = false; });
  else deactivateTooltip(tooltipId);
});

// scrollWidth and clientWidth are whole pixels, so they miss a text the browser cuts by a fraction of one.
const isCutByFraction = (el) => {
  const range = document.createRange();
  range.selectNodeContents(el);
  return range.getBoundingClientRect().width - el.getBoundingClientRect().width > 0.001;
};

const checkOverflow = () => {
  const el = textRef.value;
  if (!el) return;
  const clippedLines = props.lines > 1 && el.scrollHeight > el.clientHeight;
  isOverflow.value = clippedLines || el.scrollWidth > el.clientWidth || isCutByFraction(el);
};

let ro;
let focusHost = null;

const handleHostFocus = () => {
  if (!tooltipEnabled.value) return;
  if (focusHost && typeof focusHost.matches === 'function') {
    try {
      if (!focusHost.matches(':focus-visible')) return;
    } catch {
      // Fall back to showing the tooltip when :focus-visible is unavailable.
    }
  }
  tooltipVisible.value = true;
};

const handleHostBlur = () => {
  tooltipVisible.value = false;
};

const handleHostKeydown = (event) => {
  if (event.key === 'Escape') {
    tooltipVisible.value = false;
  }
};

const detachFocusHost = () => {
  if (!focusHost) return;
  focusHost.removeEventListener('focus', handleHostFocus);
  focusHost.removeEventListener('blur', handleHostBlur);
  focusHost.removeEventListener('keydown', handleHostKeydown);
  focusHost = null;
};

// Share focus with an enclosing link or button so keyboard users see truncated
// text tooltips without introducing duplicate Tab stops.
const syncFocusHost = () => {
  detachFocusHost();
  if (props.focusable) return;
  const el = textRef.value;
  if (!el || typeof el.closest !== 'function') return;
  const host = el.closest('a[href], button:not([disabled])');
  if (!host || host === el) return;
  focusHost = host;
  focusHost.addEventListener('focus', handleHostFocus);
  focusHost.addEventListener('blur', handleHostBlur);
  focusHost.addEventListener('keydown', handleHostKeydown);
};

onMounted(() => {
  checkOverflow();
  syncFocusHost();
  if (typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(() => checkOverflow());
    if (textRef.value) ro.observe(textRef.value);
  }
});

// Turning the tooltip on or off swaps the span, so the observer and focus host follow it.
watch(textRef, (el, previous) => {
  if (ro) {
    if (previous) ro.unobserve(previous);
    if (el) ro.observe(el);
  }
  syncFocusHost();
});

watch(() => props.focusable, () => {
  syncFocusHost();
});

onBeforeUnmount(() => {
  deactivateTooltip(tooltipId);
  detachFocusHost();
  if (ro && textRef.value) ro.unobserve(textRef.value);
  ro = undefined;
});

watch(
  () => [props.text, props.mode, props.head, props.tail, props.lines],
  () => {
    queueMicrotask(checkOverflow);
  },
);
</script>

<style scoped lang="scss">
.ellipsis-text {
  display: inline-block;
  max-width: 100%;
  min-width: 0;
}

.ellipsis-text.is-singleline {
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
}

.ellipsis-text.is-multiline {
  display: -webkit-box;
  -webkit-box-orient: vertical;
  overflow: hidden;
  white-space: normal;
  -webkit-line-clamp: var(--ellipsis-lines);
  line-clamp: var(--ellipsis-lines);
}
</style>

<style lang="scss">
.vgpu-long-text-tooltip {
  max-width: min(320px, calc(100vw - 32px));
  white-space: normal;
  overflow-wrap: anywhere;
  line-height: 20px;
}

.vgpu-long-text-tooltip.vgpu-single-line-tooltip {
  max-width: none;
  white-space: nowrap;
  overflow-wrap: normal;
}

.ellipsis-tooltip-popup.preview-legend-tooltip,
.ellipsis-tooltip-popup.preview-legend-tooltip > .t-popup__content {
  pointer-events: none;
}

.ellipsis-tooltip-popup > .t-popup__content {
  max-width: inherit;
}

.ellipsis-tooltip-body {
  display: block;
}
</style>
