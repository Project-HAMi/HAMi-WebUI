<template>
  <t-drawer
    :visible="Boolean(identityPod)"
    :header="t('scheduling.title')"
    :footer="false"
    :close-btn="true"
    size="min(600px, 100vw)"
    drawer-class-name="scheduling-drawer"
    :close-on-overlay-click="true"
    :close-on-esc-keydown="true"
    :role="identityPod ? 'dialog' : undefined"
    :aria-label="identityPod ? t('scheduling.title') : undefined"
    :aria-modal="identityPod ? 'true' : undefined"
    :aria-hidden="identityPod ? undefined : 'true'"
    :tabindex="identityPod ? 0 : -1"
    @keydown="onDialogKeydown"
    @close="$emit('close')"
  >
    <template #closeBtn><button type="button" class="scheduling-close" :aria-label="t('scheduling.close')"><CloseIcon aria-hidden="true" /></button></template>
    <section v-if="identityPod" ref="content" class="scheduling-content">
      <header class="sd-header">
        <div class="sd-header-top">
          <h2 class="sd-title">{{ identityPod.name }}</h2>
          <div class="sd-header-actions">
            <t-button
              v-if="!hideDiagnosis"
              class="sd-ghost-btn"
              variant="text"
              size="small"
              data-testid="sd-copy-summary"
              :aria-label="t('scheduling.copySummary')"
              :title="t('scheduling.copySummary')"
              @click="copySummary"
            >
              <template #icon><CheckIcon v-if="copiedKey === 'summary'" /><CopyIcon v-else /></template>
              {{ copiedKey === 'summary' ? t('scheduling.copied') : t('scheduling.copyShort') }}
            </t-button>
            <t-button
              class="sd-ghost-btn is-icon"
              variant="text"
              size="small"
              :aria-label="t('scheduling.refresh')"
              :title="t('scheduling.refresh')"
              :aria-busy="loading ? 'true' : 'false'"
              @click="refresh"
            >
              <template #icon><RefreshIcon class="sd-refresh-icon" :class="{ 'is-loading': loading }" /></template>
            </t-button>
          </div>
        </div>

        <div class="sd-meta-line">
          <span v-if="!hideDiagnosis" class="sd-state" :class="`is-${tone}`" data-testid="sd-stage">
            <svg-icon v-if="stageIcon" :icon="stageIcon" class="sd-state-icon" aria-hidden="true" />
            <span v-else class="sd-dot" aria-hidden="true" />
            <span>{{ t(stageLabelKey) }}</span>
          </span>
          <span v-if="!hideDiagnosis" class="sd-sep" aria-hidden="true" />
          <span class="sd-meta-mono">{{ identityPod.namespace }}</span>
          <template v-if="containerName">
            <span class="sd-sep" aria-hidden="true" />
            <span class="sd-meta-mono">{{ containerName }}</span>
          </template>
          <template v-if="!hideDiagnosis && pod.schedulerName">
            <span class="sd-sep" aria-hidden="true" />
            <span class="sd-meta-mono">{{ pod.schedulerName }}</span>
          </template>
          <template v-if="!hideDiagnosis && waitDuration">
            <span class="sd-sep" aria-hidden="true" />
            <span class="sd-meta-num">{{ t('scheduling.waitedFor', { duration: waitDuration }) }}</span>
          </template>
        </div>

        <div v-if="groupScope && groupScope.pendingCount > 1" class="sd-group-scope" data-testid="sd-group-scope">
          <span>{{ t('scheduling.groupScopeNotice', { name: groupScope.name, count: groupScope.pendingCount }) }}</span>
          <RouterLink v-if="groupScope.to" class="sd-link" :to="groupScope.to" @click="$emit('close')">
            <span>{{ t('scheduling.viewAllMembers') }}</span>
            <ChevronRightIcon class="sd-link-chevron" aria-hidden="true" />
          </RouterLink>
        </div>
      </header>

      <p v-if="loading && diagnosisInvalidated" class="sd-status-line" role="status">{{ t('scheduling.loading') }}</p>
      <p v-else-if="identityError" class="sd-notice" role="alert">{{ t(`scheduling.${identityError}`) }}</p>
      <p v-else-if="diagnosisInvalidated" class="sd-notice" role="alert">{{ t('scheduling.loadFailed') }}</p>
      <template v-else>
        <p v-if="loadError" class="sd-notice" role="alert">{{ t(response ? 'scheduling.previous' : 'scheduling.loadFailed') }}</p>

        <div class="scheduling-summary sd-verdict" :data-scheduling-stage="stage" :data-diagnostic-stage="diagnosticStage" data-testid="sd-conclusion">
          <ul v-if="isSingleExactReason" class="sd-reasons is-headline" data-testid="sd-reasons">
            <li v-for="reason in reasonItems" :key="reason.id">
              <svg-icon class="sd-reason-icon" :icon="reason.icon" aria-hidden="true" />
              <p class="sd-headline" data-testid="sd-headline">{{ reason.label }}</p>
            </li>
          </ul>
          <template v-else>
            <div class="sd-headline-row">
              <p class="sd-headline" data-testid="sd-headline">{{ headline }}</p>
              <time
                v-if="hasFailureSnippet && pod.bindFailureAt && pod.bindFailureMessage"
                class="sd-headline-time"
                :datetime="pod.bindFailureAt"
                :title="formatDate(pod.bindFailureAt)"
              >{{ formatAgo(pod.bindFailureAt) }}</time>
            </div>
            <ul v-if="reasonItems.length" class="sd-reasons" data-testid="sd-reasons">
              <li v-for="reason in reasonItems" :key="reason.id">
                <svg-icon class="sd-reason-icon" :icon="reason.icon" aria-hidden="true" />
                <span>{{ reason.label }}</span>
              </li>
            </ul>
          </template>

          <div
            v-if="hasFailureSnippet"
            class="sd-log-snippet"
            data-testid="sd-bind-failure"
          >
            <p v-if="pod.bindFailureMessage" class="sd-log-msg">{{ pod.bindFailureMessage }}</p>
            <p v-else class="sd-log-fallback">
              <span>{{ t(failureDetailLabelKey) }}</span>
              <time v-if="pod.bindFailureAt" class="sd-log-time" :datetime="pod.bindFailureAt" :title="formatDate(pod.bindFailureAt)">{{ formatAgo(pod.bindFailureAt) }}</time>
            </p>
          </div>

          <div v-if="stage === 'gated' && (pod.gates || []).length" class="sd-gates" data-testid="sd-gates">
            <span class="sd-gates-label">{{ t('scheduling.gates') }}</span>
            <code v-for="gate in pod.gates" :key="gate" class="sd-token">{{ gate }}</code>
          </div>

          <p v-if="primaryHint" class="sd-hint" data-testid="sd-hint">{{ primaryHint }}</p>
          <p v-if="breakdownView.hasVgpuModeMismatchHint && diagnosticStage === 'waiting'" class="sd-hint" data-testid="sd-vgpu-mode-hint">{{ t('scheduling.vgpuModeHint') }}</p>
          <p v-if="diagnosticStage === 'waiting' && pod.hasUnrecognizedClauses && reasonItems.length" class="sd-hint">{{ t('scheduling.unrecognizedTailNotice') }}</p>
          <p v-if="pod.preallocated && !pod.nodeName && diagnosticStage === 'waiting'" class="sd-hint">{{ t('scheduling.preallocated') }}</p>

          <div v-if="hasVerdictFooter" class="sd-verdict-foot" data-testid="sd-next-step">
            <div class="sd-actions-row">
              <RouterLink v-if="nextLink" class="sd-action-btn" :to="nextLink.to" data-testid="sd-next-link" @click="$emit('close')">
                <span>{{ nextLink.label }}</span>
                <ChevronRightIcon class="sd-link-chevron" aria-hidden="true" />
              </RouterLink>
              <template v-if="diagnosticStage === 'bound' && pod.nodeName && allocatedLinks.length">
                <RouterLink v-for="link in allocatedLinks" :key="link.container" class="sd-action-btn" :to="link.to" @click="$emit('close')">
                  <span>{{ t('scheduling.openAllocated', { name: link.container }) }}</span>
                  <ChevronRightIcon class="sd-link-chevron" aria-hidden="true" />
                </RouterLink>
              </template>
            </div>
          </div>
        </div>

        <dl v-if="hasProperties" class="sd-props">
          <div v-if="requestEvidence" class="sd-prop-row" data-testid="sd-evidence-line">
            <dt>{{ t('scheduling.evidence.requestLabel') }}</dt>
            <dd class="sd-prop-val">{{ requestEvidence }}</dd>
          </div>

          <div v-if="hasBackgroundNoise" class="sd-prop-row">
            <dt class="sd-prop-label-help">
              <span>{{ t('scheduling.otherNodes') }}</span>
              <MetricHelp :description="t('scheduling.backgroundHint')" :help-label="t('scheduling.otherNodes')" />
            </dt>
            <dd>
              <details class="sd-inline-fold is-value-only" data-testid="sd-background-noise">
                <summary>
                  <span class="sd-inline-fold-trigger">
                    <span>{{ breakdownView.backgroundNodeCount > 0 ? t('scheduling.backgroundCollapsed', { count: breakdownView.backgroundNodeCount }, breakdownView.backgroundNodeCount) : t('scheduling.backgroundCountOnly') }}</span>
                    <ChevronDownIcon class="sd-fold-chevron" aria-hidden="true" />
                  </span>
                </summary>
                <div class="sd-lock-card">
                  <ul class="sd-background-list">
                    <li v-for="item in breakdownView.background" :key="item.id">{{ item.label }}</li>
                  </ul>
                </div>
              </details>
            </dd>
          </div>

          <div
            v-if="pod.nodeName || pod.preallocatedNode"
            class="sd-prop-row"
            :data-testid="pod.nodeName ? undefined : 'sd-preallocated-node'"
          >
            <dt>{{ t(pod.nodeName ? 'scheduling.node' : 'scheduling.preallocatedNode') }}</dt>
            <dd class="sd-prop-inline">
              <RouterLink v-if="targetNodeLink" class="sd-link" :to="targetNodeLink" @click="$emit('close')">
                <span>{{ pod.nodeName || pod.preallocatedNode }}</span>
                <ChevronRightIcon class="sd-link-chevron" aria-hidden="true" />
              </RouterLink>
              <span v-else class="sd-prop-val">{{ pod.nodeName || pod.preallocatedNode }}</span>
              <template v-if="pod.bindPhase">
                <span class="sd-sep" aria-hidden="true" />
                <span class="sd-prop-muted" data-testid="sd-bind-phase">{{ bindPhaseLabel }}</span>
              </template>
            </dd>
          </div>

          <div v-else-if="pod.bindPhase" class="sd-prop-row" data-testid="sd-bind-phase">
            <dt>{{ t('scheduling.bindPhase') }}</dt>
            <dd class="sd-prop-val">{{ bindPhaseLabel }}</dd>
          </div>

          <div v-if="nodeLock" class="sd-prop-row is-fold">
            <dt class="sd-sr-only">{{ t('scheduling.nodeLock.summary') }}</dt>
            <dd class="sd-prop-full">
              <details class="sd-inline-fold" data-testid="sd-node-lock">
                <summary>
                  <span class="sd-prop-label sd-prop-label-help">
                    <span>{{ t('scheduling.nodeLock.summary') }}</span>
                    <span class="sd-inline-help" @click.stop.prevent>
                      <MetricHelp :description="t('scheduling.nodeLock.liveNote')" :help-label="t('scheduling.nodeLock.summary')" />
                    </span>
                  </span>
                  <span class="sd-inline-fold-trigger">
                    <span class="sd-inline-fold-title">{{ t('scheduling.nodeLock.liveSummary') }}</span>
                    <span v-if="nodeLock.lockedAt" class="sd-prop-muted">{{ formatAgo(nodeLock.lockedAt) }}</span>
                    <ChevronDownIcon class="sd-fold-chevron" aria-hidden="true" />
                  </span>
                </summary>
                <div class="sd-lock-card">
                  <dl class="sd-lock-grid">
                    <div v-if="nodeLock.nodeName && nodeLock.nodeName !== pod.preallocatedNode && nodeLock.nodeName !== pod.nodeName">
                      <dt>{{ t('scheduling.nodeLock.node') }}</dt>
                      <dd>
                        <RouterLink v-if="nodeLockNodeLink" class="sd-link" :to="nodeLockNodeLink" @click="$emit('close')">
                          <span>{{ nodeLock.nodeName }}</span>
                          <ChevronRightIcon class="sd-link-chevron" aria-hidden="true" />
                        </RouterLink>
                        <span v-else>{{ nodeLock.nodeName }}</span>
                      </dd>
                    </div>
                    <div>
                      <dt>{{ t('scheduling.nodeLock.holder') }}</dt>
                      <dd>{{ nodeLockHolderLabel }}</dd>
                    </div>
                    <div v-if="nodeLock.lockedAt">
                      <dt>{{ t('scheduling.nodeLock.lockedAt') }}</dt>
                      <dd><time :datetime="nodeLock.lockedAt" :title="formatDate(nodeLock.lockedAt)">{{ formatAgo(nodeLock.lockedAt) }}</time></dd>
                    </div>
                    <div>
                      <dt>{{ t('scheduling.nodeLock.raw') }}</dt>
                      <dd><code class="sd-lock-code">hami.io/mutex.lock={{ nodeLock.rawValue }}</code></dd>
                    </div>
                  </dl>
                </div>
              </details>
            </dd>
          </div>

          <div v-if="showFeedbackFact" class="sd-prop-row" data-testid="sd-last-feedback">
            <dt>{{ t('scheduling.lastFeedback') }}</dt>
            <dd>
              <time v-if="pod.lastFeedbackAt" class="sd-prop-val" :datetime="pod.lastFeedbackAt" :title="formatDate(pod.lastFeedbackAt)">{{ formatAgo(pod.lastFeedbackAt) }}</time>
              <span v-else class="sd-prop-muted">{{ t('scheduling.feedbackUnavailable') }}</span>
            </dd>
          </div>
        </dl>

        <details v-if="hasSecondaryDetails" class="sd-fold" data-testid="sd-constraints" :open="constraintsOpen" @toggle="onConstraintsToggle">
          <summary>
            <span class="sd-section-title">{{ t('scheduling.detailsSection') }}</span>
            <ChevronDownIcon class="sd-section-chevron" aria-hidden="true" />
          </summary>

          <div class="sd-fold-body">
            <div v-if="requestCards.length" class="sd-detail-block">
              <h4 class="sd-sub-title">{{ t('scheduling.requests') }}</h4>
              <div v-for="card in requestCards" :key="`${card.request.containerKind}/${card.request.container}`" class="sd-request">
                <p v-if="requestCards.length > 1 || card.request.containerKind !== 'regular'" class="sd-request-name">
                  {{ card.request.container }}<span v-if="card.request.containerKind !== 'regular'" class="sd-request-kind">{{ t(`scheduling.containerKind.${card.request.containerKind}`) }}</span>
                </p>
                <dl class="sd-req-list">
                  <div v-for="tile in card.tiles" :key="`${tile.kind}/${tile.name || ''}`" class="sd-req-row" :class="{ 'is-unset': tile.value === null }">
                    <dt :class="{ 'is-mono': tile.kind === 'raw' }">{{ tile.kind === 'raw' ? tile.name : t(`scheduling.resourceKind.${tile.kind}`) }}</dt>
                    <dd>
                      {{ tile.value ?? t('scheduling.notSet') }}
                      <template v-if="tile.ascendTemplate">
                        &middot; {{ t('scheduling.ascendTemplate', { name: tile.ascendTemplate.name }) }}
                        <template v-if="tile.ascendTemplate.aiCorePercent != null">
                          &middot; {{ t('scheduling.ascendTemplateAICore', { value: tile.ascendTemplate.aiCorePercent }) }}
                        </template>
                      </template>
                    </dd>
                  </div>
                </dl>
              </div>
              <p v-if="showImplicitMemoryHint" class="sd-footnote" data-testid="sd-implicit-memory-hint">{{ t('scheduling.implicitMemoryHint') }}</p>
            </div>

            <div v-if="hasConstraints" class="sd-detail-block">
              <h4 class="sd-sub-title">{{ t('scheduling.constraints') }}</h4>
              <dl class="sd-constraints">
                <div v-if="constraintView.nodeSelector.length">
                  <dt>{{ t('scheduling.constraintGroup.nodeSelector') }}</dt>
                  <dd><code v-for="item in constraintView.nodeSelector" :key="item" class="sd-token">{{ item }}</code></dd>
                </div>
                <div v-for="item in constraintView.device" :key="item.name">
                  <dt>
                    <span>{{ t(`scheduling.deviceConstraint.${item.key}`) }}</span>
                    <span class="sd-constraint-key">{{ item.name }}</span>
                  </dt>
                  <dd><code v-for="(value, index) in item.values" :key="index" class="sd-token" :title="item.name">{{ value }}</code></dd>
                </div>
                <div v-if="constraintView.priorityClassName">
                  <dt>{{ t('scheduling.constraintGroup.priorityClassName') }}</dt>
                  <dd><code class="sd-token">{{ constraintView.priorityClassName }}</code></dd>
                </div>
                <div v-if="constraintView.tolerations.length">
                  <dt>{{ t('scheduling.constraintGroup.tolerations') }}</dt>
                  <dd><code v-for="item in constraintView.tolerations" :key="item" class="sd-token">{{ item }}</code></dd>
                </div>
                <div v-for="(rule, ruleIndex) in constraintView.nodeAffinity" :key="`node-${ruleIndex}`">
                  <dt>{{ t('scheduling.withMode', { name: t('scheduling.constraintGroup.nodeAffinity'), mode: t(`scheduling.affinityMode.${rule.mode}`) }) }}</dt>
                  <dd class="sd-terms">
                    <div v-for="(term, termIndex) in rule.terms" :key="termIndex" class="sd-term">
                      <span v-if="rule.weights" class="sd-term-note">{{ t('scheduling.weight', { weight: rule.weights[termIndex] }) }}</span>
                      <code v-for="expression in term" :key="expression" class="sd-token">{{ expression }}</code>
                    </div>
                    <span v-if="rule.mode === 'required' && rule.terms.length > 1" class="sd-term-note">{{ t('scheduling.anyTerm') }}</span>
                  </dd>
                </div>
                <div v-for="(rule, ruleIndex) in constraintView.podAffinity" :key="`pod-${ruleIndex}`">
                  <dt>{{ t('scheduling.withMode', { name: t(`scheduling.constraintGroup.${rule.kind}`), mode: t(`scheduling.affinityMode.${rule.mode}`) }) }}</dt>
                  <dd class="sd-terms">
                    <div v-for="(term, termIndex) in rule.terms" :key="termIndex" class="sd-term">
                      <span v-if="term.weight !== undefined" class="sd-term-note">{{ t('scheduling.weight', { weight: term.weight }) }}</span>
                      <code v-for="expression in term.selector" :key="expression" class="sd-token">{{ expression }}</code>
                      <span v-if="term.topologyKey" class="sd-term-note">{{ t('scheduling.topologyKey', { key: term.topologyKey }) }}</span>
                      <span v-if="term.namespaces.length" class="sd-term-note">{{ t('scheduling.namespaces', { names: term.namespaces.join(', ') }) }}</span>
                    </div>
                  </dd>
                </div>
                <div v-if="constraintView.topology.length">
                  <dt>{{ t('scheduling.constraintGroup.topology') }}</dt>
                  <dd class="sd-terms">
                    <div v-for="(item, index) in constraintView.topology" :key="index" class="sd-term">
                      <code class="sd-token">{{ item.topologyKey }}</code>
                      <span class="sd-term-note">{{ t('scheduling.maxSkew', { skew: item.maxSkew }) }}</span>
                      <span v-if="item.whenUnsatisfiable" class="sd-term-note">{{ item.whenUnsatisfiable }}</span>
                    </div>
                  </dd>
                </div>
                <div v-if="constraintView.gates.length && stage !== 'gated'">
                  <dt>{{ t('scheduling.gates') }}</dt>
                  <dd><code v-for="gate in constraintView.gates" :key="gate" class="sd-token">{{ gate }}</code></dd>
                </div>
                <div v-for="item in constraintView.other" :key="item.name">
                  <dt class="sd-dt-code">{{ item.name }}</dt>
                  <dd><code class="sd-token">{{ item.value }}</code></dd>
                </div>
              </dl>
              <details v-if="rawDefinitions.length" class="sd-raw">
                <summary>
                  <span>{{ t('scheduling.rawDefinition') }}</span>
                  <ChevronDownIcon class="sd-fold-chevron" aria-hidden="true" />
                </summary>
                <template v-for="item in rawDefinitions" :key="item.name">
                  <p class="sd-code-title">{{ item.name }}</p>
                  <pre class="sd-code"><span v-for="(token, index) in item.tokens" :key="index" :class="`sd-token-${token.type}`">{{ token.text }}</span></pre>
                </template>
              </details>
            </div>
          </div>
        </details>

        <div class="sd-records-wrap">
          <details class="scheduling-records sd-fold sd-records" data-testid="sd-records" :open="recordsOpen" @toggle="onRecordsToggle">
            <summary>
              <span class="sd-section-title">{{ t('scheduling.records') }}</span>
              <span v-if="recordCount" class="sd-records-count">{{ t('scheduling.recordCount', { count: recordCount }, recordCount) }}</span>
              <span class="sd-inline-help" @click.stop.prevent>
                <MetricHelp :description="eventFootnote" :help-label="t('scheduling.records')" />
              </span>
              <ChevronDownIcon class="sd-section-chevron" aria-hidden="true" />
            </summary>
            <div class="sd-fold-body">
              <p v-if="response?.eventsIncomplete" class="sd-notice" role="status">{{ t('scheduling.recordsIncomplete') }}</p>
              <ol v-if="recordCount" class="sd-timeline">
                <li v-if="pod.condition?.message || pod.condition?.reason" class="sd-record is-condition">
                  <div class="sd-record-head">
                    <strong class="sd-record-title">{{ t('scheduling.conditionRecord') }}</strong>
                    <span v-if="pod.condition.reason" class="sd-record-source">{{ pod.condition.reason }}</span>
                    <span v-if="pod.condition.transitionAt" class="sd-record-time">
                      <time :datetime="pod.condition.transitionAt" :title="formatDate(pod.condition.transitionAt)">{{ t('scheduling.changedAgo', { time: formatAgo(pod.condition.transitionAt) }) }}</time>
                      <MetricHelp :description="t('scheduling.conditionTimeHelp')" :help-label="t('scheduling.conditionTransition')" />
                    </span>
                    <t-button class="sd-copy" size="small" variant="text" shape="square" :aria-label="t('scheduling.copyRecord')" :title="t('scheduling.copyRecord')" @click="copyRecord('condition', pod.condition)">
                      <template #icon><CheckIcon v-if="copiedKey === 'condition'" /><CopyIcon v-else /></template>
                    </t-button>
                  </div>
                  <pre v-if="pod.condition.message" class="sd-message">{{ pod.condition.message }}</pre>
                  <p v-if="pod.condition.messageTruncated" class="sd-footnote">{{ t('scheduling.messageTruncated') }}</p>
                </li>
                <li v-for="event in visibleEvents" :key="event.uid" class="sd-record" :class="{ 'is-warning': event.type === 'Warning' }" tabindex="-1">
                  <span class="sd-sr-only">{{ ['Warning', 'Normal'].includes(event.type) ? t(`scheduling.eventType.${event.type}`) : event.type }}</span>
                  <div class="sd-record-head">
                    <strong class="sd-record-title">{{ event.reason || event.type }}</strong>
                    <span class="sd-record-source">{{ event.source || '--' }}</span>
                    <span class="sd-record-time">
                      <template v-if="Number(event.count) > 1">{{ t('scheduling.repetitions', { count: event.count }) }}<span class="sd-sep" aria-hidden="true" /></template>
                      <time v-if="event.lastObservedAt" :datetime="event.lastObservedAt" :title="formatDate(event.lastObservedAt)">{{ formatAgo(event.lastObservedAt) }}</time>
                    </span>
                    <t-button class="sd-copy" size="small" variant="text" shape="square" :aria-label="t('scheduling.copyRecord')" :title="t('scheduling.copyRecord')" @click="copyRecord(event.uid, event)">
                      <template #icon><CheckIcon v-if="copiedKey === event.uid" /><CopyIcon v-else /></template>
                    </t-button>
                  </div>
                  <pre class="sd-message">{{ event.message }}</pre>
                  <p v-if="event.messageTruncated" class="sd-footnote">{{ t('scheduling.messageTruncated') }}</p>
                </li>
              </ol>
              <t-button v-if="!showAllEvents && (response?.events || []).length > 20" class="sd-more" variant="text" theme="primary" @click="showMoreEvents">
                {{ t('scheduling.showMoreEvents', { count: response.events.length - 20 }) }}
              </t-button>
            </div>
          </details>
          <p v-if="copyStatus" :class="copyStatus === 'copied' ? 'sd-sr-only' : 'sd-status-line'" role="status">{{ t(`scheduling.${copyStatus}`) }}</p>
          <p v-if="loading" :class="response ? 'sd-sr-only' : 'sd-status-line'" role="status">{{ t('scheduling.loading') }}</p>
          <p v-if="response && eventStatus !== 'available'" class="sd-status-line" role="status">{{ t(`scheduling.eventStatus.${eventStatus}`) }}</p>
        </div>
      </template>
    </section>
  </t-drawer>
