<template>
  <div class="node-admin-page vgpu-admin-page">
    <div class="vgpu-admin-page-title">{{ $t('node.title') }}</div>

    <div class="node-admin-top-wrap">
      <preview-bar
        :handle-click="handleClick"
        :model-distribution="vendorDistribution"
        :center-total="vendorNodeCount"
        :rankings="rankings"
        :ranking-status="tableStatus"
      />
    </div>

    <div class="node-admin-table-wrap">
      <toolbar
        v-model="eyeColumnKeys"
        :column-options="columnOptions"
        :refreshing="tableRefreshing"
        @refresh="refreshTable"
      >
        <div class="inventory-list-filters">
          <SegmentedControl
            v-model="filters.schedulingEligibility"
            :options="statusOptions"
            :aria-label="$t('dashboard.nodeStatus')"
          />
          <t-input
            v-model="filters.keyword"
            class="list-keyword-search inventory-filter-search"
            clearable
            :placeholder="$t('node.searchKeyword')"
            :aria-label="$t('node.searchKeyword')"
          >
            <template #prefix-icon>
              <search-icon aria-hidden="true" />
            </template>
          </t-input>
          <FilterPopover :facets="filterFacets" @select="onFilterSelect" @clear="clearScopeFilters" />
        </div>
      </toolbar>
      <ActiveFilterTags :tags="filterTags" @remove="removeScopeFilter" @clear="clearScopeFilters" />
      <stateful-table
        :status="tableStatus"
        :refreshing="tableRefreshing"
        :refresh-error="tableRefreshError"
        :has-rows="visibleNodes.length > 0"
        :filtered="filtered"
        :column-count="visibleColumns.length"
        :columns="visibleColumns"
        table-layout="auto"
        @retry="refreshTable"
        @clear-filters="clearFilters"
      >
        <t-table
          :key="locale"
          row-key="uid"
          class="node-table vgpu-table-skin"
          :data="pagedNodes"
          :columns="visibleColumns"
          table-layout="auto"
        />
        <template #footer>
          <table-pagination
            :total="pagination.total"
            :current="pagination.current"
            :page-size="pagination.pageSize"
            :page-sizes="pagination.pageSizeOptions"
            @change="handlePageChange"
          />
        </template>
      </stateful-table>
    </div>
  </div>
</template>

