<template>
  <page-header
    :title="$t('task.group.container')"
    :name="workloadDisplayName"
    :status="headerStatusDisplay.label"
    :fallback-to="{ name: 'workloads', query: { view: 'containers' } }"
  >
    <template #status>
      <WorkloadStatus v-if="detailStatus === REQUEST_STATUS.READY" :workload="detail" />
    </template>
  </page-header>

  <detail-page-state :status="detailStatus" @retry="retryDetail">
    <template #loading>
      <div class="task-top">
        <block-box :title="$t('task.detail.detailInfo')" class="basic-info-block" variant="detail">
          <div class="task-detail" :class="{ 'is-en': locale.startsWith('en') }">
            <div class="left">
              <div class="basic-info-cards">
                <div v-for="label in [$t('task.namespace'), $t('task.node'), dt('task.gpuModel'), dt('task.relatedGpu')]" :key="label" class="basic-info-card">
                  <div class="basic-info-card-title"><LoadingValue :height="28" width="100px" /></div>
                  <div class="basic-info-card-sub-title">{{ label }}</div>
                </div>
              </div>
              <div class="basic-info-summary">
                <div v-for="label in [$t('task.detail.podName'), $t('task.detail.containerName'), $t('task.image'), $t('task.createTime')]" :key="label" class="summary-item">
                  <span class="summary-item-label">{{ label }}</span>
                  <span class="summary-item-value"><LoadingValue :height="24" width="80%" /></span>
                </div>
              </div>
            </div>
          </div>
        </block-box>
      </div>
      <block-box :title="$t('task.detail.resourceOverview')" class="workload-overview" variant="detail">
        <div class="row">
          <div v-for="label in [dt('task.gpuCardCount'), $t('task.computePowerLimit'), $t('task.singleCardMemory'), $t('task.cpuLimit'), $t('task.memoryLimit')]" :key="label" class="row-card">
            <div class="row-card-content">
              <div class="row-card-content-icon"><LoadingValue :height="20" width="20px" /></div>
              <div class="row-card-content-info">
                <div class="row-card-title"><LoadingValue :height="28" width="80px" /></div>
                <div class="row-card-sub-title">{{ label }}</div>
              </div>
            </div>
          </div>
        </div>
      </block-box>
      <TrendTimeFilter :model-value="times" loading class="workload-trend-filter" />
      <div class="task-trend-row">
        <block-box v-for="item in lineConfigView" :key="item.key" :title="item.title">
          <MetricChart :option="item.option" />
        </block-box>
      </div>
    </template>

  <div class="task-top">
    <block-box :title="$t('task.detail.detailInfo')" class="basic-info-block" variant="detail">
      <div class="task-detail" :class="{ 'is-en': locale.startsWith('en') }">
        <div class="left">
          <div class="basic-info-cards">
            <div class="basic-info-card">
              <div class="basic-info-card-title">{{ detail.namespace || '--' }}</div>
              <div class="basic-info-card-sub-title">{{ $t('task.namespace') }}</div>
            </div>
            <div class="basic-info-card">
              <RouterLink
                v-if="nodeDetailLocation"
                :to="nodeDetailLocation"
                class="basic-info-card-title node-link"
              >
                <EllipsisText :text="detail.nodeName || '--'" mode="middle" tooltip="always" />
                <svg-icon icon="jump" class="node-link-icon" aria-hidden="true" />
              </RouterLink>
              <div v-else class="basic-info-card-title">
                <EllipsisText :text="detail.nodeName || '--'" mode="middle" tooltip="always" />
              </div>
              <div class="basic-info-card-sub-title">{{ $t('task.node') }}</div>
            </div>
            <div class="basic-info-card">
              <div class="basic-info-card-title">
                <div v-if="gpuModelList.length === 0">--</div>
                <div v-else class="gpu-model-container">
                  <div v-for="(item, index) in gpuModelList" :key="`${item.model}-${index}`" class="gpu-model-item">
                    <t-tag theme="default" size="medium" variant="light" :title="item.model">{{ item.model }}</t-tag>
                    <span class="gpu-count">× {{ item.count }}</span>
                  </div>
                </div>
              </div>
              <div class="basic-info-card-sub-title">{{ dt('task.gpuModel') }}</div>
            </div>
            <div class="basic-info-card">
              <div class="basic-info-card-title">
                <span class="related-gpu-count-text">{{ relatedGpuCountText }}</span>
                <span
                  v-if="distinctDeviceIds.length > 0"
                  ref="relatedGpuPopoverRef"
                  class="related-gpu-popover"
                  @keydown.esc.stop="closeRelatedGpuPopup"
                  @focusout="onRelatedGpuFocusout"
                >
                  <t-popup
                    v-model:visible="relatedGpuOpen"
                    theme="light"
                    trigger="click"
                    placement="bottom"
                    show-arrow
                    :attach="attachRelatedGpuPopup"
                    :popper-options="RELATED_GPU_POPPER_OPTIONS"
                    overlay-class-name="relative-gpu-tooltip"
                  >
                    <template #default>
                      <button
                        ref="relatedGpuTriggerRef"
                        type="button"
                        class="gpu-eye-trigger"
                        :aria-label="dt('task.relatedGpu')"
                        :aria-expanded="String(relatedGpuOpen)"
                        :aria-controls="relatedGpuOpen ? RELATED_GPU_POPUP_ID : undefined"
                      >
                        <svg-icon icon="related-gpu-eye" class="gpu-eye-icon" aria-hidden="true" />
                      </button>
                    </template>
                    <template #content>
                      <div v-if="relatedGpuOpen" :id="RELATED_GPU_POPUP_ID" class="relative-gpu-tooltip-content">
                        <div class="popup-title">{{ dt('task.relatedGpu') }}</div>
                        <table class="related-gpu-table">
                          <thead>
                            <tr>
                              <th class="related-gpu-table__model">{{ dt('task.gpuModel') }}</th>
                              <th class="related-gpu-table__uuid">{{ dt('card.detail.title') }}</th>
                            </tr>
                          </thead>
                          <tbody>
                            <tr v-for="row in relatedGpuTableData" :key="row.uuid">
                              <td class="related-gpu-table__model" :title="row.model">{{ row.model }}</td>
                              <td class="related-gpu-table__uuid">
                                <TTooltip v-if="row.to" :content="row.uuid" :overlay-inner-style="GPU_UUID_TOOLTIP_STYLE">
                                  <RouterLink
                                    class="node-link-container"
                                    :to="row.to"
                                    @click="relatedGpuOpen = false"
                                  >
                                    <span class="text">{{ row.uuid }}</span>
                                    <svg-icon icon="jump" class="related-gpu-link-icon" aria-hidden="true" />
                                  </RouterLink>
                                </TTooltip>
                                <TTooltip v-else-if="row.uuid" :content="row.uuid" :overlay-inner-style="GPU_UUID_TOOLTIP_STYLE">
                                  <span class="node-link-container node-link-container--plain">
                                    <span class="text">{{ row.uuid }}</span>
                                  </span>
                                </TTooltip>
                                <span v-else>--</span>
                              </td>
                            </tr>
                          </tbody>
                        </table>
                      </div>
                    </template>
                  </t-popup>
                </span>
              </div>
              <div class="basic-info-card-sub-title">{{ dt('task.relatedGpu') }}</div>
            </div>
          </div>
          <div class="basic-info-summary">
            <div v-if="owningWorkloadLocation" class="summary-item">
              <span class="summary-item-label">{{ $t('task.group.owningWorkload') }}</span>
              <span class="summary-item-value summary-identity-value">
                <RouterLink class="vgpu-resource-link" :to="owningWorkloadLocation">{{ owningWorkloadLabel }}</RouterLink>
              </span>
            </div>
            <div class="summary-item">
              <span class="summary-item-label">{{ $t('task.detail.podName') }}</span>
              <span class="summary-item-value summary-identity-value">{{ detail.appName || '--' }}</span>
            </div>
            <div class="summary-item">
              <span class="summary-item-label">{{ $t('task.detail.containerName') }}</span>
              <span class="summary-item-value summary-identity-value">{{ detail.name || '--' }}</span>
            </div>
            <div class="summary-item">
              <span class="summary-item-label">{{ $t('task.image') }}</span>
              <span class="summary-item-value summary-item-image">
                <TTooltip
                  v-if="basicImageTooltip"
                  :content="basicImageTooltip"
                  :visible="imageTooltipHovered || imageTooltipFocused"
                  :overlay-inner-style="LONG_TEXT_TOOLTIP_STYLE"
                >
                  <span
                    class="image-reference"
                    tabindex="0"
                    @mouseenter="imageTooltipHovered = true"
                    @mouseleave="imageTooltipHovered = false"
                    @focus="imageTooltipFocused = true"
                    @blur="imageTooltipFocused = false"
                    @keydown.esc="dismissImageTooltip"
                  >{{ basicImage }}</span>
                </TTooltip>
                <EllipsisText v-else :text="basicImage" mode="end" tooltip="overflow" />
              </span>
            </div>
            <div class="summary-item">
              <span class="summary-item-label">{{ $t('task.createTime') }}</span>
              <span class="summary-item-value">{{ basicCreateTime }}</span>
            </div>
            <div v-if="allocationShapeText" class="summary-item">
              <span class="summary-item-label">{{ $t('task.allocation.label') }}</span>
              <span class="summary-item-value summary-item-allocation">
                <svg-icon v-if="allocationIcon" :icon="allocationIcon" aria-hidden="true" />
                {{ allocationShapeText }}
                <MetricHelp
                  v-if="shapeUnknownReason"
                  multiline
                  :description="shapeUnknownReason"
                  :help-label="$t('task.allocation.shapeReasonLabel')"
                />
              </span>
            </div>
          </div>
        </div>
      </div>
    </block-box>
  </div>

  <block-box :title="$t('task.detail.resourceOverview')" class="workload-overview" variant="detail">
    <div class="row">
      <div class="row-card">
        <div class="row-card-content">
          <div class="row-card-content-icon"><svg-icon icon="vgpu-card" /></div>
          <div class="row-card-content-info">
            <div class="row-card-title">{{ resourceOverviewTexts.gpuCards }}</div>
            <div class="row-card-sub-title">{{ dt('task.gpuCardCount') }}</div>
          </div>
        </div>
      </div>
      <div class="row-card">
        <div class="row-card-content">
          <div class="row-card-content-icon"><svg-icon icon="vgpu-core" /></div>
          <div class="row-card-content-info">
            <div class="row-card-title">{{ resourceOverviewTexts.computeLimit }}</div>
            <div class="row-card-sub-title">
              {{ $t('task.computePowerLimit') }}
              <MetricHelp
                v-if="coresUnknownReason"
                :description="coresUnknownReason"
                :help-label="$t('task.allocation.reasonLabel')"
              />
            </div>
            <div v-if="resourceOverviewTexts.perCardQuota" class="row-card-meta">
              {{ $t('task.compute.currentPerCardQuota', { value: resourceOverviewTexts.perCardQuota }) }}
            </div>
          </div>
        </div>
      </div>
      <div class="row-card">
        <div class="row-card-content">
          <div class="row-card-content-icon"><svg-icon icon="node-memory-total" /></div>
          <div class="row-card-content-info">
            <div class="row-card-title">{{ resourceOverviewTexts.deviceMemory }}</div>
            <div class="row-card-sub-title">{{ resourceOverviewTexts.deviceMemoryLabel }}</div>
          </div>
        </div>
      </div>
      <div class="row-card">
        <div class="row-card-content">
          <div class="row-card-content-icon"><svg-icon icon="node-cpu-total" /></div>
          <div class="row-card-content-info">
            <div class="row-card-title">{{ resourceOverviewTexts.cpuLimit }}</div>
            <div class="row-card-sub-title">{{ $t('task.cpuLimit') }}</div>
          </div>
        </div>
      </div>
      <div class="row-card">
        <div class="row-card-content">
          <div class="row-card-content-icon"><svg-icon icon="node-memory-total" /></div>
          <div class="row-card-content-info">
            <div class="row-card-title">{{ resourceOverviewTexts.memoryLimit }}</div>
            <div class="row-card-sub-title">{{ $t('task.memoryLimit') }}</div>
          </div>
        </div>
      </div>
    </div>
  </block-box>

  <block-box
    v-if="deviceSplits.length"
    :title="$t('card.split.title')"
    class="workload-split"
    variant="detail"
  >
    <template v-if="deviceSplits.some((split) => split.device.mode === 'mig')" #extra>
      <MetricHelp multiline :description="$t('card.split.help')" :help-label="$t('card.split.title')" />
    </template>
    <div class="workload-split-devices">
      <DeviceSplit
        v-for="split in deviceSplits"
        :key="split.uuid"
        show-device
        :device="split.device"
        :containers="split.containers"
        :total-containers="split.totalContainers"
        :truncated="split.truncated"
        :status="split.status"
        :show-chart="Boolean(getSplitModeKey(split.device?.mode))"
        :highlight="splitHighlight"
        @retry="loadDeviceSplit(split)"
      />
    </div>
  </block-box>

  <TrendTimeFilter
    v-model="times"
    :loading="trendLoading"
    :min-range-ms="CONTAINER_TREND_MIN_RANGE_MS"
    :max-range-ms="CONTAINER_TREND_MAX_RANGE_MS"
    :step-seconds="trendStepSeconds"
    class="workload-trend-filter"
  />

  <div class="task-trend-row">
    <block-box v-for="item in lineConfigView" :key="item.key" :title="item.title" class="task-trend-card">
      <template v-if="item.readouts?.length" #extra>
        <div
          v-for="readout in item.readouts"
          :key="readout.key"
          class="task-trend-metric"
          :class="{ 'task-trend-metric--secondary': readout.emphasis === 'secondary' }"
        >
          <span
            class="task-trend-metric__value"
            :class="{ 'task-trend-metric__value--empty': readout.value === '--' }"
          >
            {{ readout.value }}
          </span>
          <span v-if="readout.label" class="task-trend-metric__label">{{ readout.label }}</span>
        </div>
      </template>
      <MetricChart
        :status="item.status"
        :option="item.option"
        :state-text="item.stateText"
        :refreshing="item.refreshing"
        :refresh-error="Boolean(item.refreshError)"
      >
        <template #action>
          <t-button
            v-if="item.status === REQUEST_STATUS.ERROR || item.status === REQUEST_STATUS.INVALID"
            theme="primary"
            @click="retryTaskMonitoring"
          >
            {{ $t('common.retry') }}
          </t-button>
        </template>
      </MetricChart>
    </block-box>
  </div>
  </detail-page-state>
