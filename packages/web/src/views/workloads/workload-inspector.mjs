import { getSplitIcon, getSplitModeKey } from '../../components/split-mode.mjs';
import { buildNodeDetailLocation } from '../nodes/detail-location.mjs';
import { isUnreservedSoftSplit, resolveAllocatedMemoryMiB } from './allocation-display.mjs';
import { formatSchedulingDuration, getSchedulingSummary } from './scheduling-display.mjs';
import {
  buildResourcePillData,
  formatCreateTime,
  formatDeviceModeDisplay,
  formatMemoryGiB,
  getAllocationStateKey,
} from './workload-group-display.mjs';
import { buildWorkloadDetailLocation } from './workload-identity.mjs';
import { getWorkloadStatus } from './workload-status.mjs';
import {
  containerLastTerminationReason,
  containerRestartCount,
  formatCardShapePhrase,
  groupTitle,
  isIssueStatus,
  isOwnCardMemoryComplete,
  mergePodRawRequests,
  requestParts,
  summarizeRequestForPill,
} from './workload-topology.mjs';

export const shortImage = (image) => {
  const raw = String(image || '').trim();
  if (!raw) return '';
  const parts = raw.split('/');
  if (parts.length >= 3 && /[.:]/.test(parts[0])) return parts.slice(1).join('/');
  return raw;
};

export const shortDeviceId = (id) => {
  const raw = String(id || '').trim();
  if (raw.length <= 18) return raw;
  return `${raw.slice(0, 8)}\u2026${raw.slice(-6)}`;
};

export const containerKindLabel = (kind, t) => (
  kind === 'init' || kind === 'sidecar' ? t(`scheduling.containerKind.${kind}`) : ''
);

export const buildHeaderMetaItems = ({ kind, summary, group, pod, kindLabel }, t) => {
  if (kind === 'root' && summary) {
    const items = [];
    const identity = [summary.owner?.kind || 'Pod', summary.namespace].filter(Boolean).join(' / ');
    if (identity) items.push({ key: 'identity', text: identity });
    const created = formatCreateTime(summary.createTime);
    if (created !== '--') items.push({ key: 'created', text: t('task.group.createdAt', { time: created }) });
    return items;
  }
  if (kind === 'group' && group) {
    const items = [{ key: 'kind', text: kindLabel }];
    if (group.kind === 'revision' && !group.singleRevision && group.name) {
      items.push({ key: 'rev', text: group.name });
    }
    items.push({ key: 'ready', text: t('task.group.readyRatio', { ready: group.readyCount, total: group.total }) });
    if (group.pendingCount) {
      items.push({ key: 'pending', text: t('task.group.pendingCount', { count: group.pendingCount }, group.pendingCount), tone: 'warning' });
    }
    if (group.abnormalCount) {
      items.push({ key: 'abnormal', text: t('task.group.abnormalCount', { count: group.abnormalCount }, group.abnormalCount), tone: 'danger' });
    }
    return items;
  }
  if (kind === 'pod' && pod) {
    const items = [{ key: 'kind', text: kindLabel }];
    const created = formatCreateTime(pod.createTime);
    if (created !== '--') items.push({ key: 'created', text: t('task.group.createdAt', { time: created }) });
    return items;
  }
  return [];
};

export const buildCardModeFact = (card, device, t) => {
  const modeRaw = card?.mode || device?.mode || '';
  const modeKey = modeRaw ? getSplitModeKey(modeRaw) : '';
  const mode = modeKey ? formatDeviceModeDisplay(t(modeKey), t('task.group.deviceModeSuffix')) : '';
  const shape = card ? formatCardShapePhrase(card.shapeInfo, card.mode, t) : '';
  const icon = getSplitIcon(modeRaw) || '';
  if (!shape && !mode) return { primary: '', secondary: '', icon: '' };
  if (!shape) return { primary: mode, secondary: '', icon };
  const lowerShape = shape.toLowerCase();
  const lowerMode = mode.toLowerCase();
  const redundant = !mode
    || lowerShape === lowerMode
    || lowerShape.startsWith(`${lowerMode} `)
    || lowerShape.startsWith(`${lowerMode}（`)
    || lowerShape.startsWith(`${lowerMode}(`);
  return { primary: shape, secondary: redundant ? '' : mode, icon };
};