<script setup lang="jsx">
import apiClient from '@/api/client.mjs';
import { useRouter, useRoute } from 'vue-router';
import PreviewBar from '@/components/previewBar.vue';
import AllocationRing from '@/components/AllocationRing.vue';
import VendorMark from '@/components/VendorMark.vue';
import EllipsisText from '@/components/EllipsisText.vue';
import MetricHelp from '@/components/MetricHelp.vue';
import AllocationSortHeader from '@/components/AllocationSortHeader.vue';
import { nextAllocationSort, sortByAllocationValue } from '@/components/allocation-sort.mjs';
import SegmentedControl from '@/components/SegmentedControl/index.vue';
import Toolbar from '@/components/TablePlus/Toolbar.vue';
import FilterPopover from '@/components/TablePlus/FilterPopover.vue';
import ActiveFilterTags from '@/components/TablePlus/ActiveFilterTags.vue';
import StatefulTable from '@/components/TablePlus/StatefulTable.vue';
import TablePagination from '@/components/TablePlus/Pagination.vue';
import TextPlus from '@/components/TextPlus.vue';
import { buildNodeDetailLocation } from './detail-location.mjs';
import { getAllocatedTotalText } from '@/views/accelerators/allocation-percent.mjs';
import { MessagePlugin } from 'tdesign-vue-next';
import { SearchIcon } from 'tdesign-icons-vue-next';
import { computed, reactive, ref, onMounted, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import useTableColumnVisibility from '@/hooks/useTableColumnVisibility';
import useLocalPagination from '@/hooks/useLocalPagination';
import { readQuery, sameQuery, writeQuery } from '@/hooks/route-filters.mjs';
import { matchesKeywords, parseKeywords } from '@/utils/keyword-search.mjs';
import useFetchList from '@/hooks/useFetchList';
import { REQUEST_STATUS } from '@/hooks/request-state.mjs';
import {
  countNodesBySchedulingEligibility,
  countNodeTypeOptions,
  getNodeSchedulingEligibilityStatus,
  matchesNodeSchedulingEligibility,
} from '@/views/nodes/node-status.mjs';
import { buildNodeRankings, buildNodeVendorDistribution, countVendorNodes } from './node-rankings.mjs';

const router = useRouter();
const route = useRoute();
const { t, locale } = useI18n();
const filters = reactive({
  schedulingEligibility: '',
  type: undefined,
  keyword: '',
});
// GPU type lives in the filter popover and reads back as a removable tag.
const filterTags = computed(() => (filters.type ? [{ key: 'type', label: t('card.model'), value: filters.type }] : []));
const removeScopeFilter = (key) => { filters[key] = undefined; };
const clearScopeFilters = () => { filters.type = undefined; };
// Filter the full result before paginating so option counts cover every match.
const tableState = useFetchList(async () => {
  const reply = await apiClient.listNodes();
  if (reply?.inventoryCoverage?.entity !== 'node') {
    throw new Error('Node inventory coverage is missing');
  }
  return reply;
}, { immediate: false });
const {
  data: tableData,
  refresh: refreshTable,
  refreshError: tableRefreshError,
  refreshing: tableRefreshing,
  status: tableStatus,
} = tableState;
const vendorDistribution = computed(() => buildNodeVendorDistribution(tableData.value));
const vendorNodeCount = computed(() => countVendorNodes(tableData.value));
const rankings = computed(() => buildNodeRankings(tableData.value));
const nodeModels = computed(() => [...new Set(tableData.value.flatMap((node) => node.type ?? []))]
  .filter(Boolean).sort());
const statusOptions = computed(() => [
  { value: '', label: t('task.statusAll'), count: statusNodeCount.value('') },
  { value: 'schedulable', label: t('node.schedulable'), count: statusNodeCount.value('schedulable') },
  { value: 'temporarilyUnschedulable', label: t('node.temporarilyUnschedulable'), count: statusNodeCount.value('temporarilyUnschedulable') },
]);
const filterFacets = computed(() => [{
  key: 'type',
  label: t('card.model'),
  value: filters.type,
  allLabel: t('node.allTypes'),
  options: nodeModels.value.map((type) => ({
    label: type,
    value: type,
    ...nodeCount(typeNodeCounts.value.get(type)),
  })),
}]);
const onFilterSelect = ({ key, value }) => {
  filters[key] = value || undefined;
};

const handleClick = ({ data: { uid, name } = {} }) => {
  const node = tableData.value.find((row) => (uid && row.uid === uid) || row.name === name);
  const to = buildNodeDetailLocation({ uid: node?.uid, nodeName: node?.name || name });
  if (to) router.push(to);
  else MessagePlugin.error(t('node.nodeNotFound'));
};

const renderNodeStatus = (row) => {
  const { icon, labelKey, descriptionKey, showHelp } =
    getNodeSchedulingEligibilityStatus(row);
  return (
    <span style={{ display: 'inline-flex', alignItems: 'center', gap: '6px' }}>
      <svg-icon icon={icon} style={{ fontSize: '16px' }} aria-hidden="true" />
      <span>{t(labelKey)}</span>
      {showHelp && (
        <MetricHelp
          description={t(descriptionKey)}
          helpLabel={t('node.schedulingStatusHelpLabel')}
        />
      )}
    </span>
  );
};

const allocationSort = ref({ field: '', direction: '' });
const toggleAllocationSort = (field) => {
  allocationSort.value = nextAllocationSort(allocationSort.value, field);
  resetToFirstPage();
};

const renderAllocationHeader = (field, title, description) => (
  <AllocationSortHeader
    title={title}
    description={description}
    helpLabel={t('dashboard.metricHelpLabel', { metric: title })}
    direction={allocationSort.value.field === field ? allocationSort.value.direction : ''}
    onToggle={() => toggleAllocationSort(field)}
  />
);

const GIB = 1024 ** 3;
const TIB = 1024 ** 4;

const formatNodeMemoryStats = (usedBytes, capacityBytes) => {
  const used = Number(usedBytes);
  const total = Number(capacityBytes);
  if (!Number.isFinite(used) || used < 0 || !Number.isFinite(total) || total <= 0) return null;
  const useTiB = total >= TIB;
  return getAllocatedTotalText({
    used,
    total,
    divisor: useTiB ? TIB : GIB,
    unit: useTiB ? 'TiB' : 'GiB',
    digits: 1,
  });
};

const renderAllocation = (percent, stats = null) => (
  <AllocationRing
    percent={percent}
    detail={stats ? `${stats.used} / ${stats.total}${stats.unitText}` : ''}
    progressClass="node-admin-circle-progress"
  />
);

const renderNodeModel = ({ type, providers }) => {
  const models = [...new Set(
    (Array.isArray(type) ? type : [])
      .map((model) => (typeof model === 'string' ? model.trim() : ''))
      .filter(Boolean),
  )];
  if (!models.length) return <span>--</span>;
  const vendorList = [...new Set(
    (Array.isArray(providers) ? providers : [])
      .map((provider) => (typeof provider === 'string' ? provider.trim() : ''))
      .filter(Boolean),
  )];
  const vendor = vendorList.length === 1 ? vendorList[0] : '';
  const extraCount = models.length - 1;
  return (
    <span class="node-model-cell">
      <span class="node-model-cell__mark" aria-hidden="true">
        <VendorMark vendor={vendor} size={18}>
          <svg-icon icon="vgpu-card" style={{ fontSize: '18px' }} />
        </VendorMark>
      </span>
      <span class="node-model-cell__name">
        <EllipsisText text={models[0]} mode="end" tooltip="overflow" />
      </span>
      {extraCount > 0 && (
        <t-tooltip content={models.join(', ')} placement="top" show-arrow={false}>
          <span class="node-model-cell__more">+{extraCount}</span>
        </t-tooltip>
      )}
    </span>
  );
};

const baseColumns = computed(() => [
  {
    title: t('node.name'),
    minWidth: 200,
    dataIndex: 'name',
    render: ({ uid, name, ip }) => {
      const to = buildNodeDetailLocation({ uid, nodeName: name });
      return (
        <div class="node-id-cell vgpu-table-name-cell">
          <span class="vgpu-table-name-icon-card node-name-icon-card">
            <svg-icon icon="node-name" style={{ fontSize: '20px' }} />
          </span>
          <div class="node-id-cell-right">
            <span class="node-id-cell-name vgpu-table-name-text-wrap">
              <TextPlus text={name} to={to} mode="end" tooltip="overflow" />
            </span>
            {ip && <p class="node-id-cell-ip">{ip}</p>}
          </div>
        </div>
      );
    },
  },
  {
    title: t('node.status'),
    minWidth: 150,
    dataIndex: 'schedulingEligibility',
    render: (row) => renderNodeStatus(row),
  },
  {
    title: t('node.computeAllocTotal'),
    renderTitle: () => renderAllocationHeader('compute', t('node.computeAllocTotal'), t('dashboard.computeAllocRateDescription')),
    key: 'node-compute-allocation',
    minWidth: 165,
    dataIndex: 'used',
    render: ({ coreAllocationPercent, coreAllocatedShare, coreCapacityShare }) => renderAllocation(
      coreAllocationPercent,
      getAllocatedTotalText({ used: coreAllocatedShare, total: coreCapacityShare, digits: 2 }),
    ),
  },
  {
    title: t('node.memoryAllocTotal'),
    renderTitle: () => renderAllocationHeader('memory', t('node.memoryAllocTotal'), t('dashboard.memAllocRateDescription')),
    key: 'node-memory-allocation',
    minWidth: 165,
    dataIndex: 'used',
    render: ({ memoryAllocationPercent, memoryAllocatedBytes, memoryCapacityBytes }) => renderAllocation(
      memoryAllocationPercent,
      formatNodeMemoryStats(memoryAllocatedBytes, memoryCapacityBytes),
    ),
  },
  {
    title: t('card.model'),
    key: 'node-gpu-model',
    minWidth: 185,
    dataIndex: 'type',
    render: (row) => renderNodeModel(row),
  },
]);
const { eyeColumnKeys, columnOptions, visibleColumns } = useTableColumnVisibility(baseColumns);

const keywords = computed(() => parseKeywords(filters.keyword));
const filtered = computed(() => Boolean(filters.type || filters.schedulingEligibility || keywords.value.length));
const keywordNodes = computed(() => tableData.value.filter((node) =>
  matchesKeywords(keywords.value, [node.name, node.ip, node.uid, ...(node.type ?? [])])));
const hasType = (node, type) => !type || (node.type ?? []).includes(type);
const visibleNodes = computed(() => keywordNodes.value.filter((node) =>
  matchesNodeSchedulingEligibility(node, filters.schedulingEligibility) && hasType(node, filters.type)));
const sortedNodes = computed(() => sortByAllocationValue(
  visibleNodes.value,
  allocationSort.value,
  (node, field) => (field === 'compute' ? node.coreAllocationPercent : node.memoryAllocationPercent),
));
const DEFAULT_PAGE_SIZE = 10;
const { pagination, pagedTableData: pagedNodes, syncTotalAndClamp, resetToFirstPage } = useLocalPagination(sortedNodes, {
  pageSize: DEFAULT_PAGE_SIZE,
  pageSizeOptions: [10, 20, 50, 100],
});
// A link can restore a later page before its node list has arrived.
watch([() => visibleNodes.value.length, tableStatus, () => pagination.current, () => pagination.pageSize], () => {
  if (tableStatus.value === REQUEST_STATUS.READY) syncTotalAndClamp();
}, { immediate: true });
const handlePageChange = ({ current, pageSize }) => {
  pagination.current = pageSize === pagination.pageSize ? current : 1;
  pagination.pageSize = pageSize;
};
// Options show how many nodes picking them would list under the other filters.
const statusNodeCount = computed(() => {
  const nodes = keywordNodes.value.filter((node) => hasType(node, filters.type));
  return (status) => tableStatus.value === REQUEST_STATUS.READY
    ? countNodesBySchedulingEligibility(nodes, status) : undefined;
});
const typeNodeCounts = computed(() => countNodeTypeOptions(keywordNodes.value, filters.schedulingEligibility));
// Counts stay hidden until the list loads; a loaded empty list still shows 0.
const nodeCount = (count = 0) => (tableStatus.value === REQUEST_STATUS.READY ? { count, countLabel: t('node.nodeCount', { count }, count) } : {});
const clearFilters = () => {
  filters.keyword = '';
  filters.type = undefined;
  filters.schedulingEligibility = '';
};

const parseSchedulingEligibility = (value) =>
  (value === 'schedulable' || value === 'temporarilyUnschedulable' ? value : '');
const ROUTE_KEYS = ['q', 'schedulingEligibility', 'type', 'page', 'pageSize'];
// Reset on meaningful edits. When a link supplies both filters and a page, restore the page last.
watch([() => keywords.value.join(' '), () => filters.schedulingEligibility || '', () => filters.type || ''],
  resetToFirstPage, { flush: 'sync' });
watch(
  () => route.query,
  (query) => {
    const values = readQuery(query, ROUTE_KEYS);
    // Keep the typed text, including spaces between words, when the query only trimmed it.
    if ((values.q ?? '') !== filters.keyword.trim()) filters.keyword = values.q ?? '';
    filters.schedulingEligibility = parseSchedulingEligibility(values.schedulingEligibility);
    filters.type = values.type;
    const page = Number(values.page);
    const size = Number(values.pageSize);
    pagination.pageSize = pagination.pageSizeOptions.includes(size) ? size : DEFAULT_PAGE_SIZE;
    pagination.current = Number.isSafeInteger(page) && page > 0 ? page : 1;
  },
  { immediate: true },
);
watch(
  () => [filters.keyword, filters.schedulingEligibility, filters.type, pagination.current, pagination.pageSize],
  () => {
    const query = writeQuery(route.query, {
      q: filters.keyword.trim(),
      schedulingEligibility: filters.schedulingEligibility || undefined,
      type: filters.type,
      page: pagination.current > 1 ? pagination.current : undefined,
      pageSize: pagination.pageSize !== DEFAULT_PAGE_SIZE ? pagination.pageSize : undefined,
    });
    if (!sameQuery(query, route.query)) router.replace({ query });
  },
  { immediate: true },
);

onMounted(refreshTable);
</script>

<style scoped lang="scss">
.node-admin-page {
  :deep(.preview) {
    margin-bottom: 0;
  }
}

.node-admin-top-wrap {
  display: flex;
  flex-direction: column;
  overflow: visible;
}

.node-admin-table-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;

  :deep(.node-table) {
    margin-top: 8px;
  }
}

