<template>
  <div class="task-admin-page vgpu-admin-page">
    <div class="vgpu-admin-page-title">{{ $t('task.title') }}</div>

    <div class="task-admin-top-wrap">
      <WorkloadTop
        :selected-namespace="filters.namespace || ''"
        :refresh-key="summaryRefreshKey"
        @select-namespace="onSelectNamespace"
      />
    </div>

    <div ref="tableWrap" class="task-admin-table-wrap">
      <toolbar
        v-model="eyeColumnKeys"
        :column-options="columnOptions"
        :refreshing="tableRefreshing"
        @refresh="onRefreshAll"
      >
        <div class="workload-filters inventory-list-filters">
          <SegmentedControl
            v-model="filters.status"
            class="workload-status-filter"
            :options="statusTabOptions"
            :aria-label="$t('task.status')"
            @change="applyFilters"
          />
          <t-input
            v-model="filters.keyword"
            class="workload-search inventory-filter-search"
            clearable
            :placeholder="$t('task.searchKeyword')"
            :aria-label="$t('task.searchKeyword')"
            @clear="submitKeyword"
            @enter="onKeywordEnter"
            @compositionstart="onKeywordCompositionStart"
            @compositionend="onKeywordCompositionEnd"
          >
            <template #prefix-icon>
              <search-icon aria-hidden="true" />
            </template>
          </t-input>
          <FilterPopover :facets="filterFacets" @select="onFilterSelect" @clear="clearScopeFilters" />
        </div>
        <template #actions>
          <button
            type="button"
            role="switch"
            class="workload-view-switch"
            :class="{ 'is-checked': !isGroupView }"
            :aria-checked="!isGroupView"
            :title="$t('task.group.containerViewHint')"
            @click="toggleContainerView"
          >
            <span class="workload-view-switch__label">{{ $t('task.group.containerView') }}</span>
            <span class="workload-view-switch__track" aria-hidden="true">
              <span class="workload-view-switch__thumb" />
            </span>
          </button>
        </template>
      </toolbar>
      <ActiveFilterTags :tags="filterTags" @remove="removeScopeFilter" @clear="clearScopeFilters" />
      <stateful-table
        :status="tableStatus"
        :refreshing="tableRefreshing"
        :refresh-error="tableRefreshError"
        :has-rows="tableData.length > 0"
        :filtered="displayedFiltered"
        :column-count="visibleColumns.length"
        :columns="visibleColumns"
        table-layout="auto"
        @retry="refreshTable"
        @clear-filters="clearFilters"
      >
        <t-table
          :key="locale"
          row-key="workloadRowKey"
          class="workload-table vgpu-table-skin"
          :data="tableData"
          :columns="visibleColumns"
          table-layout="auto"
        />
        <template #footer>
          <table-pagination
            :total="pagination.total"
            :current="pagination.current"
            :page-size="pagination.pageSize"
            :page-sizes="pagination.pageSizeOptions"
            :show-jumper="pagination.showJumper"
            @change="changePage"
          />
        </template>
      </stateful-table>
    </div>
    <SchedulingDrawer
      :identity-pod="selectedSchedulingPod"
      :container-name="selectedSchedulingContainer"
      :group-scope="selectedSchedulingGroup"
      :focus-return-target="tableWrap"
      @close="selectedSchedulingPod = null; selectedSchedulingGroup = null"
      @updated="onSchedulingUpdated"
    />
  </div>
</template>

<script setup lang="jsx">
import apiClient from '@/api/client.mjs';
import Toolbar from '@/components/TablePlus/Toolbar.vue';
import FilterPopover from '@/components/TablePlus/FilterPopover.vue';
import ActiveFilterTags from '@/components/TablePlus/ActiveFilterTags.vue';
import TablePagination from '@/components/TablePlus/Pagination.vue';
import StatefulTable from '@/components/TablePlus/StatefulTable.vue';
import EllipsisText from '@/components/EllipsisText.vue';
import { timeParse } from '@/utils';
import { ChevronRightIcon, SearchIcon } from 'tdesign-icons-vue-next';
import { Popup as TPopup } from 'tdesign-vue-next';
import { reactive, ref, computed, defineComponent, onBeforeUnmount, onMounted, toRefs, watch } from 'vue';
import { RouterLink, useRoute, useRouter } from 'vue-router';
import WorkloadTop from './WorkloadTop.vue';
import WorkloadGroupStatus from './components/WorkloadGroupStatus.vue';
import { useI18n } from 'vue-i18n';
import useTableColumnVisibility from '@/hooks/useTableColumnVisibility';
import useTableFilters from '@/hooks/useTableFilters';
import { buildWorkloadDetailLocation, createWorkloadRowKey, formatWorkloadName } from './workload-identity.mjs';
import WorkloadStatus from './WorkloadStatus.vue';
import { getWorkloadStatusOptions } from './workload-status.mjs';
import { createRequestState, isLatestRequest, rejectRequest, REQUEST_STATUS, resolveRequest, startRequest } from '@/hooks/request-state.mjs';
import SchedulingDrawer from './SchedulingDrawer.vue';
import SegmentedControl from '@/components/SegmentedControl/index.vue';
import {
  getAllocationShapeCopy,
  getCoresOnlyReasonKey,
  getShapeUnknownReasonKey,
  isUnreservedSoftSplit,
  resolveAllocatedMemoryMiB,
} from './allocation-display.mjs';
import { getSplitIcon } from '@/components/split-mode.mjs';
import InlineTooltip from '@/components/InlineTooltip.vue';
import MetricHelp from '@/components/MetricHelp.vue';
import { optionCountOf, readOptionCounts } from './option-counts.mjs';
import { buildNodeDetailLocation } from '@/views/nodes/detail-location.mjs';
import {
  buildOptionListWithCounts,
  buildResourcePillData,
  buildWorkloadGroupLocation,
  decodeCardFacetValue,
  encodeCardFacetValue,
  formatCreateTime,
  getActiveAllocated,
  renderResourceSummaryPill,
  resolveCardFacetActiveValue,
  resolveGroupDeviceNodeUid,
  workloadKindIcon,
} from './workload-group-display.mjs';
import { summarizePodRequestsForPill, summarizeRequestForPill } from './workload-topology.mjs';

