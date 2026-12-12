<template>
  <span class="workload-group-status">
    <span class="workload-group-status__row">
      <template v-if="partial || unreadyRunning">
        <svg-icon :icon="degraded ? 'status-unschedulable' : 'status-unmanaged'" class="workload-group-status__icon" aria-hidden="true" />
        <span>{{ partialLabel }}</span>
        <span class="workload-group-status__ready">{{ summary.readyPods }}/{{ summary.pods }}</span>
        <MetricHelp v-if="showPartialHelp" :description="explanation" :help-label="$t('task.statusHelpLabel')" multiline />
      </template>
      <WorkloadStatus v-else :workload="statusSource" :hide-help="showPurePendingTrigger || showAllocationFailedTrigger" />
    </span>
    <button
      v-if="showMixedPendingTrigger"
      type="button"
      class="workload-group-status__reason-trigger scheduling-reason-trigger"
      data-testid="workload-group-pending-trigger"
      :title="mixedPendingTitle"
      :aria-label="$t('task.group.openPendingDiagnosis', { count: summary.pendingPods })"
      aria-haspopup="dialog"
      @click.stop="openPending"
    >
      <span class="workload-group-status__pending-count scheduling-reason-affordance">{{ pendingTriggerLabel }}</span>
      <span v-if="verifiedGroupPendingSummary" class="workload-group-status__sep" aria-hidden="true" />
      <span v-if="verifiedGroupPendingSummary" class="workload-group-status__reason-label scheduling-reason-affordance">{{ verifiedGroupPendingSummary }}</span>
    </button>
    <button
      v-else-if="showPurePendingTrigger || showAllocationFailedTrigger"
      type="button"
      class="workload-group-status__reason-trigger scheduling-reason-trigger"
      data-testid="workload-group-pending-trigger"
      :title="purePendingTriggerTitle"
      :aria-label="isMultiPending ? $t('task.group.openPendingDiagnosis', { count: summary.pendingPods }) : undefined"
      aria-haspopup="dialog"
      @click.stop="openPending"
    >
      <span v-if="isMultiPending && showPurePendingTrigger" class="workload-group-status__pending-count scheduling-reason-affordance">{{ pendingTriggerLabel }}</span>
      <span v-else class="workload-group-status__reason-label scheduling-reason-affordance">{{ pendingSummary }}</span>
    </button>
    <span
      v-else-if="showPurePendingText"
      class="workload-group-status__reason-text"
      data-testid="workload-group-pending-reason"
      :title="verifiedGroupPendingSummary"
    >
      {{ verifiedGroupPendingSummary }}
    </span>
    <span
      v-else-if="showMixedPendingText"
      class="workload-group-status__reason-text"
      data-testid="workload-group-pending-reason"
    >
      {{ pendingTriggerLabel }}
    </span>
  </span>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import MetricHelp from '@/components/MetricHelp.vue';
import { deviceWording, sharedVendor } from '@/components/device-copy.mjs';
import WorkloadStatus from '../WorkloadStatus.vue';
import { getSchedulingSummary } from '../scheduling-display.mjs';
import { getWorkloadStatus } from '../workload-status.mjs';
import { memberIssueHint } from '../workload-group-display.mjs';

const props = defineProps({
  summary: { type: Object, required: true },
  // The member that explains a status other than running or completed.
  representative: { type: Object, default: null },
  clickablePending: { type: Boolean, default: false },
});
const emit = defineEmits(['open-scheduling']);

