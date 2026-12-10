<template>
  <t-table
    row-key="uid"
    class="vgpu-table-skin workload-members-table"
    :data="rows"
    :columns="columns"
    table-layout="auto"
  />
</template>

<script setup lang="jsx">
import { computed } from 'vue';
import { RouterLink } from 'vue-router';
import { useI18n } from 'vue-i18n';
import EllipsisText from '@/components/EllipsisText.vue';
import { buildNodeDetailLocation } from '@/views/nodes/detail-location.mjs';
import WorkloadStatus from '../WorkloadStatus.vue';
import { buildWorkloadDetailLocation } from '../workload-identity.mjs';
import { formatCreateTime, renderPodResourceSummary } from '../workload-group-display.mjs';
import { groupTitle } from '../workload-topology.mjs';

const props = defineProps({
  graph: { type: Object, required: true },
});
const emit = defineEmits(['open-scheduling', 'select-pod']);
const { t } = useI18n();

const detailContainerOf = (pod) => {
  const list = Array.isArray(pod.containers) ? pod.containers : [];
  const supported = list.filter((c) => c.detailSupported === true);
  if (!supported.length) return null;
  return supported.find((c) => c.name === pod.representativeContainer)
    || supported.find((c) => c.kind !== 'init' && c.kind !== 'sidecar')
    || supported[0];
};

const rows = computed(() => props.graph.groups.flatMap((group) => group.members.map((pod) => ({
  ...pod,
  groupLabel: groupTitle(group, props.graph.root.owner?.name, t),
  detailContainer: detailContainerOf(pod),
  statusModel: {
    status: pod.status,
    pending: pod.pending,
    statusDetail: pod.statusDetail,
    scheduling: pod.scheduling,
    createTime: pod.createTime,
    scope: 'pod',
  },
}))));
const showGroup = computed(() => props.graph.groups.length > 1);
const showRestarts = computed(() => rows.value.some((row) => row.totalRestarts > 0));

const columns = computed(() => [
  {
    colKey: 'name',
    title: t('task.group.columnMembers'),
    cell: (_h, { row }) => {
      const label = <EllipsisText text={row.name} mode="middle" tooltip="overflow" />;
      if ((row.pending || row.scheduling?.stage === 'allocation_failed' || row.scheduling?.bindPhase === 'failed') && row.scheduling) {
        return <button type="button" class="vgpu-resource-link member-name-button" onClick={() => emit('open-scheduling', row)}>{label}</button>;
      }
      const to = row.detailContainer ? buildWorkloadDetailLocation({ podUid: row.uid, name: row.detailContainer.name }) : null;
      return to ? <RouterLink class="vgpu-resource-link member-name-link" to={to}>{label}</RouterLink> : label;
    },
  },
  ...(showGroup.value ? [{ colKey: 'group', title: t('task.group.groupColumn'), className: 'member-nowrap', cell: (_h, { row }) => row.groupLabel }] : []),
  { colKey: 'status', title: t('task.status'), cell: (_h, { row }) => <WorkloadStatus workload={row.statusModel} /> },
  ...(showRestarts.value ? [{
    colKey: 'restarts',
    title: t('task.group.columnRestarts'),
    className: 'member-nowrap',
    cell: (_h, { row }) => (row.totalRestarts > 0
      ? (
        <button
          type="button"
          class="vgpu-resource-link member-restart-button"
          onClick={() => emit('select-pod', row.id)}
        >
          <span class="member-link-text">{t('task.group.restartsShort', { count: row.totalRestarts }, row.totalRestarts)}</span>
        </button>
      )
      : <span class="member-muted">0</span>),
  }] : []),
  {
    colKey: 'node',
    title: t('task.node'),
    className: 'member-nowrap',
    cell: (_h, { row }) => {
      const to = buildNodeDetailLocation({ uid: row.nodeUid, nodeName: row.nodeName });
      return to ? <RouterLink class="vgpu-resource-link" to={to}><span class="member-link-text">{row.nodeName}</span></RouterLink> : (row.nodeName || '--');
    },
  },
  {
    colKey: 'resource',
    title: t('task.resourceConfiguration'),
    className: 'member-nowrap',
    cell: (_h, { row }) => renderPodResourceSummary(row, t, {
      mutedClass: 'member-muted',
    }),
  },
  { colKey: 'created', title: t('task.createTime'), className: 'member-nowrap', cell: (_h, { row }) => formatCreateTime(row.createTime) },
]);
</script>

<style scoped lang="scss">
:deep(.member-name-link),
:deep(.member-name-button) {
  display: inline-flex;
  max-width: 220px;
}

:deep(.vgpu-resource-link .ellipsis-text),
:deep(.vgpu-resource-link .member-link-text) {
  text-decoration: underline;
  text-decoration-color: var(--resource-link-underline);
  text-underline-offset: 3px;
}

:deep(.member-name-button),
:deep(.member-restart-button) {
  padding: 0;
  border: 0;
  background: transparent;
  font: inherit;
  text-align: left;
  cursor: pointer;
}

:deep(.member-restart-button) {
  color: #b45309;
  font-variant-numeric: tabular-nums;
}

:deep(.member-nowrap) {
  white-space: nowrap;
}

:deep(.member-muted) {
  color: #939ea9;
}
</style>