</template>

<script setup>
import PageHeader from '@/components/PageHeader.vue';
import EllipsisText from '@/components/EllipsisText.vue';
import TrendTimeFilter from '@/components/TrendTimeFilter.vue';
import { REQUEST_STATUS } from '@/hooks/request-state.mjs';
import { RouterLink, useRoute } from 'vue-router';
import { ref, watch, computed, onBeforeUnmount } from 'vue';
import { Tooltip as TTooltip } from 'tdesign-vue-next';

import apiClient, { ApiClientError } from '@/api/client.mjs';
import { useTelemetryTrends } from '@/hooks/useTelemetryTrends.mjs';
import { timeParse, roundToDecimal } from '@/utils';
import BlockBox from '@/components/BlockBox.vue';
import MetricChart from '@/components/MetricChart.vue';
import { buildTimeSeriesOptions } from '@/metrics/chart-presets.mjs';
import { CHART_COLORS } from '@/metrics/chart-colors.mjs';
import { useI18n } from 'vue-i18n';
import { formatWorkloadName } from './workload-identity.mjs';
import { buildWorkloadGroupLocation } from './workload-group-display.mjs';
import WorkloadStatus from './WorkloadStatus.vue';
import { getWorkloadStatus } from './workload-status.mjs';
import DetailPageState from '@/components/DetailPageState.vue';
import LoadingValue from '@/components/LoadingValue.vue';
import MetricHelp from '@/components/MetricHelp.vue';
import { deviceWording } from '@/components/device-copy.mjs';
import {
  buildContainerCardTypeMap,
  getAllocationShapeCopy,
  getCoresOnlyReasonKey,
  getShapeUnknownReasonKey,
  isUnreservedSoftSplit,
  resolveContainerDeviceModels,
  resolveContainerMemoryDisplay,
  resolveContainerSplitDeviceIds,
} from './allocation-display.mjs';
import {
  buildContainerComputeView,
  buildContainerMemoryView,
  resolveCurrentPerCardQuotaPercent,
} from './container-compute-view.mjs';
import { getSplitIcon, getSplitModeKey } from '@/components/split-mode.mjs';
import DeviceSplit from '@/components/DeviceSplit.vue';
import {
  GPU_UUID_TOOLTIP_STYLE,
  LONG_TEXT_TOOLTIP_STYLE,
} from '@/components/tooltip-policy.mjs';
import { classifyDetailPayload } from '@/hooks/detail-resource-state.mjs';
import useDetailResource from '@/hooks/useDetailResource';
import { parseDeviceSplitPage } from '@/components/device-split.mjs';
import { buildNodeDetailLocation } from '@/views/nodes/detail-location.mjs';

