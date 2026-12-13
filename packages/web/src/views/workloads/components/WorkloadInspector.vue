<template>
  <block-box variant="detail" class="workload-inspector">
    <header class="inspector-head">
      <div class="inspector-head__lead">
        <span class="inspector-head__icon" aria-hidden="true">
          <VendorMark v-if="target.kind === 'card' && card" :vendor="card.vendor" :size="18">
            <svg-icon icon="vgpu-card" />
          </VendorMark>
          <svg-icon v-else :icon="headerIcon" />
        </span>
        <div class="inspector-head__titles">
          <div class="inspector-head__top">
            <h3 class="inspector-head__name" :title="title">{{ title }}</h3>
            <WorkloadStatus v-if="target.kind === 'pod' && pod" :workload="podStatusModel" />
          </div>
          <p v-if="target.kind === 'card' && card" class="inspector-head__uuid" :title="card.deviceId">
            {{ card.deviceId }}
          </p>
          <div v-else-if="headerMetaItems.length" class="inspector-head__meta">
            <span
              v-for="item in headerMetaItems"
              :key="item.key"
              class="inspector-head__meta-item"
              :class="item.tone ? `is-${item.tone}` : ''"
              :title="item.text"
            >{{ item.text }}</span>
          </div>
        </div>
      </div>

      <div class="inspector-head__actions">
        <RouterLink v-if="headerNodeLink" class="vgpu-resource-link inspector-head__node" :to="headerNodeLink.to">
          <svg-icon icon="vgpu-node" class="inspector-head__node-icon" aria-hidden="true" />
          <span>{{ headerNodeLink.name }}</span>
        </RouterLink>
        <span v-else-if="headerNodeName" class="inspector-head__node-plain">
          <svg-icon icon="vgpu-node" class="inspector-head__node-icon" aria-hidden="true" />
          <span>{{ headerNodeName }}</span>
        </span>
        <RouterLink v-if="card" class="vgpu-resource-link" :to="cardLocation"><span>{{ cdt('task.group.openDevice') }}</span></RouterLink>
        <button type="button" class="inspector-close" :aria-label="$t('task.group.closeInspector')" @click="$emit('close')">
          <CloseIcon aria-hidden="true" />
        </button>
      </div>
    </header>

    <div class="inspector-body">
      <!-- Structured diagnostic / recovery conclusion -->
      <div
        v-if="activeAlert"
        class="inspector-alert"
        :class="[
          activeAlert.kind === 'abnormal'
            ? 'inspector-abnormal-strip'
            : (activeAlert.kind === 'recovery' ? 'inspector-recovery-strip' : 'inspector-issue'),
          { 'has-action': Boolean(activeAlert.action) },
        ]"
      >
        <div class="inspector-alert__main">
          <div class="inspector-alert__headline-row">
            <svg-icon :icon="activeAlert.icon" class="inspector-alert__icon" aria-hidden="true" />
            <div class="inspector-alert__headline-body">
              <span class="inspector-alert__headline">{{ activeAlert.headline }}</span>
              <span v-if="activeAlert.diagnosis" class="inspector-alert__diagnosis">{{ activeAlert.diagnosis }}</span>
              <span v-if="activeAlert.containerLabel" class="inspector-alert__tag">{{ activeAlert.containerLabel }}</span>
              <span v-if="activeAlert.reason" class="inspector-alert__code" :class="`is-${activeAlert.tone}`">{{ activeAlert.reason }}</span>
            </div>
          </div>

          <div
            v-if="activeAlert.target || (activeAlert.facts && activeAlert.facts.length) || (activeAlert.chips && activeAlert.chips.length)"
            class="inspector-alert__details"
          >
            <span v-if="activeAlert.target" class="inspector-alert__target">
              <span v-if="activeAlert.target.prefix" class="inspector-alert__target-prefix">{{ activeAlert.target.prefix }}</span>
              <button
                v-if="activeAlert.target.selectId"
                type="button"
                class="inspector-inline-link inspector-alert__target-name"
                @click="$emit('select', activeAlert.target.selectId)"
              >
                {{ activeAlert.target.name }}
              </button>
              <span v-else class="inspector-alert__target-name">{{ activeAlert.target.name }}</span>
              <span v-if="activeAlert.target.sub" class="inspector-alert__target-sub">{{ activeAlert.target.sub }}</span>
            </span>

            <span v-if="activeAlert.facts && activeAlert.facts.length" class="inspector-alert__facts">
              <span
                v-for="(fact, idx) in activeAlert.facts"
                :key="idx"
                class="inspector-alert__fact"
                :class="fact.tone ? `is-${fact.tone}` : ''"
              >{{ fact.text }}</span>
            </span>

            <span v-if="activeAlert.chips && activeAlert.chips.length" class="inspector-alert__chips">
              <span v-for="(chip, idx) in activeAlert.chips" :key="idx" class="inspector-chip">{{ chip }}</span>
            </span>
          </div>

          <p v-if="activeAlert.note" class="inspector-alert__note">{{ activeAlert.note }}</p>
          <p v-if="activeAlert.message" class="inspector-alert__message" :title="activeAlert.message">{{ activeAlert.message }}</p>
        </div>

        <div v-if="activeAlert.action" class="inspector-alert__action">
          <RouterLink v-if="activeAlert.action.kind === 'route'" class="inspector-action-btn" :to="activeAlert.action.to">
            <span>{{ activeAlert.actionLabel }}</span>
            <ChevronRightIcon aria-hidden="true" />
          </RouterLink>
          <button v-else type="button" class="inspector-action-btn" @click="dispatchAlertAction(activeAlert.action)">
            <span>{{ activeAlert.actionLabel }}</span>
            <ChevronRightIcon aria-hidden="true" />
          </button>
        </div>
      </div>

      <!-- Workload & bare Pod: graphical GPU footprint, co-tenancy & optional node placement -->
      <div
        v-if="(target.kind === 'root' || (target.kind === 'pod' && pod && isBarePod)) && cardSummary.cardCount > 0"
        class="inspector-overview"
        :class="{ 'has-placement': target.kind === 'root' && placementNodes.length > 0 }"
      >
        <section class="inspector-panel inspector-panel--allocation">
          <header class="inspector-panel__head">
            <div class="inspector-panel__models">
              <span
                v-for="(item, idx) in cardSummary.models"
                :key="`${item.vendor}-${item.model}-${idx}`"
                class="inspector-model-pill"
              >
                <VendorMark :vendor="item.vendor" :size="15">
                  <svg-icon icon="vgpu-card" />
                </VendorMark>
                <span class="inspector-model-pill__name">{{ item.model || $t('dashboard.unknownModel') }}</span>
                <span v-if="cardSummary.models.length > 1" class="inspector-model-pill__count">×{{ item.count }}</span>
              </span>
            </div>
            <div v-if="rootShapeBadges.length" class="inspector-panel__shapes">
              <span v-for="badge in rootShapeBadges" :key="badge.key" class="inspector-chip inspector-chip--shape">
                <svg-icon v-if="badge.icon" :icon="badge.icon" class="inspector-chip__icon" aria-hidden="true" />
                <span>{{ badge.label }}</span>
              </span>
            </div>
          </header>

          <div class="inspector-meters" :class="{ 'is-wide': target.kind !== 'root' || placementNodes.length === 0 }">
            <!-- Graphic 1: Occupied GPU memory footprint -->
            <div class="inspector-meter">
              <div class="inspector-meter__head">
                <span class="inspector-meter__title">{{ $t('task.group.occupiedMemoryLabel') }}</span>
                <span
                  class="inspector-meter__total"
                  :class="{ 'is-warning': cardSummary.memory.overAllocated, 'is-muted': !cardSummary.memory.allCapacityKnown }"
                >
                  <InlineTooltip
                    v-if="memoryMeterPartialTooltip"
                    :content="memoryMeterPartialTooltip"
                    :tone="cardSummary.memory.overAllocated ? 'danger' : 'default'"
                  >
                    {{ memoryMeterTotalText }}
                  </InlineTooltip>
                  <template v-else>{{ memoryMeterTotalText }}</template>
                </span>
              </div>
              <div v-if="cardSummary.memory.allCapacityKnown" class="inspector-bar" aria-hidden="true">
                <span
                  v-if="cardSummary.memory.ownPct > 0"
                  class="inspector-bar__seg inspector-bar__seg--own"
                  :style="{ width: `${cardSummary.memory.ownPct}%` }"
                />
                <span
                  v-if="cardSummary.memory.otherPct > 0"
                  class="inspector-bar__seg inspector-bar__seg--other"
                  :style="{ width: `${cardSummary.memory.otherPct}%` }"
                />
              </div>
              <div class="inspector-legend">
                <span class="inspector-legend__item">
                  <i class="inspector-swatch inspector-swatch--own" aria-hidden="true" />
                  <span class="inspector-legend__label">{{ $t('task.group.thisWorkloadShort') }}</span>
                  <strong class="inspector-legend__val">
                    <InlineTooltip v-if="ownMemoryPartialTooltip" :content="ownMemoryPartialTooltip">{{ ownMemoryDisplayText }}</InlineTooltip>
                    <template v-else>{{ ownMemoryDisplayText }}</template>
                  </strong>
                  <span v-if="cardSummary.memory.allCapacityKnown && showOwnMemoryPct" class="inspector-legend__pct">{{ cardSummary.memory.ownPct }}%</span>
                </span>
                <span v-if="cardSummary.memory.otherMiB > 0" class="inspector-legend__item">
                  <i class="inspector-swatch inspector-swatch--other" aria-hidden="true" />
                  <span class="inspector-legend__label">{{ $t(!cardSummary.memory.allAllocationsComplete ? 'task.group.otherOrUnattributedShort' : 'task.group.otherWorkloadsShort') }}</span>
                  <strong class="inspector-legend__val">{{ formatMemoryGiB(cardSummary.memory.otherMiB) }}</strong>
                </span>
                <span v-if="cardSummary.memory.allCapacityKnown && cardSummary.memory.freeMiB > 0" class="inspector-legend__item">
                  <i class="inspector-swatch inspector-swatch--free" aria-hidden="true" />
                  <span class="inspector-legend__label">{{ $t('task.group.freeMemoryShort') }}</span>
                  <strong class="inspector-legend__val">
                    <InlineTooltip v-if="!cardSummary.memory.allMemoryComplete" :content="freeMemoryPartialTooltip">--</InlineTooltip>
                    <template v-else>{{ formatMemoryGiB(cardSummary.memory.freeMiB) }}</template>
                  </strong>
                </span>
              </div>
            </div>

            <!-- Graphic 2: Co-tenancy distribution -->
            <div class="inspector-meter">
              <div class="inspector-meter__head">
                <span class="inspector-meter__title">{{ $t('task.group.coTenancyLabel') }}</span>
                <span class="inspector-meter__total">{{ $t('task.group.cardsCount', { count: cardSummary.cardCount }, cardSummary.cardCount) }}</span>
              </div>
              <div class="inspector-bar inspector-bar--segmented">
                <template v-for="seg in coTenancySegments" :key="seg.key">
                  <t-tooltip
                    v-if="seg.cardId && seg.incompleteCoTenancy"
                    :content="seg.tooltip"
                    :visible="isCoTenancyTipVisible(`bar:${seg.key}`)"
                    :overlay-inner-style="LONG_TEXT_TOOLTIP_STYLE"
                  >
                    <button
                      type="button"
                      class="inspector-bar__seg is-interactive"
                      :class="`inspector-bar__seg--${seg.tone}`"
                      :style="{ flex: `${seg.count} 0 0` }"
                      :aria-label="seg.tooltip"
                      @mouseenter="onCoTenancyEnter(`bar:${seg.key}`)"
                      @mouseleave="onCoTenancyLeave(`bar:${seg.key}`)"
                      @focus="onCoTenancyFocus(`bar:${seg.key}`)"
                      @blur="onCoTenancyBlur(`bar:${seg.key}`)"
                      @keydown.esc="dismissCoTenancyTip"
                      @click="$emit('select', seg.cardId)"
                    />
                  </t-tooltip>
                  <component
                    :is="seg.cardId ? 'button' : 'span'"
                    v-else
                    :type="seg.cardId ? 'button' : undefined"
                    class="inspector-bar__seg"
                    :class="[`inspector-bar__seg--${seg.tone}`, { 'is-interactive': Boolean(seg.cardId) }]"
                    :style="{ flex: `${seg.count} 0 0` }"
                    :title="seg.tooltip"
                    :aria-label="seg.cardId ? seg.tooltip : undefined"
                    @click="seg.cardId && $emit('select', seg.cardId)"
                  />
                </template>
              </div>
              <div class="inspector-legend">
                <template v-for="seg in coTenancySegments" :key="seg.key">
                  <t-tooltip
                    v-if="seg.cardId && seg.incompleteCoTenancy"
                    :content="seg.tooltip"
                    :visible="isCoTenancyTipVisible(`legend:${seg.key}`)"
                    placement="bottom"
                    :overlay-inner-style="LONG_TEXT_TOOLTIP_STYLE"
                  >
                    <button
                      type="button"
                      class="inspector-legend__item inspector-legend__btn"
                      :aria-label="seg.tooltip"
                      @mouseenter="onCoTenancyEnter(`legend:${seg.key}`)"
                      @mouseleave="onCoTenancyLeave(`legend:${seg.key}`)"
                      @focus="onCoTenancyFocus(`legend:${seg.key}`)"
                      @blur="onCoTenancyBlur(`legend:${seg.key}`)"
                      @keydown.esc="dismissCoTenancyTip"
                      @click="$emit('select', seg.cardId)"
                    >
                      <i class="inspector-swatch" :class="`inspector-swatch--${seg.tone}`" aria-hidden="true" />
                      <span class="inspector-legend__label">{{ seg.label }}</span>
                      <strong class="inspector-legend__val">{{ seg.count }}</strong>
                      <span v-if="seg.extra" class="inspector-legend__extra">{{ seg.extra }}</span>
                      <ChevronRightIcon class="inspector-legend__chevron" aria-hidden="true" />
                    </button>
                  </t-tooltip>
                  <button
                    v-else-if="seg.cardId"
                    type="button"
                    class="inspector-legend__item inspector-legend__btn"
                    :title="seg.tooltip"
                    @click="$emit('select', seg.cardId)"
                  >
                    <i class="inspector-swatch" :class="`inspector-swatch--${seg.tone}`" aria-hidden="true" />
                    <span class="inspector-legend__label">{{ seg.label }}</span>
                    <strong class="inspector-legend__val">{{ seg.count }}</strong>
                    <span v-if="seg.extra" class="inspector-legend__extra">{{ seg.extra }}</span>
                    <ChevronRightIcon class="inspector-legend__chevron" aria-hidden="true" />
                  </button>
                  <span v-else class="inspector-legend__item">
                    <i class="inspector-swatch" :class="`inspector-swatch--${seg.tone}`" aria-hidden="true" />
                    <span class="inspector-legend__label">{{ seg.label }}</span>
                    <strong class="inspector-legend__val">{{ seg.count }}</strong>
                  </span>
                </template>
              </div>
            </div>
          </div>
        </section>

        <section v-if="target.kind === 'root' && placementNodes.length" class="inspector-panel inspector-panel--nodes">
          <header class="inspector-panel__head">
            <h4 class="inspector-panel__title">{{ $t('task.group.placementLabel') }}</h4>
            <span class="inspector-panel__meta">{{ $t('task.group.nodeCount', { count: placementNodes.length }, placementNodes.length) }}</span>
          </header>
          <div class="inspector-nodes">
            <div v-for="item in placementNodes" :key="item.key" class="inspector-node">
              <RouterLink v-if="item.to" :to="item.to" class="inspector-node__link">
                <svg-icon icon="vgpu-node" class="inspector-node__icon" aria-hidden="true" />
                <span :title="item.name">{{ item.name }}</span>
                <svg-icon icon="jump" aria-hidden="true" />
              </RouterLink>
              <span v-else class="inspector-node__name" :title="item.name">
                <svg-icon icon="vgpu-node" class="inspector-node__icon" aria-hidden="true" />
                <span>{{ item.name }}</span>
              </span>
              <span class="inspector-node__cards">
                <span v-if="item.cardCount > 0" class="inspector-node__metric">
                  {{ $t('task.group.cardsCount', { count: item.cardCount }, item.cardCount) }}
                </span>
                <span v-else class="inspector-chip inspector-chip--muted">{{ $t('task.group.cpuOnlyBadge') }}</span>
              </span>
              <span class="inspector-node__memory">
                <template v-if="item.cardCount > 0">
                  <InlineTooltip
                    v-if="!item.ownMemoryComplete"
                    :content="$t('task.group.partialCardMemoryTooltip')"
                  >{{ item.memMiB === 0 ? '--' : formatMemoryGiB(item.memMiB) }}</InlineTooltip>
                  <template v-else>{{ formatMemoryGiB(item.memMiB) }}</template>
                </template>
              </span>
              <span class="inspector-node__pods" :class="{ 'is-shared': item.sharedByOwnPods }">
                {{ item.sharedByOwnPods
                  ? $t('task.group.membersSharedCard', { count: item.podCount }, item.podCount)
                  : $t('task.group.membersCount', { count: item.podCount }, item.podCount) }}
              </span>
            </div>
          </div>
        </section>
      </div>

      <!-- Workload fallback state & resolution notice -->
      <template v-if="target.kind === 'root'">
        <p v-if="cardSummary.cardCount === 0 && !activeAlert" class="inspector-empty-state">
          {{ summary.status === 'closed'
            ? $t('task.group.allocationState.released')
            : (hasUnconfirmedAllocation ? $t('task.group.allocationUnconfirmed') : $t('task.group.noObservedAllocation')) }}
        </p>

        <p v-if="noteKey" class="inspector-notice">{{ $t(noteKey) }}</p>
      </template>

      <!-- Group: complete member table -->
      <template v-else-if="target.kind === 'group' && group">
        <t-table
          row-key="uid"
          size="small"
          class="vgpu-table-skin"
          :data="group.members"
          :columns="memberColumns"
          :pagination="group.members.length > 10 ? { defaultPageSize: 10, total: group.members.length } : undefined"
          table-layout="auto"
        />
      </template>

      <!-- Pod: framed hairline container table -->
      <template v-else-if="target.kind === 'pod' && pod">
        <section class="inspector-section">
          <div class="inspector-section__head">
            <h4 class="inspector-section__title">{{ $t('task.detail.containerInfo') }}</h4>
            <button
              v-if="containerPartition.collapsibleCpu.length"
              type="button"
              class="inspector-link-toggle"
              @click="showCpuContainers = !showCpuContainers"
            >
              {{ showCpuContainers
                ? $t('task.group.hideCpuContainers')
                : $t('task.group.showCpuContainers', { count: containerPartition.collapsibleCpu.length }, containerPartition.collapsibleCpu.length) }}
            </button>
          </div>
          <div class="inspector-table">
            <ul class="inspector-list" :style="containerGridStyle">
              <li class="inspector-list__head" aria-hidden="true">
                <span>{{ $t('task.group.container') }}</span>
                <span v-if="hasContainerImageCol">{{ $t('task.image') }}</span>
                <span v-if="hasContainerStatusCol">{{ $t('task.status') }}</span>
                <span v-if="hasContainerDeviceCol">{{ $t('task.relatedGpu') }}</span>
                <span class="is-right">{{ containerValueColHeader }}</span>
                <span v-if="hasContainerActionCol" />
              </li>
              <li v-for="item in visibleContainerRows" :key="item.key" class="inspector-list__item">
                <component
                  :is="item.row.detailSupported === true ? RouterLink : 'div'"
                  class="inspector-row"
                  :class="{ 'inspector-row--interactive': item.row.detailSupported === true }"
                  :to="item.location"
                >
                  <span class="inspector-row__identity">
                    <span class="inspector-row__main">{{ item.row.name }}</span>
                    <span v-if="item.kindLabel" class="inspector-row__kind">{{ item.kindLabel }}</span>
                  </span>
                  <span v-if="hasContainerImageCol" class="inspector-row__image" :title="item.row.image">
                    {{ item.imageShort }}
                  </span>
                  <span v-if="hasContainerStatusCol" class="inspector-row__status">
                    <WorkloadStatus v-if="showContainerStatus" :workload="item.row" />
                    <span v-if="item.restartTokens.length" class="inspector-row__restarts">
                      <span
                        v-for="token in item.restartTokens"
                        :key="token.key"
                        class="inspector-row__restart-token"
                        :class="`is-${token.tone}`"
                      >{{ token.text }}</span>
                    </span>
                  </span>
                  <span
                    v-if="hasContainerDeviceCol"
                    class="inspector-row__device"
                    :title="item.deviceSummary?.title"
                  >
                    {{ item.deviceSummary?.label || '--' }}
                  </span>
                  <span
                    class="inspector-row__value"
                    :class="{
                      'is-muted': item.resourceDisplay.kind === 'muted',
                      'is-action': item.resourceDisplay.kind === 'action',
                    }"
                  >
                    <ContainerResourcePill :display="item.resourceDisplay" />
                  </span>
                  <span v-if="hasContainerActionCol" class="inspector-row__action">
                    <ChevronRightIcon v-if="item.row.detailSupported === true" class="inspector-row__chevron" aria-hidden="true" />
                  </span>
                </component>
              </li>
            </ul>
          </div>
        </section>
      </template>

      <!-- GPU: native DeviceFacts-style aligned metric strip + full-width whole-card split -->
      <template v-else-if="target.kind === 'card' && card">
        <div v-if="hasCardFacts" class="inspector-facts">
          <dl v-if="cardModeFact.primary" class="inspector-fact">
            <dt>{{ $t('task.group.allocationShapeLabel') }}</dt>
            <dd>
              <span class="inspector-fact__mode">
                <svg-icon v-if="cardModeFact.icon" :icon="cardModeFact.icon" aria-hidden="true" />
                <span>{{ cardModeFact.primary }}</span>
              </span>
              <span v-if="cardModeFact.secondary" class="inspector-fact__sub">{{ cardModeFact.secondary }}</span>
            </dd>
          </dl>

          <dl v-if="ownCardPods.length" class="inspector-fact inspector-fact--members">
            <dt>{{ $t('task.group.ownCardMembers') }}</dt>
            <dd class="inspector-card-members" :title="ownCardPods.map((m) => m.name).join('\n')">
              <button
                v-for="member in ownCardPods.slice(0, 2)"
                :key="member.id"
                type="button"
                class="inspector-inline-link inspector-card-members__link"
                @click="$emit('select', member.id)"
              >
                {{ member.name }}
              </button>
              <span v-if="ownCardPods.length > 2" class="inspector-chip inspector-chip--muted">
                {{ $t('task.group.moreMembers', { count: ownCardPods.length - 2 }) }}
              </span>
            </dd>
          </dl>

          <dl v-if="cardSensors.temperature" class="inspector-fact inspector-fact--sensor">
            <dt>{{ cdt('card.detail.gpuTemperature') }}</dt>
            <dd>{{ cardSensors.temperature }}</dd>
          </dl>

          <dl v-if="cardSensors.power" class="inspector-fact inspector-fact--sensor">
            <dt>{{ cdt('card.detail.gpuPower') }}</dt>
            <dd>{{ cardSensors.power }}</dd>
          </dl>
        </div>

        <section class="inspector-section inspector-section--split">
          <div class="inspector-section__head">
            <h4 class="inspector-section__title">{{ cdt('task.group.cardSplit') }}</h4>
          </div>
          <DeviceSplit
            :show-device="false"
            stack-summary
            :device="split.device"
            :containers="split.containers"
            :total-containers="split.totalContainers"
            :truncated="split.truncated"
            :highlight="{ podUids: card.podUids || [] }"
            :status="split.status"
            @retry="loadCard"
          />
        </section>
      </template>
    </div>
  </block-box>
