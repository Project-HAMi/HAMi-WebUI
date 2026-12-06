<template>
  <span class="workload-group-status">
    <template v-if="partial || unreadyRunning">
      <svg-icon :icon="degraded ? 'status-unschedulable' : 'status-unmanaged'" class="workload-group-status__icon" aria-hidden="true" />
      <span>{{ partialLabel }}</span>
      <span class="workload-group-status__ready">{{ summary.readyPods }}/{{ summary.pods }}</span>
      <MetricHelp :description="explanation" :help-label="$t('task.statusHelpLabel')" multiline />
    </template>
    <WorkloadStatus v-else :workload="statusSource" />
  </span>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import MetricHelp from '@/components/MetricHelp.vue';
import WorkloadStatus from '../WorkloadStatus.vue';
import { getWorkloadStatus } from '../workload-status.mjs';
import { memberIssueHint } from '../workload-group-display.mjs';

const props = defineProps({
  summary: { type: Object, required: true },
  // The member that explains a status other than running or completed.
  representative: { type: Object, default: null },
});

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
  } else if (props.summary.scheduling || (Number(props.summary.pendingPods || 0) > 0 && !Number(props.summary.abnormalPods || 0))) {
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
  align-items: center;
  gap: 6px;
  min-width: 0;
  font-size: 14px;
  font-weight: 400;
  line-height: 24px;
  white-space: nowrap;

  &__icon {
    flex: none;
    font-size: 16px;
  }

  &__ready {
    color: #697886;
    font-size: 12px;
    font-variant-numeric: tabular-nums;
  }
}
</style>