const { t, locale } = useI18n();
const tableWrap = ref(null);
const summaryRefreshKey = ref(0);
const selectedSchedulingPod = ref(null);
const selectedSchedulingContainer = ref('');
const selectedSchedulingGroup = ref(null);
const viewMode = ref('groups');
const isGroupView = computed(() => viewMode.value === 'groups');
const filters = reactive({
  keyword: '',
  namespace: undefined,
  nodeName: undefined,
  status: '',
  deviceId: undefined,
});
const rawNodes = ref([]);
const rawCards = ref([]);
// Workloads each option would list under the other filters; older backends send no counts.
const namespaceCounts = ref(null);
const nodeCounts = ref(null);
const deviceCounts = ref(null);
const optionCount = (counts, key) => {
  if (!counts) return {};
  const count = optionCountOf(counts, key);
  return { count, countLabel: t('task.workloadCount', { count }, count) };
};
const namespaceFacetOptions = computed(() => {
  const counts = namespaceCounts.value;
  if (isGroupView.value && counts && Object.keys(counts).length > 0) {
    return buildOptionListWithCounts(
      counts,
      filters.namespace,
      t('task.group.allNamespaces'),
    )
      .filter((opt) => opt.value)
      .map((opt) => ({
        value: opt.value,
        label: opt.label,
        count: opt.count,
        countLabel: t('task.workloadCount', { count: opt.count }, opt.count),
      }));
  }
  const names = new Set(
    counts && typeof counts === 'object'
      ? Object.keys(counts).filter((ns) => typeof ns === 'string' && ns.trim())
      : [],
  );
  for (const item of tableData.value) {
    const ns = item?.namespace || item?.namespaceName;
    if (typeof ns === 'string' && ns.trim()) names.add(ns.trim());
  }
  if (typeof filters.namespace === 'string' && filters.namespace.trim()) {
    names.add(filters.namespace.trim());
  }
  return [...names]
    .sort((a, b) => a.localeCompare(b))
    .map((ns) => ({
      value: ns,
      label: ns,
    }));
});
const nodeFacetOptions = computed(() => rawNodes.value.map((node) => ({
  value: node.name,
  label: node.name,
  hints: [node.ip].filter(Boolean),
  ...optionCount(nodeCounts.value, node.name),
})));
const cardFacetOptions = computed(() => {
  // When a node is selected, only offer the cards that live on that node.
  const cards = filters.nodeName
    ? rawCards.value.filter((card) => card.nodeName === filters.nodeName)
    : rawCards.value;
  return cards.map((card) => ({
    value: encodeCardFacetValue(card.nodeName, card.uuid),
    label: card.uuid,
    hints: [card.type, filters.nodeName ? undefined : card.nodeName].filter(Boolean),
    // Server deviceCounts are only node-scoped once the response for the active filters.nodeName
    // has resolved; omit stale counts while in-flight or after a failed refresh.
    ...(filters.nodeName && filters.nodeName === appliedFilters.nodeName
      ? optionCount(deviceCounts.value, card.uuid)
      : {}),
  }));
});
const activeCardFacetValue = computed(() => resolveCardFacetActiveValue(filters.nodeName, filters.deviceId));
const filterFacets = computed(() => [
  {
    key: 'namespace',
    label: t('task.namespace'),
    value: filters.namespace,
    allLabel: t('task.group.allNamespaces'),
    options: namespaceFacetOptions.value,
  },
  {
    key: 'nodeName',
    label: t('task.group.nodeFilterLabel'),
    value: filters.nodeName,
    allLabel: t('task.allNodes'),
    options: nodeFacetOptions.value,
  },
  {
    key: 'deviceId',
    label: t('task.group.deviceFilterLabel'),
    value: activeCardFacetValue.value,
    allLabel: t('task.allCards'),
    options: cardFacetOptions.value,
  },
]);
const filterTags = computed(() => [
  filters.namespace && { key: 'namespace', label: t('task.namespace'), value: filters.namespace },
  filters.nodeName && { key: 'nodeName', label: t('task.group.nodeFilterLabel'), value: filters.nodeName },
  filters.deviceId && { key: 'deviceId', label: t('task.group.deviceFilterLabel'), value: filters.deviceId },
].filter(Boolean));
const onFilterSelect = ({ key, value }) => {
  if (key === 'deviceId') {
    if (!value) {
      filters.deviceId = undefined;
    } else {
      const { nodeName, uuid } = decodeCardFacetValue(value);
      filters.deviceId = uuid || undefined;
      // Preserve the selected card's node scope explicitly so unregistered nodes
      // with identical device IDs never merge into the list or diverge from detail links.
      if (nodeName) {
        filters.nodeName = nodeName;
      }
    }
    applyFilters();
    return;
  }
  filters[key] = value || undefined;
  if (key === 'nodeName') {
    onNodeNameChange();
    return;
  }
  applyFilters();
};
const onSelectNamespace = (ns) => {
  filters.namespace = ns || undefined;
  applyFilters();
};
const removeScopeFilter = (key) => {
  filters[key] = undefined;
  applyFilters();
};
const clearScopeFilters = () => {
  filters.namespace = undefined;
  filters.nodeName = undefined;
  filters.deviceId = undefined;
  applyFilters();
};
const statusCounts = ref(null);
const pendingMatchingGroups = ref(null);
const statusTabOptions = computed(() => {
  const counts = statusCounts.value;
  return [
    { value: '', label: t('task.statusAll'), count: counts ? counts.all ?? 0 : undefined },
    ...[
      ...getWorkloadStatusOptions(t),
      ...(isGroupView.value ? [{ value: 'closed', label: t('task.statusCompleted') }] : []),
    ].map((option) => ({
      ...option,
      count: option.value === 'pending' && isGroupView.value && pendingMatchingGroups.value !== null
        ? pendingMatchingGroups.value
        : (counts ? counts[option.value] ?? 0 : undefined),
      tone: option.value === 'abnormal' ? 'danger' : undefined,
    })),
  ];
});