:deep(.node-name-icon-card) {
  user-select: none;
}

:deep(.vgpu-table-name-text-wrap .text-plus) {
  align-items: center;
}

:deep(.node-id-cell) {
  max-width: clamp(212px, calc(100vw - 1064px), 300px);
}

:deep(.node-id-cell-right) {
  min-width: 0;
  max-width: clamp(160px, calc(100vw - 1116px), 248px);
  flex: 1;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

:deep(.node-id-cell-name) {
  display: flex;
  min-width: 0;
  max-width: 100%;
  line-height: 20px;
}

:deep(.node-id-cell-ip) {
  margin: 0;
  color: #939ea9;
  font-size: 12px;
  font-weight: 400;
  line-height: 16px;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}

:deep(.node-model-cell) {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  max-width: clamp(160px, calc(100vw - 1100px), 240px);
}

:deep(.node-model-cell__mark) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 18px;
  height: 18px;
}

:deep(.node-model-cell__name) {
  display: flex;
  min-width: 0;
  color: #324558;
}

:deep(.node-model-cell__more) {
  display: inline-flex;
  flex: none;
  align-items: center;
  justify-content: center;
  height: 18px;
  padding: 0 6px;
  border-radius: 4px;
  background: #eef2f6;
  color: #697886;
  font-size: 11px;
  font-weight: 500;
  line-height: 1;
  font-variant-numeric: tabular-nums;
}

:deep(.vgpu-table-name-text-wrap) {
  flex: 1;
}
</style>