</template>

<script setup lang="jsx">
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { useI18n } from 'vue-i18n';
import { ChevronRightIcon, CloseIcon } from 'tdesign-icons-vue-next';
import apiClient from '@/api/client.mjs';
import BlockBox from '@/components/BlockBox.vue';
import DeviceSplit from '@/components/DeviceSplit.vue';
import InlineTooltip from '@/components/InlineTooltip.vue';
import { LONG_TEXT_TOOLTIP_STYLE } from '@/components/tooltip-policy.mjs';
import { useKeyedTooltip } from '@/components/useCoordinatedTooltip.mjs';
import VendorMark from '@/components/VendorMark.vue';
import { parseDeviceSplitPage } from '@/components/device-split.mjs';
import { deviceWording } from '@/components/device-copy.mjs';
import { getSplitIcon } from '@/components/split-mode.mjs';
import { formatOptionalTelemetry } from '@/views/accelerators/optional-telemetry-display.mjs';
import { buildNodeDetailLocation } from '@/views/nodes/detail-location.mjs';
import WorkloadStatus from '../WorkloadStatus.vue';
import { buildWorkloadDetailLocation } from '../workload-identity.mjs';
import {
  formatMemoryGiB,
  getResolutionNoteKey,
  partitionPodContainers,
  renderPodResourceSummary,
  renderResourceSummaryPill,
  workloadKindIcon,
} from '../workload-group-display.mjs';
import {
  buildActiveAlert,
  buildCardModeFact,
  buildContainerDeviceSummary,
  buildContainerResourceDisplay,
  buildContainerRestartTokens,
  buildCoTenancySegments,
  buildHeaderMetaItems,
  buildPlacementNodes,
  containerKindLabel,
  isSingleBareContainer,
  shortImage,
} from '../workload-inspector.mjs';
import {
  containerHasAbnormalLastTermination,
  containerRestartCount,
  formatCardShapePhrase,
  getBarePod,
  groupTitle,
  summarizeWorkloadCards,
} from '../workload-topology.mjs';