let filterOptionsController = null;
const fetchFilterOptions = async () => {
  filterOptionsController?.abort();
  const controller = new AbortController();
  filterOptionsController = controller;
  try {
    const requests = [
      apiClient.listNodes({}, { signal: controller.signal }),
      apiClient.listDevices({}, { signal: controller.signal }),
    ];
    const [nodesReply, { list: cardList = [] }] = await Promise.all(requests);
    if (controller.signal.aborted) return;
    const nodeList = Array.isArray(nodesReply?.list) ? nodesReply.list : [];
    rawNodes.value = nodeList
      .filter((item) => item?.name)
      .map((item) => ({ name: item.name, uid: item.uid || '', ip: item.ip }));
    rawCards.value = cardList
      .filter((item) => item?.uuid)
      .map((item) => ({ uuid: item.uuid, nodeName: item.nodeName, nodeUid: item.nodeUid || '', type: item.type }));
  } catch {
    if (controller.signal.aborted) return;
    rawNodes.value = [];
    rawCards.value = [];
  } finally {
    if (filterOptionsController === controller) filterOptionsController = null;
  }
};

const baseColumns = computed(() => [
  {
    title: t('task.group.container'),
    dataIndex: 'name',
    hideTooltip: true,
    render: (workload) => {
      const { name, appName, podUid, namespace, namespaceName, request: resourceRequest, scheduling, containerKind } = workload;
      const to = buildWorkloadDetailLocation({ podUid, name });
      const workloadPodName = appName || '--';
      const workloadContainerName = name || '--';
      const workloadNamespace = namespace || namespaceName || '--';
      const workloadName = formatWorkloadName({ appName, name });
      const identityLabel = (
        <span class="workload-identity-label">
          {workloadPodName !== workloadContainerName && (
            <>
              <span class="workload-pod-name">
                <EllipsisText text={workloadPodName} mode="middle" tooltip="always" />
              </span>
              <span class="workload-identity-separator" aria-hidden="true">/</span>
            </>
          )}
          <span class="workload-container-name">
            <EllipsisText text={workloadContainerName} mode="end" tooltip="overflow" />
          </span>
        </span>
      );
      const containerKindBadge = ['init', 'sidecar'].includes(containerKind) ? (
        <span class="workload-container-kind">{t(`scheduling.containerKind.${containerKind}`)}</span>
      ) : null;
      return (
        <span class="vgpu-table-name-cell">
          <span class="task-name-icon-card vgpu-table-name-icon-card">
            <svg-icon icon="task-name" style={{ fontSize: '20px' }} />
          </span>
          <span class="task-name-text-wrap vgpu-table-name-text-wrap">
            <span class="workload-identity">
              {scheduling && (resourceRequest || scheduling.stage === 'allocation_failed' || scheduling.bindPhase === 'failed') ? (
                <button
                  type="button"
                  class="workload-identity-primary vgpu-resource-link workload-identity-button"
                  aria-label={workloadName}
                  aria-haspopup="dialog"
                  onClick={() => { selectedSchedulingGroup.value = null; selectedSchedulingContainer.value = name; selectedSchedulingPod.value = scheduling; }}
                >
                  {identityLabel}
                  {containerKindBadge}
                </button>
              ) : to ? (
                <RouterLink class="workload-identity-primary vgpu-resource-link" to={to} aria-label={workloadName}>
                  {identityLabel}
                  {containerKindBadge}
                </RouterLink>
              ) : (
                <span class="workload-identity-primary">
                  {identityLabel}
                  {containerKindBadge}
                </span>
              )}
              <span class="workload-namespace-line">
                <span class="workload-namespace-label">{t('task.namespace')}:</span>
                <span class="task-namespace-text">
                  <EllipsisText text={workloadNamespace} mode="end" tooltip="overflow" />
                </span>
              </span>
            </span>
          </span>
        </span>
      );
    },
  },
  {
    title: t('task.status'),
    dataIndex: 'status',
    render: (workload) => (
      <WorkloadStatus
        workload={workload}
        showInlinePendingReason
        clickablePending
        onOpenScheduling={(scheduling) => {
          selectedSchedulingGroup.value = null;
          selectedSchedulingContainer.value = workload.name || '';
          selectedSchedulingPod.value = scheduling;
        }}
      />
    ),
  },
  {
    title: t('task.resourceConfiguration'),
    dataIndex: 'deviceIds',
    render: (row) => {
      const { deviceIds, allocatedCores, allocatedCoresKnown, request: resourceRequest } = row;
      const ids = Array.isArray(deviceIds) ? deviceIds : [];
      const coresReasonKey = resourceRequest ? '' : getCoresOnlyReasonKey(row);
      const helpNode = coresReasonKey ? (
        <MetricHelp description={t(coresReasonKey)} helpLabel={t('task.allocation.reasonLabel')} />
      ) : null;
      if (resourceRequest) {
        const req = summarizeRequestForPill(resourceRequest);
        return renderResourceSummaryPill(buildResourcePillData({ requested: true, ...req }, t));
      }
      const pill = buildResourcePillData({
        requested: false,
        cardCount: ids.length || null,
        compute: isUnreservedSoftSplit(row)
          ? null
          : (allocatedCoresKnown !== false ? allocatedCores : null),
        computeUnlimited: isUnreservedSoftSplit(row),
        memoryMiB: resolveAllocatedMemoryMiB(row),
      }, t);
      return renderResourceSummaryPill(pill, { helpNode });
    },
  },
  {
    title: t('task.allocation.label'),
    dataIndex: 'allocationShape',
    width: 180,
    render: (row) => {
      const copy = row.request ? undefined : getAllocationShapeCopy(row);
      if (!copy) return <span>--</span>;
      const icon = getSplitIcon(row.allocationShape);
      const reasonKey = getShapeUnknownReasonKey(row);
      return (
        <span class="task-split-cell">
          <span class="task-split-cell-icon" aria-hidden="true">{icon ? <svg-icon icon={icon} /> : null}</span>
          <span>{t(copy.key, copy.params)}</span>
          {reasonKey ? (
            <MetricHelp description={t(reasonKey)} helpLabel={t('task.allocation.shapeReasonLabel')} />
          ) : null}
        </span>
      );
    },
  },
  {
    title: t('task.createTime'),
    dataIndex: 'createTime',
    render: ({ createTime }) => <span class="workload-time-cell">{timeParse(createTime)}</span>,
  },

]);
const WorkloadNodesCell = defineComponent({
  name: 'WorkloadNodesCell',
  props: {
    nodes: { type: Array, default: () => [] },
  },
  setup(props) {
    const open = ref(false);
    const pinned = ref(false);
    const popoverWrapRef = ref(null);
    const triggerRef = ref(null);

    const onTriggerClick = () => {
      if (open.value && pinned.value) {
        pinned.value = false;
        open.value = false;
        return;
      }
      pinned.value = true;
      open.value = true;
    };

    const onPopupVisibleChange = (nextVisible, context) => {
      if (nextVisible) {
        open.value = true;
        return;
      }
      if (context?.trigger === 'document') {
        pinned.value = false;
        open.value = false;
        return;
      }
      if (pinned.value || popoverWrapRef.value?.contains(document.activeElement)) {
        return;
      }
      open.value = false;
    };

    const onPopoverKeydown = (e) => {
      if (e.key === 'Escape' && open.value) {
        e.preventDefault();
        e.stopPropagation();
        pinned.value = false;
        open.value = false;
        triggerRef.value?.focus?.({ preventScroll: true });
      }
    };

    const onPopoverFocusout = (e) => {
      if (!open.value) return;
      const nextTarget = e.relatedTarget;
      if (nextTarget && !popoverWrapRef.value?.contains(nextTarget)) {
        pinned.value = false;
        open.value = false;
      }
    };

    return () => {
      const list = (props.nodes || []).filter((node) => node?.name);
      if (!list.length) return <span class="workload-group-muted">--</span>;
      const first = list[0];
      const firstTo = buildNodeDetailLocation({ uid: first.uid, nodeName: first.name });
      if (list.length === 1) {
        const label = <EllipsisText text={first.name} mode="end" tooltip="overflow" />;
        return firstTo
          ? <RouterLink class="vgpu-resource-link workload-node-link" to={firstTo}><span class="workload-link-text">{label}</span></RouterLink>
          : <span class="workload-node-link"><span class="workload-link-text">{label}</span></span>;
      }
      const primaryLabel = <EllipsisText text={first.name} mode="end" tooltip="overflow" />;
      return (
        <span class="workload-nodes-cell">
          {firstTo
            ? <RouterLink class="workload-node-primary" to={firstTo}>{primaryLabel}</RouterLink>
            : <span class="workload-node-primary">{primaryLabel}</span>}
          <span
            ref={popoverWrapRef}
            class="workload-nodes-popover"
            onKeydown={onPopoverKeydown}
            onFocusout={onPopoverFocusout}
          >
            <TPopup
              visible={open.value}
              trigger="hover"
              delay={[80, 160]}
              placement="bottom-left"
              attach={() => popoverWrapRef.value}
              popperOptions={{ strategy: 'fixed' }}
              destroy-on-close
              overlay-inner-class-name="workload-nodes-surface"
              onVisibleChange={onPopupVisibleChange}
              v-slots={{
                content: () => (
                  <ul class="workload-nodes-popup__list">
                    {list.map((node) => {
                      const to = buildNodeDetailLocation({ uid: node.uid, nodeName: node.name });
                      return (
                        <li key={node.uid || node.name}>
                          {to
                            ? (
                              <RouterLink class="workload-nodes-popup__item workload-nodes-popup__item--link" to={to}>
                                <span>{node.name}</span>
                                <ChevronRightIcon class="workload-nodes-popup__chevron" aria-hidden="true" />
                              </RouterLink>
                            )
                            : <span class="workload-nodes-popup__item">{node.name}</span>}
                        </li>
                      );
                    })}
                  </ul>
                ),
              }}
            >
              <button
                ref={triggerRef}
                type="button"
                class="workload-node-more"
                aria-label={t('task.group.nodeCount', { count: list.length }, list.length)}
                aria-expanded={String(open.value)}
                aria-haspopup="true"
                onClick={onTriggerClick}
              >
                +{list.length - 1}
              </button>
            </TPopup>
          </span>
        </span>
      );
    };
  },
});
const nodeCell = (nodes = []) => <WorkloadNodesCell nodes={nodes} />;
const groupColumns = computed(() => [
  {
    key: 'group_owner',
    title: t('task.workload'),
    dataIndex: 'owner',
    hideTooltip: true,
    render: (group) => {
      const owner = group?.owner || {};
      const nodeUid = resolveGroupDeviceNodeUid(group, {
        deviceId: appliedFilters.deviceId,
        nodeName: appliedFilters.nodeName,
        rawCards: rawCards.value,
        rawNodes: rawNodes.value,
      });
      const to = buildWorkloadGroupLocation(group, { deviceId: appliedFilters.deviceId, nodeUid });
      const name = <EllipsisText text={owner.name || '--'} mode="end" tooltip="overflow" />;
      return (
        <span class="vgpu-table-name-cell">
          <span class="task-name-icon-card vgpu-table-name-icon-card">
            <svg-icon icon={workloadKindIcon(owner)} style={{ fontSize: '20px' }} />
          </span>
          <span class="task-name-text-wrap vgpu-table-name-text-wrap">
            <span class="workload-identity">
              {to
                ? <RouterLink class="workload-identity-primary vgpu-resource-link workload-group-name" to={to}>{name}</RouterLink>
                : <span class="workload-identity-primary workload-group-name">{name}</span>}
              <span class="workload-group-meta">{owner.kind || 'Pod'} / {group?.namespace || '--'}</span>
            </span>
          </span>
        </span>
      );
    },
  },
  {
    key: 'group_status',
    title: t('task.status'),
    dataIndex: 'status',
    render: (group) => (
      <WorkloadGroupStatus
        summary={group}
        clickablePending
        onOpenScheduling={(pod) => {
          selectedSchedulingContainer.value = '';
          selectedSchedulingGroup.value = Number(group?.pendingPods || 0) > 1
            ? { name: group?.owner?.name || pod?.name || '', pendingCount: Number(group.pendingPods), to: buildWorkloadGroupLocation(group) }
            : null;
          selectedSchedulingPod.value = pod;
        }}
      />
    ),
  },
  {
    key: 'group_allocated',
    title: t('task.resourceConfiguration'),
    dataIndex: 'allocated',
    render: (group) => {
      const totals = getActiveAllocated(group, { deviceId: appliedFilters.deviceId });
      if (!totals?.hasAllocation) {
        if (totals?.hasUnconfirmed) {
          return <span class="workload-group-muted">{t('task.group.allocationUnconfirmed')}</span>;
        }
        if (!appliedFilters.deviceId && Number(group?.pods || 0) === 1 && group?.scheduling?.requests?.length) {
          const req = summarizePodRequestsForPill(group.scheduling.requests);
          if (req) {
            return renderResourceSummaryPill(buildResourcePillData({ requested: true, ...req }, t));
          }
        }
        return <span class="workload-group-muted">{t('task.group.noAllocation')}</span>;
      }
      const pill = buildResourcePillData({
        requested: false,
        cardCount: totals.cardCount,
        compute: totals.coresKnown && totals.computeCores != null ? Number(totals.computeCores) : null,
        memoryMiB: totals.memoryMib,
        pendingPods: !appliedFilters.deviceId ? Number(group?.pendingPods || 0) : 0,
        unconfirmed: Boolean(totals.hasUnconfirmed),
      }, t);
      const pillNode = renderResourceSummaryPill(pill);
      if (totals.hasUnconfirmed) {
        return <InlineTooltip content={t('task.group.allocationUnconfirmedPartialTooltip')}>{pillNode}</InlineTooltip>;
      }
      return pillNode;
    },
  },
  {
    key: 'group_nodes',
    title: t('task.group.nodes'),
    dataIndex: 'nodes',
    hideTooltip: true,
    render: (group) => nodeCell(group?.nodes),
  },
  {
    key: 'group_created',
    title: t('task.createTime'),
    dataIndex: 'createTime',
    render: (group) => <span class="workload-time-cell">{formatCreateTime(group?.createTime)}</span>,
  },
]);
const activeColumns = computed(() => (isGroupView.value ? groupColumns.value : baseColumns.value));
const { eyeColumnKeys, columnOptions, visibleColumns } = useTableColumnVisibility(activeColumns);

