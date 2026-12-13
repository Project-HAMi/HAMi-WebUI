<template>
  <button
    type="button"
    class="gpu-card"
    :class="{ 'is-selected': selected, 'is-dimmed': dimmed }"
    :aria-label="cardAriaLabel"
    :aria-describedby="isMemoryPartial ? partialNoteId : undefined"
    @click="$emit('select')"
    @focus="onCardFocus"
    @blur="onCardBlur"
    @keydown.esc="dismissPartialTip"
  >
    <div class="gpu-card__head">
      <span class="gpu-card__icon" aria-hidden="true">
        <VendorMark :vendor="card.vendor" :size="16">
          <svg-icon icon="vgpu-card" />
        </VendorMark>
      </span>
      <div class="gpu-card__identity">
        <span class="gpu-card__model">
          <EllipsisText :text="card.model || '--'" mode="end" tooltip="overflow" />
        </span>
        <div class="gpu-card__meta">
          <span class="gpu-card__id">
            <EllipsisText
              :text="card.deviceId"
              mode="end"
              tooltip="overflow"
              tooltip-class="vgpu-long-text-tooltip vgpu-single-line-tooltip"
            />
          </span>
          <span v-if="showNode && card.nodeName" class="gpu-card__node" :title="card.nodeName">{{ card.nodeName }}</span>
        </div>
      </div>
    </div>

    <div class="gpu-card__usage" :title="isMemoryPartial ? undefined : barTitle">
      <div class="gpu-card__numbers">
        <span class="gpu-card__own">
          {{ $t('task.group.thisWorkload') }}<strong>{{ ownDisplay }}</strong>
        </span>
        <t-tooltip
          v-if="isMemoryPartial"
          :content="partialMemoryTooltip"
          :visible="partialTipVisible"
          :overlay-inner-style="LONG_TEXT_TOOLTIP_STYLE"
        >
          <span
            class="gpu-card__whole gpu-card__whole--partial"
            :class="{ 'is-warning': isOverAllocated }"
            @mouseenter="onWholeEnter"
            @mouseleave="onWholeLeave"
          >
            {{ total > 0 ? wholeText : $t('task.group.capacityUnknownShort') }}
          </span>
        </t-tooltip>
        <span v-else class="gpu-card__whole" :class="{ 'is-warning': isOverAllocated }">
          {{ total > 0 ? wholeText : $t('task.group.capacityUnknownShort') }}
        </span>
      </div>
      <span v-if="isMemoryPartial" :id="partialNoteId" class="gpu-card__sr-only">{{ partialMemoryTooltip }}</span>
      <div v-if="total > 0" class="gpu-card__bar">
        <span class="gpu-card__bar-own" :style="{ width: `${ownPct}%` }" />
        <span class="gpu-card__bar-other" :style="{ width: `${otherPct}%` }" />
      </div>
    </div>
  </button>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import EllipsisText from '@/components/EllipsisText.vue';
import { LONG_TEXT_TOOLTIP_STYLE } from '@/components/tooltip-policy.mjs';
import { useSingleTooltip } from '@/components/useCoordinatedTooltip.mjs';
import VendorMark from '@/components/VendorMark.vue';
import { formatMemoryGiB } from '../workload-group-display.mjs';
import { isCardMemoryComplete, isOwnCardMemoryComplete } from '../workload-topology.mjs';

const props = defineProps({
  card: { type: Object, required: true },
  selected: { type: Boolean, default: false },
  dimmed: { type: Boolean, default: false },
  showNode: { type: Boolean, default: true },
});
defineEmits(['select']);