const route = useRoute();
const { t, locale } = useI18n();

const routeParam = (value) => (typeof value === 'string' ? value.trim() : '');
const requestedIdentity = computed(() => ({
  name: routeParam(route.params.container),
  podUid: routeParam(route.params.podUid),
}));
const {
  data: detail,
  status: detailStatus,
  retry: retryDetail,
} = useDetailResource({
  source: requestedIdentity,
  isValidSource: ({ name, podUid } = {}) => Boolean(name && podUid),
  request: async ({ name, podUid }, signal) => {
    try {
      return await apiClient.getContainer(podUid, name, { signal });
    } catch (error) {
      if (error?.status === 404 && error?.reason === 'RESOURCE_CONTAINER_NOT_FOUND') {
        return {};
      }
      throw error;
    }
  },
  classify: (payload, identity) => classifyDetailPayload(payload, {
    identityKeys: ['name', 'podUid'],
    expectedIdentity: identity,
  }),
});
const dt = (key) => deviceWording(t(key), detailStatus.value === REQUEST_STATUS.READY ? detail.value?.vendor : '');
const workloadDisplayName = computed(() => (
  detailStatus.value === REQUEST_STATUS.READY
    ? formatWorkloadName(detail.value)
    : requestedIdentity.value.name || '--'
));
const owningWorkloadLocation = computed(() => (
  detailStatus.value === REQUEST_STATUS.READY && detail.value?.owner?.uid
    ? buildWorkloadGroupLocation({ owner: detail.value.owner })
    : null
));
const owningWorkloadLabel = computed(() => {
  const owner = detail.value?.owner;
  if (!owner?.name) return '';
  return owner.kind ? `${owner.kind} / ${owner.name}` : owner.name;
});
const nodeUid = ref('');
const resolvedNodeUid = computed(() => (
  nodeUid.value || detail.value?.nodeUid || detail.value?.node_uid || ''
));
const nodeDetailLocation = computed(() => buildNodeDetailLocation({
  uid: resolvedNodeUid.value,
  nodeName: detail.value?.nodeName || detail.value?.node_name,
}));
const cardTypeById = ref({});