</template>

<script setup>
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue';
import { RouterLink } from 'vue-router';
import { useI18n } from 'vue-i18n';
import { CheckIcon, ChevronDownIcon, ChevronRightIcon, CloseIcon, CopyIcon, RefreshIcon } from 'tdesign-icons-vue-next';
import apiClient from '@/api/client.mjs';
import MetricHelp from '@/components/MetricHelp.vue';
import { deviceWording, sharedVendor } from '@/components/device-copy.mjs';
import {
  SCHEDULING_REASON_ICONS, describeSchedulingConstraints, formatSchedulingAgo, formatSchedulingDuration,
  formatSchedulingPlainSummary, formatSchedulingRequestEvidence, getSchedulingBreakdownView, getSchedulingChecks,
  getSchedulingDetailError, getSchedulingDiagnosticStage, getSchedulingNextLink, getSchedulingPrimaryHint,
  getSchedulingRequestTiles, getSchedulingStageLabelKey, getSchedulingSummary, hasImplicitMemoryRequest,
  schedulingIdentity, shouldAutoExpandConstraints, shouldAutoExpandRecords, tokenizeJSON,
} from './scheduling-display.mjs';
import { buildWorkloadDetailLocation } from './workload-identity.mjs';

const props = defineProps({
  identityPod: { type: Object, default: null },
  containerName: { type: String, default: '' },
  groupScope: { type: Object, default: null },
  focusReturnTarget: { type: Object, default: null },
});
const emit = defineEmits(['close', 'updated']);
const { t: translate, locale } = useI18n();
// Every drawer string names the requested device.
const t = (...args) => deviceWording(translate(...args), requestVendor.value);
const response = ref(null);
const loading = ref(false);
const loadError = ref(false);
const identityError = ref('');
const diagnosisInvalidated = ref(false);
const hideDiagnosis = computed(() => Boolean(identityError.value) || diagnosisInvalidated.value);
const copyStatus = ref('');
const copiedKey = ref('');
const showAllEvents = ref(false);
const recordsOpen = ref(false);
const recordsUserToggled = ref(false);
const constraintsOpen = ref(false);
const constraintsUserToggled = ref(false);
const content = ref(null);
let generation = 0;
let controller;
let opener;