const sameNode = (node, item) => (node.uid && item.nodeUid ? node.uid === item.nodeUid : node.name === item.nodeName);

// Node placement table is shown only when informative (multi-node, GPU+CPU split, or intra-workload shared cards).
export const buildPlacementNodes = (summary, graph) => {
  const cards = graph?.cards || [];
  const allPods = (graph?.groups || []).flatMap((g) => g.members || []);
  const nodes = (summary?.nodes || []).map((node) => {
    const cardsOnNode = cards.filter((c) => sameNode(node, c));
    const podsOnNode = allPods.filter((p) => !p.pending && sameNode(node, p));
    const gpuPodsOnNode = podsOnNode.filter((p) => p.cardKeys.length > 0);
    const sharedByOwnPods = gpuPodsOnNode.length >= 2 && cardsOnNode.some((c) => (c.podUids || []).length >= 2);
    const memMiB = cardsOnNode.reduce((sum, c) => sum + Number(c.memoryMib || 0), 0);
    const ownMemoryComplete = cardsOnNode.every((c) => isOwnCardMemoryComplete(c));
    return {
      key: node.uid || node.name,
      name: node.name || '--',
      to: buildNodeDetailLocation({ uid: node.uid, nodeName: node.name }),
      cardCount: cardsOnNode.length,
      memMiB,
      ownMemoryComplete,
      podCount: podsOnNode.length,
      sharedByOwnPods,
    };
  });
  const gpuNodes = nodes.filter((n) => n.cardCount > 0);
  const cpuNodes = nodes.filter((n) => n.cardCount === 0 && n.podCount > 0);
  if (gpuNodes.length >= 2 || (gpuNodes.length >= 1 && cpuNodes.length >= 1)) return nodes;
  if (gpuNodes.length === 1 && gpuNodes[0].sharedByOwnPods) return gpuNodes;
  return [];
};

export const buildCoTenancySegments = (cardSummary, t) => {
  const ct = cardSummary?.coTenancy;
  if (!ct) return [];
  const out = [];
  if (ct.sole.length) {
    out.push({
      key: 'sole',
      tone: 'sole',
      label: t('task.group.coTenancySole'),
      count: ct.sole.length,
      extra: '',
      cardId: '',
      tooltip: `${t('task.group.coTenancySole')} ${ct.sole.length}`,
    });
  }
  if (ct.shared.length) {
    let extra = '';
    let incompleteCoTenancy = false;
    if (ct.shared.length === 1) {
      const info = ct.shared[0].coTenancy;
      if (info?.state === 'shared' && info.count > 0) {
        extra = t('task.group.coTenancyOtherCount', { count: info.count }, info.count);
      } else if (info?.state === 'shared_at_least' && info.count > 0) {
        extra = t('task.group.coTenancyOtherAtLeast', { count: info.count }, info.count);
        incompleteCoTenancy = true;
      }
    }
    const baseTooltip = extra
      ? `${t('task.group.coTenancyShared')} ${ct.shared.length} ${extra}`
      : `${t('task.group.coTenancyShared')} ${ct.shared.length}`;
    out.push({
      key: 'shared',
      tone: 'shared',
      label: t('task.group.coTenancyShared'),
      count: ct.shared.length,
      extra,
      incompleteCoTenancy,
      cardId: ct.shared[0].id,
      tooltip: incompleteCoTenancy
        ? [baseTooltip, t('task.group.coTenancyOtherMoreHint')].join(t('task.group.listSeparator'))
        : baseTooltip,
    });
  }
  if (ct.verify.length) {
    out.push({
      key: 'verify',
      tone: 'verify',
      label: t('task.group.coTenancyVerify'),
      count: ct.verify.length,
      extra: '',
      cardId: ct.verify[0].id,
      tooltip: `${t('task.group.coTenancyVerify')} ${ct.verify.length}`,
    });
  }
  if (ct.unknown.length) {
    out.push({
      key: 'unknown',
      tone: 'unknown',
      label: t('task.group.coTenancyUnknown'),
      count: ct.unknown.length,
      extra: '',
      cardId: '',
      tooltip: `${t('task.group.coTenancyUnknown')} ${ct.unknown.length}`,
    });
  }
  return out;
};