const end = new Date();
const start = new Date();
start.setTime(start.getTime() - 3600 * 1000);

const times = ref([start, end]);

const safeDeviceIds = computed(() => (
  Array.isArray(detail.value?.deviceIds) ? detail.value.deviceIds : []
));
// One request can hold two MIG instances of the same GPU.
const distinctDeviceIds = computed(() => [...new Set(safeDeviceIds.value)]);
const hasText = (value) => typeof value === 'string' && value.trim() !== '';
const hasValidAllocationShape = computed(() => {
  const expectedVgpuCount = Number(detail.value?.allocatedDevices);
  return (
    Number.isSafeInteger(expectedVgpuCount) &&
    expectedVgpuCount > 0 &&
    safeDeviceIds.value.length === expectedVgpuCount &&
    safeDeviceIds.value.every(hasText)
  );
});
const deviceModels = computed(() => resolveContainerDeviceModels(detail.value, cardTypeById.value));
const gpuModelList = computed(() => deviceModels.value.grouped);
const allocationShapeText = computed(() => {
  const copy = detailStatus.value === REQUEST_STATUS.READY ? getAllocationShapeCopy(detail.value) : undefined;
  return copy ? t(copy.key, copy.params) : '';
});
const splitDeviceIds = computed(() => resolveContainerSplitDeviceIds(detail.value));
const deviceSplits = ref([]);
const splitHighlight = computed(() => ({ podUid: detail.value?.podUid, container: detail.value?.name }));
let workloadSplitGeneration = 0;
const splitControllers = new Map();
const abortSplitRequests = () => {
  for (const controller of splitControllers.values()) {
    controller.abort();
  }
  splitControllers.clear();
};
onBeforeUnmount(abortSplitRequests);
const loadDeviceSplit = async (split, generation = workloadSplitGeneration) => {
  splitControllers.get(split.uuid)?.abort();
  const controller = new AbortController();
  splitControllers.set(split.uuid, controller);
  split.status = 'loading';
  split.totalContainers = undefined;
  split.truncated = false;
  try {
    const scopeNodeUid = resolvedNodeUid.value || undefined;
    const scopeNodeName = scopeNodeUid
      ? undefined
      : (detail.value?.nodeName || detail.value?.node_name || undefined);
    const [card, workloads] = await Promise.all([
      apiClient.getDevice(split.uuid, { nodeUid: scopeNodeUid, signal: controller.signal }).catch((error) => {
        if (error instanceof ApiClientError && error.status === 404 && error.reason === 'RESOURCE_GPU_NOT_FOUND') {
          return null;
        }
        throw error;
      }),
      apiClient.listContainers(
        { deviceId: split.uuid, nodeUid: scopeNodeUid, nodeName: scopeNodeName, page: 1, pageSize: 100 },
        { signal: controller.signal },
      ),
    ]);
    if (controller.signal.aborted || generation !== workloadSplitGeneration) return;
    let resolvedCard = card;
    if (resolvedCard !== null) {
      if (!resolvedCard || typeof resolvedCard !== 'object' || !resolvedCard.uuid) {
        throw new Error('Device not found');
      }
      const cardNodeUid = resolvedCard.nodeUid || resolvedCard.node_uid || '';
      const cardNodeName = resolvedCard.nodeName || resolvedCard.node_name || '';
      if (scopeNodeUid && cardNodeUid && cardNodeUid !== scopeNodeUid) {
        throw new Error('Device node mismatch');
      }
      if (!scopeNodeUid && scopeNodeName && cardNodeName && cardNodeName !== scopeNodeName) {
        resolvedCard = null;
      }
    }
    const page = parseDeviceSplitPage(workloads, 100);
    let containers = page.items;
    if (resolvedCard) {
      split.device = { ...resolvedCard, uuid: split.uuid, nodeUid: resolvedCard.nodeUid || scopeNodeUid };
    } else {
      const currentPodUid = detail.value?.podUid;
      const currentName = detail.value?.name;
      if (currentPodUid && currentName) {
        const hasCurrent = containers.some(
          (item) => item?.podUid === currentPodUid && item?.name === currentName,
        );
        if (!hasCurrent) {
          containers = [detail.value, ...containers];
        }
      }
      const matchedContainer = containers.find(
        (item) => item?.podUid === currentPodUid && item?.name === currentName,
      ) || containers[0];
      split.device = {
        uuid: split.uuid,
        nodeUid: scopeNodeUid,
        type: deviceModels.value.byId[split.uuid] || '',
        vendor: matchedContainer?.vendor || detail.value?.vendor || '',
        mode: '',
        memoryTotal: 0,
        missing: true,
      };
    }
    split.containers = containers;
    split.totalContainers = page.totalContainers;
    split.truncated = page.truncated;
    split.status = 'ready';
  } catch {
    if (!controller.signal.aborted && generation === workloadSplitGeneration) {
      split.status = 'error';
    }
  } finally {
    if (splitControllers.get(split.uuid) === controller) {
      splitControllers.delete(split.uuid);
    }
  }
};
watch([() => detail.value?.podUid, resolvedNodeUid, splitDeviceIds], ([podUid, _nodeUid, uuids]) => {
  const generation = ++workloadSplitGeneration;
  abortSplitRequests();
  deviceSplits.value = podUid
    ? uuids.map((uuid) => ({ uuid, device: { uuid }, containers: [], totalContainers: undefined, truncated: false, status: 'loading' }))
    : [];
  deviceSplits.value.forEach((split) => loadDeviceSplit(split, generation));
}, { immediate: true });
const allocationIcon = computed(() => (
  detailStatus.value === REQUEST_STATUS.READY ? getSplitIcon(detail.value?.allocationShape) : ''
));
const shapeUnknownReason = computed(() => {
  const key = detailStatus.value === REQUEST_STATUS.READY ? getShapeUnknownReasonKey(detail.value) : '';
  return key ? t(key) : '';
});
const coresUnknownReason = computed(() => {
  const key = detailStatus.value === REQUEST_STATUS.READY ? getCoresOnlyReasonKey(detail.value) : '';
  return key ? t(key) : '';
});
const relatedGpuOpen = ref(false);
const relatedGpuPopoverRef = ref(null);
const relatedGpuTriggerRef = ref(null);
const RELATED_GPU_POPUP_ID = 'related-gpu-popover-content';
const RELATED_GPU_POPPER_OPTIONS = Object.freeze({ strategy: 'fixed' });
const attachRelatedGpuPopup = () => relatedGpuPopoverRef.value || document.body;
const closeRelatedGpuPopup = (event) => {
  if (!relatedGpuOpen.value) return;
  event?.preventDefault?.();
  relatedGpuOpen.value = false;
  relatedGpuTriggerRef.value?.focus?.({ preventScroll: true });
};
const onRelatedGpuFocusout = (event) => {
  if (!relatedGpuOpen.value) return;
  const nextTarget = event.relatedTarget;
  if (nextTarget && !relatedGpuPopoverRef.value?.contains(nextTarget)) {
    relatedGpuOpen.value = false;
  }
};
watch(requestedIdentity, () => {
  relatedGpuOpen.value = false;
});
const confirmedDeviceIds = computed(() => {
  const confirmed = new Set();
  const splitTargets = new Set(splitDeviceIds.value);
  const splitById = new Map(deviceSplits.value.map((split) => [split.uuid, split]));
  for (const uuid of distinctDeviceIds.value) {
    if (splitTargets.has(uuid)) {
      const split = splitById.get(uuid);
      if (split?.status === 'ready' && !split.device?.missing) {
        confirmed.add(uuid);
      }
      continue;
    }
    if (Object.prototype.hasOwnProperty.call(cardTypeById.value, uuid)) {
      confirmed.add(uuid);
    }
  }
  return confirmed;
});
const buildAcceleratorDetailLocation = (uuid) => (
  uuid && confirmedDeviceIds.value.has(uuid)
    ? {
        name: 'accelerator-detail',
        params: { uuid },
        ...(resolvedNodeUid.value ? { query: { nodeUid: resolvedNodeUid.value } } : {}),
      }
    : null
);
const relatedGpuCountText = computed(() => {
  const count = distinctDeviceIds.value.length;
  return deviceWording(t('task.relatedGpuCards', { count }, count), detail.value?.vendor);
});
const relatedGpuTableData = computed(() => distinctDeviceIds.value.map((uuid) => ({
  model: deviceModels.value.byId[uuid] || '--',
  uuid,
  to: buildAcceleratorDetailLocation(uuid),
})));
const extractImageList = (payload) => {
  const all = (Array.isArray(payload?.images) ? payload.images : [])
    .map((item) => (typeof item === 'string' ? item.trim() : ''))
    .filter(Boolean);

  return Array.from(new Set(all));
};