const props = defineProps({
  target: { type: Object, required: true },
  graph: { type: Object, required: true },
});
const emit = defineEmits(['close', 'select', 'open-scheduling']);

const { t } = useI18n();
const summary = computed(() => props.graph.root || {});
const ownerName = computed(() => summary.value.owner?.name || '');
const allPods = computed(() => props.graph.groups.flatMap((g) => g.members));
const hasUnconfirmedAllocation = computed(() => {
  const allocated = summary.value.allocated;
  if (allocated?.hasUnconfirmed !== undefined && allocated?.hasUnconfirmed !== null) {
    return Boolean(allocated.hasUnconfirmed);
  }
  return allPods.value.some((p) => p.hasUnconfirmed);
});
const group = computed(() => props.graph.groups.find((g) => g.id === props.target.id));
const pod = computed(() => allPods.value.find((p) => p.id === props.target.id));
const card = computed(() => props.graph.cards.find((c) => c.id === props.target.id));
const cdt = (key) => deviceWording(t(key), card.value?.vendor);
const isBarePod = computed(() => Boolean(getBarePod(props.graph)));

const headerIcon = computed(() => {
  if (props.target.kind === 'root') return workloadKindIcon(summary.value.owner);
  if (props.target.kind === 'group') return 'vgpu-task';
  return 'kubernetes';
});
const kindLabel = computed(() => {
  if (props.target.kind === 'group' && group.value) {
    if (group.value.kind === 'revision' && !group.value.singleRevision) return t('task.group.inspectorKind.revision');
    if (group.value.kind === 'role') return t('task.group.inspectorKind.role');
  }
  return t(`task.group.inspectorKind.${props.target.kind}`);
});
const title = computed(() => {
  if (props.target.kind === 'root') return ownerName.value || '--';
  if (props.target.kind === 'group') return group.value ? groupTitle(group.value, ownerName.value, t) : '--';
  if (props.target.kind === 'pod') return pod.value?.name || '--';
  return card.value?.model || card.value?.deviceId || '--';
});