const tableState = reactive(createRequestState([]));
const pagination = reactive({ total: 0, current: 1, pageSize: 10, pageSizeOptions: [10, 20, 50, 100], showJumper: false });

// Keep filters and page in the address so Back restores them.
const route = useRoute();
const router = useRouter();
const listPath = route.path;
const ROUTE_STATUSES = ['pending', 'waiting', 'success', 'abnormal', 'closed'];
const isRouteStatusAllowed = (status, view) => (
  ROUTE_STATUSES.includes(status) && (view === 'groups' || status !== 'closed')
);
const DEFAULT_PAGE_SIZE = 10;
const firstQueryValue = (value) => (Array.isArray(value) ? value[0] : value);
const queryText = (query, key) => {
  const value = firstQueryValue(query?.[key]);
  return typeof value === 'string' ? value : '';
};
const sameQuery = (left = {}, right = {}) => [...new Set([...Object.keys(left), ...Object.keys(right)])]
  .every((key) => queryText(left, key) === queryText(right, key));
let lastRouteQuery = { ...route.query };
const resetTableForViewChange = () => {
  tableState.data = [];
  tableState.hasResolved = false;
  tableState.status = REQUEST_STATUS.LOADING;
  tableState.refreshing = false;
  tableState.refreshError = false;
  pagination.total = 0;
  statusCounts.value = null;
  pendingMatchingGroups.value = null;
  namespaceCounts.value = null;
  nodeCounts.value = null;
  deviceCounts.value = null;
};
const setViewMode = (nextView) => {
  if (nextView === viewMode.value) return false;
  viewMode.value = nextView;
  resetTableForViewChange();
  return true;
};
const applyRouteQuery = (query) => {
  const status = queryText(query, 'status');
  const view = queryText(query, 'view');
  const page = Number(queryText(query, 'page'));
  const pageSize = Number(queryText(query, 'pageSize'));
  const nextView = view === 'containers' ? 'containers' : 'groups';
  setViewMode(nextView);
  // Older links used ?name= for the Pod or container name.
  filters.keyword = queryText(query, 'q') || queryText(query, 'name');
  filters.namespace = queryText(query, 'namespace') || undefined;
  filters.nodeName = queryText(query, 'nodeName') || undefined;
  filters.deviceId = queryText(query, 'deviceId') || undefined;
  filters.status = isRouteStatusAllowed(status, nextView) ? status : '';
  pagination.current = Number.isInteger(page) && page > 0 ? page : 1;
  pagination.pageSize = pagination.pageSizeOptions.includes(pageSize) ? pageSize : DEFAULT_PAGE_SIZE;
};
const syncRouteQuery = () => {
  if (route.path !== listPath) return;
  const keyword = typeof filters.keyword === 'string' ? filters.keyword.trim() : '';
  const query = {
    ...(viewMode.value === 'containers' ? { view: 'containers' } : {}),
    ...(filters.status ? { status: filters.status } : {}),
    ...(filters.namespace ? { namespace: filters.namespace } : {}),
    ...(filters.nodeName ? { nodeName: filters.nodeName } : {}),
    ...(filters.deviceId ? { deviceId: filters.deviceId } : {}),
    ...(keyword ? { q: keyword } : {}),
    ...(pagination.current > 1 ? { page: String(pagination.current) } : {}),
    ...(pagination.pageSize !== DEFAULT_PAGE_SIZE ? { pageSize: String(pagination.pageSize) } : {}),
  };
  lastRouteQuery = query;
  if (!sameQuery(query, route.query)) router.replace({ query }).catch(() => {});
};
const displayedFiltered = ref(false);
const appliedFilters = reactive({
  deviceId: undefined,
  nodeName: undefined,
});
const clearFilters = () => {
  filters.keyword = '';
  filters.namespace = undefined;
  filters.nodeName = undefined;
  filters.deviceId = undefined;
  filters.status = '';
  applyFilters();
};
let tableController = null;
let submittedKeyword = '';
const applyTablePageResult = async ({
  result,
  requestId,
  hasResolved,
  filtered,
  queryContext,
  rowKeyOf,
  invalidMessage,
  includeNamespaceCounts = false,
}) => {
  const total = Number(result?.total ?? 0);
  if (!Array.isArray(result?.items) || !Number.isInteger(total) || total < 0) {
    rejectRequest(tableState, new TypeError(invalidMessage), {
      requestId,
      hasResolved,
      status: REQUEST_STATUS.INVALID,
    });
    return;
  }
  pagination.total = total;
  // Older backends omit status counts; the filter then shows labels only.
  const counts = result?.statusCounts;
  statusCounts.value = counts && typeof counts === 'object' && Object.values(counts).every(Number.isInteger) ? counts : null;
  pendingMatchingGroups.value = includeNamespaceCounts && Number.isInteger(result?.pendingMatchingGroups) && result.pendingMatchingGroups >= 0
    ? result.pendingMatchingGroups
    : null;
  namespaceCounts.value = includeNamespaceCounts ? readOptionCounts(result?.namespaceCounts) : null;
  nodeCounts.value = readOptionCounts(result?.nodeCounts);
  deviceCounts.value = readOptionCounts(result?.deviceCounts);
  const lastPage = Math.max(1, Math.ceil(pagination.total / pagination.pageSize));
  if (pagination.current > lastPage) {
    pagination.current = lastPage;
    await fetchTableData();
    return;
  }
  displayedFiltered.value = filtered;
  appliedFilters.deviceId = queryContext?.deviceId;
  appliedFilters.nodeName = queryContext?.nodeName;
  resolveRequest(tableState, {
    requestId,
    data: result.items.map((item) => ({
      ...item,
      workloadRowKey: rowKeyOf(item),
    })),
  });
};