const basicImage = computed(() => {
  const imageList = extractImageList(detail.value);
  if (!imageList.length) return '--';
  if (imageList.length === 1) return imageList[0];
  return `${imageList[0]} +${imageList.length - 1}`;
});
const basicImageTooltip = computed(() => {
  const imageList = extractImageList(detail.value);
  if (imageList.length <= 1) return '';
  return imageList.join('\n');
});
const imageTooltipHovered = ref(false);
const imageTooltipFocused = ref(false);
const dismissImageTooltip = () => {
  imageTooltipHovered.value = false;
  imageTooltipFocused.value = false;
};
watch(basicImageTooltip, dismissImageTooltip);
const basicCreateTime = computed(() => (
  detail.value?.createTime ? timeParse(detail.value.createTime) : '--'
));
const formatPositiveNumber = (value, formatter) => {
  const number = Number(value);
  return value !== null && value !== undefined && Number.isFinite(number) && number > 0
    ? formatter(number)
    : undefined;
};
const resourceOverviewTexts = computed(() => {
  if (detailStatus.value !== REQUEST_STATUS.READY || !detail.value) {
    return {
      gpuCards: '--',
      computeLimit: '--',
      perCardQuota: '',
      deviceMemory: '--',
      deviceMemoryLabel: t('task.singleCardMemory'),
      cpuLimit: '--',
      memoryLimit: '--',
    };
  }
  const current = detail.value;
  const allocatedDevices = Number(current.allocatedDevices);
  const allocatedCores = Number(current.allocatedCores);
  const gpuCards = Number.isFinite(allocatedDevices) && allocatedDevices > 0
    ? `${Math.round(allocatedDevices)}`
    : '--';
  const migSliceDisplay = (() => {
    if (current.allocationShape !== 'mig' || !Array.isArray(current.devices) || !current.devices.length) return null;
    let totalUsed = 0;
    let denominator = 0;
    for (const dev of current.devices) {
      const n = Number(dev?.migComputeSlices);
      const d = Number(dev?.migTotalComputeSlices);
      if (!Number.isFinite(n) || n <= 0 || !Number.isFinite(d) || d <= 0 || dev?.allocatedCoresKnown === false) {
        return '--';
      }
      if (denominator && denominator !== d) return '--';
      denominator = d;
      totalUsed += Math.trunc(n);
    }
    return denominator > 0
      ? t('card.split.migSliceFraction', { used: totalUsed, total: Math.trunc(denominator) })
      : '--';
  })();
  const computeLimit = migSliceDisplay !== null
    ? migSliceDisplay
    : isUnreservedSoftSplit(current)
      ? t('common.notLimited')
      : current.allocatedCoresKnown !== false && Number.isFinite(allocatedCores)
        ? `${roundToDecimal(allocatedCores / 100, 2)}`
        : '--';
  const memoryDisplay = resolveContainerMemoryDisplay(current);
  const cpuLimit = formatPositiveNumber(
    current.cpuLimitCores,
    (cores) => `${roundToDecimal(cores, 3)} Core`,
  ) || t('common.notLimited');
  const memoryLimit = formatPositiveNumber(
    current.memoryLimitBytes,
    (bytes) => `${(bytes / 1024 / 1024 / 1024).toFixed(1)} GiB`,
  ) || t('common.notLimited');
  return {
    gpuCards,
    computeLimit,
    perCardQuota: resolveCurrentPerCardQuotaPercent(current),
    deviceMemory: memoryDisplay.value,
    deviceMemoryLabel: t(memoryDisplay.labelKey),
    cpuLimit,
    memoryLimit,
  };
});

