<template>
  <t-tooltip
    v-if="content"
    :content="content"
    :visible="visible"
    :placement="placement"
    :show-arrow="showArrow"
    :overlay-inner-style="tooltipStyle"
  >
    <span
      class="inline-tooltip__target"
      :class="{
        'is-danger': tone === 'danger',
        'is-block': block,
        'is-plain': !underline,
      }"
      :tabindex="focusable ? 0 : undefined"
      :aria-describedby="descriptionId"
      @mouseenter="onEnter"
      @mouseleave="onLeave"
      @focus="onFocus"
      @blur="onBlur"
      @keydown.esc="dismiss"
    >
      <slot />
    </span>
  </t-tooltip>
  <slot v-else />
  <Teleport to="body">
    <span v-if="content" :id="descriptionId" class="inline-tooltip__sr-only">
      {{ content }}
    </span>
  </Teleport>
</template>

<script setup>
import { computed } from 'vue';
import { LONG_TEXT_TOOLTIP_STYLE } from './tooltip-policy.mjs';
import { useSingleTooltip } from './useCoordinatedTooltip.mjs';

const props = defineProps({
  content: { type: String, default: '' },
  placement: { type: String, default: 'top' },
  showArrow: { type: Boolean, default: true },
  focusable: { type: Boolean, default: true },
  underline: { type: Boolean, default: true },
  block: { type: Boolean, default: false },
  tone: { type: String, default: 'default' },
});

const tooltipStyle = computed(() => (props.content.includes('\n')
  ? { ...LONG_TEXT_TOOLTIP_STYLE, whiteSpace: 'pre-line' }
  : LONG_TEXT_TOOLTIP_STYLE));
const {
  id: descriptionId,
  visible,
  onEnter,
  onLeave,
  onFocus,
  onBlur,
  dismiss,
} = useSingleTooltip({
  enabled: () => Boolean(props.content),
  focusable: () => props.focusable,
});
</script>

<style lang="scss" scoped>
.inline-tooltip {
  &__target {
    display: inline;
    border-bottom: 1px dashed #b9c4cf;
    cursor: help;

    &.is-danger {
      border-bottom-color: #f0a8a3;
    }

    &.is-plain {
      border-bottom: 0;
    }

    &.is-block {
      display: inline-flex;
      flex-direction: column;
      align-items: center;
      gap: 2px;
      max-width: 100%;
    }

    &:focus-visible {
      border-radius: 3px;
      outline: 2px solid var(--td-brand-color);
      outline-offset: 2px;
    }
  }

  &__sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    margin: -1px;
    padding: 0;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }
}
</style>