const fetchTableData = async () => {
  cancelKeywordTimer();
  submittedKeyword = getTrimValue(filters.keyword);
  syncRouteQuery();
  const hasResolved = tableState.hasResolved && tableState.status === REQUEST_STATUS.READY;
  const requestId = startRequest(tableState, { hasResolved });
  tableController?.abort();
  const controller = new AbortController();
  tableController = controller;
  const filtered = Boolean(
    submittedKeyword
    || filters.namespace
    || filters.nodeName
    || filters.deviceId
    || filters.status
  );
  const sharedQuery = {
    ...(submittedKeyword ? { keyword: submittedKeyword } : {}),
    ...(filters.namespace ? { namespace: filters.namespace } : {}),
    ...(filters.nodeName ? { nodeName: filters.nodeName } : {}),
    ...(filters.status ? { status: filters.status } : {}),
    ...(filters.deviceId ? { deviceId: filters.deviceId } : {}),
    page: pagination.current,
    pageSize: pagination.pageSize,
  };
  try {
    if (isGroupView.value) {
      const result = await apiClient.listWorkloadGroups(sharedQuery, { signal: controller.signal });
      if (controller.signal.aborted || !isLatestRequest(tableState, requestId)) return;
      await applyTablePageResult({
        result,
        requestId,
        hasResolved,
        filtered,
        queryContext: { deviceId: sharedQuery.deviceId, nodeName: sharedQuery.nodeName },
        includeNamespaceCounts: true,
        invalidMessage: 'Expected workload group items and a nonnegative total',
        rowKeyOf: (item) => item?.owner?.uid || `${item?.namespace || ''}/${item?.owner?.kind || 'Pod'}/${item?.owner?.name || ''}`,
      });
      return;
    }

    const namespaceQuery = {
      ...(submittedKeyword ? { keyword: submittedKeyword } : {}),
      ...(filters.nodeName ? { nodeName: filters.nodeName } : {}),
      ...(filters.deviceId ? { deviceId: filters.deviceId } : {}),
      page: 1,
      pageSize: 1,
    };
    const [result, groupNamespaceReply] = await Promise.all([
      apiClient.listContainers(sharedQuery, { signal: controller.signal }),
      apiClient.listWorkloadGroups(namespaceQuery, { signal: controller.signal }).catch(() => null),
    ]);
    if (controller.signal.aborted || !isLatestRequest(tableState, requestId)) return;
    const containerNamespaceCounts = readOptionCounts(groupNamespaceReply?.namespaceCounts);
    await applyTablePageResult({
      result,
      requestId,
      hasResolved,
      filtered,
      queryContext: { deviceId: sharedQuery.deviceId, nodeName: sharedQuery.nodeName },
      invalidMessage: 'Expected workload items and a nonnegative total',
      rowKeyOf: (item) => `${createWorkloadRowKey(item)}/${item.containerKind || 'regular'}`,
    });
    if (controller.signal.aborted || !isLatestRequest(tableState, requestId)) return;
    namespaceCounts.value = containerNamespaceCounts;
  } catch (error) {
    if (controller.signal.aborted || !isLatestRequest(tableState, requestId)) return;
    rejectRequest(tableState, error, { requestId, hasResolved });
  } finally {
    if (tableController === controller) tableController = null;
  }
};
const {
  data: tableData,
  refreshError: tableRefreshError,
  refreshing: tableRefreshing,
  status: tableStatus,
} = toRefs(tableState);
const resetToFirstPage = () => { pagination.current = 1; };
const changePage = ({ current, pageSize }) => {
  pagination.current = pageSize === pagination.pageSize ? current : 1;
  pagination.pageSize = pageSize;
  fetchTableData();
};
const onSchedulingUpdated = (pod) => {
  if (pod.nodeName || ['bound', 'terminating', 'finished'].includes(pod.stage)) {
    if (tableData.value.some((item) => (item.pending && item.podUid === pod.uid) || item.scheduling?.uid === pod.uid)) fetchTableData();
    return;
  }
  tableData.value = tableData.value.map((item) => {
    if (item.pending && item.podUid === pod.uid) return { ...item, scheduling: pod };
    if (item.scheduling?.uid === pod.uid) return { ...item, scheduling: pod };
    return item;
  });
};
const { getTrimValue, applyFilters, refreshTable } = useTableFilters({
  fetchTableData,
  resetBeforeApply: resetToFirstPage,
});
const onRefreshAll = () => {
  summaryRefreshKey.value += 1;
  fetchFilterOptions();
  refreshTable();
};
const toggleContainerView = () => {
  setViewMode(isGroupView.value ? 'containers' : 'groups');
  if (!isRouteStatusAllowed(filters.status, viewMode.value)) {
    filters.status = '';
  }
  applyFilters();
};
// Typing waits briefly before searching; Enter and clearing search at once, and IME composition does not search.
const KEYWORD_DELAY = 250;
let keywordTimer;
const composingKeyword = ref(false);
function cancelKeywordTimer() {
  clearTimeout(keywordTimer);
  keywordTimer = undefined;
}
const submitKeyword = () => {
  cancelKeywordTimer();
  if (!composingKeyword.value && getTrimValue(filters.keyword) !== submittedKeyword) applyFilters();
};
// A pause queued before composition must not search the text being composed.
const onKeywordCompositionStart = () => {
  composingKeyword.value = true;
  cancelKeywordTimer();
};
const onKeywordEnter = (_, { e } = {}) => {
  if (!composingKeyword.value && !e?.isComposing) submitKeyword();
};
const scheduleKeyword = () => {
  cancelKeywordTimer();
  if (composingKeyword.value || getTrimValue(filters.keyword) === submittedKeyword) return;
  keywordTimer = setTimeout(submitKeyword, KEYWORD_DELAY);
};
const onKeywordCompositionEnd = () => {
  composingKeyword.value = false;
  scheduleKeyword();
};
watch(() => filters.keyword, scheduleKeyword);
const onNodeNameChange = () => {
  // The card dropdown is scoped to the selected node; drop a previously chosen
  // card if it doesn't belong to that node so the table isn't filtered by an
  // out-of-scope device.
  if (filters.nodeName && filters.deviceId) {
    const stillValid = rawCards.value.some(
      (card) => card.nodeName === filters.nodeName && card.uuid === filters.deviceId,
    );
    if (!stillValid) {
      filters.deviceId = undefined;
    }
  }
  applyFilters();
};