const headerStatusDisplay = computed(() => (
  detailStatus.value === REQUEST_STATUS.READY
    ? getWorkloadStatus(detail.value, t)
    : { label: '' }
));

const CONTAINER_TREND_MIN_RANGE_MS = 30 * 1000;
const CONTAINER_TREND_MAX_RANGE_MS = 31 * 24 * 60 * 60 * 1000;
const CONTAINER_TREND_METRICS = Object.freeze([
  {
    key: 'computeQuota',
    metric: 'compute_quota_utilization_percent',
    sectionIndex: 'compute',
  },
  {
    key: 'computeBoard',
    metric: 'compute_board_activity_percent',
    sectionIndex: 'compute',
  },
  {
    key: 'computeInstance',
    metric: 'compute_instance_activity_percent',
    sectionIndex: 'compute',
  },
  {
    key: 'computeVdev',
    metric: 'compute_utilization_percent',
    sectionIndex: 'compute',
  },
  {
    key: 'memoryUsage',
    metric: 'memory_utilization_percent',
    sectionIndex: 'memory',
  },
  {
    key: 'memoryUsedBytes',
    metric: 'memory_used_bytes',
    sectionIndex: 'memory',
  },
  {
    key: 'memoryAllocatedBytes',
    metric: 'memory_allocated_bytes',
    sectionIndex: 'memory',
  },
]);

const trendParams = computed(() => {
  if (detailStatus.value !== REQUEST_STATUS.READY || !hasValidAllocationShape.value) return {};
  const namespace = detail.value?.namespace || '';
  const pod = detail.value?.appName || '';
  const container = detail.value?.name || '';
  const podUid = detail.value?.podUid || requestedIdentity.value.podUid || '';
  if (!hasText(namespace) || !hasText(pod) || !hasText(container) || !hasText(podUid)) {
    return {};
  }
  return { namespace, pod, container, podUid };
});
const {
  data: taskMonitoringSeries,
  stepSeconds: trendStepSeconds,
  refresh: retryTaskMonitoring,
} = useTelemetryTrends({
  scope: 'container',
  params: trendParams,
  metrics: CONTAINER_TREND_METRICS,
  times,
});
const lineConfigView = computed(() => {
  const missingAllocation = detailStatus.value === REQUEST_STATUS.READY && !trendParams.value.podUid;
  const byMetric = Object.fromEntries(taskMonitoringSeries.value.map((item) => [item.metric, item]));
  const computeView = buildContainerComputeView({
    detail: detail.value,
    seriesByMetric: byMetric,
    missingAllocation,
    t,
    dt,
  });
  const memoryView = buildContainerMemoryView({
    seriesByMetric: byMetric,
    missingAllocation,
    t,
    dt,
  });
  const buildTrendCard = (key, view) => ({
    key,
    ...view.series,
    title: view.title,
    readouts: view.readouts,
    stateText: getTaskMonitoringStateText(view.series.status),
    option: buildTimeSeriesOptions({
      series: [
        {
          name: view.legendName,
          data: view.series.data,
          color: CHART_COLORS.single,
        },
      ],
      referenceLine: view.referenceLine,
      tooltipExtraRows: view.tooltipExtraRows,
    }),
  });
  return [
    buildTrendCard('computeUsage', computeView),
    buildTrendCard('memoryUsage', memoryView),
  ];
});
const trendLoading = computed(() => lineConfigView.value.some((item) => item.refreshing || item.status === REQUEST_STATUS.LOADING));
const getTaskMonitoringStateText = (status) => {
  if (status === REQUEST_STATUS.ERROR) return t('dashboard.metricQueryFailed');
  if (status === REQUEST_STATUS.INVALID) return t('dashboard.metricInvalid');
  return t('task.noCompleteMonitorData');
};