const pod = computed(() => response.value?.pod || props.identityPod || {});
const allocatedLinks = computed(() => (pod.value.allocatedContainers || [])
  .map((container) => ({ container, to: buildWorkloadDetailLocation({ podUid: pod.value.uid, name: container }) }))
  .filter((link) => link.to));
const stage = computed(() => ['terminating', 'finished'].includes(pod.value.stage)
  ? pod.value.stage : (pod.value.nodeName ? 'bound' : (pod.value.stage || 'unknown')));
const diagnosticStage = computed(() => getSchedulingDiagnosticStage(pod.value, props.containerName));
const stageLabelKey = computed(() => getSchedulingStageLabelKey(pod.value, props.containerName));
const breakdownView = computed(() => getSchedulingBreakdownView(pod.value, t));
const headline = computed(() => getSchedulingSummary(pod.value, t, props.containerName, breakdownView.value));
const checks = computed(() => getSchedulingChecks(pod.value, t, props.containerName, breakdownView.value));
const primaryHint = computed(() => getSchedulingPrimaryHint(pod.value, t, props.containerName, breakdownView.value));
const now = ref(Date.now());
const waitDuration = computed(() => (['waiting', 'gated', 'bind_failed', 'preallocated'].includes(diagnosticStage.value) ? formatSchedulingDuration(pod.value.createdAt, now.value, t) : ''));
const showFeedbackFact = computed(() => Boolean(
  pod.value.lastFeedbackAt
  || (response.value && ['waiting', 'bind_failed', 'preallocated'].includes(diagnosticStage.value)),
));
const bindPhaseLabel = computed(() => {
  const phase = pod.value.bindPhase || '';
  if (['allocating', 'failed', 'success'].includes(phase)) return t(`scheduling.bindPhaseValue.${phase}`);
  return phase;
});
const hasFailureSnippet = computed(() => (
  ['bind_failed', 'allocation_failed', 'node_admission_failed'].includes(diagnosticStage.value)
  && Boolean(pod.value.bindFailureMessage || pod.value.bindFailureAt)
));
const failureDetailLabelKey = computed(() => {
  if (diagnosticStage.value === 'node_admission_failed') return 'scheduling.nodeAdmissionFailureDetail';
  if (diagnosticStage.value === 'allocation_failed') return 'scheduling.allocationFailureDetail';
  return 'scheduling.bindFailureDetail';
});
const formatAgo = (value) => formatSchedulingAgo(value, now.value, t) || formatDate(value);
const tone = computed(() => {
  if (diagnosticStage.value === 'bound') return 'success';
  if (['bind_failed', 'allocation_failed', 'node_admission_failed'].includes(diagnosticStage.value)) return 'danger';
  if (['waiting', 'preallocated', 'allocating', 'bound_unobserved'].includes(diagnosticStage.value)) return 'warning';
  return 'neutral';
});
const stageIcon = computed(() => {
  if (tone.value === 'success') return 'status-schedulable';
  if (tone.value === 'danger') return 'status-unschedulable';
  if (tone.value === 'warning') return 'status-unmanaged';
  return '';
});
const reasonItems = computed(() => {
  if (diagnosticStage.value !== 'waiting') return [];
  const items = breakdownView.value.primary;
  if (!items.some((reason) => SCHEDULING_REASON_ICONS[reason.key])) return [];
  return items;
});
const isSingleExactReason = computed(() => (
  reasonItems.value.length === 1 && reasonItems.value[0].label === headline.value
));
const requestEvidence = computed(() => formatSchedulingRequestEvidence(pod.value, t));
const targetNodeUid = computed(() => response.value?.targetNodeUid || '');
const targetNodeLink = computed(() => {
  const name = pod.value.nodeName || pod.value.preallocatedNode || '';
  if (!name || !targetNodeUid.value) return null;
  return { path: `/nodes/${encodeURIComponent(targetNodeUid.value)}`, query: { nodeName: name } };
});
const nextLink = computed(() => getSchedulingNextLink(pod.value, { targetNodeUid: targetNodeUid.value }, t, props.containerName, breakdownView.value));
const hasBackgroundNoise = computed(() => (
  diagnosticStage.value === 'waiting' && breakdownView.value.background.length > 0
));
const hasVerdictFooter = computed(() => (
  Boolean(nextLink.value)
  || (diagnosticStage.value === 'bound' && Boolean(pod.value.nodeName) && allocatedLinks.value.length > 0)
));