onMounted(() => {
  fetchFilterOptions();
});
onBeforeUnmount(() => {
  cancelKeywordTimer();
  tableState.requestId += 1;
  tableController?.abort();
  tableController = null;
  filterOptionsController?.abort();
  filterOptionsController = null;
});

applyRouteQuery(route.query);
fetchTableData();
// Links to this page, such as the sidebar entry, reset the filters.
watch(() => route.query, (query) => {
  if (route.path !== listPath || sameQuery(query, lastRouteQuery)) return;
  applyRouteQuery(query);
  fetchTableData();
});
</script>

<style scoped lang="scss">
:deep(.task-split-cell) {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}

// A fixed slot keeps the text aligned when a shape has no icon.
:deep(.task-split-cell-icon) {
  display: inline-flex;
  width: 18px;
  height: 18px;
  flex-shrink: 0;

  svg {
    width: 100%;
    height: 100%;
  }
}

.task-admin-top-wrap {
  display: flex;
  flex-direction: column;

  :deep(.home-block) {
    margin-bottom: 0;
  }
}

.task-admin-table-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;

  :deep(.workload-table) {
    margin-top: 8px;
  }
}

:deep(.workload-time-cell) {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}

:deep(.task-name-icon-card) {
  user-select: none;
}

:deep(.task-name-text-wrap) {
  flex: 1;
}

