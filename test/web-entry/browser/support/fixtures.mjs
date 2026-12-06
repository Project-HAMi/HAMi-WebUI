import { coverageFixture } from './helpers.mjs'

const defaultApiVersion = (kind) => (
  kind === 'Pod' ? 'v1'
    : kind === 'Job' ? 'batch/v1'
      : ['PyTorchJob', 'MPIJob'].includes(kind) ? 'kubeflow.org/v1'
        : 'apps/v1'
)

function buildAllocated(overrides = {}) {
  if (overrides === false || overrides === null) {
    return { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' }
  }
  const memoryMib = String(overrides.memoryMib ?? '8192')
  const hasAllocation = overrides.hasAllocation ?? Number(memoryMib) > 0
  if (!hasAllocation) {
    return { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, ...overrides, memoryMib: String(overrides.memoryMib ?? '0') }
  }
  return { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, ...overrides, memoryMib }
}

export function makeContainer(overrides = {}) {
  const {
    name = 'worker', kind = 'regular', status = 'success',
    allocationState = 'allocated', detailSupported = allocationState === 'allocated',
    allocatedMem, allocatedCores, allocatedCoresKnown, devices, deviceId, ...rest
  } = overrides
  const container = { name, kind, status, allocationState, detailSupported, ...rest }
  if (allocationState === 'allocated') {
    const mem = allocatedMem ?? 8192
    const cores = allocatedCores ?? 50
    const coresKnown = allocatedCoresKnown ?? true
    container.allocatedMem = mem
    container.allocatedCores = cores
    container.allocatedCoresKnown = coresKnown
    container.devices = devices ?? [{
      id: deviceId ?? 'GPU-0', type: 'A100-80GB', allocationShape: 'soft',
      allocatedMem: mem, allocatedCores: cores, allocatedCoresKnown: coresKnown,
    }]
  } else {
    if (allocatedMem !== undefined) container.allocatedMem = allocatedMem
    if (allocatedCores !== undefined) container.allocatedCores = allocatedCores
    if (allocatedCoresKnown !== undefined) container.allocatedCoresKnown = allocatedCoresKnown
    if (devices !== undefined) container.devices = devices
  }
  return container
}

export function makePod(overrides = {}) {
  const {
    podUid = 'pod-1', name = 'job-0', namespace = 'default',
    status = 'success', pending = status === 'pending', ready = status === 'success' && !pending,
    nodeName = pending ? undefined : 'node-1', nodeUid = pending ? undefined : 'n1',
    containers = [makeContainer({ status, allocationState: pending ? 'requested_unobserved' : 'allocated' })],
    representativeContainer = containers[0]?.name ?? 'worker',
    createTime = '2026-12-05T10:00:00Z', allocated, ...rest
  } = overrides
  const active = containers.filter((container) => container.allocationState === 'allocated')
  const computedAllocated = allocated !== undefined ? buildAllocated(allocated)
    : !active.length ? buildAllocated(false) : {
        hasAllocation: true,
        cardCount: Math.max(1, new Set(active.flatMap((c) => (c.devices || []).map((d) => d.id))).size),
        vgpuCount: Math.max(1, active.reduce((sum, c) => sum + (c.devices?.length || 0), 0)),
        computeCores: active.reduce((sum, c) => sum + (c.allocatedCores || 0), 0),
        coresKnown: active.every((c) => c.allocatedCoresKnown !== false),
        memoryMib: String(active.reduce((sum, c) => sum + (c.allocatedMem || 0), 0)),
      }
  return {
    podUid, name, namespace,
    ...(nodeName !== undefined ? { nodeName } : {}),
    ...(nodeUid !== undefined ? { nodeUid } : {}),
    ready, pending, status, representativeContainer, createTime,
    allocated: computedAllocated, containers, ...rest,
  }
}

export function makeCard(overrides = {}) {
  const memoryMib = String(overrides.memoryMib ?? '8192')
  const cardMemoryMib = String(overrides.cardMemoryMib ?? memoryMib)
  return {
    deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
    mode: 'hami-core', memoryTotalMib: '81920', podUids: ['pod-1'],
    ...overrides, memoryMib, cardMemoryMib,
  }
}

export function makeWorkloadDetail({
  uid = 'wl-1', name = uid, kind = 'Deployment', apiVersion = defaultApiVersion(kind),
  owner, namespace = 'default', status, pods = [], cards = [],
  groups, nodes, allocated, createTime = '2026-12-05T10:00:00Z', redirectUid, summary: summaryOverrides = {},
} = {}) {
  const readyPods = pods.filter((pod) => pod.ready).length
  const pendingPods = pods.filter((pod) => pod.pending || pod.status === 'pending').length
  const abnormalPods = pods.filter((pod) => ['error', 'failed', 'not_ready', 'unknown'].includes(pod.status)).length
  const derivedStatus = status ?? (abnormalPods > 0 ? 'degraded' : pendingPods === pods.length && pods.length > 0 ? 'pending' : 'success')
  const derivedNodes = nodes ?? Array.from(
    new Map(pods.filter((pod) => pod.nodeName).map((pod) => [pod.nodeUid || pod.nodeName, { uid: pod.nodeUid, name: pod.nodeName }])).values()
  )
  const active = pods.filter((pod) => pod.allocated?.hasAllocation)
  const derivedAllocated = allocated !== undefined ? buildAllocated(allocated)
    : !active.length ? buildAllocated(false) : {
        hasAllocation: true,
        cardCount: cards.length || active.reduce((sum, pod) => sum + Number(pod.allocated.cardCount || 0), 0),
        vgpuCount: active.reduce((sum, pod) => sum + Number(pod.allocated.vgpuCount || 0), 0),
        computeCores: active.reduce((sum, pod) => sum + Number(pod.allocated.computeCores || 0), 0),
        coresKnown: active.every((pod) => pod.allocated.coresKnown !== false),
        memoryMib: String(active.reduce((sum, pod) => sum + Number(pod.allocated.memoryMib || 0), 0)),
      }
  return {
    summary: {
      owner: owner ?? { apiVersion, kind, name, uid },
      namespace, status: derivedStatus, pods: pods.length, readyPods, pendingPods, abnormalPods,
      allocated: derivedAllocated, nodes: derivedNodes, createTime, ...summaryOverrides,
    },
    ...(redirectUid !== undefined ? { redirectUid } : {}),
    groups: groups ?? [{ key: 'all', kind: 'all', name: '', podUids: pods.map((pod) => pod.podUid), pendingPods, abnormalPods }],
    pods,
    cards,
  }
}

export function makeWorkloadListResponse(items, overrides = {}) {
  const statusCounts = { all: items.length, pending: 0, waiting: 0, success: 0, abnormal: 0, closed: 0 }
  const namespaceCounts = {}
  const nodeCounts = {}
  for (const item of items) {
    if (item.status === 'pending') statusCounts.pending += 1
    else if (item.status === 'waiting') statusCounts.waiting += 1
    else if (item.status === 'success') statusCounts.success += 1
    else if (item.status === 'closed') statusCounts.closed += 1
    else statusCounts.abnormal += 1
    if (item.namespace) namespaceCounts[item.namespace] = (namespaceCounts[item.namespace] ?? 0) + 1
    for (const node of item.nodes ?? []) {
      if (node.name) nodeCounts[node.name] = (nodeCounts[node.name] ?? 0) + 1
    }
  }
  return { items, total: items.length, statusCounts, namespaceCounts, nodeCounts, deviceCounts: {}, ...overrides }
}

export function makeContainerRecord(overrides = {}) {
  const {
    name = 'worker', appName = 'job-1', podUid = 'pod-1', namespace = 'default',
    nodeName = 'node-1', nodeUid = 'node-1', status = 'success',
    deviceIds = ['gpu-1'], allocatedCores = 50, allocatedMem = 8192, ...rest
  } = overrides
  return {
    name, appName, podUid, namespace, nodeName, nodeUid, status,
    allocatedDevices: deviceIds.length, allocatedCores, allocatedCoresKnown: true, allocatedMem, deviceIds, ...rest,
  }
}

export function makeNode(overrides = {}) {
  const uid = overrides.uid ?? overrides.name ?? 'node-1'
  const name = overrides.name ?? uid
  return { ip: '192.0.2.10', isReady: true, isSchedulable: true, providers: ['NVIDIA'], ...overrides, uid, name }
}

export function makePhysicalInventory(nodes, devices, { nodeComplete = true, deviceComplete = true, summary } = {}) {
  return {
    nodes,
    devices,
    nodeCoverage: { ...coverageFixture('node', nodes.length), complete: nodeComplete },
    deviceCoverage: {
      entity: 'device',
      observed: devices.length,
      ...(deviceComplete ? { total: devices.length } : {}),
      complete: deviceComplete,
    },
    ...(summary ? { summary } : {}),
  }
}

export function makeRedirectWorkloadDetail({
  name = 'qwen-redirect', uid = 'ptj-1', namespace = 'ml-prod',
  nodeUid = 'uid-n2', nodeName = 'node-2', deviceId = 'GPU-dup',
  vendor = 'Ascend', model = 'Ascend-910B2', mode = 'template', memoryTotalMib = '65536',
  redirectUid = uid, pods, cards, ...rest
} = {}) {
  const defaultPods = pods ?? [makePod({
    podUid: 'pod-1', name: `${name}-0`, namespace, nodeName, nodeUid,
    containers: [makeContainer({ name: 'trainer', deviceId, allocatedMem: 8192, allocatedCores: 50, devices: [{ id: deviceId, allocatedMem: 8192 }] })],
  })]
  const defaultCards = cards ?? [makeCard({
    deviceId, nodeUid, nodeName, vendor, model, mode, memoryMib: '8192', memoryTotalMib,
    podUids: defaultPods.map((pod) => pod.podUid),
  })]
  return makeWorkloadDetail({ uid, name, kind: 'PyTorchJob', namespace, redirectUid, pods: defaultPods, cards: defaultCards, ...rest })
}