const { t } = useI18n();
const total = computed(() => Number(props.card.memoryTotalMib || 0));
const own = computed(() => Number(props.card.memoryMib || 0));
const whole = computed(() => Math.max(Number(props.card.cardMemoryMib || 0), own.value));
const isOverAllocated = computed(() => total.value > 0 && whole.value > total.value);
const scale = computed(() => Math.max(total.value, whole.value));
const pct = (v) => (scale.value ? Math.min(100, Math.round((v / scale.value) * 1000) / 10) : 0);
const ownPct = computed(() => pct(own.value));
const otherPct = computed(() => Math.max(0, pct(whole.value) - ownPct.value));
const isOwnMemoryComplete = computed(() => isOwnCardMemoryComplete(props.card));
const isMemoryPartial = computed(() => !isCardMemoryComplete(props.card) || !isOwnMemoryComplete.value);
const {
  id: partialNoteId,
  visible: partialTipVisible,
  onEnter: onWholeEnter,
  onLeave: onWholeLeave,
  onFocus: onCardFocus,
  onBlur: onCardBlur,
  dismiss: dismissPartialTip,
} = useSingleTooltip({ enabled: () => isMemoryPartial.value });
const ownDisplay = computed(() => (
  !isOwnMemoryComplete.value && own.value === 0
    ? '--'
    : formatMemoryGiB(own.value)
));
const wholeDisplay = computed(() => (
  isMemoryPartial.value && whole.value === 0
    ? '--'
    : formatMemoryGiB(whole.value)
));
const wholeRatioText = computed(() => `${wholeDisplay.value} / ${formatMemoryGiB(total.value)}`);
const wholeText = computed(() => (isOverAllocated.value
  ? t('task.group.cardReservedOver', { used: wholeDisplay.value, total: formatMemoryGiB(total.value) })
  : wholeRatioText.value));
const capacityUnknownText = computed(() => t('task.group.cardCapacityUnknown', {
  own: ownDisplay.value,
  whole: wholeDisplay.value,
}));
const barTitle = computed(() => (total.value > 0
  ? [`${t('task.group.thisWorkload')} ${ownDisplay.value}`, `${t('task.group.wholeCard')} ${wholeRatioText.value}`].join(t('task.group.listSeparator'))
  : capacityUnknownText.value));
const partialMemoryTooltip = computed(() => [barTitle.value, t('task.group.partialCardMemoryTooltip')].join(t('task.group.listSeparator')));
const cardAriaLabel = computed(() => [
  props.card.model || props.card.deviceId,
  props.card.deviceId,
  barTitle.value,
].filter(Boolean).join(t('task.group.listSeparator')));
</script>

<style scoped lang="scss">
.gpu-card {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 12px 14px;
  border: 1px solid #e4ebf1;
  border-radius: 10px;
  background: #fff;
  text-align: left;
  font: inherit;
  outline: none;
  cursor: pointer;
  transition: border-color 160ms ease, background-color 160ms ease, opacity 160ms ease;

  &:hover {
    border-color: #b7cbf4;
  }

  &:focus-visible {
    box-shadow: 0 0 0 2px rgb(37 99 235 / 30%);
  }

  &.is-selected {
    border-color: #2563eb;
    background: #f2f7ff;

    .gpu-card__bar {
      background: #dde8fb;
    }
  }

  &.is-dimmed {
    opacity: 0.45;
  }

  &__head {
    display: flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
  }

  &__icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex: none;
    width: 32px;
    height: 32px;
    border: 1px solid #eef2f6;
    border-radius: 8px;
    background: #fff;
    box-shadow: 0 1px 4px rgb(2 5 8 / 5%), 0 2px 8px rgb(2 5 8 / 4%);
  }

  &__identity {
    display: flex;
    flex: 1;
    flex-direction: column;
    gap: 1px;
    min-width: 0;
  }

  &__model {
    display: flex;
    min-width: 0;
    color: #1d2b3a;
    font-size: 13px;
    font-weight: 600;
    line-height: 19px;
  }

  &__meta {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 10px;
    min-width: 0;
    font-size: 12px;
    line-height: 18px;
  }

  &__id {
    display: flex;
    flex: 1 1 auto;
    min-width: 0;
    color: #526477;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 11px;
  }

  &__node {
    flex: none;
    max-width: 44%;
    overflow: hidden;
    color: #939ea9;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__usage {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  &__numbers {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 2px 8px;
    font-size: 12px;
    line-height: 18px;
  }

  &__own {
    color: #697886;

    strong {
      margin-left: 5px;
      color: #1d2b3a;
      font-weight: 600;
      font-variant-numeric: tabular-nums;
    }
  }

  &__whole {
    color: #939ea9;
    font-variant-numeric: tabular-nums;

    &--partial {
      border-bottom: 1px dashed #b9c4cf;
      cursor: help;
    }

    &.is-warning {
      color: #d54941;
      font-weight: 500;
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

  &__bar {
    display: flex;
    width: 100%;
    height: 5px;
    overflow: hidden;
    border-radius: 999px;
    background: #edf1f5;
  }

  &__bar-own {
    background: #5b8ff9;
  }

  &__bar-other {
    background: #cbd5e1;
  }
}
</style>