:deep(.workload-identity) {
  display: flex;
  flex-direction: column;
  gap: 4px;
  width: 100%;
  min-width: 0;
}

:deep(.workload-identity-primary) {
  display: flex;
  width: 100%;
  min-width: 0;
  line-height: 20px;
}

:deep(.workload-identity-primary.vgpu-resource-link) {
  align-self: flex-start;
  width: auto;
  max-width: 100%;
  font-weight: 500;
}

:deep(.workload-identity-button) {
  padding: 0;
  border: 0;
  background: transparent;
  font-family: inherit;
  font-size: inherit;
  text-align: left;
  cursor: pointer;
}

:deep(.workload-identity-label) {
  position: relative;
  display: inline-flex;
  flex: 0 1 auto;
  align-items: baseline;
  gap: 6px;
  max-width: 100%;
  min-width: 0;
  line-height: inherit;
}

:deep(.workload-pod-name) {
  display: flex;
  flex: 0 1 auto;
  min-width: 0;
  max-width: 240px;
  overflow: hidden;
  line-height: inherit;
}

:deep(.workload-identity-separator) {
  flex: 0 0 auto;
  color: inherit;
  line-height: inherit;
}

:deep(.workload-container-name) {
  display: flex;
  flex: 0 0 auto;
  min-width: 0;
  max-width: 240px;
  overflow: hidden;
  line-height: inherit;
}

:deep(.workload-container-kind) {
  order: 1;
  flex: 0 0 auto;
  align-self: center;
  padding: 0 4px;
  margin-left: 6px;
  border-radius: 3px;
  background: #e4ebf1;
  color: #697886;
  font-size: 11px;
  font-weight: 400;
  line-height: 18px;
  white-space: nowrap;
}

:deep(.workload-identity-label::after) {
  position: absolute;
  right: 0;
  bottom: 0;
  left: 0;
  height: 1px;
  background: var(--resource-link-underline, transparent);
  content: '';
  pointer-events: none;
}

:deep(.workload-namespace-line) {
  display: flex;
  align-items: baseline;
  gap: 4px;
  min-width: 0;
  font-size: 12px;
  line-height: 16px;
}