const nodeLock = computed(() => response.value?.nodeLock || null);
const hasProperties = computed(() => Boolean(
  requestEvidence.value
  || hasBackgroundNoise.value
  || pod.value.nodeName
  || pod.value.preallocatedNode
  || pod.value.bindPhase
  || nodeLock.value
  || showFeedbackFact.value,
));
const nodeLockNodeLink = computed(() => {
  if (!nodeLock.value?.nodeUid) return null;
  return { path: `/nodes/${encodeURIComponent(nodeLock.value.nodeUid)}`, query: { nodeName: nodeLock.value.nodeName } };
});
const nodeLockHolderLabel = computed(() => {
  const lock = nodeLock.value;
  if (!lock) return '';
  if (!lock.holderNamespace || !lock.holderPodName) return t('scheduling.nodeLock.holderUnknown');
  const fullPod = `${lock.holderNamespace}/${lock.holderPodName}`;
  if (lock.isSelfPod) return t('scheduling.nodeLock.holderSelf', { pod: fullPod });
  if (lock.holderStatus === 'present') return t('scheduling.nodeLock.holderPresent', { pod: fullPod });
  if (lock.holderStatus === 'not_found') return t('scheduling.nodeLock.holderNotFound', { pod: fullPod });
  if (lock.holderStatus === 'replaced') return t('scheduling.nodeLock.holderReplaced', { pod: fullPod });
  return t('scheduling.nodeLock.holderUnreadable', { pod: fullPod });
});