const { t } = useI18n();
const degraded = computed(() => props.summary.status === 'degraded');
const unreadyRunning = computed(() => (
  props.summary.status === 'success'
  && Number(props.summary.pods || 0) > 0
  && Number(props.summary.readyPods || 0) < Number(props.summary.pods || 0)
));
const partial = computed(() => degraded.value || props.summary.status === 'partial');
const partialLabel = computed(() => {
  if (degraded.value) return t('task.group.statusDegraded');
  if (unreadyRunning.value) return t('task.statusRunning');
  return Number(props.summary.readyPods || 0) > 0
    ? t('task.group.statusPartial')
    : t('task.group.statusPartialRunning');
});
const statusSource = computed(() => (
  props.representative && !['success', 'closed'].includes(props.summary.status)
    ? { ...props.representative, status: props.summary.status, scope: 'group' }
    : {
      status: props.summary.status,
      statusDetail: props.summary.statusDetail,
      scheduling: props.summary.scheduling,
      createTime: props.summary.createTime,
      scope: 'group',
    }
));
const pendingPodCount = computed(() => Number(props.summary.pendingPods || 0));
const hasPendingMembers = computed(() => pendingPodCount.value > 0);
const isMultiPending = computed(() => pendingPodCount.value > 1);
const pendingVendor = computed(() => sharedVendor(
  (props.summary.scheduling?.requests || []).flatMap((request) => (request.resources || []).map((resource) => resource.vendor)),
));
const pendingSummary = computed(() => (
  props.summary.scheduling
    ? deviceWording(getSchedulingSummary(props.summary.scheduling, t), pendingVendor.value)
    : ''
));
// Only project a Pod-level scheduling reason onto the group row when there is a single
// pending Pod in the group; multi-pending groups show the count trigger directly so one
// representative Pod's reason is never presented as a verified whole-group conclusion.
const verifiedGroupPendingSummary = computed(() => (
  isMultiPending.value ? '' : pendingSummary.value
));
const pendingTriggerLabel = computed(() => (
  t('task.group.pendingTrigger', { count: pendingPodCount.value }, pendingPodCount.value)
));
const mixedPendingTitle = computed(() => (
  verifiedGroupPendingSummary.value
    ? `${pendingTriggerLabel.value} ${verifiedGroupPendingSummary.value}`
    : pendingTriggerLabel.value
));
const purePendingTriggerTitle = computed(() => (
  isMultiPending.value ? pendingTriggerLabel.value : pendingSummary.value
));
const showMixedPendingTrigger = computed(() => (
  props.clickablePending
  && props.summary.status !== 'pending'
  && hasPendingMembers.value
  && Boolean(props.summary.scheduling?.uid)
));
const showPurePendingTrigger = computed(() => (
  props.clickablePending
  && props.summary.status === 'pending'
  && Boolean(props.summary.scheduling?.uid)
  && (isMultiPending.value || Boolean(pendingSummary.value))
));
const showAllocationFailedTrigger = computed(() => (
  props.clickablePending
  && !showMixedPendingTrigger.value
  && !showPurePendingTrigger.value
  && Boolean(props.summary.scheduling?.uid)
  && (props.summary.scheduling?.stage === 'allocation_failed' || props.summary.scheduling?.bindPhase === 'failed')
  && Boolean(pendingSummary.value)
));
const showPurePendingText = computed(() => (
  !showPurePendingTrigger.value
  && props.summary.status === 'pending'
  && Boolean(verifiedGroupPendingSummary.value)
));
const showMixedPendingText = computed(() => (
  props.clickablePending
  && !showMixedPendingTrigger.value
  && props.summary.status !== 'pending'
  && hasPendingMembers.value
));
// Omit the redundant help icon when every unready member is pending and already
// surfaced by the clickable scheduling diagnosis line directly underneath.
const showPartialHelp = computed(() => !(
  showMixedPendingTrigger.value
  && !degraded.value
  && Number(props.summary.abnormalPods || 0) === 0
  && pendingPodCount.value >= Math.max(0, Number(props.summary.pods || 0) - Number(props.summary.readyPods || 0))
));
const openPending = () => {
  if (props.summary.scheduling) emit('open-scheduling', props.summary.scheduling);
};

// Which members are not up, then why the most severe one is not.
const explanation = computed(() => {
  const lines = [memberIssueHint({ ...props.summary, status: 'success' }, t)];
  let member = null;
  if (props.representative) {
    member = { ...props.representative, scope: 'group' };
  } else if (unreadyRunning.value) {
    if (props.summary.statusDetail) {
      member = { status: 'success', statusDetail: props.summary.statusDetail, scope: 'group' };
    }
  } else if (Number(props.summary.abnormalPods || 0) > 0 && props.summary.statusDetail) {
    member = { status: 'error', statusDetail: props.summary.statusDetail, scope: 'group' };
  } else if (props.summary.scheduling || (hasPendingMembers.value && !Number(props.summary.abnormalPods || 0))) {
    member = {
      status: 'pending',
      scheduling: props.summary.scheduling,
      createTime: props.summary.createTime,
      scope: 'group',
    };
  } else if (props.summary.statusDetail) {
    member = { status: 'error', statusDetail: props.summary.statusDetail, scope: 'group' };
  }
  if (member) {
    const info = getWorkloadStatus(member, t);
    if (info.hasDetails || !unreadyRunning.value) lines.push(info.description);
  }
  return lines.filter(Boolean).join('\n') || t('task.group.someMembersNotReady');
});
</script>

<style scoped lang="scss">
.workload-group-status {
  display: inline-flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 1px;
  min-width: 0;
  max-width: 100%;
  font-size: 14px;
  font-weight: 400;
  line-height: 20px;

  &__row {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    white-space: nowrap;
  }

  &__icon {
    flex: none;
    font-size: 16px;
  }

  &__ready {
    color: #697886;
    font-size: 12px;
    font-variant-numeric: tabular-nums;
  }

  &__reason-trigger,
  &__reason-text {
    margin-left: 22px;
    max-width: min(clamp(240px, 26vw, 480px), calc(100% - 22px));
    font-size: 12px;
    line-height: 17px;
  }

  &__pending-count {
    flex: none;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }

  &__sep {
    display: inline-block;
    width: 1px;
    height: 10px;
    flex: none;
    background: #dce3ec;
  }

  &__reason-label {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__reason-text {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    color: #697886;
  }
}
</style>