const headerMetaItems = computed(() => buildHeaderMetaItems({
  kind: props.target.kind,
  summary: summary.value,
  group: group.value,
  pod: pod.value,
  kindLabel: kindLabel.value,
}, t));

// Node link in header actions: shown only for CPU-only scheduled Pods (GPU cards already live inside a linked Node box).
const headerNodeInfo = computed(() => {
  if (props.target.kind === 'pod' && pod.value && !pod.value.pending && !pod.value.cardKeys.length && pod.value.nodeName) {
    return {
      name: pod.value.nodeName,
      to: buildNodeDetailLocation({ uid: pod.value.nodeUid, nodeName: pod.value.nodeName }),
    };
  }
  return null;
});
const headerNodeLink = computed(() => (headerNodeInfo.value?.to ? headerNodeInfo.value : null));
const headerNodeName = computed(() => (headerNodeInfo.value && !headerNodeInfo.value.to ? headerNodeInfo.value.name : ''));

const cardLocation = computed(() => ({
  name: 'accelerator-detail',
  params: { uuid: card.value?.deviceId },
  ...(card.value?.nodeUid ? { query: { nodeUid: card.value.nodeUid } } : {}),
}));

// GPU split live loader
const split = reactive({ device: {}, containers: [], totalContainers: undefined, truncated: false, status: 'loading' });

const cardModeFact = computed(() => buildCardModeFact(card.value, split.device, t));
const cardSensors = computed(() => {
  const d = split.device || {};
  const temp = formatOptionalTelemetry(d.temperatureCelsius, '℃');
  const power = formatOptionalTelemetry(d.powerWatts, 'W');
  return {
    temperature: temp !== '--' ? temp : '',
    power: power !== '--' ? power : '',
  };
});
const ownCardPods = computed(() => {
  if (!card.value) return [];
  const uidSet = new Set(card.value.podUids || []);
  return allPods.value.filter((p) => uidSet.has(p.uid));
});
const hasCardFacts = computed(() => Boolean(
  cardModeFact.value.primary
  || ownCardPods.value.length
  || cardSensors.value.temperature
  || cardSensors.value.power,
));

// Graphical workload-level card summary (Root & Bare Pod)
const cardSummary = computed(() => summarizeWorkloadCards(props.graph.cards || []));