const buildPodAbnormalAlert = (current, t, { includeAction = true } = {}) => {
  if (!current || current.pending || !isIssueStatus(current.status)) return null;
  const containers = current.containers || [];
  const repCtr = containers.find((c) => c.name === current.representativeContainer && isIssueStatus(c.status))
    || containers.find((c) => isIssueStatus(c.status))
    || containers.find((c) => c.name === current.representativeContainer)
    || null;
  const statusSource = {
    status: repCtr?.status || current.status,
    statusDetail: repCtr?.statusDetail || current.statusDetail,
  };
  const detail = statusSource.statusDetail || {};
  const lines = getWorkloadStatus(statusSource, t).description
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  const headline = lines[0] || t('task.statusAbnormal');
  const reason = typeof detail.reason === 'string' && detail.reason.trim() && !headline.includes(detail.reason.trim())
    ? detail.reason.trim()
    : '';
  const facts = lines.slice(1).map((text) => ({ text }));
  const message = [detail.message, detail.podMessage, detail.lastTerminationMessage]
    .find((text) => typeof text === 'string' && text.trim() !== '')
    ?.trim() || '';
  const kindTag = repCtr ? containerKindLabel(repCtr.kind, t) : '';
  const containerLabel = (containers.length > 1 || Boolean(kindTag)) && repCtr?.name
    ? (kindTag ? `${repCtr.name} (${kindTag})` : repCtr.name)
    : '';
  const to = includeAction && repCtr?.detailSupported === true
    ? buildWorkloadDetailLocation({ podUid: current.uid, name: repCtr.name })
    : null;
  const isOom = detail.reason === 'OOMKilled' || detail.lastTerminationReason === 'OOMKilled';
  return {
    kind: 'abnormal',
    tone: 'danger',
    icon: 'status-unschedulable',
    headline,
    diagnosis: '',
    containerLabel,
    reason,
    target: null,
    facts,
    chips: [],
    message,
    note: isOom ? t('task.group.oomCgroupNote') : '',
    action: to ? { kind: 'route', to } : null,
    actionLabel: to ? t('task.group.openContainer') : '',
  };
};

const groupLabelOfPod = (targetPod, graph, t) => {
  const groups = graph?.groups || [];
  if (!targetPod || groups.length <= 1) return '';
  const match = groups.find((g) => (g.members || []).some((m) => m.id === targetPod.id));
  return match ? groupTitle(match, graph?.root?.owner?.name || '', t) : '';
};

export const hasAcceleratorRequest = (pod) => {
  if (!pod) return false;
  const resources = Array.isArray(pod.containers)
    ? pod.containers.flatMap((c) => (Array.isArray(c?.request?.resources) ? c.request.resources : []))
    : [];
  if (resources.length > 0) {
    return true;
  }
  return Boolean(
    pod.requestCount > 0
    || pod.requestMemoryMiB > 0
    || pod.requestHasCores
    || pod.requestCores > 0
    || pod.requestMemoryPercent > 0
    || (Array.isArray(pod.requestRaw) && pod.requestRaw.length > 0),
  );
};