const onRecordsToggle = (event) => {
  const open = Boolean(event?.target?.open);
  if (open !== recordsOpen.value) {
    recordsOpen.value = open;
    recordsUserToggled.value = true;
  }
};
const syncRecordsOpen = () => {
  if (!recordsUserToggled.value) {
    recordsOpen.value = shouldAutoExpandRecords(pod.value, props.containerName);
  }
};
const onConstraintsToggle = (event) => {
  const open = Boolean(event?.target?.open);
  if (open !== constraintsOpen.value) {
    constraintsOpen.value = open;
    constraintsUserToggled.value = true;
  }
};
const syncConstraintsOpen = () => {
  if (!constraintsUserToggled.value) {
    constraintsOpen.value = shouldAutoExpandConstraints(pod.value, props.containerName, breakdownView.value);
  }
};

const requestCards = computed(() => (pod.value.requests || []).map((request) => ({ request, tiles: getSchedulingRequestTiles(request) })));
const showImplicitMemoryHint = computed(() => (
  ['waiting', 'allocation_failed'].includes(diagnosticStage.value) && hasImplicitMemoryRequest(pod.value)
));
const requestVendor = computed(() => sharedVendor(requestCards.value.flatMap(({ tiles }) => tiles.filter((tile) => tile.value !== null).map((tile) => tile.vendor))));
const constraintView = computed(() => describeSchedulingConstraints(pod.value.constraints || [], pod.value.gates || []));
const hasConstraints = computed(() => {
  const view = constraintView.value;
  // A gated Pod already shows its gates in the summary.
  const gates = stage.value === 'gated' ? [] : view.gates;
  return Boolean(view.priorityClassName) || gates.length > 0
    || ['nodeSelector', 'device', 'tolerations', 'nodeAffinity', 'podAffinity', 'topology', 'other', 'raw'].some((key) => view[key].length > 0);
});
const hasSecondaryDetails = computed(() => hasConstraints.value || requestCards.value.length > 0);
const rawDefinitions = computed(() => constraintView.value.raw.map((item) => ({ name: item.name, tokens: tokenizeJSON(item.text) })));
const eventStatus = computed(() => ['available', 'empty', 'forbidden', 'timeout', 'limited', 'error'].includes(response.value?.eventStatus) ? response.value.eventStatus : 'error');
const visibleEvents = computed(() => (response.value?.events || []).slice(0, showAllEvents.value ? 50 : 20));
const recordCount = computed(() => (response.value?.events || []).length + (pod.value.condition?.message || pod.value.condition?.reason ? 1 : 0));
const formatDate = (value) => {
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString(locale.value === 'zh' ? 'zh-CN' : 'en-US') : '--';
};

