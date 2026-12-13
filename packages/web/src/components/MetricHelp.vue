<template>
  <t-tooltip
    :content="$slots.content ? undefined : description"
    :visible="visible"
    :placement="placement"
    :overlay-inner-style="tooltipStyle"
  >
    <template v-if="$slots.content" #content>
      <slot name="content" />
    </template>
    <button
      type="button"
      class="metric-help"
      :class="buttonClass"
      :aria-label="helpLabel"
      :aria-describedby="srText ? descriptionId : undefined"
      @mouseenter="onEnter"
      @mouseleave="onLeave"
      @focus="onFocus"
      @blur="onBlur"
      @keydown.esc="dismiss"
    >
      <help-circle-icon aria-hidden="true" />
    </button>
  </t-tooltip>
  <Teleport to="body">
    <span v-if="srText" :id="descriptionId" class="metric-help__description">
      {{ srText }}
    </span>
  </Teleport>
</template>

<script setup>
import { computed, useSlots } from 'vue';
import { HelpCircleIcon } from 'tdesign-icons-vue-next';
import { LONG_TEXT_TOOLTIP_STYLE } from './tooltip-policy.mjs';
import { useSingleTooltip } from './useCoordinatedTooltip.mjs';

const props = defineProps({
  description: { type: String, default: '' },
  accessibleDescription: { type: String, default: '' },
  helpLabel: { type: String, required: true },
  multiline: { type: Boolean, default: false },
  placement: { type: String, default: 'top' },
  buttonClass: { type: [String, Array, Object], default: '' },
});

const slots = useSlots();
const hasContent = computed(() => Boolean(slots.content || props.description));
const srText = computed(() => props.accessibleDescription || props.description);
const tooltipStyle = computed(() => (props.multiline || props.description.includes('\n'))
  ? { ...LONG_TEXT_TOOLTIP_STYLE, whiteSpace: 'pre-line' }
  : LONG_TEXT_TOOLTIP_STYLE);
const {
  id: descriptionId,
  visible,
  onEnter,
  onLeave,
  onFocus,
  onBlur,
  dismiss,
} = useSingleTooltip({ enabled: () => hasContent.value });
</script>

<style lang="scss" scoped>
.metric-help {
  display: inline-flex;
  flex: 0 0 auto;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
  padding: 0;
  border: 0;
  color: #939ea9;
  background: transparent;
  cursor: help;

  svg {
    width: 14px;
    height: 14px;
  }

  &:hover {
    color: var(--td-brand-color);
  }

  &:focus-visible {
    border-radius: 4px;
    outline: 2px solid var(--td-brand-color);
    outline-offset: 1px;
  }

  &__description {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }
}
</style>
