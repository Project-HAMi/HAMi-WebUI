<template>
  <div ref="canvasRef" class="topology-canvas">
    <svg class="topology-canvas__edges" aria-hidden="true">
      <g
        v-for="edge in renderedEdges"
        :key="edge.key"
        class="topology-canvas__edge-group"
        :class="{ 'is-active': edge.active, 'is-dimmed': edge.dimmed, 'is-warning': edge.tone === 'warning', 'is-danger': edge.tone === 'danger', 'is-muted': edge.muted }"
      >
        <path :d="edge.d" class="topology-canvas__edge" />
        <circle :cx="edge.x1" :cy="edge.y1" :r="edge.active ? 3 : 2.5" class="topology-canvas__port" />
        <circle :cx="edge.x2" :cy="edge.y2" :r="edge.active ? 3 : 2.5" class="topology-canvas__port" />
      </g>
    </svg>

    <div class="topology-canvas__grid" :class="{ 'has-grid-node': hasGridNodeBox, 'is-bare-pod': isBarePod }">
      <section class="topology-col">
        <header class="topology-col__title">{{ $t('task.group.columnWorkload') }}</header>
        <div class="topology-col__body">
          <div
            :ref="setNodeRef(rootNodeId)"
            role="button"
            tabindex="0"
            class="topology-node topology-root"
            :class="{
              'is-selected': selectedId === rootNodeId || (isBarePod && selectedId === graph.root.id),
              'is-dimmed': dim(rootNodeId),
              'is-issue': barePod && isIssueStatus(barePod.status),
              'is-pending': barePod && barePod.status === 'pending',
              'is-abnormal': barePod && isIssueStatus(barePod.status) && barePod.status !== 'pending',
            }"
            @click="$emit('select', rootNodeId)"
            @keydown.enter.self="$emit('select', rootNodeId)"
          >
            <div class="topology-root__head">
              <span class="topology-root__icon" aria-hidden="true"><svg-icon :icon="kindIcon" /></span>
              <div class="topology-root__titles">
                <span class="topology-root__name">
                  <svg-icon v-if="barePod" :icon="statusIcon(barePod)" class="topology-root__status" aria-hidden="true" />
                  <span>{{ owner.name || '--' }}</span>
                </span>
                <span class="topology-root__sub">
                  <span class="topology-root__kind" :title="`${owner.kind || 'Pod'} / ${summary.namespace || '--'}`">{{ owner.kind || 'Pod' }} / {{ summary.namespace || '--' }}</span>
                  <MetricHelp v-if="noteKey" :description="$t(noteKey)" :help-label="$t('task.group.resolutionNoteLabel')" />
                </span>
                <span v-if="barePod && !barePod.pending && barePod.totalRestarts > 0" class="topology-root__restart">
                  {{ $t('task.group.restartsShort', { count: barePod.totalRestarts }, barePod.totalRestarts) }}
                </span>
              </div>
            </div>
            <dl class="topology-root__summary">
              <div>
                <dt>{{ $t('task.group.gpuCount') }}</dt>
                <dd>
                  <InlineTooltip v-if="hasPartialUnconfirmed" :content="$t('task.group.allocationUnconfirmedPartialTooltip')">{{ rootCardCountText }}</InlineTooltip>
                  <template v-else>{{ rootCardCountText }}</template>
                </dd>
              </div>
              <div>
                <dt>{{ $t('task.group.allocatedMemory') }}</dt>
                <dd>
                  <InlineTooltip v-if="hasPartialUnconfirmed" :content="$t('task.group.allocationUnconfirmedPartialTooltip')">{{ rootMemoryText }}</InlineTooltip>
                  <template v-else>{{ rootMemoryText }}</template>
                </dd>
              </div>
              <div>
                <dt>{{ $t('task.group.allocatedCompute') }}</dt>
                <dd>
                  <InlineTooltip v-if="hasPartialUnconfirmed" :content="$t('task.group.allocationUnconfirmedPartialTooltip')">{{ computeText }}</InlineTooltip>
                  <template v-else>{{ computeText }}</template>
                </dd>
              </div>
            </dl>
            <p v-if="summary.source?.name" class="topology-root__source">
              {{ $t('task.group.startedBy', { kind: summary.source.kind, name: summary.source.name }) }}
            </p>
          </div>
        </div>
      </section>

      <section v-if="!isBarePod" class="topology-col">
        <header class="topology-col__title">{{ $t('task.group.columnMembers') }}</header>
        <div class="topology-col__list topology-col__body">
          <div
            v-for="group in graph.groups"
            :key="group.id"
            :ref="setNodeRef(group.id)"
            class="topology-group"
            :class="{ 'is-selected': selectedId === group.id, 'is-dimmed': dimGroup(group) }"
          >
            <button type="button" class="topology-group__head" @click="$emit('select', group.id)">
              <span class="topology-group__name">
                {{ groupTitle(group, owner.name, t) }}
                <span v-if="group.kind === 'revision' && revisionCount > 1 && hasNewestRevision" class="topology-group__age" :class="{ 'is-new': group.newest }">
                  {{ group.newest ? $t('task.group.newRevision') : $t('task.group.oldRevision') }}
                </span>
              </span>
              <span class="topology-group__count">{{ group.readyCount }}/{{ group.total }}</span>
            </button>

            <div v-if="graph.compact" class="topology-group__compact">
              <span v-if="group.pendingCount">{{ $t('task.group.pendingCount', { count: group.pendingCount }, group.pendingCount) }}</span>
              <span v-if="group.abnormalCount" class="is-danger">{{ $t('task.group.abnormalCount', { count: group.abnormalCount }, group.abnormalCount) }}</span>
              <span v-if="compactUnreadyCount(group)" class="is-unready">{{ $t('task.group.unreadyCount', { count: compactUnreadyCount(group) }, compactUnreadyCount(group)) }}</span>
              <span v-if="group.total > 0 && !group.pendingCount && !group.abnormalCount && compactUnreadyCount(group) === 0 && group.readyCount === group.total">{{ $t('task.group.allReady') }}</span>
            </div>

            <div v-else class="topology-group__pods">
              <button
                v-for="pod in group.pods"
                :key="pod.id"
                :ref="setNodeRef(pod.id)"
                type="button"
                class="topology-pod"
                :class="{
                  'is-selected': selectedId === pod.id,
                  'is-dimmed': dim(pod.id),
                  'is-issue': isIssueStatus(pod.status),
                  'is-pending': pod.status === 'pending',
                  'is-abnormal': isIssueStatus(pod.status) && pod.status !== 'pending',
                }"
                @click="$emit('select', pod.id)"
              >
                <span class="topology-pod__top">
                  <svg-icon :icon="statusIcon(pod)" class="topology-pod__icon" aria-hidden="true" />
                  <span class="topology-pod__sr-only">{{ pod.name }}</span>
                  <span class="topology-pod__name" :title="podTooltip(pod)" aria-hidden="true">
                    <span class="topology-pod__name-head">{{ splitPodDisplayName(pod.name).head }}</span><span v-if="splitPodDisplayName(pod.name).tail" class="topology-pod__name-tail">{{ splitPodDisplayName(pod.name).tail }}</span>
                  </span>
                  <span v-if="!podSubtitle(pod)" class="topology-pod__resource" :class="{ 'is-muted': !isActivePendingPod(pod) && !pod.cardKeys.length }" :title="podResourceTitle(pod)">{{ podResource(pod) }}</span>
                </span>
                <span v-if="podSubtitle(pod)" class="topology-pod__meta">
                  <span
                    class="topology-pod__sub"
                    :class="{
                      'is-pending': isActivePendingPod(pod),
                      'is-restart': !isActivePendingPod(pod) && pod.totalRestarts > 0,
                      'is-unready': !isActivePendingPod(pod) && isUnreadyRunningPod(pod) && pod.totalRestarts === 0,
                    }"
                  >{{ podSubtitle(pod) }}</span>
                  <span
                    class="topology-pod__resource"
                    :class="{ 'is-warning': isActivePendingPod(pod), 'is-muted': !isActivePendingPod(pod) && !pod.cardKeys.length }"
                    :title="podResourceTitle(pod)"
                  >{{ podResource(pod) }}</span>
                </span>
              </button>
            </div>

            <button v-if="!graph.compact && (group.hiddenCount > 0 || group.expanded)" type="button" class="topology-group__toggle" @click="toggle(group.key)">
              {{ group.expanded ? $t('task.group.collapseMembers') : $t('task.group.expandMembers', { count: group.hiddenCount }) }}
            </button>
          </div>
        </div>
      </section>

      <section class="topology-col">
        <header class="topology-col__title">{{ $t('task.group.columnDevices') }}</header>
        <div v-if="nodeCardGroups.length" class="topology-col__list">
          <div
            v-for="nodeGroup in nodeCardGroups"
            :key="nodeGroup.key"
            :ref="nodeGroup.grid ? setNodeRef(nodeGroup.id) : undefined"
            class="topology-node-box"
            :class="{ 'is-grid': nodeGroup.grid, 'is-active': nodeGroupActive(nodeGroup), 'is-dimmed': nodeGroupDimmed(nodeGroup) }"
          >
            <div v-if="nodeGroup.name" class="topology-node-box__head">
              <span class="topology-node-box__identity">
                <svg-icon icon="vgpu-node" class="topology-node-box__icon" aria-hidden="true" />
                <RouterLink v-if="nodeGroup.to" class="topology-node-box__link" :to="nodeGroup.to" :title="nodeGroup.name">
                  <span>{{ nodeGroup.name }}</span>
                </RouterLink>
                <span v-else class="topology-node-box__name" :title="nodeGroup.name">{{ nodeGroup.name }}</span>
              </span>
              <span class="topology-node-box__count">{{ $t('task.group.cardsCount', { count: nodeGroup.cards.length }, nodeGroup.cards.length) }}</span>
            </div>
            <div class="topology-node-box__cards">
              <div v-for="card in nodeGroup.cards" :key="card.id" :ref="setNodeRef(card.id)">
                <GpuCard
                  :card="card"
                  :selected="selectedId === card.id"
                  :dimmed="dim(card.id)"
                  :show-node="false"
                  @select="$emit('select', card.id)"
                />
              </div>
            </div>
          </div>
        </div>
        <div v-else class="topology-col__body">
          <div class="topology-empty">{{ hasUnconfirmed ? $t('task.group.allocationUnconfirmed') : $t('task.group.noAllocation') }}</div>
        </div>
      </section>
    </div>
  </div>