const buildSchedulingFacts = (sched, now, t) => {
  if (!sched) return [];
  const items = [];
  const duration = formatSchedulingDuration(sched.createdAt, now, t);
  if (duration) items.push({ text: t('scheduling.waitedFor', { duration }) });
  if (sched.schedulerName) items.push({ text: sched.schedulerName });
  return items;
};

const isRunningContainer = (c) => (
  c?.statusDetail?.containerState
    ? c.statusDetail.containerState === 'Running'
    : (c?.status === 'success' || c?.status === 'not_ready')
);

const isActiveRunningPod = (p, graph) => (
  !p.pending
  && !isIssueStatus(p.status)
  && p.status !== 'closed'
  && p.status !== 'terminating'
  && p.status !== 'waiting'
  && graph?.root?.status !== 'closed'
);

export const buildActiveAlert = (target, { graph, pod, now = Date.now() } = {}, t) => {
  const allPods = (graph?.groups || []).flatMap((g) => g.members || []);

  if (target?.kind === 'root') {
    const pendingPods = allPods.filter((p) => p.pending);
    const abnormalPods = allPods.filter((p) => !p.pending && isIssueStatus(p.status));
    const restartedRunningPods = allPods
      .filter((p) => isActiveRunningPod(p, graph) && p.totalRestarts > 0 && p.restartedContainers?.some(isRunningContainer))
      .sort((a, b) => Number(b.hasOomRestart) - Number(a.hasOomRestart) || b.totalRestarts - a.totalRestarts || a.name.localeCompare(b.name));

    if (!pendingPods.length && allPods.length === 1 && abnormalPods.length === 1) {
      return buildPodAbnormalAlert(abnormalPods[0], t);
    }
    if (pendingPods.length) {
      const first = pendingPods[0];
      const hasNonSummable = pendingPods.length > 1 && pendingPods.some((p) => p.requestNonSummable);
      const reqSummary = pendingPods.length === 1
        ? first
        : (hasNonSummable
          ? null
          : {
            ...pendingPods.reduce((acc, p) => ({
              requestCount: acc.requestCount + p.requestCount,
              requestMemoryMiB: acc.requestMemoryMiB + p.requestMemoryMiB,
              requestCores: acc.requestCores + (p.requestCores || 0),
              requestMemoryPercent: acc.requestMemoryPercent + (p.requestMemoryPercent || 0),
            }), { requestCount: 0, requestMemoryMiB: 0, requestCores: 0, requestMemoryPercent: 0 }),
            requestRaw: mergePodRawRequests(pendingPods),
          });
      const diagnosis = pendingPods.length === 1 && first.scheduling
        ? getSchedulingSummary(first.scheduling, t)
        : '';
      const alertTarget = pendingPods.length === 1 && allPods.length > 1
        ? { prefix: groupLabelOfPod(first, graph, t), name: first.name, selectId: first.id }
        : null;
      const canDiagnose = pendingPods.length === 1 && Boolean(first.scheduling);
      const needsResourceNamesHint = !canDiagnose && pendingPods.some((p) => p.status !== 'terminating' && !p.scheduling && hasAcceleratorRequest(p));
      return {
        kind: 'issue',
        tone: 'warning',
        icon: 'status-unmanaged',
        headline: t('task.group.pendingCount', { count: pendingPods.length }, pendingPods.length),
        diagnosis,
        target: alertTarget,
        facts: [],
        chips: requestParts(reqSummary, t),
        note: needsResourceNamesHint ? t('task.group.schedulingResourceNamesHint') : '',
        actionLabel: t(canDiagnose ? 'task.group.inspectScheduling' : 'task.group.inspectPending'),
        action: canDiagnose ? { kind: 'open-scheduling', pod: first } : { kind: 'select', selectId: first.id },
      };
    }
    if (abnormalPods.length) {
      const first = abnormalPods[0];
      const repCtr = (first.containers || []).find((c) => c.name === first.representativeContainer && isIssueStatus(c.status))
        || (first.containers || []).find((c) => isIssueStatus(c.status));
      const reason = first.statusDetail?.reason || repCtr?.statusDetail?.reason || '';
      return {
        kind: 'issue',
        tone: 'danger',
        icon: 'status-unschedulable',
        headline: t('task.group.abnormalCount', { count: abnormalPods.length }, abnormalPods.length),
        diagnosis: '',
        reason,
        target: allPods.length > 1 ? { name: first.name, sub: repCtr?.name || '', selectId: first.id } : null,
        facts: [],
        chips: [],
        note: '',
        actionLabel: t('task.group.inspectAbnormal'),
        action: { kind: 'select', selectId: first.id },
      };
    }
    if (restartedRunningPods.length) {
      const members = restartedRunningPods.length;
      const total = restartedRunningPods.reduce((sum, p) => sum + p.totalRestarts, 0);
      const oomMembers = restartedRunningPods.filter((p) => p.hasOomRestart).length;
      const worst = restartedRunningPods[0];
      const worstCtr = (worst.restartedContainers || []).filter(isRunningContainer)[0];
      const facts = [{ text: t('task.group.totalRestartsShort', { count: total }) }];
      if (oomMembers > 0) {
        facts.push({ text: t('task.group.runningRestartsOomSuffix', { count: oomMembers }), tone: 'danger' });
      }
      return {
        kind: 'recovery',
        tone: 'warning',
        icon: 'status-unmanaged',
        headline: t('task.group.runningRestartsHeadline', { members }, members),
        diagnosis: '',
        target: {
          name: worst.name,
          sub: worstCtr?.name && (worst.containers || []).length > 1 ? worstCtr.name : '',
          selectId: worst.id,
        },
        facts,
        chips: [],
        note: '',
        actionLabel: t('task.group.locateMember'),
        action: { kind: 'select', selectId: worst.id },
      };
    }
    return null;
  }

  if (target?.kind === 'pod' && pod) {
    if (pod.pending && pod.status !== 'terminating') {
      return {
        kind: 'issue',
        tone: 'warning',
        icon: 'status-unmanaged',
        headline: pod.scheduling ? getSchedulingSummary(pod.scheduling, t) : t('task.statusPending'),
        diagnosis: '',
        target: null,
        facts: buildSchedulingFacts(pod.scheduling, now, t),
        chips: [],
        note: !pod.scheduling && hasAcceleratorRequest(pod) ? t('task.group.schedulingResourceNamesHint') : '',
        actionLabel: pod.scheduling ? t('task.group.inspectScheduling') : '',
        action: pod.scheduling ? { kind: 'open-scheduling', pod } : null,
      };
    }
    if (isIssueStatus(pod.status)) {
      return buildPodAbnormalAlert(pod, t, { includeAction: false });
    }
    const runningRestarted = isActiveRunningPod(pod, graph) && pod.totalRestarts > 0
      ? (pod.restartedContainers || []).filter(isRunningContainer)
      : [];
    if (runningRestarted.length) {
      const primary = runningRestarted[0];
      const restCount = runningRestarted.length - 1;
      const count = containerRestartCount(primary);
      const reason = containerLastTerminationReason(primary);
      const lastExit = primary?.statusDetail?.lastExitCode;
      const facts = [{ text: t('task.group.restartsShort', { count }, count) }];
      if (Number.isInteger(lastExit) && lastExit !== 0) {
        facts.push({ text: t('task.group.inlineExitCode', { code: lastExit }) });
      }
      if (restCount > 0) {
        facts.push({ text: t('task.group.moreContainers', { count: restCount }) });
      }
      const kindTag = containerKindLabel(primary.kind, t);
      const containerLabel = kindTag ? `${primary.name} (${kindTag})` : primary.name;
      const hasRunningOom = runningRestarted.some((c) => containerLastTerminationReason(c) === 'OOMKilled');
      return {
        kind: 'recovery',
        tone: reason === 'OOMKilled' ? 'danger' : 'warning',
        icon: 'status-unmanaged',
        headline: t('task.group.podRecoveredHeadline'),
        diagnosis: '',
        containerLabel,
        reason: reason && reason !== 'Completed' ? reason : '',
        target: null,
        facts,
        chips: [],
        note: hasRunningOom ? t('task.group.oomCgroupNote') : '',
        actionLabel: '',
        action: null,
      };
    }
  }

  return null;
};

