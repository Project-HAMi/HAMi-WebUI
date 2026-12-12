<template>
  <span class="workload-status" :data-workload-status="status.code">
    <span class="workload-status__row">
      <svg-icon :icon="statusIcon" class="workload-status__icon" aria-hidden="true" />
      <span class="workload-status__label">{{ status.label }}</span>
      <MetricHelp
        v-if="status.hasDetails && !hideHelp && !canOpenScheduling"
        :description="status.description"
        :help-label="$t('task.statusHelpLabel')"
        multiline
      />
    </span>
    <button
      v-if="canOpenScheduling"
      type="button"
      class="workload-status__reason-trigger scheduling-reason-trigger"
      data-testid="workload-pending-reason"
      :title="inlinePendingReason"
      aria-haspopup="dialog"
      @click.stop="emit('open-scheduling', props.workload.scheduling)"
    >
      <span class="workload-status__reason-label scheduling-reason-affordance">{{ inlinePendingReason }}</span>
    </button>
    <span
      v-else-if="inlinePendingReason"
      class="workload-status__reason"
      data-testid="workload-pending-reason"
      :title="inlinePendingReason"
    >
      {{ inlinePendingReason }}
    </span>
  </span>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import MetricHelp from '@/components/MetricHelp.vue';
import { deviceWording, sharedVendor } from '@/components/device-copy.mjs';
import { getSchedulingSummary } from './scheduling-display.mjs';
import { getWorkloadStatus } from './workload-status.mjs';

const props = defineProps({
  workload: { type: Object, default: () => ({}) },
  showInlinePendingReason: { type: Boolean, default: false },
  clickablePending: { type: Boolean, default: false },
  hideHelp: { type: Boolean, default: false },
});
const emit = defineEmits(['open-scheduling']);
const { t } = useI18n();
const status = computed(() => getWorkloadStatus(props.workload, t));
const inlinePendingVendor = computed(() => sharedVendor(
  (props.workload?.scheduling?.requests || []).flatMap((request) => (request.resources || []).map((resource) => resource.vendor)),
));
const isInlineSchedulingRow = computed(() => (
  status.value.code === 'pending'
  || props.workload?.scheduling?.stage === 'allocation_failed'
  || props.workload?.scheduling?.bindPhase === 'failed'
));
const inlinePendingReason = computed(() => (
  props.showInlinePendingReason && isInlineSchedulingRow.value && props.workload?.scheduling
    ? deviceWording(getSchedulingSummary(props.workload.scheduling, t, props.workload?.name), inlinePendingVendor.value)
    : ''
));
const canOpenScheduling = computed(() => (
  props.clickablePending && Boolean(props.workload?.scheduling?.uid) && Boolean(inlinePendingReason.value)
));
const statusIcons = {
  pending: 'status-unmanaged',
  waiting: 'status-unmanaged',
  terminating: 'status-unmanaged',
  success: 'status-schedulable',
  closed: 'status-completed',
  not_ready: 'status-unschedulable',
  failed: 'status-unschedulable',
  error: 'status-unschedulable',
  unknown: 'status-unschedulable',
};
const isUnreadySuccess = computed(() => (
  status.value.code === 'success' && ['False', 'Unknown'].includes(props.workload?.statusDetail?.podReady)
));
const statusIcon = computed(() => (
  isUnreadySuccess.value ? 'status-unmanaged' : (statusIcons[status.value.code] || 'status-unmanaged')
));
</script>

<style scoped lang="scss">
.workload-status {
  display: inline-flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 1px;
  min-width: 0;
  max-width: 100%;
  line-height: 20px;

  &__row {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    white-space: nowrap;
  }

  &__icon {
    flex: none;
    font-size: 16px;
  }

  &__label {
    align-self: baseline;
  }

  &__reason-trigger,
  &__reason {
    margin-left: 22px;
    max-width: min(clamp(240px, 26vw, 480px), calc(100% - 22px));
    font-size: 12px;
    line-height: 17px;
  }

  &__reason {
    color: #697886;
  }

  &__reason-label,
  &__reason {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
}
</style>