:deep(.workload-namespace-label) {
  flex: 0 0 auto;
  color: #939ea9;
  line-height: inherit;
  white-space: nowrap;
}

:deep(.task-namespace-text) {
  display: flex;
  align-items: baseline;
  min-width: 0;
  overflow: hidden;
  color: #939ea9;
  line-height: inherit;
}

.workload-filters > .workload-search {
  flex: 1 1 130px;
  min-width: 130px;
  max-width: 240px;
}

.workload-status-filter :deep(.segmented-control__option) {
  padding-inline: 8px;
}

.workload-view-switch {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 36px;
  padding: 0 8px 0 10px;
  border: 1px solid #e4ebf1;
  border-radius: 6px;
  background: #fff;
  color: #324558;
  font: var(--td-font-body-medium);
  white-space: nowrap;
  cursor: pointer;
  transition: border-color 140ms ease, color 140ms ease;

  &:hover {
    border-color: #cbd5e1;
    color: #1d2b3a;
  }

  &.is-checked {
    color: #1d2b3a;

    .workload-view-switch__track {
      background: var(--td-brand-color, #2563eb);
    }

    .workload-view-switch__thumb {
      transform: translateX(12px);
    }
  }

  &:focus {
    outline: none;
  }

  &:focus-visible {
    border-color: var(--td-brand-color, #2563eb);
    box-shadow: 0 0 0 2px rgb(37 99 235 / 22%);
  }

  &__label {
    line-height: 1;
  }

  &__track {
    position: relative;
    display: inline-flex;
    flex: none;
    align-items: center;
    width: 28px;
    height: 16px;
    padding: 2px;
    border-radius: 999px;
    background: #cbd5e1;
    transition: background-color 160ms ease;
  }

  &__thumb {
    width: 12px;
    height: 12px;
    border-radius: 50%;
    background: #fff;
    box-shadow: 0 1px 2px rgb(15 23 42 / 22%);
    transition: transform 160ms ease;
  }
}

:deep(.workload-group-name) {
  display: flex;
  max-width: 100%;
  font-weight: 500;
}

:deep(.workload-group-name.vgpu-resource-link .ellipsis-text),
:deep(.vgpu-resource-link .workload-link-text) {
  text-decoration: underline;
  text-decoration-color: var(--resource-link-underline);
  text-underline-offset: 3px;
}

:deep(.workload-group-meta) {
  color: #939ea9;
  font-size: 12px;
  line-height: 16px;
  white-space: nowrap;
}

:deep(.workload-group-muted) {
  color: #939ea9;
}

:deep(.workload-node-link) {
  display: inline-flex;
  align-items: last baseline;
  min-width: 0;
  max-width: 220px;
  white-space: nowrap;

  .workload-link-text {
    display: flex;
    flex: 0 1 auto;
    min-width: 0;
    max-width: 100%;
  }
}

:deep(.workload-nodes-cell) {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  max-width: 220px;
  white-space: nowrap;
}

:deep(.workload-nodes-popover) {
  display: inline-flex;
  flex: none;
  align-items: center;
}

:deep(.workload-node-primary) {
  display: inline-flex;
  flex: 0 1 auto;
  min-width: 0;
  max-width: 100%;
  color: #324558;
  white-space: nowrap;
  text-decoration: none;
  transition: color 140ms ease;

  &:hover,
  &:focus-visible {
    color: var(--td-brand-color, #2563eb);

    :deep(.ellipsis-text) {
      text-decoration: underline;
      text-underline-offset: 3px;
    }
  }
}

:deep(.workload-node-more) {
  display: inline-flex;
  flex: none;
  align-items: center;
  justify-content: center;
  height: 18px;
  padding: 0 6px;
  border: 0;
  border-radius: 4px;
  background: #eef2f6;
  color: #697886;
  font-family: -apple-system, BlinkMacSystemFont, 'SF Pro Text', Inter, sans-serif;
  font-size: 11px;
  font-weight: 500;
  line-height: 1;
  font-variant-numeric: tabular-nums;
  cursor: pointer;
  transition: background-color 140ms ease, color 140ms ease;

  &:hover,
  &:focus-visible {
    background: #e0ecff;
    color: var(--td-brand-color, #2563eb);
  }

  &:focus {
    outline: none;
  }

  &:focus-visible {
    box-shadow: 0 0 0 2px rgb(37 99 235 / 22%);
  }
}

:global(.t-popup__content.workload-nodes-surface) {
  border: 1px solid #e4ebf1;
  border-radius: 8px;
  padding: 4px;
  background: #fff;
  box-shadow: 0 4px 16px rgb(32 48 64 / 10%);
}

:global(.workload-nodes-popup__list) {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 148px;
  max-width: min(360px, calc(100vw - 32px));
  max-height: 210px;
  margin: 0;
  padding: 0;
  overflow-y: auto;
  list-style: none;
  white-space: normal;
}

:global(.workload-nodes-popup__item) {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  width: 100%;
  box-sizing: border-box;
  padding: 5px 8px;
  border-radius: 5px;
  background: transparent;
  color: #324558;
  font-size: 13px;
  line-height: 20px;
  white-space: normal;
  overflow-wrap: anywhere;
  text-decoration: none;
  transition: background-color 120ms ease, color 120ms ease;
}

:global(.workload-nodes-popup__item > span) {
  min-width: 0;
  overflow-wrap: anywhere;
}

:global(a.workload-nodes-popup__item--link:hover),
:global(a.workload-nodes-popup__item--link:focus-visible) {
  background: #f5f7fa;
  color: var(--td-brand-color, #2563eb);
}

:global(.workload-nodes-popup__chevron) {
  flex: none;
  color: var(--td-brand-color, #2563eb);
  font-size: 13px;
  opacity: 0;
  transition: opacity 120ms ease;
}

:global(a.workload-nodes-popup__item--link:hover .workload-nodes-popup__chevron),
:global(a.workload-nodes-popup__item--link:focus-visible .workload-nodes-popup__chevron) {
  opacity: 1;
}

</style>