const rootShapeBadges = computed(() => {
  const cards = props.graph.cards || [];
  const byPhrase = new Map();
  for (const c of cards) {
    const phrase = formatCardShapePhrase(c.shapeInfo, c.mode, t);
    if (!phrase) continue;
    const existing = byPhrase.get(phrase);
    if (existing) {
      existing.count += 1;
    } else {
      byPhrase.set(phrase, { phrase, count: 1, icon: getSplitIcon(c.mode) || '' });
    }
  }
  const entries = [...byPhrase.values()].sort((a, b) => b.count - a.count || a.phrase.localeCompare(b.phrase));
  return entries.map((entry) => ({
    key: entry.phrase,
    icon: entries.length === 1 && entry.count === cards.length ? entry.icon : '',
    label: entries.length === 1 && entry.count === cards.length
      ? entry.phrase
      : `${entry.count} × ${entry.phrase}`,
  }));
});

const ownMemoryPartialTooltip = computed(() => (
  cardSummary.value.memory.allOwnMemoryComplete
    ? ''
    : t('task.group.partialCardMemoryTooltip')
));
const ownMemoryDisplayText = computed(() => {
  const mem = cardSummary.value.memory;
  if (!mem.allOwnMemoryComplete && mem.ownMiB === 0) return '--';
  return formatMemoryGiB(mem.ownMiB);
});
const showOwnMemoryPct = computed(() => !(
  !cardSummary.value.memory.allOwnMemoryComplete && cardSummary.value.memory.ownMiB === 0
));
const {
  isVisible: isCoTenancyTipVisible,
  open: openCoTenancyTip,
  close: closeCoTenancyTip,
  dismiss: dismissCoTenancyTip,
} = useKeyedTooltip();
const onCoTenancyEnter = (key) => openCoTenancyTip(key, 'hover');
const onCoTenancyLeave = (key) => closeCoTenancyTip(key, 'hover');
const onCoTenancyFocus = (key) => openCoTenancyTip(key, 'focus');
const onCoTenancyBlur = (key) => closeCoTenancyTip(key, 'focus');

const memoryMeterPartialTooltip = computed(() => {
  const mem = cardSummary.value.memory;
  if (!mem.allCapacityKnown || mem.allMemoryComplete) return '';
  return t('task.group.partialCardMemoryTooltip');
});
const freeMemoryPartialTooltip = computed(() => {
  const mem = cardSummary.value.memory;
  if (!mem.allCapacityKnown || mem.allMemoryComplete || mem.freeMiB <= 0) return '';
  return t('task.group.freeMemoryUncountedTooltip', { gap: formatMemoryGiB(mem.freeMiB) });
});

const memoryMeterTotalText = computed(() => {
  const mem = cardSummary.value.memory;
  if (!mem.allCapacityKnown) return t('task.group.partialCapacityUnknown');
  const usedText = !mem.allMemoryComplete && mem.cardMiB === 0 ? '--' : formatMemoryGiB(mem.cardMiB);
  return `${usedText} / ${formatMemoryGiB(mem.totalMiB)}`;
});

const coTenancySegments = computed(() => buildCoTenancySegments(cardSummary.value, t));
const placementNodes = computed(() => buildPlacementNodes(summary.value, props.graph));

const activeAlert = computed(() => buildActiveAlert(props.target, { graph: props.graph, pod: pod.value }, t));
const dispatchAlertAction = (action) => {
  if (!action) return;
  if (action.kind === 'open-scheduling') emit('open-scheduling', action.pod);
  else if (action.kind === 'select') emit('select', action.selectId);
};
const noteKey = computed(() => getResolutionNoteKey(summary.value.resolutionNote));

// Group members table
const groupHasRestarts = computed(() => Boolean(group.value?.members?.some((m) => m.totalRestarts > 0)));
const memberColumns = computed(() => [
  {
    colKey: 'name',
    title: t('task.group.columnMembers'),
    cell: (_h, { row }) => (
      <button type="button" class="vgpu-resource-link inspector-member-btn" onClick={() => emit('select', row.id)}><span>{row.name}</span></button>
    ),
  },
  {
    colKey: 'status',
    title: t('task.status'),
    cell: (_h, { row }) => (
      <WorkloadStatus
        workload={{
          status: row.status,
          pending: row.pending,
          statusDetail: row.statusDetail,
          scheduling: row.scheduling,
          createTime: row.createTime,
          scope: 'pod',
        }}
      />
    ),
  },
  ...(groupHasRestarts.value ? [{
    colKey: 'restarts',
    title: t('task.group.columnRestarts'),
    cell: (_h, { row }) => (row.totalRestarts > 0
      ? (
        <button type="button" class="vgpu-resource-link inspector-member-btn inspector-member-restart" onClick={() => emit('select', row.id)}>
          <span>{t('task.group.restartsShort', { count: row.totalRestarts }, row.totalRestarts)}</span>
        </button>
      )
      : <span class="inspector-member-muted">0</span>),
  }] : []),
  { colKey: 'node', title: t('task.node'), cell: (_h, { row }) => row.nodeName || '--' },
  {
    colKey: 'resource',
    title: t('task.resourceConfiguration'),
    cell: (_h, { row }) => renderPodResourceSummary(row, t, {
      mutedClass: 'inspector-member-muted',
    }),
  },
]);

// Pod containers
const showCpuContainers = ref(false);
watch(() => props.target.id, () => {
  showCpuContainers.value = false;
  dismissCoTenancyTip();
});
const podStatusModel = computed(() => (
  pod.value ? {
    status: pod.value.status,
    pending: pod.value.pending,
    statusDetail: pod.value.statusDetail,
    scheduling: pod.value.scheduling,
    createTime: pod.value.createTime,
    scope: 'pod',
  } : {}
));
const containerPartition = computed(() => partitionPodContainers(pod.value?.containers));
const visibleContainers = computed(() => (
  showCpuContainers.value
    ? [...containerPartition.value.primary, ...containerPartition.value.collapsibleCpu]
    : containerPartition.value.primary
));
const gpuContainerCount = computed(() => (
  (pod.value?.containers || []).filter((c) => c.allocationState === 'allocated' && (c.devices || []).length > 0).length
));
const containerHasRestartSignal = (row) => (
  containerRestartCount(row) > 0 || containerHasAbnormalLastTermination(row)
);
const showContainerStatus = computed(() => {
  const list = pod.value?.containers || [];
  if (list.some((c) => containerHasRestartSignal(c))) return true;
  if (list.length <= 1) return false;
  return list.some((c) => c.status !== pod.value?.status);
});
const visibleContainerRows = computed(() => {
  const currentPod = pod.value;
  const podCardCount = currentPod?.cardKeys?.length || 0;
  return visibleContainers.value.map((row) => ({
    row,
    key: `${row.name}/${row.kind}`,
    kindLabel: containerKindLabel(row.kind, t),
    imageShort: row.image ? shortImage(row.image) : '--',
    restartTokens: buildContainerRestartTokens(row, t),
    deviceSummary: buildContainerDeviceSummary(row, gpuContainerCount.value, podCardCount, t),
    resourceDisplay: buildContainerResourceDisplay(row, currentPod, isBarePod.value, t),
    location: row.detailSupported === true
      ? buildWorkloadDetailLocation({ podUid: currentPod?.uid, name: row.name })
      : undefined,
  }));
});
const ContainerResourcePill = ({ display }) => {
  if (display.kind === 'pill') return renderResourceSummaryPill(display.pill);
  return <span>{display.text}</span>;
};