export const buildContainerRestartTokens = (row, t) => {
  const restarts = containerRestartCount(row);
  const d = row?.statusDetail;
  const reason = containerLastTerminationReason(row);
  const tokens = [];
  if (restarts > 0) tokens.push({ key: 'restarts', text: t('task.group.restartsShort', { count: restarts }, restarts), tone: 'warning' });
  if (reason === 'OOMKilled') tokens.push({ key: 'reason', text: 'OOMKilled', tone: 'danger' });
  else if (reason && reason !== 'Completed') tokens.push({ key: 'reason', text: reason, tone: 'warning' });
  if (Number.isInteger(d?.lastExitCode) && d.lastExitCode !== 0) {
    tokens.push({ key: 'exit', text: t('task.group.inlineExitCode', { code: d.lastExitCode }), tone: 'muted' });
  }
  return tokens;
};

export const buildContainerDeviceSummary = (row, gpuContainerCount, podCardCount, t) => {
  if (row?.allocationState !== 'allocated' || gpuContainerCount <= 1 || podCardCount <= 1) return null;
  const ids = [...new Set((row.devices || []).map((d) => d?.id).filter(Boolean))];
  if (!ids.length) return null;
  if (ids.length <= 2) {
    return { label: ids.map(shortDeviceId).join(' '), title: ids.join('\n') };
  }
  return { label: t('task.group.cardsCount', { count: ids.length }, ids.length), title: ids.join('\n') };
};

