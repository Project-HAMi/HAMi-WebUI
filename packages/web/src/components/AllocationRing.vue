<template>
  <div v-if="isValid" class="allocation-ring">
    <t-progress
      :class="progressClass"
      theme="circle"
      :size="24"
      :stroke-width="3"
      :percentage="roundedProgress"
      :color="color"
      :label="false"
    />
    <div class="allocation-ring__values">
      <span class="allocation-ring__percent">{{ roundedPercent }}%</span>
      <span v-if="detail" class="allocation-ring__detail">{{ detail }}</span>
    </div>
  </div>
  <span v-else>--</span>
</template>

<script setup>
import { computed } from 'vue';
import { getResourceColor, roundToDecimal } from '@/utils';

const props = defineProps({
  percent: { type: Number, default: Number.NaN },
  detail: { type: String, default: '' },
  progressClass: { type: String, default: '' },
});

const isValid = computed(() => Number.isFinite(props.percent) && props.percent >= 0);
const clampedProgress = computed(() => (isValid.value ? Math.min(100, props.percent) : 0));
const roundedProgress = computed(() => roundToDecimal(clampedProgress.value, 2));
const roundedPercent = computed(() => roundToDecimal(props.percent, 2));
const color = computed(() => getResourceColor(clampedProgress.value));
</script>

<style scoped lang="scss">
.allocation-ring {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-width: 0;

  &__values {
    display: flex;
    flex-direction: column;
    gap: 1px;
    min-width: 0;
  }

  &__percent {
    color: #324558;
    font-size: 14px;
    font-weight: 500;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &__detail {
    color: #939ea9;
    font-size: 12px;
    font-weight: 400;
    line-height: 16px;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
}
</style>