const hasContainerImageCol = computed(() => visibleContainerRows.value.some((item) => Boolean(item.row.image)));
const hasContainerStatusCol = computed(() => visibleContainerRows.value.length > 0 && (
  showContainerStatus.value || visibleContainerRows.value.some((item) => item.restartTokens.length > 0)
));
const hasContainerDeviceCol = computed(() => visibleContainerRows.value.some((item) => Boolean(item.deviceSummary)));
const hasContainerActionCol = computed(() => visibleContainerRows.value.some((item) => item.row.detailSupported === true));
const containerValueColHeader = computed(() => (
  visibleContainers.value.length === 1 && isSingleBareContainer(visibleContainers.value[0], pod.value, isBarePod.value)
    ? t('common.operation')
    : t('task.resourceConfiguration')
));
const containerGridStyle = computed(() => {
  const cols = [hasContainerImageCol.value ? 'minmax(148px, 0.7fr)' : 'minmax(0, 1fr)'];
  if (hasContainerImageCol.value) cols.push('minmax(180px, 1.3fr)');
  if (hasContainerStatusCol.value) cols.push('auto');
  if (hasContainerDeviceCol.value) cols.push('auto');
  cols.push('auto');
  if (hasContainerActionCol.value) cols.push('auto');
  return { gridTemplateColumns: cols.join(' ') };
});

let controller = null;
const resetSplit = (deviceId = '') => {
  Object.assign(split, {
    device: deviceId ? { uuid: deviceId } : {},
    containers: [],
    totalContainers: undefined,
    truncated: false,
    status: 'loading',
  });
};
const loadCard = async () => {
  controller?.abort();
  const c = card.value;
  if (!c) {
    resetSplit();
    return;
  }
  controller = new AbortController();
  const { signal } = controller;
  resetSplit(c.deviceId);
  try {
    const [device, page] = await Promise.all([
      apiClient.getDevice(c.deviceId, { nodeUid: c.nodeUid || undefined, signal }),
      apiClient.listContainers({ deviceId: c.deviceId, nodeUid: c.nodeUid || undefined, page: 1, pageSize: 100 }, { signal }),
    ]);
    if (signal.aborted) return;
    const parsed = parseDeviceSplitPage(page, 100);
    const currentUids = new Set(c.podUids || []);
    const orderedContainers = [...parsed.items].sort((left, right) => (
      Number(currentUids.has(right?.podUid)) - Number(currentUids.has(left?.podUid))
    ));
    Object.assign(split, {
      device: { ...device, uuid: c.deviceId, nodeUid: device?.nodeUid || c.nodeUid },
      containers: orderedContainers,
      totalContainers: parsed.totalContainers,
      truncated: parsed.truncated,
      status: 'ready',
    });
  } catch {
    if (!signal.aborted) split.status = 'error';
  }
};
watch(() => (props.target.kind === 'card' ? props.target.id : ''), (id) => {
  if (id) loadCard();
  else {
    controller?.abort();
    resetSplit();
  }
}, { immediate: true });
onBeforeUnmount(() => {
  controller?.abort();
});
</script>

<style scoped lang="scss">
.workload-inspector {
  margin-top: 16px;
}

