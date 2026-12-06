<template>
  <div ref="pageRef" class="workload-detail-page">
    <PageHeader :title="ownerKind" :name="ownerName" :status="ready ? statusLabel : ''" fallback-to="/workloads">
      <template #status>
        <WorkloadGroupStatus :summary="summary" :representative="representative" />
      </template>
      <template #actions>
        <SegmentedControl
          v-if="!isUnavailableState"
          v-model="view"
          :options="viewOptions"
          :aria-label="$t('task.group.viewLabel')"
          @change="syncQuery"
        />
      </template>
    </PageHeader>

    <detail-page-state :status="detailStatus" @retry="retryDetail">
      <template #loading>
        <block-box variant="detail">
          <t-skeleton animation="gradient" :row-col="[{ width: '30%', height: '20px' }, { width: '100%', height: '320px', marginTop: '16px' }]" />
        </block-box>
      </template>

      <template v-if="ready">
        <block-box variant="detail" :title="view === 'members' ? $t('task.group.viewMembers') : $t('task.group.viewTopology')">
          <template #extra>
            <RefreshButton compact :label="$t('common.refresh')" @click="retryDetail" />
          </template>
          <TopologyCanvas
            v-if="view === 'topology'"
            :detail="detail"
            :selected-id="selectedTarget?.id || ''"
            @select="select"
          />
          <WorkloadMembersTable
            v-else
            :graph="graph"
            @open-scheduling="openScheduling"
            @select-pod="selectPodFromMembers"
          />
        </block-box>

        <WorkloadInspector
          v-if="view === 'topology' && selectedTarget"
          :key="`${detailEntityKey}:${selectedTarget.id}`"
          :target="selectedTarget"
          :graph="graph"
          @close="select('')"
          @select="select"
          @open-scheduling="openScheduling"
        />
      </template>
    </detail-page-state>

    <SchedulingDrawer
      :identity-pod="schedulingPod"
      :container-name="schedulingContainer"
      :focus-return-target="pageRef"
      @close="schedulingPod = null"
      @updated="onSchedulingUpdated"
    />
  </div>
</template>