// Chinese sentences need no separating space.
const eventFootnote = computed(() => [
  t('scheduling.eventLifetime'),
  response.value?.eventsFetchedAt ? t('scheduling.fetchedAt', { time: formatDate(response.value.eventsFetchedAt) }) : '',
].filter(Boolean).join(locale.value === 'zh' ? '' : ' '));

const onDialogKeydown = (event) => {
  if (event.key !== 'Tab') return;
  const root = content.value?.closest('[role="dialog"]');
  if (!root) return;
  const focusable = [...root.querySelectorAll('button:not([disabled]), a[href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), summary, [tabindex]:not([tabindex="-1"])')]
    .filter((element) => element.getClientRects().length > 0);
  const first = focusable[0];
  const last = focusable[focusable.length - 1];
  if (!first) { event.preventDefault(); root.focus(); return; }
  if (event.shiftKey && (document.activeElement === first || document.activeElement === root)) {
    event.preventDefault();
    last.focus();
  } else if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault();
    first.focus();
  }
};

const refresh = async () => {
  if (!props.identityPod) return;
  const identity = props.identityPod;
  now.value = Date.now();
  const current = ++generation;
  controller?.abort();
  const requestController = new AbortController();
  controller = requestController;
  loading.value = true;
  loadError.value = false;
  try {
    const result = await apiClient.getSchedulingPod(
      identity.namespace,
      identity.name,
      identity.uid,
      { signal: requestController.signal },
    );
    if (requestController.signal.aborted || current !== generation) return;
    if (!result?.pod || schedulingIdentity(result.pod) !== schedulingIdentity(identity)) throw new Error('Unexpected Pod identity');
    response.value = result;
    now.value = Date.now();
    identityError.value = '';
    diagnosisInvalidated.value = false;
    syncRecordsOpen();
    syncConstraintsOpen();
    emit('updated', result.pod);
  } catch (error) {
    if (requestController.signal.aborted || current !== generation) return;
    const kind = getSchedulingDetailError(error);
    if (['gone', 'recreated', 'notConfigured'].includes(kind)) {
      identityError.value = kind;
      response.value = null;
      diagnosisInvalidated.value = true;
    } else {
      identityError.value = '';
      loadError.value = true;
    }
  } finally {
    if (controller === requestController) controller = null;
    if (current === generation) loading.value = false;
  }
};

let copyTimer;
const copyText = async (key, text) => {
  clearTimeout(copyTimer);
  copyStatus.value = '';
  await nextTick();
  try {
    await navigator.clipboard.writeText(text);
    copyStatus.value = 'copied';
    copiedKey.value = key;
    copyTimer = setTimeout(() => { copiedKey.value = ''; }, 1500);
  } catch {
    copyStatus.value = 'copyFailed';
    copiedKey.value = '';
  }
};
const copyRecord = (key, record) => copyText(key, JSON.stringify(record, null, 2));

const copySummary = () => {
  const feedback = pod.value.lastFeedbackAt
    ? `${formatAgo(pod.value.lastFeedbackAt)} (${formatDate(pod.value.lastFeedbackAt)})`
    : t('scheduling.feedbackUnavailable');
  const text = formatSchedulingPlainSummary({
    pod: pod.value,
    stageLabel: t(stageLabelKey.value),
    headline: headline.value,
    evidence: requestEvidence.value,
    feedback,
    nextStep: checks.value[0] || nextLink.value?.label || '',
  });
  return copyText('summary', text);
};

// The button disappears, so focus the first revealed record.
const showMoreEvents = async () => {
  const firstHidden = (pod.value.condition?.message || pod.value.condition?.reason ? 1 : 0) + 20;
  showAllEvents.value = true;
  await nextTick();
  content.value?.querySelectorAll('.sd-record')[firstHidden]?.focus();
};

let hasOpened = false;
watch(() => schedulingIdentity(props.identityPod || {}), () => {
  ++generation;
  controller?.abort();
  response.value = null;
  loading.value = false;
  identityError.value = '';
  diagnosisInvalidated.value = false;
  loadError.value = false;
  copyStatus.value = '';
  copiedKey.value = '';
  clearTimeout(copyTimer);
  showAllEvents.value = false;
  recordsUserToggled.value = false;
  constraintsUserToggled.value = false;
  recordsOpen.value = props.identityPod ? shouldAutoExpandRecords(props.identityPod, props.containerName) : false;
  constraintsOpen.value = props.identityPod ? shouldAutoExpandConstraints(pod.value, props.containerName, breakdownView.value) : false;
  if (props.identityPod) {
    // Safari and Firefox do not focus a clicked button.
    if (!hasOpened) opener = document.activeElement === document.body ? null : document.activeElement;
    hasOpened = true;
    now.value = Date.now();
    refresh();
    nextTick(() => content.value?.closest('[role="dialog"]')?.focus());
  } else if (hasOpened) {
    hasOpened = false;
    // Run after TDesign's own focus handling on close.
    nextTick(() => requestAnimationFrame(() => {
      if (props.identityPod) return;
      if (opener?.isConnected) opener.focus();
      else props.focusReturnTarget?.querySelector('input, button, [tabindex="0"]')?.focus();
    }));
  }
}, { immediate: true });
onBeforeUnmount(() => { ++generation; controller?.abort(); clearTimeout(copyTimer); });
</script>