.inspector-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding-bottom: 14px;
  border-bottom: 1px solid #eef2f6;

  &__lead {
    display: flex;
    flex: 1;
    align-items: center;
    gap: 12px;
    min-width: 0;
  }

  &__icon {
    display: inline-flex;
    flex: none;
    align-items: center;
    justify-content: center;
    width: 36px;
    height: 36px;
    border: 1px solid #e6ecf2;
    border-radius: 8px;
    background: #fff;
    box-shadow: 0 1px 3px rgb(2 5 8 / 4%);
    color: #526477;
    font-size: 18px;
  }

  &__titles {
    display: flex;
    flex: 1;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  &__top {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }

  &__name {
    flex: 0 1 auto;
    min-width: 0;
    margin: 0;
    overflow: hidden;
    color: #1d2b3a;
    font-size: 15px;
    font-weight: 600;
    line-height: 22px;
    letter-spacing: -0.01em;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__uuid {
    margin: 0;
    overflow: hidden;
    color: #697886;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 18px;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    row-gap: 2px;
    overflow: hidden;
    color: #697886;
    font-size: 12px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &__meta-item {
    position: relative;
    display: inline-flex;
    align-items: center;
    white-space: nowrap;

    + .inspector-head__meta-item {
      margin-left: 10px;
      padding-left: 10px;

      &::before {
        position: absolute;
        top: 50%;
        left: 0;
        width: 1px;
        height: 11px;
        background: #dce3ec;
        content: '';
        transform: translateY(-50%);
      }
    }

    &.is-warning {
      color: #d97706;
    }

    &.is-danger {
      color: #d54941;
    }
  }

  &__actions {
    display: flex;
    flex: none;
    align-items: center;
    gap: 14px;
    font-size: 13px;

    .vgpu-resource-link > span {
      text-decoration: underline;
      text-decoration-color: var(--resource-link-underline);
      text-underline-offset: 3px;
    }
  }

  &__node,
  &__node-plain {
    display: inline-flex;
    align-items: center;
    gap: 5px;
  }

  &__node::after {
    align-self: center;
    margin-inline-start: 0;
  }

  &__node-plain {
    color: #526477;
    font-size: 12.5px;
  }

  &__node-icon {
    flex: none;
    font-size: 14px;
    opacity: 0.75;
  }
}

.inspector-close {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  padding: 0;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: #697886;
  outline: none;
  cursor: pointer;

  &:hover {
    background: #f1f4f7;
    color: #1d2b3a;
  }

  &:focus-visible {
    box-shadow: 0 0 0 2px rgb(37 99 235 / 24%);
  }
}

.inspector-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding-top: 14px;
}

.inspector-alert {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  align-items: center;
  gap: 12px 20px;
  padding: 13px 16px;
  border: 1px solid #e6ecf2;
  border-radius: 8px;
  background: #f7f9fc;

  &.has-action {
    grid-template-columns: minmax(0, 1fr) auto;
  }

  &__main {
    display: flex;
    flex-direction: column;
    gap: 7px;
    min-width: 0;
  }

  &__headline-row {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    min-width: 0;
  }

  &__headline-body {
    display: flex;
    flex: 1;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 4px 10px;
    min-width: 0;
  }

  &__icon {
    flex: none;
    margin-top: 2.5px;
    font-size: 15px;
  }

  &__headline {
    color: #1d2b3a;
    font-size: 13.5px;
    font-weight: 600;
    line-height: 20px;
  }

  &__diagnosis {
    position: relative;
    padding-left: 10px;
    color: #526477;
    font-size: 13px;
    line-height: 20px;

    &::before {
      position: absolute;
      top: 50%;
      left: 0;
      width: 1px;
      height: 12px;
      background: #d5dfe9;
      content: '';
      transform: translateY(-50%);
    }
  }

  &__tag {
    flex: none;
    color: #526477;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 18px;
  }

  &__code {
    flex: none;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    font-weight: 500;
    line-height: 18px;

    &.is-danger {
      color: #d54941;
    }

    &.is-warning {
      color: #d97706;
    }
  }

  &__details {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 14px;
    padding-left: 23px;
    font-size: 12.5px;
    line-height: 18px;
  }

  &__target {
    display: inline-flex;
    align-items: baseline;
    gap: 6px;
    min-width: 0;
  }

  &__target-prefix {
    color: #697886;
    font-size: 12px;
  }

  &__target-name {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
  }

  &__target-sub {
    color: #697886;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;

    &::before {
      margin-right: 6px;
      color: #c2cdd8;
      content: '/';
    }
  }

  &__facts {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    color: #526477;
    font-size: 12px;
    font-variant-numeric: tabular-nums;
  }

  &__fact {
    position: relative;

    + .inspector-alert__fact {
      margin-left: 10px;
      padding-left: 10px;

      &::before {
        position: absolute;
        top: 50%;
        left: 0;
        width: 1px;
        height: 11px;
        background: #dce3ec;
        content: '';
        transform: translateY(-50%);
      }
    }

    &.is-danger {
      color: #d54941;
      font-weight: 500;
    }
  }

  &__chips {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
  }

  &__note {
    margin: 0;
    padding-left: 23px;
    color: #697886;
    font-size: 12px;
    line-height: 18px;
  }

  &__message {
    display: -webkit-box;
    margin: 0;
    margin-left: 23px;
    padding: 7px 10px;
    overflow: hidden;
    border: 1px solid #e6ecf2;
    border-radius: 6px;
    background: #fff;
    color: #324558;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 18px;
    overflow-wrap: anywhere;
    -webkit-box-orient: vertical;
    -webkit-line-clamp: 2;
  }

  &__action {
    display: flex;
    flex: none;
    align-items: center;
  }
}

.inspector-chip {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 1px 7px;
  border: 1px solid #dfe6ee;
  border-radius: 5px;
  background: #fff;
  color: #324558;
  font-size: 12px;
  line-height: 18px;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;

  &--shape {
    font-weight: 500;
  }

  &--muted {
    border-color: #e6ecf2;
    background: #f5f7fa;
    color: #697886;
  }

  &__icon {
    flex: none;
    font-size: 13px;
    color: #526477;
  }
}

.inspector-action-btn {
  display: inline-flex;
  flex: none;
  align-items: center;
  gap: 4px;
  padding: 5px 12px;
  border: 1px solid #d5dfe9;
  border-radius: 6px;
  background: #fff;
  color: #1d2b3a;
  font: inherit;
  font-size: 12.5px;
  font-weight: 500;
  line-height: 20px;
  white-space: nowrap;
  text-decoration: none;
  outline: none;
  cursor: pointer;
  transition: border-color 140ms ease, color 140ms ease, background-color 140ms ease;

  &:hover {
    border-color: #93b4f2;
    background: #f5f9ff;
    color: var(--td-brand-color, #2563eb);
  }

  &:focus-visible {
    border-color: var(--td-brand-color, #2563eb);
    box-shadow: 0 0 0 2px rgb(37 99 235 / 18%);
  }

  svg {
    font-size: 14px;
    color: #697886;
  }

  &:hover svg {
    color: currentColor;
  }
}

// Graphical Root & Bare-Pod Overview
.inspector-overview {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px;

  &.has-placement {
    grid-template-columns: minmax(0, 1.25fr) minmax(0, 1fr);
  }
}

.inspector-panel {
  display: flex;
  flex-direction: column;
  gap: 10px;
  min-width: 0;
  padding: 13px 15px;
  border: 1px solid #e6ecf2;
  border-radius: 8px;
  background: #f7f9fc;

  &__head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 12px;
    min-width: 0;
  }

  &__title {
    margin: 0;
    color: #324558;
    font-size: 13px;
    font-weight: 600;
    line-height: 20px;
  }

  &__meta {
    color: #697886;
    font-size: 12px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &__models {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 12px;
    min-width: 0;
  }

  &__shapes {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
  }
}

.inspector-model-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  color: #1d2b3a;
  font-size: 13px;
  font-weight: 600;
  line-height: 20px;

  &__name {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__count {
    color: #697886;
    font-size: 12px;
    font-weight: 500;
    font-variant-numeric: tabular-nums;
  }
}

.inspector-meters {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 14px;
  padding: 12px 14px;
  border: 1px solid #eaeff5;
  border-radius: 8px;
  background: #fff;

  &.is-wide {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 14px 28px;
  }
}

.inspector-meter {
  display: flex;
  flex-direction: column;
  gap: 7px;
  min-width: 0;

  &__head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 10px;
    font-size: 12px;
    line-height: 18px;
  }

  &__title {
    color: #697886;
  }

  &__total {
    color: #324558;
    font-weight: 500;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;

    &.is-warning {
      color: #d54941;
    }

    &.is-muted {
      color: #7c8d9e;
      font-weight: 400;
    }
  }
}

.inspector-bar {
  display: flex;
  gap: 2px;
  width: 100%;
  height: 8px;
  overflow: hidden;
  border-radius: 999px;
  background: #edf1f5;

  &__seg {
    height: 100%;
    padding: 0;
    border: 0;
    transition: opacity 140ms ease, filter 140ms ease;

    &--own {
      background: #5b8ff9;
    }

    &--other {
      background: #cbd5e1;
    }

    &--sole {
      background: #2ec78d;
    }

    &--shared {
      background: #5b8ff9;
    }

    &--verify {
      background: #e37318;
    }

    &--unknown {
      background: #cbd5e1;
    }

    &.is-interactive {
      cursor: pointer;

      &:hover,
      &:focus-visible {
        filter: brightness(0.92);
        outline: none;
      }
    }
  }
}

.inspector-legend {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 14px;
  font-size: 12px;
  line-height: 18px;
  font-variant-numeric: tabular-nums;

  &__item {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    color: #526477;
  }

  &__label {
    color: #697886;
  }

  &__val {
    color: #1d2b3a;
    font-weight: 600;
  }

  &__pct,
  &__extra {
    color: #697886;
  }

  &__btn {
    padding: 1px 5px 1px 4px;
    margin: -1px -5px -1px -4px;
    border: 0;
    border-radius: 5px;
    background: transparent;
    font: inherit;
    cursor: pointer;
    transition: background-color 140ms ease, color 140ms ease;

    .inspector-legend__label,
    .inspector-legend__val {
      color: var(--td-brand-color, #2563eb);
    }

    &:hover,
    &:focus-visible {
      background: #edf4ff;
      outline: none;
    }
  }

  &__chevron {
    margin-left: -2px;
    color: var(--td-brand-color, #2563eb);
    font-size: 13px;
  }
}

.inspector-swatch {
  display: inline-block;
  flex: none;
  width: 8px;
  height: 8px;
  border-radius: 2px;

  &--own {
    background: #5b8ff9;
  }

  &--other {
    background: #cbd5e1;
  }

  &--free {
    background: #edf1f5;
    box-shadow: inset 0 0 0 1px #d8e1eb;
  }

  &--sole {
    background: #2ec78d;
  }

  &--shared {
    background: #5b8ff9;
  }

  &--verify {
    background: #e37318;
  }

  &--unknown {
    background: #cbd5e1;
  }
}

// Node placement table inside Root overview panel
.inspector-nodes {
  display: grid;
  flex: 1;
  align-content: start;
  grid-template-columns: minmax(0, 1fr) auto auto auto;
  border: 1px solid #eaeff5;
  border-radius: 8px;
  background: #fff;
  overflow: hidden;
}

.inspector-node {
  grid-column: 1 / -1;
  display: grid;
  grid-template-columns: subgrid;
  align-items: center;
  column-gap: 12px;
  min-width: 0;
  padding: 9px 12px;
  border-bottom: 1px solid #eef2f6;
  font-size: 12.5px;
  line-height: 20px;

  &:last-child {
    border-bottom: 0;
  }

  &__icon {
    flex: none;
    color: #7c8d9e;
    font-size: 14px;
  }

  &__link {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    color: #1d2b3a;
    font-weight: 500;
    text-decoration: none;

    > span {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    :deep(svg) {
      flex: none;
      width: 13px;
      height: 13px;
      color: #939ea9;
    }

    &:hover,
    &:focus-visible {
      color: var(--td-brand-color, #2563eb);

      > span {
        text-decoration: underline;
        text-underline-offset: 3px;
      }

      :deep(svg) {
        color: currentColor;
      }
    }
  }

  &__name {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    overflow: hidden;
    color: #1d2b3a;
    font-weight: 500;

    > span {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
  }

  &__cards,
  &__memory,
  &__pods {
    justify-self: end;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }

  &__metric {
    color: #324558;
    font-weight: 500;
  }

  &__memory {
    color: #526477;
  }

  &__pods {
    color: #697886;

    &.is-shared {
      color: #324558;
      font-weight: 500;
    }
  }
}

// Card Inspector aligned facts strip (modeled after native DeviceFacts.vue)
.inspector-facts {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.inspector-fact {
  display: flex;
  flex: 1 1 150px;
  flex-direction: column;
  justify-content: center;
  gap: 4px;
  min-width: 0;
  margin: 0;
  padding: 11px 14px;
  border-radius: 8px;
  background: #f5f7fa;

  dt {
    color: #697886;
    font-size: 12px;
    font-weight: 400;
    line-height: 16px;
  }

  dd {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 8px;
    min-width: 0;
    margin: 0;
    color: #1d2b3a;
    font-size: 14.5px;
    font-weight: 600;
    line-height: 22px;
    font-variant-numeric: tabular-nums;
  }

  &__mode {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;

    :deep(svg) {
      flex: none;
      width: 15px;
      height: 15px;
      color: #526477;
    }
  }

  &__sub {
    color: #697886;
    font-size: 12px;
    font-weight: 400;
  }

  &--members {
    flex: 2 1 240px;

    dd {
      font-size: 13px;
      font-weight: 500;
    }
  }

  &--sensor {
    flex: 0.7 1 110px;

    dd {
      font-size: 15px;
    }
  }
}

.inspector-card-members {
  &__link {
    max-width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
}

.inspector-empty-state {
  margin: 0;
  padding: 12px 14px;
  border: 1px solid #e6ecf2;
  border-radius: 8px;
  background: #fafbfd;
  color: #697886;
  font-size: 13px;
  line-height: 20px;
}

.inspector-inline-link {
  display: inline;
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--td-brand-color, #2563eb);
  font: inherit;
  text-decoration: underline;
  text-decoration-color: var(--resource-link-underline, rgb(37 99 235 / 45%));
  text-underline-offset: 3px;
  cursor: pointer;

  &:hover,
  &:focus-visible {
    color: #1d4ed8;
    text-decoration-color: currentColor;
    outline: none;
  }
}

.inspector-link-toggle {
  padding: 0;
  border: 0;
  background: transparent;
  color: var(--td-brand-color, #2563eb);
  font: inherit;
  font-size: 12px;
  cursor: pointer;

  &:hover {
    text-decoration: underline;
    text-underline-offset: 3px;
  }
}

.inspector-notice {
  margin: 0;
  padding: 10px 14px;
  border: 1px solid #e6ecf2;
  border-radius: 8px;
  background: #f7f9fc;
  color: #526477;
  font-size: 12px;
  line-height: 18px;
}

.inspector-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;

  &__head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
  }

  &__title {
    margin: 0;
    color: #324558;
    font-size: 13px;
    font-weight: 600;
    line-height: 20px;
  }
}

.inspector-table {
  border: 1px solid #e6ecf2;
  border-radius: 8px;
  background: #fff;
  overflow: hidden;
}

.inspector-list {
  display: grid;
  row-gap: 0;
  column-gap: 20px;
  max-height: 280px;
  margin: 0;
  padding: 0;
  overflow-y: auto;
  list-style: none;
  scrollbar-width: thin;
  scrollbar-color: #d4dce4 transparent;

  &__head {
    grid-column: 1 / -1;
    display: grid;
    grid-template-columns: subgrid;
    align-items: center;
    padding: 8px 0;
    border-bottom: 1px solid #e6ecf2;
    background: #f8fafc;
    color: #697886;
    font-size: 12px;
    font-weight: 500;
    line-height: 18px;

    > :first-child {
      padding-left: 14px;
    }

    > :last-child {
      padding-right: 14px;
    }

    .is-right {
      text-align: right;
    }
  }

  &__item {
    display: contents;

    &:last-child .inspector-row {
      border-bottom: 0;
    }
  }
}

.inspector-row {
  grid-column: 1 / -1;
  display: grid;
  grid-template-columns: subgrid;
  align-items: center;
  width: 100%;
  padding: 11px 0;
  border: 0;
  border-bottom: 1px solid #eef2f6;
  background: transparent;
  color: inherit;
  font: inherit;
  font-size: 13px;
  text-align: left;
  text-decoration: none;
  outline: none;
  transition: background-color 140ms ease;

  > :first-child {
    padding-left: 14px;
  }

  > :last-child {
    padding-right: 14px;
  }

  &--interactive {
    cursor: pointer;

    &:hover {
      background: #f7faff;

      .inspector-row__main,
      .inspector-row__chevron {
        color: var(--td-brand-color, #2563eb);
      }
    }

    &:focus-visible {
      box-shadow: inset 0 0 0 2px rgb(37 99 235 / 24%);
    }
  }

  &__identity {
    display: flex;
    align-items: baseline;
    gap: 6px;
    min-width: 0;
  }

  &__main {
    overflow: hidden;
    color: #1d2b3a;
    font-weight: 500;
    text-overflow: ellipsis;
    white-space: nowrap;
    transition: color 140ms ease;
  }

  &__kind {
    flex: none;
    color: #7c8d9e;
    font-size: 11.5px;
    line-height: 18px;
  }

  &__image {
    min-width: 0;
    overflow: hidden;
    color: #526477;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__status {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 8px;
    white-space: nowrap;
  }

  &__restarts {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }

  &__restart-token {
    &.is-warning {
      color: #b45309;
    }

    &.is-danger {
      color: #d54941;
      font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
      font-weight: 500;
    }

    &.is-muted {
      color: #697886;
    }
  }

  &__device {
    color: #526477;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 18px;
    white-space: nowrap;
  }

  &__value {
    color: #1d2b3a;
    font-size: 12.5px;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;

    &.is-muted {
      color: #939ea9;
    }

    &.is-action {
      color: var(--td-brand-color, #2563eb);
      font-weight: 500;
    }
  }

  &__action {
    display: inline-flex;
    align-items: center;
    justify-content: flex-end;
    min-width: 16px;
  }

  &__chevron {
    color: #939ea9;
    font-size: 14px;
    transition: color 140ms ease;
  }
}

.inspector-section--split {
  :deep(.split-rows) {
    max-height: 260px;
    padding-right: 4px;
    overflow-y: auto;
    scrollbar-width: thin;
    scrollbar-color: #d4dce4 transparent;
  }
}

:deep(.inspector-member-btn) {
  padding: 0;
  border: 0;
  background: transparent;
  font: inherit;
  text-align: left;
  cursor: pointer;

  > span {
    text-decoration: underline;
    text-decoration-color: var(--resource-link-underline);
    text-underline-offset: 3px;
  }
}

:deep(.inspector-member-restart) {
  color: #b45309;
  font-variant-numeric: tabular-nums;
}

:deep(.inspector-member-muted) {
  color: #939ea9;
}

@media (max-width: 960px) {
  .inspector-alert.has-action {
    grid-template-columns: minmax(0, 1fr);
  }

  .inspector-overview.has-placement {
    grid-template-columns: minmax(0, 1fr);
  }

  .inspector-meters.is-wide {
    grid-template-columns: minmax(0, 1fr);
  }

  .inspector-list {
    display: flex;
    flex-direction: column;

    &__head {
      display: none;
    }
  }

  .inspector-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 6px 12px;
    padding: 10px 14px;

    > :first-child {
      padding-left: 0;
    }

    > :last-child {
      padding-right: 0;
    }
  }
}
</style>