</template>

<script setup>
import { computed, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { useI18n } from 'vue-i18n';
import InlineTooltip from '@/components/InlineTooltip.vue';
import MetricHelp from '@/components/MetricHelp.vue';
import { buildNodeDetailLocation } from '@/views/nodes/detail-location.mjs';
import {
  formatComputeEquivalent,
  formatMemoryGiB,
  getResolutionNoteKey,
  workloadKindIcon,
} from '../workload-group-display.mjs';
import {
  buildTopologyGraph,
  compactUnreadyCount,
  getBarePod,
  groupTitle,
  isIssueStatus,
  requestText,
  selectTopology,
  splitPodDisplayName,
} from '../workload-topology.mjs';
import GpuCard from './GpuCard.vue';
import useTopologyEdges from './useTopologyEdges.js';

const props = defineProps({
  detail: { type: Object, required: true },
  selectedId: { type: String, default: '' },
});
defineEmits(['select']);

const { t, locale } = useI18n();
const canvasRef = ref(null);
const expanded = ref(new Set());
const toggle = (key) => {
  const next = new Set(expanded.value);
  if (next.has(key)) next.delete(key);
  else next.add(key);
  expanded.value = next;
};
watch(() => props.detail?.summary?.owner?.uid, () => {
  expanded.value = new Set();
});

const graph = computed(() => buildTopologyGraph(props.detail, { expandedGroups: expanded.value }));
watch(
  [() => props.selectedId, () => props.detail],
  ([selId]) => {
    if (!selId || !selId.startsWith('pod:') || graph.value.compact) return;
    const matchGroup = graph.value.groups.find(
      (g) => g.hiddenCount > 0 && g.members.some((p) => p.id === selId) && !g.pods.some((p) => p.id === selId),
    );
    if (matchGroup && !expanded.value.has(matchGroup.key)) {
      const next = new Set(expanded.value);
      next.add(matchGroup.key);
      expanded.value = next;
    }
  },
  { immediate: true },
);
const selection = computed(() => selectTopology(graph.value, props.selectedId));
const summary = computed(() => props.detail.summary || {});
const owner = computed(() => summary.value.owner || {});
const barePod = computed(() => getBarePod(graph.value));
const isBarePod = computed(() => Boolean(barePod.value));
const rootNodeId = computed(() => barePod.value?.id || graph.value.root.id);
const allocated = computed(() => summary.value.allocated || {});
const hasUnconfirmed = computed(() => (
  allocated.value.hasUnconfirmed !== undefined && allocated.value.hasUnconfirmed !== null
    ? Boolean(allocated.value.hasUnconfirmed)
    : graph.value.groups.some((g) => g.members.some((p) => p.hasUnconfirmed))
));
const isUnconfirmedOnly = computed(() => !allocated.value.hasAllocation && hasUnconfirmed.value);
const hasPartialUnconfirmed = computed(() => Boolean(allocated.value.hasAllocation) && hasUnconfirmed.value);
const kindIcon = computed(() => workloadKindIcon(owner.value));
const noteKey = computed(() => getResolutionNoteKey(summary.value.resolutionNote));
const rootCardCountText = computed(() => (isUnconfirmedOnly.value ? '--' : String(allocated.value.cardCount || 0)));
const computeText = computed(() => (
  isUnconfirmedOnly.value
    ? '--'
    : formatComputeEquivalent(allocated.value.computeCores, allocated.value.coresKnown, t)
));
const rootMemoryText = computed(() => {
  if (isUnconfirmedOnly.value) return '--';
  const memMiB = Number(allocated.value.memoryMib || 0);
  const hasUnknownOwn = graph.value.cards.some((card) => card.ownMemoryComplete === false);
  if (hasUnknownOwn && memMiB === 0) return '--';
  return formatMemoryGiB(memMiB);
});
const revisionCount = computed(() => graph.value.groups.filter((g) => g.kind === 'revision').length);
const hasNewestRevision = computed(() => graph.value.groups.some((g) => g.kind === 'revision' && g.newest));

const nodeCardGroups = computed(() => {
  const byNode = new Map();
  const list = [];
  for (const card of graph.value.cards) {
    const key = card.nodeUid || card.nodeName || '__unknown__';
    let entry = byNode.get(key);
    if (!entry) {
      entry = {
        key,
        id: `nodebox:${key}`,
        name: card.nodeName || '',
        to: buildNodeDetailLocation({ uid: card.nodeUid, nodeName: card.nodeName }),
        cards: [],
        podUids: new Set(),
      };
      byNode.set(key, entry);
      list.push(entry);
    }
    entry.cards.push(card);
    for (const uid of card.podUids || []) entry.podUids.add(uid);
  }
  return list.map((entry) => ({
    ...entry,
    // One Pod fanning out to 4+ GPUs on the same Node uses a compact 2-column grid
    // with one clean Pod -> Node wire instead of a tall 1x8 waterfall.
    grid: !graph.value.compact && entry.cards.length >= 4 && entry.podUids.size === 1,
  }));
});
const hasGridNodeBox = computed(() => nodeCardGroups.value.some((g) => g.grid));
const cardToGridBox = computed(() => {
  const map = new Map();
  for (const nodeGroup of nodeCardGroups.value) {
    if (nodeGroup.grid) {
      for (const card of nodeGroup.cards) map.set(card.id, nodeGroup.id);
    }
  }
  return map;
});
const displayEdges = computed(() => {
  const boxOf = cardToGridBox.value;
  const sourceEdges = isBarePod.value
    ? graph.value.edges.filter((edge) => edge.from === barePod.value.id)
    : graph.value.edges;
  if (!boxOf.size) return sourceEdges;
  const merged = new Map();
  const out = [];
  for (const edge of sourceEdges) {
    const boxId = boxOf.get(edge.to);
    if (!boxId) {
      out.push({ ...edge, sourceKeys: [edge.key] });
      continue;
    }
    const mergedKey = `${edge.from}->${boxId}`;
    let entry = merged.get(mergedKey);
    if (!entry) {
      entry = { ...edge, key: mergedKey, to: boxId, sourceKeys: [edge.key] };
      merged.set(mergedKey, entry);
      out.push(entry);
    } else {
      entry.sourceKeys.push(edge.key);
      if (edge.tone === 'danger') entry.tone = 'danger';
      else if (edge.tone === 'warning' && entry.tone !== 'danger') entry.tone = 'warning';
      if (!edge.muted) entry.muted = false;
    }
  }
  return out;
});

const { paths, setNodeRef, scheduleCompute } = useTopologyEdges({
  containerRef: canvasRef,
  edges: displayEdges,
});
watch([graph, locale], scheduleCompute, { flush: 'post' });

const dim = (id) => selection.value.active && !selection.value.nodes.has(id);
const dimGroup = (group) => dim(group.id) && !group.pods.some((p) => selection.value.nodes.has(p.id));
const renderedEdges = computed(() => paths.value.map((edge) => {
  const keys = edge.sourceKeys || [edge.key];
  const active = selection.value.active && keys.some((k) => selection.value.edges.has(k));
  return { ...edge, active, dimmed: selection.value.active && !active };
}));

const nodeGroupActive = (nodeGroup) => (
  selection.value.active && nodeGroup.cards.some((c) => selection.value.nodes.has(c.id))
);
const nodeGroupDimmed = (nodeGroup) => (
  selection.value.active && nodeGroup.cards.every((c) => !selection.value.nodes.has(c.id))
);

const STATUS_ICONS = { success: 'status-schedulable', closed: 'status-completed', error: 'status-unschedulable', failed: 'status-unschedulable', not_ready: 'status-unschedulable', unknown: 'status-unschedulable', abnormal: 'status-unschedulable' };
const isActivePendingPod = (pod) => Boolean(pod?.pending && pod.status !== 'terminating');
const isUnreadyRunningPod = (pod) => Boolean(pod && pod.status === 'success' && !pod.ready);
const statusIcon = (pod) => (isUnreadyRunningPod(pod) ? 'status-unmanaged' : (STATUS_ICONS[pod?.status] || 'status-unmanaged'));
const podSubtitle = (pod) => {
  if (pod.status === 'terminating') return t('task.statusTerminating');
  if (pod.pending) return t('task.statusPending');
  const parts = [];
  if (isUnreadyRunningPod(pod)) parts.push(t('task.group.podNotReadyShort'));
  if (pod.totalRestarts > 0) parts.push(t('task.group.restartsShort', { count: pod.totalRestarts }, pod.totalRestarts));
  return parts.join(t('task.group.listSeparator'));
};
const podTooltip = (pod) => {
  const base = pod.nodeName ? `${pod.name} (${pod.nodeName})` : pod.name;
  if (!isUnreadyRunningPod(pod)) return base;
  const reasonKey = pod.statusDetail?.podReady === 'Unknown'
    ? 'task.statusInfo.podScopeReadinessUnknown'
    : 'task.statusInfo.podScopeNotReady';
  return `${base}\n${t(reasonKey)}`;
};
const podResource = (pod) => {
  if (isActivePendingPod(pod)) return requestText(pod, t);
  if (!pod.cardKeys.length) {
    return pod.hasUnconfirmed ? t('task.group.allocationUnconfirmed') : t('task.group.noGpu');
  }
  if (pod.memoryComplete === false && Number(pod.memoryMiB || 0) === 0) return '--';
  return formatMemoryGiB(pod.memoryMiB);
};
const podResourceTitle = (pod) => (
  !isActivePendingPod(pod) && pod.cardKeys.length && pod.hasUnconfirmed
    ? t('task.group.allocationUnconfirmedPartialTooltip')
    : undefined
);
</script>

<style scoped lang="scss">
.topology-canvas {
  position: relative;
  padding: 20px 22px;
  overflow-x: auto;
  border-radius: 10px;
  background: #f7f9fc;

  &__edges {
    position: absolute;
    inset: 0;
    z-index: 2;
    width: 100%;
    height: 100%;
    overflow: visible;
    pointer-events: none;
  }

  &__edge-group {
    transition: opacity 160ms ease;

    &.is-muted .topology-canvas__edge {
      stroke-dasharray: 3 3;
    }

    &.is-active {
      .topology-canvas__edge {
        stroke: #2563eb;
        stroke-width: 2;
      }

      .topology-canvas__port {
        fill: #2563eb;
      }
    }

    &.is-warning {
      .topology-canvas__edge {
        stroke: #e37318;
      }

      .topology-canvas__port {
        fill: #e37318;
      }
    }

    &.is-danger {
      .topology-canvas__edge {
        stroke: #d54941;
      }

      .topology-canvas__port {
        fill: #d54941;
      }
    }

    &.is-dimmed {
      opacity: 0.2;
    }
  }

  &__edge {
    fill: none;
    stroke: #cbd5e1;
    stroke-width: 1.5;
    stroke-linecap: round;
    transition: stroke 160ms ease, stroke-width 160ms ease;
  }

  &__port {
    fill: #94a3b8;
    stroke: #fff;
    stroke-width: 1.5;
    transition: fill 160ms ease;
  }

  &__grid {
    position: relative;
    z-index: 1;
    display: grid;
    grid-template-columns: minmax(220px, 0.9fr) minmax(220px, 0.95fr) minmax(300px, 1.25fr);
    gap: clamp(20px, 2.4vw, 36px);
    align-items: start;
    min-width: 764px;

    &.is-bare-pod {
      grid-template-columns: minmax(260px, 0.9fr) minmax(300px, 1.2fr);
      align-items: stretch;
      min-width: 560px;
    }

    &.has-grid-node {
      grid-template-columns: minmax(220px, 0.9fr) minmax(210px, 0.9fr) minmax(480px, 1.9fr);
      align-items: stretch;

      &.is-bare-pod {
        grid-template-columns: minmax(250px, 0.85fr) minmax(480px, 1.85fr);
      }
    }

    &.is-bare-pod,
    &.has-grid-node {
      .topology-col__body {
        display: flex;
        flex: 1;
        flex-direction: column;
        justify-content: center;
      }
    }
  }
}

.topology-col {
  display: flex;
  flex-direction: column;
  gap: 10px;
  min-width: 0;

  &__title {
    padding-left: 2px;
    color: #697886;
    font-size: 12px;
    line-height: 18px;
  }

  &__list {
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
}

.topology-node,
.topology-pod {
  border: 1px solid #e4ebf1;
  background: #fff;
  text-align: left;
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
  }

  &.is-dimmed {
    opacity: 0.45;
  }
}

.topology-root {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 14px;
  border-radius: 10px;

  &.is-pending {
    border-style: dashed;
    border-color: #f3c89b;
    background: #fffaf3;

    &:hover {
      border-color: #e69b4c;
    }

    &:focus-visible {
      box-shadow: 0 0 0 2px rgb(227 115 24 / 26%);
    }

    .topology-root__summary {
      background: rgb(255 255 255 / 72%);
    }

    &.is-selected {
      border-style: solid;
      border-color: #e37318;
      background: #fff5e6;

      .topology-root__summary {
        background: #fff;
        box-shadow: inset 0 0 0 1px #f6dec1;
      }
    }
  }

  &.is-abnormal {
    border-style: dashed;
    border-color: #f2b8b5;
    background: #fff7f6;

    &:hover {
      border-color: #e2837e;
    }

    &:focus-visible {
      box-shadow: 0 0 0 2px rgb(213 73 65 / 26%);
    }

    .topology-root__summary {
      background: rgb(255 255 255 / 72%);
    }

    &.is-selected {
      border-style: solid;
      border-color: #d54941;
      background: #fef0ef;

      .topology-root__summary {
        background: #fff;
        box-shadow: inset 0 0 0 1px #f7d6d4;
      }
    }
  }

  &__head {
    display: flex;
    align-items: center;
    gap: 10px;
    min-width: 0;
  }

  &__icon {
    display: inline-flex;
    flex: none;
    align-items: center;
    justify-content: center;
    width: 38px;
    height: 38px;
    border: 1px solid #eef2f6;
    border-radius: 8px;
    background: #fff;
    box-shadow: 0 1px 4px rgb(2 5 8 / 5%), 0 2px 8px rgb(2 5 8 / 4%);
    font-size: 20px;
  }

  &__titles {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  &__name {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: #1d2b3a;
    font-size: 14px;
    font-weight: 600;
    line-height: 20px;
    overflow-wrap: anywhere;
  }

  &__status {
    flex: none;
    font-size: 14px;
  }

  &__sub {
    display: flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
    color: #939ea9;
    font-size: 12px;
    line-height: 18px;
  }

  &__kind {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__restart {
    color: #b45309;
    font-size: 12px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &.is-selected {
    .topology-root__summary {
      background: #fff;
      box-shadow: inset 0 0 0 1px #e2ebfc;
    }
  }

  &__summary {
    display: grid;
    grid-template-columns: auto auto auto;
    justify-content: space-between;
    gap: 10px;
    margin: 0;
    padding: 10px 12px;
    border-radius: 8px;
    background: #f5f7fa;
    transition: background-color 160ms ease, box-shadow 160ms ease;

    div {
      display: flex;
      flex-direction: column;
      gap: 2px;
      min-width: 0;
    }

    dt {
      color: #697886;
      font-size: 11px;
      line-height: 16px;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    dd {
      margin: 0;
      color: #1d2b3a;
      font-size: 13px;
      font-weight: 600;
      line-height: 20px;
      font-variant-numeric: tabular-nums;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
    }
  }

  &__source {
    margin: 0;
    color: #697886;
    font-size: 12px;
  }
}

.topology-group {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 10px;
  border: 1px solid #e4ebf1;
  border-radius: 10px;
  background: #fff;
  transition: border-color 160ms ease, opacity 160ms ease;

  &.is-selected {
    border-color: #2563eb;
  }

  &.is-dimmed {
    opacity: 0.45;
  }

  &__head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 2px 4px;
    border: 0;
    background: transparent;
    font: inherit;
    cursor: pointer;
  }

  &__name {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    color: #1d2b3a;
    font-size: 13px;
    font-weight: 600;
  }

  &__age {
    padding: 0 4px;
    border-radius: 3px;
    background: #eef2f6;
    color: #697886;
    font-size: 11px;
    font-weight: 400;
    line-height: 18px;

    &.is-new {
      background: #e8f0fe;
      color: #2563eb;
    }
  }

  &__count {
    flex: none;
    color: #697886;
    font-size: 12px;
    font-variant-numeric: tabular-nums;
  }

  &__pods {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  &__compact {
    display: flex;
    flex-wrap: wrap;
    gap: 10px;
    padding: 0 4px;
    color: #697886;
    font-size: 12px;

    .is-danger {
      color: #d54941;
    }

    .is-unready {
      color: #8a6830;
    }
  }

  &__toggle {
    padding: 5px 8px;
    border: 0;
    border-radius: 6px;
    background: #f5f7fa;
    color: #2563eb;
    font: inherit;
    font-size: 12px;
    cursor: pointer;

    &:hover {
      background: #eff6ff;
    }
  }
}

.topology-pod {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 8px 10px;
  border-radius: 8px;
  background: #fafbfd;
  font: inherit;

  &.is-pending {
    border-style: dashed;
    border-color: #f3c89b;
    background: #fffaf3;

    &:hover {
      border-color: #e69b4c;
    }

    &:focus-visible {
      box-shadow: 0 0 0 2px rgb(227 115 24 / 26%);
    }

    &.is-selected {
      border-style: solid;
      border-color: #e37318;
      background: #fff5e6;
    }
  }

  &.is-abnormal {
    border-style: dashed;
    border-color: #f2b8b5;
    background: #fff7f6;

    &:hover {
      border-color: #e2837e;
    }

    &:focus-visible {
      box-shadow: 0 0 0 2px rgb(213 73 65 / 26%);
    }

    &.is-selected {
      border-style: solid;
      border-color: #d54941;
      background: #fef0ef;
    }
  }

  &__top {
    position: relative;
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }

  &__sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }

  &__icon {
    flex: none;
    font-size: 14px;
  }

  &__name {
    display: flex;
    flex: 1;
    align-items: baseline;
    min-width: 0;
    overflow: hidden;
    color: #324558;
    font-size: 12px;
    font-weight: 500;
    line-height: 18px;
    white-space: nowrap;
  }

  &__name-head {
    flex: 0 1 auto;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__name-tail {
    flex: none;
    white-space: nowrap;
  }

  &__meta {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 8px;
    padding-left: 20px;
    color: #939ea9;
    font-size: 12px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &__sub {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;

    &.is-pending {
      flex: none;
    }

    &.is-restart {
      flex: none;
      color: #b45309;
    }

    &.is-unready {
      flex: none;
      color: #8a6830;
    }
  }

  &__resource {
    flex: none;
    color: #697886;
    font-size: 12px;
    font-weight: 400;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
    text-align: right;

    &.is-muted {
      color: #939ea9;
    }

    &.is-warning {
      flex: 0 1 auto;
      color: #e37318;
    }
  }
}

.topology-node-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 10px;
  border: 1px dashed #cbd5e1;
  border-radius: 12px;
  background: rgb(255 255 255 / 55%);
  transition: border-color 160ms ease, background-color 160ms ease, opacity 160ms ease;

  &.is-active {
    border-color: #93b4f2;
    background: rgb(242 247 255 / 45%);
  }

  &.is-dimmed {
    opacity: 0.55;
  }

  &__head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 0 2px;
    font-size: 12px;
    line-height: 18px;
  }

  &__identity {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    min-width: 0;
  }

  &__icon {
    flex: none;
    color: #7c8d9e;
    font-size: 13px;
  }

  &__link,
  &__name {
    min-width: 0;
    overflow: hidden;
    color: #526477;
    font-weight: 500;
    text-overflow: ellipsis;
    white-space: nowrap;
    text-decoration: none;
  }

  &__link:hover,
  &__link:focus-visible {
    color: var(--td-brand-color, #2563eb);
    text-decoration: underline;
    text-underline-offset: 3px;
  }

  &__count {
    flex: none;
    color: #939ea9;
    font-size: 11.5px;
    font-variant-numeric: tabular-nums;
  }

  &__cards {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  &.is-grid {
    .topology-node-box__cards {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 8px;
    }

    :deep(.gpu-card) {
      height: 100%;
      justify-content: space-between;
      gap: 8px;
      padding: 10px 12px;
    }
  }
}

.topology-empty {
  padding: 24px 14px;
  border: 1px dashed #cbd5e1;
  border-radius: 10px;
  background: #fff;
  color: #697886;
  font-size: 12px;
  text-align: center;
}
</style>