let enrichmentGeneration = 0;
watch(
  [detailStatus, detail],
  ([status, currentDetail], _prev, onCleanup) => {
    const generation = ++enrichmentGeneration;
    nodeUid.value = '';
    cardTypeById.value = {};
    if (status !== REQUEST_STATUS.READY) return;

    const controller = new AbortController();
    onCleanup(() => controller.abort());

    const isCurrent = () => (
      !controller.signal.aborted &&
      generation === enrichmentGeneration &&
      detailStatus.value === REQUEST_STATUS.READY &&
      detail.value?.name === currentDetail?.name &&
      detail.value?.podUid === currentDetail?.podUid
    );

    const detailNodeName = currentDetail.nodeName || currentDetail.node_name || '';
    const detailNodeUid = currentDetail.nodeUid || currentDetail.node_uid || '';
    nodeUid.value = detailNodeUid;

    void (async () => {
      try {
        const deviceFilters = detailNodeName && detailNodeUid
          ? { nodeName: detailNodeName, nodeUid: detailNodeUid }
          : {};
        const cards = await apiClient.listDevices(deviceFilters, { signal: controller.signal });
        if (!isCurrent()) return;
        cardTypeById.value = buildContainerCardTypeMap(cards?.list, {
          nodeUid: detailNodeUid,
          nodeName: detailNodeName,
        });
      } catch {
        // Device enrichment is optional; keep the core detail usable.
      }
    })();

    if (!nodeUid.value && detailNodeName) {
      void (async () => {
        try {
          const { list = [] } = await apiClient.listNodes({}, { signal: controller.signal });
          if (!isCurrent()) return;
          const node = list.find((item) => item?.name === detailNodeName);
          nodeUid.value = node?.uid || '';
        } catch {
          // Node enrichment is optional; keep the core detail usable.
        }
      })();
    }
  },
  { deep: true, immediate: true },
);
</script>

<style scoped lang="scss">
.task-top {
  display: block;
}

.task-detail {
  width: 100%;

  .basic-info-cards {
    width: 100%;
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr));
    gap: 8px;
    align-items: stretch;
    margin-top: 0;
    margin-bottom: 16px;
  }

  .basic-info-card {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    justify-content: center;
    border-radius: 8px;
    padding: 15px 20px;
    background: #f5f7fa;
    box-shadow: none;
    min-width: 0;
  }

  .basic-info-card-title {
    display: flex;
    align-items: center;
    justify-content: flex-start;
    gap: 4px;
    width: 100%;
    color: #1d2b3a;
    font-size: 16px;
    font-weight: 500;
    line-height: 28px;
    min-height: 28px;
    min-width: 0;
  }

  .gpu-model-container {
    display: flex;
    align-items: center;
    gap: 6px 10px;
    flex-wrap: wrap;
    width: 100%;
    min-width: 0;
  }

  .gpu-model-item {
    display: flex;
    align-items: center;
    gap: 4px;
    max-width: 100%;
    min-width: 0;
  }

  .gpu-count {
    flex-shrink: 0;
    color: #324558;
    font-size: 14px;
    font-weight: 500;
    line-height: 22px;
    white-space: nowrap;
  }

  :deep(.t-tag) {
    display: block;
    flex: 0 1 auto;
    min-width: 0;
    max-width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    margin: 0;
    font-size: 13px;
    font-weight: 500;
    line-height: 22px;
    height: auto;
    padding: 2px 5px;
    color: #324558;
    border-radius: 6px;
    background-color: #e4ebf1;
    border-color: #d5dee7;
    white-space: nowrap;
  }

  .basic-info-card-sub-title {
    color: #939ea9;
    font-size: 12px;
    line-height: 20px;
    white-space: nowrap;
  }

  .node-link {
    align-self: flex-start;
    max-width: 100%;
    border-radius: 3px;
    cursor: pointer;
    text-decoration: none;
    transition: color 0.2s ease;

    :deep(.ellipsis-text) {
      flex: 1;
      min-width: 0;
      text-decoration: underline;
      text-decoration-color: transparent;
      text-underline-offset: 3px;
      transition: text-decoration-color 0.2s ease;
    }

    .node-link-icon {
      flex-shrink: 0;
    }

    &:hover,
    &:focus-visible {
      color: var(--td-brand-color, #2563eb);

      :deep(.ellipsis-text) {
        text-decoration-color: currentColor;
      }
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color, #2563eb);
      outline-offset: 2px;
    }
  }

  .related-gpu-popover {
    display: inline-flex;
    align-items: center;
  }

  .gpu-eye-trigger {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 24px;
    height: 24px;
    padding: 0;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: #697886;
    cursor: pointer;
    transition: color 0.2s ease, background-color 0.2s ease;

    &:hover,
    &:focus-visible {
      color: var(--td-brand-color, #2563eb);
      background: rgb(37 99 235 / 8%);
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color, #2563eb);
      outline-offset: 2px;
    }
  }

  .gpu-eye-icon {
    color: currentColor;
    font-size: 16px;
  }

  .related-gpu-count-text {
    color: #324558;
    font-size: 16px;
    font-weight: 500;
    line-height: 28px;
  }

  .basic-info-summary {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 16px;
  }

  .summary-item {
    display: flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
  }

  .summary-item-allocation {
    display: inline-flex;
    align-items: center;
    gap: 6px;

    svg {
      width: 18px;
      height: 18px;
      flex-shrink: 0;
    }
  }

  .summary-item-label {
    width: 120px;
    color: #939ea9;
    font-size: 14px;
    line-height: 24px;
    flex-shrink: 0;
  }

  .summary-item-value {
    flex: 1;
    color: #324558;
    font-size: 14px;
    line-height: 24px;
    min-width: 0;
    overflow: hidden;
  }

  .summary-identity-value {
    overflow: visible;
    overflow-wrap: anywhere;
  }

  .image-reference {
    display: block;
    width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    cursor: help;
  }

  .summary-item-image :deep(.ellipsis-text) {
    vertical-align: top;
  }

  &.is-en {
    .summary-item-label { width: 120px; }
  }
}

.task-trend-row {
  container: metric-trends / inline-size;
  display: flex;
  flex-wrap: wrap;
  gap: 16px;

  > .home-block {
    flex: 1 1 calc(50% - 10px);
    min-width: 0;
    margin-bottom: 0;
  }
}

// Narrow rows stack like the other trend pages, though these single-line charts have no legend.
@container metric-trends (max-width: 699px) {
  .task-trend-row > .home-block {
    flex-basis: 100%;
  }
}

.workload-overview {
  .row {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(180px, 100%), 1fr));
    gap: 8px;
    align-items: stretch;
    margin: 0;
  }

  .row-card {
    display: flex;
    align-items: center;
    min-width: 0;
    gap: 8px;
    padding: 15px 20px;
    border-radius: 8px;
    border: 0;
    background-color: #f5f7fa;
  }

  .row-card-content {
    display: flex;
    align-items: center;
    gap: 20px;
    width: 100%;
    min-width: 0;
  }

  .row-card-content-icon {
    width: 40px;
    height: 40px;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 10px;
    border-radius: 8px;
    background: #fff;
    box-shadow:
      0 2px 8px 0 rgb(2 5 8 / 4%),
      0 6px 20px 0 rgb(2 5 8 / 8%);
    flex-shrink: 0;
  }

  .row-card-content-icon :deep(svg) {
    font-size: 20px;
  }

  .row-card-content-info {
    flex: 1;
    min-width: 0;
  }

  .row-card-title {
    display: flex;
    align-items: center;
    gap: 4px;
    font-size: 16px;
    font-weight: 500;
    color: #324558;
    line-height: 28px;
    min-height: 28px;
    overflow-wrap: anywhere;
  }

  .row-card-sub-title {
    display: flex;
    align-items: center;
    gap: 2px;
    color: #939ea9;
    font-size: 12px;
    line-height: 20px;
  }

  .row-card-meta {
    margin-top: 2px;
    color: #6b7785;
    font-size: 12px;
    line-height: 18px;
  }
}