export const isSingleBareContainer = (row, pod, isBarePod) => (
  Boolean(isBarePod)
  && (pod?.containers?.length || 0) === 1
  && row?.allocationState === 'allocated'
  && row?.detailSupported === true
);

export const buildContainerResourceDisplay = (row, pod, isBarePod, t) => {
  if (isSingleBareContainer(row, pod, isBarePod)) return { kind: 'action', text: t('task.group.openContainer') };
  if (row?.allocationState === 'allocated') {
    const devices = Array.isArray(row.devices) ? row.devices : [];
    const ids = [...new Set(devices.map((d) => d?.id).filter(Boolean))];
    const cardCount = ids.length || null;
    const compute = row.allocatedCoresKnown !== false && row.allocatedCores != null ? Number(row.allocatedCores) : null;
    const computeUnlimited = compute === 0
      && devices.length > 0
      && devices.every((d) => isUnreservedSoftSplit(d));
    const memoryMiB = resolveAllocatedMemoryMiB(row);
    if (cardCount !== null || compute !== null || computeUnlimited || memoryMiB !== null) {
      return {
        kind: 'pill',
        pill: buildResourcePillData({
          requested: false,
          cardCount,
          compute: computeUnlimited ? null : compute,
          computeUnlimited,
          memoryMiB,
        }, t),
      };
    }
  }
  if ((pod?.pending || row?.allocationState === 'requested_unobserved') && row?.request) {
    const req = summarizeRequestForPill(row.request);
    const hasReq = req.cardCount !== null
      || req.compute !== null
      || req.memoryMiB !== null
      || req.memoryPercent !== null
      || req.raw.length > 0;
    if (hasReq) {
      return {
        kind: 'pill',
        pill: buildResourcePillData({ requested: true, ...req }, t),
      };
    }
  }
  const stateKey = getAllocationStateKey(row?.allocationState);
  return { kind: 'muted', text: stateKey ? t(stateKey) : t('task.group.noGpu') };
};