<style scoped lang="scss">
// Aligned with HAMi-WebUI 2.0 soft rounded palette (matching WorkloadInspector & Workloads list).
$heading: #1d2b3a;
$text: #324558;
$muted: #697886;
$surface: #f7f9fc;
$line: #edf2f7;
$border: #e4ebf1;
$brand: var(--td-brand-color, #2563eb);
$warn: #ed7b2f;
$mono: ui-monospace, SFMono-Regular, 'SF Mono', Menlo, Consolas, 'Liberation Mono', monospace;

.scheduling-content { color: $text; font-size: 13px; line-height: 1.55; }

.scheduling-close {
  display: flex; align-items: center; justify-content: center; width: 26px; height: 26px;
  padding: 0; border: 0; border-radius: 6px; background: transparent; color: $muted; font-size: inherit; cursor: pointer;
  transition: background-color 140ms ease, color 140ms ease;
  &:hover { background: $surface; color: $heading; }
  &:focus-visible { outline: 2px solid $brand; outline-offset: 2px; }
}

.sd-sep { display: inline-block; width: 1px; height: 11px; background: #dce3ec; flex: none; }

.sd-header { padding-bottom: 14px; }
.sd-header-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; }
.sd-title {
  margin: 0; color: $heading; font-size: 17px; font-weight: 600; line-height: 24px; overflow-wrap: anywhere;
}
.sd-header-actions { display: flex; flex: none; align-items: center; gap: 6px; margin-top: -2px; }
.sd-ghost-btn {
  height: 30px; padding: 0 11px; border-radius: 999px; background: $surface; color: $muted;
  font-size: 12px; font-weight: 500; transition: background-color 140ms ease, color 140ms ease;
  &:hover { background: #edf2f7; color: $heading; }
  &.is-icon { width: 30px; padding: 0; }
}

.sd-meta-line {
  display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px;
  margin-top: 8px; color: $muted; font-size: 12.5px; line-height: 18px;
}
.sd-meta-mono { font-family: $mono; font-size: 12px; color: $text; overflow-wrap: anywhere; }
.sd-meta-num { font-variant-numeric: tabular-nums; }

.sd-state {
  display: inline-flex; align-items: center; gap: 5px; color: $heading; font-size: 12.5px; font-weight: 500; white-space: nowrap;
}
.sd-state-icon { flex: none; font-size: 15px; }
.sd-dot { width: 7px; height: 7px; border-radius: 50%; background: #94a3b8; flex: none; }

.sd-group-scope {
  display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 6px 12px;
  margin-top: 12px; padding: 8px 12px; border-radius: 8px; background: $surface; color: $muted; font-size: 12px;
}

.sd-notice {
  margin: 0 0 14px; padding: 10px 14px; border: 1px solid #f4dec0; border-radius: 10px;
  background: #fffaf2; color: #7a4f16; font-size: 12.5px; line-height: 18px;
}

.sd-verdict {
  padding: 16px 18px; border: 1px solid $border; border-radius: 12px; background: $surface;
}
.sd-headline-row {
  display: flex; align-items: baseline; justify-content: space-between; gap: 8px 12px;
}
.sd-headline {
  margin: 0; color: $heading; font-size: 14.5px; font-weight: 600; line-height: 22px;
  text-wrap: pretty; font-variant-numeric: tabular-nums;
}
.sd-headline-time {
  flex: none; color: $muted; font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap;
}

.sd-reasons {
  display: grid; gap: 8px; margin: 10px 0 0; padding: 0; list-style: none;
  &.is-headline { margin-top: 0; }
  li { display: flex; align-items: flex-start; gap: 8px; color: $heading; font-variant-numeric: tabular-nums; }
}
.sd-reason-icon { flex: none; margin-top: 3px; color: $muted; font-size: 15px; }

.sd-log-snippet {
  margin-top: 10px; padding: 9px 12px; border-radius: 8px; background: rgb(29 43 58 / 4.5%);
}
.sd-log-fallback {
  display: flex; align-items: center; justify-content: space-between; gap: 8px;
  margin: 0; color: $text; font-size: 12.5px;
}
.sd-log-time { color: $muted; font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap; }
.sd-log-msg {
  margin: 0; color: $text; font-family: $mono; font-size: 12px; line-height: 1.55; overflow-wrap: anywhere;
}

.sd-gates { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; margin-top: 10px; }
.sd-gates-label { color: $muted; font-size: 12px; }

.sd-hint { margin: 10px 0 0; color: $muted; font-size: 12.5px; line-height: 1.6; }

.sd-verdict-foot {
  margin-top: 14px;
}
.sd-actions-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }

// Matches WorkloadInspector .inspector-action-btn soft rounded surface.
.sd-action-btn {
  display: inline-flex; flex: none; align-items: center; gap: 4px; padding: 5px 12px;
  border: 1px solid #d5dfe9; border-radius: 8px; background: #fff; color: $heading;
  font-size: 12.5px; font-weight: 500; line-height: 18px; text-decoration: none;
  transition: border-color 140ms ease, color 140ms ease, background-color 140ms ease;
  &:hover, &:focus-visible { border-color: #93b4f2; background: #f5f9ff; color: $brand; }
  &:hover .sd-link-chevron { transform: translateX(2px); }
  &:focus-visible { outline: 2px solid $brand; outline-offset: 2px; }
}

.sd-link {
  display: inline-flex; align-items: center; gap: 2px; color: $brand; font-size: 12.5px; font-weight: 500; text-decoration: none;
  &:hover, &:focus-visible { text-decoration: underline; text-underline-offset: 2px; }
  &:hover .sd-link-chevron { transform: translateX(2px); }
}
.sd-link-chevron { flex: none; font-size: 14px; transition: transform 140ms ease; }
.sd-fold-chevron { flex: none; font-size: 14px; color: $muted; transition: transform 160ms ease, color 140ms ease; }
.sd-section-chevron { margin-left: auto; flex: none; font-size: 15px; color: $muted; transition: transform 160ms ease; }

.sd-background-list {
  margin: 0; padding: 0; list-style: none; color: $text; font-size: 12.5px; line-height: 1.6;
  li + li { margin-top: 3px; }
}

.sd-props {
  display: grid; margin: 14px 0 6px; padding: 0;
}
.sd-prop-row {
  display: grid; grid-template-columns: 112px minmax(0, 1fr); gap: 6px 12px; align-items: baseline;
  padding: 10px 4px; border-bottom: 1px solid $line;
  dt { color: $muted; font-size: 12.5px; font-weight: 400; }
  dd { margin: 0; min-width: 0; font-size: 13px; text-align: left; overflow-wrap: anywhere; }
  &.is-fold { display: block; }
}
.sd-prop-full { width: 100%; text-align: left; }
.sd-prop-label { color: $muted; font-size: 12.5px; font-weight: 400; }
.sd-prop-label-help { display: inline-flex; align-items: center; gap: 3px; }
.sd-inline-help { display: inline-flex; align-items: center; }
.sd-prop-val { color: $heading; font-weight: 500; font-variant-numeric: tabular-nums; }
.sd-prop-muted { color: $muted; font-size: 12px; font-variant-numeric: tabular-nums; }
.sd-prop-inline { display: inline-flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; }

.sd-inline-fold {
  width: 100%;
  > summary {
    display: grid; grid-template-columns: 112px minmax(0, 1fr); gap: 6px 12px; align-items: baseline;
    list-style: none; cursor: pointer; color: $text;
    &::-webkit-details-marker { display: none; }
    &:hover .sd-inline-fold-trigger,
    &:hover .sd-fold-chevron { color: $brand; }
    &:focus-visible { outline: 2px solid $brand; outline-offset: 2px; border-radius: 6px; }
  }
  &.is-value-only > summary { display: inline-flex; align-items: center; }
  &[open] > summary .sd-fold-chevron { transform: rotate(180deg); }
}
.sd-inline-fold-trigger { display: inline-flex; flex-wrap: wrap; align-items: center; gap: 4px 6px; font-size: 13px; transition: color 140ms ease; }
.sd-inline-fold-title { font-size: 13px; font-weight: 500; }
.sd-lock-card {
  margin-top: 10px; padding: 12px 14px; border: 1px solid $border; border-radius: 10px; background: $surface; text-align: left;
}
.sd-lock-grid {
  display: grid; gap: 7px; margin: 0;
  > div { display: grid; grid-template-columns: minmax(76px, max-content) minmax(0, 1fr); gap: 14px; align-items: start; }
  dt { color: $muted; font-size: 12px; line-height: 19px; }
  dd { margin: 0; color: $heading; font-size: 12.5px; line-height: 19px; text-align: left; overflow-wrap: anywhere; }
}
.sd-lock-code { font-family: $mono; font-size: 12px; line-height: 19px; color: $text; overflow-wrap: anywhere; }

.sd-token {
  display: inline-block; max-width: 100%; padding: 2px 8px; border-radius: 6px;
  background: $surface; color: $heading; font-family: $mono; font-size: 12px; line-height: 18px; overflow-wrap: anywhere;
}

.sd-fold {
  border-bottom: 1px solid $line;
  > summary {
    display: flex; align-items: center; gap: 8px; margin: 4px 0; padding: 10px 4px;
    border-radius: 8px; list-style: none; cursor: pointer; transition: background-color 140ms ease;
    &::-webkit-details-marker { display: none; }
    &:hover { background: $surface; }
    &:focus-visible { outline: 2px solid $brand; outline-offset: 1px; }
  }
  &[open] > summary .sd-section-chevron { transform: rotate(180deg); }
}
.sd-fold-body { padding: 4px 4px 14px; }
.sd-section-title { color: $heading; font-size: 13.5px; font-weight: 600; line-height: 20px; }
.sd-records-count { color: $muted; font-size: 12px; font-variant-numeric: tabular-nums; }

.sd-detail-block + .sd-detail-block { margin-top: 14px; padding-top: 14px; border-top: 1px solid $line; }
.sd-sub-title { margin: 0 0 8px; color: $muted; font-size: 12px; font-weight: 500; line-height: 18px; }

.sd-request + .sd-request { margin-top: 10px; padding-top: 10px; border-top: 1px solid $line; }
.sd-request-name { margin: 0 0 6px; color: $heading; font-size: 13px; font-weight: 500; overflow-wrap: anywhere; }
.sd-request-kind { margin-left: 8px; color: $muted; font-weight: 400; font-size: 12px; }

.sd-req-list { display: grid; margin: 0; }
.sd-req-row {
  display: grid; grid-template-columns: 160px minmax(0, 1fr); gap: 4px 12px; align-items: baseline;
  padding: 7px 0; border-bottom: 1px solid $line;
  &:last-child { border-bottom: 0; }
  dt { color: $muted; font-size: 12.5px; font-weight: 400; overflow-wrap: anywhere; }
  dt.is-mono { font-family: $mono; font-size: 12px; }
  dd { margin: 0; color: $heading; font-size: 13px; font-weight: 500; text-align: left; font-variant-numeric: tabular-nums; overflow-wrap: anywhere; }
  &.is-unset dd { color: $muted; font-weight: 400; }
}

.sd-constraints {
  margin: 0;
  > div {
    display: grid; grid-template-columns: 140px minmax(0, 1fr); gap: 4px 12px; padding: 8px 0;
    & + div { border-top: 1px solid $line; }
  }
  dt { color: $text; font-size: 12.5px; font-weight: 400; line-height: 20px; overflow-wrap: anywhere; }
  dd { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; margin: 0; min-width: 0; }
  .sd-terms { flex-direction: column; align-items: flex-start; }
}
.sd-constraint-key { display: block; margin-top: 1px; color: $muted; font-family: $mono; font-size: 11px; line-height: 16px; overflow-wrap: anywhere; }
.sd-term { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; }
.sd-term-note { color: $muted; font-size: 12px; }
.sd-dt-code { font-family: $mono; font-size: 12px; }

.sd-raw {
  margin-top: 10px;
  > summary {
    display: inline-flex; align-items: center; gap: 4px; color: $brand; font-size: 12.5px; font-weight: 500; list-style: none; cursor: pointer;
    &::-webkit-details-marker { display: none; }
    &:focus-visible { outline: 2px solid $brand; outline-offset: 2px; border-radius: 4px; }
  }
  &[open] > summary .sd-fold-chevron { transform: rotate(180deg); }
}
.sd-code-title { margin: 10px 0 6px; color: $muted; font-family: $mono; font-size: 12px; }

// The global stylesheet also styles pre.
pre.sd-code,
pre.sd-message {
  padding: 9px 12px; border: 1px solid $border; border-radius: 8px; background: $surface; color: $heading;
  font-family: $mono; font-size: 12px; line-height: 1.6;
}
pre.sd-code { max-height: 300px; margin: 0; overflow: auto; white-space: pre; }
pre.sd-message { margin: 6px 0 0; white-space: pre-wrap; overflow-wrap: anywhere; }

.sd-token-key { color: #0550ae; }
.sd-token-string { color: #0a3069; }
.sd-token-number { color: #953800; }
.sd-token-literal { color: #cf222e; }

.sd-status-line { margin: 10px 0 0; padding: 0 2px; color: $muted; font-size: 12px; }

.sd-timeline { margin: 6px 0 0; padding: 0; list-style: none; }
.sd-record {
  position: relative; padding: 0 0 16px 20px;
  &::before { position: absolute; top: 15px; bottom: -6px; left: 3.5px; width: 1px; background: $border; content: ''; }
  &::after {
    position: absolute; top: 7px; left: 0; box-sizing: border-box; width: 8px; height: 8px;
    border-radius: 50%; background: #c5d1dc; content: '';
  }
  &:last-child { padding-bottom: 4px; &::before { display: none; } }
  &.is-warning::after { background: $warn; box-shadow: 0 0 0 3px rgb(237 123 47 / 16%); }
  &.is-condition::after { border: 1.5px solid $muted; background: #fff; }
  &:focus-visible { outline: 2px solid $brand; outline-offset: 4px; border-radius: 6px; }
}

.sd-record-head { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; min-height: 22px; font-size: 12.5px; }
.sd-record-title { color: $heading; font-weight: 500; overflow-wrap: anywhere; }
.sd-record-source { color: $muted; font-family: $mono; font-size: 12px; overflow-wrap: anywhere; }
.sd-record-time {
  display: inline-flex; align-items: center; gap: 6px; margin-left: auto;
  color: $muted; font-size: 12px; font-variant-numeric: tabular-nums; white-space: nowrap;
}
.sd-copy { flex: none; margin: -4px 0; border-radius: 6px; color: $muted; }
.sd-more { margin-left: 12px; }
.sd-footnote { margin: 8px 0 0; color: $muted; font-size: 12px; }

.sd-sr-only {
  position: absolute; width: 1px; height: 1px; margin: -1px; padding: 0;
  overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; border: 0;
}

// TDesign's loading state would disable the button and drop focus.
.sd-refresh-icon.is-loading { animation: sd-spin 0.9s linear infinite; }
@keyframes sd-spin { to { transform: rotate(360deg); } }

@media (prefers-reduced-motion: reduce) {
  .sd-fold-chevron, .sd-section-chevron, .sd-link-chevron { transition: none; }
  .sd-refresh-icon.is-loading { animation: none; opacity: 0.5; }
}

@media (max-width: 480px) {
  .sd-prop-row, .sd-req-row, .sd-inline-fold > summary, .sd-constraints > div, .sd-lock-grid > div {
    grid-template-columns: minmax(0, 1fr); gap: 2px;
  }
}
</style>

<style lang="scss">
// The panel is outside this component's scoped styles.
.scheduling-drawer .t-drawer__content-wrapper--right {
  border-radius: 12px 0 0 12px;

  @media (max-width: 680px) {
    border-radius: 0;
  }
}
</style>