.workload-trend-filter {
  margin-top: 24px;
}

.workload-split-devices {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.relative-gpu-tooltip-content {
  width: 400px;
  max-width: 50vw;
  max-height: 40vh;
  overflow: auto;
  display: flex;
  flex-direction: column;
  gap: 18px;
  padding: 16px 12px;
  font-size: 14px;
  font-weight: 400;
  line-height: 22px;
  text-align: left;
}

.popup-title {
  color: #1d2b3a;
  font-size: 14px;
  font-weight: 500;
}

.related-gpu-table {
  width: 100%;
  border-collapse: collapse;
  table-layout: fixed;
}

.related-gpu-table__model {
  width: 140px;
}

.related-gpu-table__uuid {
  width: 220px;
}

.related-gpu-table thead th {
  padding: 10px 12px;
  background: #f5f7fa;
  color: #939ea9;
  font-size: 14px;
  font-weight: 400;
  text-align: left;
}

.related-gpu-table thead th:first-child {
  border-top-left-radius: 8px;
  border-bottom-left-radius: 8px;
}

.related-gpu-table thead th:last-child {
  border-top-right-radius: 8px;
  border-bottom-right-radius: 8px;
}

.related-gpu-table tbody td {
  padding: 10px 12px;
  color: #1d2b3a;
  font-size: 14px;
  font-weight: 400;
}

.related-gpu-table tbody td.related-gpu-table__model {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.relative-gpu-tooltip-content .node-link-container {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  max-width: 100%;
  color: #1d2b3a;
  text-decoration: none;
  border-radius: 3px;
  cursor: pointer;

  &:not(.node-link-container--plain):hover,
  &:not(.node-link-container--plain):focus-visible {
    color: var(--td-brand-color, #2563eb);

    .text {
      text-decoration: underline;
      text-underline-offset: 3px;
    }

    .related-gpu-link-icon {
      color: currentColor;
    }
  }

  &:not(.node-link-container--plain):focus-visible {
    outline: 2px solid var(--td-brand-color, #2563eb);
    outline-offset: 2px;
  }

  &.node-link-container--plain {
    color: #697886;
    cursor: default;
  }
}

.relative-gpu-tooltip-content .node-link-container .text {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.related-gpu-link-icon {
  flex-shrink: 0;
  color: #697886;
  font-size: 14px;
}

.task-trend-card {
  display: flex;
  flex-direction: column;

  :deep(.home-block-header) {
    align-items: flex-start;
    flex-wrap: wrap;
    gap: 8px 16px;
    margin-bottom: 10px;
  }

  :deep(.home-block-header .title) {
    flex-shrink: 0;
    white-space: nowrap;
    padding-top: 2px;
  }

  :deep(.home-block-header .extra) {
    display: flex;
    align-items: flex-end;
    margin-left: auto;
  }

  :deep(.home-block-content) {
    flex: 1;
    display: flex;
    flex-direction: column;
  }

  :deep(.metric-chart) {
    margin-top: auto;
  }
}

.task-trend-metric {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  min-width: 0;
  white-space: nowrap;

  & + & {
    margin-left: 16px;
    padding-left: 16px;
    border-left: 1px solid #e4ebf1;
  }

  &__value {
    color: #1d2b3a;
    font-size: 18px;
    font-weight: 600;
    line-height: 22px;
    font-variant-numeric: tabular-nums;

    &--empty {
      color: #939ea9;
      font-weight: 500;
    }
  }

  &__label {
    margin-top: 2px;
    color: #8693a0;
    font-size: 11px;
    font-weight: 400;
    line-height: 16px;
  }

  &--secondary &__value {
    color: #4b5e71;
    font-size: 14px;
    font-weight: 500;
    line-height: 22px;

    &.task-trend-metric__value--empty {
      color: #939ea9;
    }
  }
}

</style>