<script setup>
import { computed, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { useI18n } from 'vue-i18n';
import apiClient from '@/api/client.mjs';
import BlockBox from '@/components/BlockBox.vue';
import DetailPageState from '@/components/DetailPageState.vue';
import PageHeader from '@/components/PageHeader.vue';
import RefreshButton from '@/components/RefreshButton.vue';
import SegmentedControl from '@/components/SegmentedControl/index.vue';
import { isEmptyDetailPayload } from '@/hooks/detail-resource-state.mjs';
import { REQUEST_STATUS } from '@/hooks/request-state.mjs';
import useDetailResource from '@/hooks/useDetailResource';
import SchedulingDrawer from './SchedulingDrawer.vue';
import TopologyCanvas from './components/TopologyCanvas.vue';
import WorkloadGroupStatus from './components/WorkloadGroupStatus.vue';
import WorkloadInspector from './components/WorkloadInspector.vue';
import WorkloadMembersTable from './components/WorkloadMembersTable.vue';
import { getWorkloadStatus } from './workload-status.mjs';
import { buildTopologyGraph } from './workload-topology.mjs';

const route = useRoute();
const router = useRouter();
const { t } = useI18n();
const pageRef = ref(null);

const text = (value) => (Array.isArray(value) ? String(value[0] || '') : String(value || '')).trim();
const pendingRedirect = ref(null);
let lastRedirectConsumedKey = '';
// A string key, so changing only the selection or view never refetches the workload.
const sourceKey = computed(() => JSON.stringify([text(route.params.uid), text(route.query.deviceId), text(route.query.nodeUid)]));

const {
  data: detail, status: detailStatus, entityKey: detailEntityKey, retry: retryDetail,
} = useDetailResource({
  source: sourceKey,
  entityKey: (key) => key,
  isValidSource: (key) => Boolean(JSON.parse(key)[0]),
  consumeCached: (key) => {
    if (pendingRedirect.value?.key === key) {
      const { reply } = pendingRedirect.value;
      pendingRedirect.value = null;
      lastRedirectConsumedKey = key;
      return reply;
    }
    return undefined;
  },
  request: async (key, signal) => {
    const [uid, deviceId, nodeUid] = JSON.parse(key);
    try {
      const reply = await apiClient.getWorkloadGroup(uid, { deviceId, nodeUid, signal });
      if (!signal?.aborted && reply?.redirectUid && reply.redirectUid !== uid) {
        const entry = {
          key: JSON.stringify([reply.redirectUid, deviceId, nodeUid]),
          reply,
        };
        pendingRedirect.value = entry;
        router.replace({ name: 'workload-group-detail', params: { uid: reply.redirectUid }, query: route.query })
          .catch(() => {})
          .finally(() => {
            if (pendingRedirect.value === entry && sourceKey.value !== entry.key) {
              pendingRedirect.value = null;
            }
          });
      }
      return reply;
    } catch (error) {
      if (error?.status === 404 && error?.reason === 'WORKLOAD_GROUP_NOT_FOUND') return {};
      throw error;
    }
  },
  classify: (payload, key) => {
    const [uid] = JSON.parse(key);
    const owner = payload?.summary?.owner?.uid;
    if (owner && (owner === uid || owner === payload.redirectUid)) return REQUEST_STATUS.READY;
    return isEmptyDetailPayload(payload) ? REQUEST_STATUS.MISSING : REQUEST_STATUS.INVALID;
  },
});

const ready = computed(() => detailStatus.value === REQUEST_STATUS.READY);
const isUnavailableState = computed(() => (
  [REQUEST_STATUS.MISSING, REQUEST_STATUS.ERROR, REQUEST_STATUS.INVALID].includes(detailStatus.value)
));
const summary = computed(() => detail.value?.summary || {});
const ownerKind = computed(() => summary.value.owner?.kind || t('task.group.inspectorKind.root'));
const ownerName = computed(() => summary.value.owner?.name || text(route.params.uid));
const graph = computed(() => (ready.value ? buildTopologyGraph(detail.value) : null));
const representative = computed(() => {
  const pods = Array.isArray(detail.value?.pods) ? detail.value.pods : [];
  const pod = pods.find((p) => p.podUid === summary.value.representativePodUid);
  if (!pod) return null;
  return {
    status: pod.status,
    pending: pod.pending,
    statusDetail: pod.statusDetail,
    scheduling: pod.scheduling,
    createTime: pod.createTime,
  };
});
const statusLabel = computed(() => {
  if (summary.value.status === 'degraded') return t('task.group.statusDegraded');
  if (summary.value.status === 'partial') {
    return Number(summary.value.readyPods || 0) > 0
      ? t('task.group.statusPartial')
      : t('task.group.statusPartialRunning');
  }
  return getWorkloadStatus({ status: summary.value.status, statusDetail: summary.value.statusDetail }, t).label;
});

const view = ref(text(route.query.view) === 'members' ? 'members' : 'topology');
const selectedId = ref(text(route.query.select));
const viewOptions = computed(() => [
  { value: 'topology', label: t('task.group.viewTopology') },
  { value: 'members', label: t('task.group.viewMembers') },
]);

const syncQuery = () => {
  const query = { ...route.query };
  if (view.value === 'members') query.view = 'members';
  else delete query.view;
  if (selectedId.value) query.select = selectedId.value;
  else delete query.select;
  router.replace({ query }).catch(() => {});
};
const select = (id) => {
  selectedId.value = selectedId.value === id ? '' : id;
  syncQuery();
};
const selectPodFromMembers = (podId) => {
  if (!podId) return;
  view.value = 'topology';
  selectedId.value = podId;
  syncQuery();
};
watch([() => route.query.view, () => route.query.select], ([nextView, nextSelect]) => {
  view.value = text(nextView) === 'members' ? 'members' : 'topology';
  selectedId.value = text(nextSelect);
});

const parseTarget = (id, g) => {
  if (!id || !g) return null;
  if (id === g.root.id) return { kind: 'root', id };
  if (id.startsWith('group:') && g.groups.some((x) => x.id === id)) return { kind: 'group', id };
  if (id.startsWith('pod:') && g.groups.some((x) => x.members.some((p) => p.id === id))) return { kind: 'pod', id };
  if (id.startsWith('card:') && g.cards.some((c) => c.id === id)) return { kind: 'card', id };
  return null;
};
const findCardByQuery = (g, deviceId, nodeUid) => {
  if (!g || !deviceId) return null;
  if (nodeUid) {
    return g.cards.find((c) => c.deviceId === deviceId && c.nodeUid === nodeUid) || null;
  }
  const matches = g.cards.filter((c) => c.deviceId === deviceId);
  return matches.length === 1 ? matches[0] : null;
};
const schedulingPod = ref(null);
const schedulingContainer = ref('');
let autoSelectedSource = '';
watch(sourceKey, (newKey, oldKey) => {
  if (newKey === oldKey) return;
  if (pendingRedirect.value && pendingRedirect.value.key !== newKey) {
    pendingRedirect.value = null;
  }
  if (lastRedirectConsumedKey === newKey) {
    lastRedirectConsumedKey = '';
    return;
  }
  lastRedirectConsumedKey = '';
  selectedId.value = text(route.query.select);
  autoSelectedSource = '';
  schedulingPod.value = null;
  schedulingContainer.value = '';
});
watch([graph, detailEntityKey], ([nextGraph, loadedKey]) => {
  if (!nextGraph || loadedKey !== sourceKey.value || autoSelectedSource === loadedKey) return;
  autoSelectedSource = loadedKey;
  if (text(route.query.select)) return;
  const match = findCardByQuery(nextGraph, text(route.query.deviceId), text(route.query.nodeUid));
  if (match) selectedId.value = match.id;
}, { immediate: true });
const selectedTarget = computed(() => parseTarget(selectedId.value, graph.value));

const openScheduling = (pod) => {
  if (!pod?.scheduling) return;
  schedulingContainer.value = pod.representativeContainer || pod.containers?.[0]?.name || '';
  schedulingPod.value = pod.scheduling;
};
const onSchedulingUpdated = (pod) => {
  if (pod?.nodeName || ['bound', 'terminating', 'finished'].includes(pod?.stage)) {
    retryDetail();
  }
};
</script>

<style scoped lang="scss">
.workload-detail-page {
  display: flex;
  flex-direction: column;
  gap: 0;
}
</style>
