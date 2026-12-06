import assert from 'node:assert/strict'
import http from 'node:http'

import {
  coverageFixture,
  detailPodName,
  listFixture,
  longImageReference,
  workloadGroupFixture,
} from './helpers.mjs'

async function readJSONBody(req) {
  const chunks = []
  for await (const chunk of req) chunks.push(chunk)
  if (chunks.length === 0) return undefined
  try {
    return JSON.parse(Buffer.concat(chunks).toString('utf8'))
  } catch {
    return undefined
  }
}

export function createMockBackend({ host = '127.0.0.1' } = {}) {
  const requestCounts = new Map()
  const responseGates = new Map()
  const errorOverrides = new Map()

  let server = null
  let url = ''

  function countRequest(key) {
    const count = (requestCounts.get(key) ?? 0) + 1
    requestCounts.set(key, count)
    return count
  }

  function getRequestCount(key) {
    return requestCounts.get(key) ?? 0
  }

  function createResponseGate(key) {
    responseGates.get(key)?.release()
    let release
    const promise = new Promise((resolve) => {
      release = resolve
    })
    const gate = { promise, release }
    responseGates.set(key, gate)
    return gate
  }

  function deleteResponseGate(key) {
    const gate = responseGates.get(key)
    if (gate) {
      gate.release()
      responseGates.delete(key)
    }
  }

  async function waitForResponseGate(key) {
    await responseGates.get(key)?.promise
  }

  function setErrorOverride(key, response) {
    errorOverrides.set(key, response)
  }

  function reset() {
    for (const gate of responseGates.values()) {
      gate.release()
    }
    responseGates.clear()
    requestCounts.clear()
    errorOverrides.clear()
  }

  function maybeWriteErrorOverride(res, keys) {
    for (const key of keys) {
      const override = errorOverrides.get(key)
      if (!override) continue
      res.writeHead(override.status ?? 503, { 'content-type': 'application/json' })
      res.end(JSON.stringify(override.body ?? { code: override.status ?? 503, message: 'injected error' }))
      return true
    }
    return false
  }

  async function handleRequest(req, res) {
    let body
    try {
      body = await readJSONBody(req)
    } catch (error) {
      if (req.aborted) return
      throw error
    }
    const requestURL = new URL(req.url, 'http://backend.local')
    const { pathname } = requestURL
    const now = Math.floor(Date.now() / 1000)
    let payload = { code: 0, data: {}, list: [], total: 0 }

    if (maybeWriteErrorOverride(res, [pathname])) return

    if (pathname === '/v1/gpu' || pathname === '/api/v1/device') {
      const uid = (pathname === '/api/v1/device' ? requestURL.searchParams.get('id') : requestURL.searchParams.get('uid')) ?? ''
      const requestKey = `gpu:${uid}`
      countRequest(requestKey)
      await waitForResponseGate(requestKey)
      if (maybeWriteErrorOverride(res, [requestKey])) return
      if (uid === 'gpu-missing') {
        res.writeHead(404, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 404,
          reason: 'RESOURCE_GPU_NOT_FOUND',
          message: 'Accelerator device was not found',
        }))
        return
      }
      payload = {
        uuid: uid,
        nodeName: 'node-1',
        type: 'NVIDIA',
        vgpuUsed: 0,
        vgpuTotal: 1,
        coreUsed: 0,
        coreTotal: 100,
        coreUnknownCount: 0,
        coreUsedKnown: true,
        memoryUsed: 0,
        memoryTotal: 16_384,
        nodeUid: 'node-1',
        health: true,
        mode: '',
        telemetryDeviceId: Buffer.from(`NVIDIA\0node-1\0${uid}`).toString('base64url'),
        utilizationRatio: 0.4,
        memoryUsedBytes: String(4096 * 1024 * 1024),
        memoryPhysicalBytes: String(16384 * 1024 * 1024),
        temperatureCelsius: 48,
        powerWatts: 120,
      }
    } else if (pathname === '/v1/node') {
      const uid = requestURL.searchParams.get('uid') ?? ''
      const requestKey = `node:${uid}`
      const attempt = countRequest(requestKey)
      if (maybeWriteErrorOverride(res, [requestKey])) return
      if (uid === 'node-retry' && attempt === 1) {
        res.writeHead(503, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 503,
          reason: 'TEMPORARILY_UNAVAILABLE',
          message: 'temporary node lookup failure',
        }))
        return
      }
      payload = {
        uid,
        name: uid,
        ip: '192.0.2.10',
        isSchedulable: uid !== 'node-cordoned',
        isReady: uid !== 'node-readability',
        type: ['NVIDIA'],
        vgpuUsed: 0,
        vgpuTotal: 1,
        coreUsed: 0,
        coreTotal: 100,
        memoryUsed: 0,
        memoryTotal: 16_384,
        cardCnt: 1,
      }
    } else if (/^\/api\/v1\/containers\/[^/]+\/[^/]+$/.test(pathname)) {
      const [, rawPodUid = '', rawName = ''] = pathname.match(/^\/api\/v1\/containers\/([^/]+)\/([^/]+)$/) || []
      const podUid = decodeURIComponent(rawPodUid)
      const name = decodeURIComponent(rawName)
      const requestKey = `container:${podUid}:${name}`
      countRequest(requestKey)
      if (maybeWriteErrorOverride(res, [requestKey])) return
      if (name === 'missing-worker') {
        res.writeHead(404, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 404,
          reason: 'RESOURCE_CONTAINER_NOT_FOUND',
          message: 'Allocated container was not found',
        }))
        return
      }
      payload = {
        name,
        status: 'success',
        appName: name === 'long-image-worker' ? detailPodName : 'job-1',
        nodeName: 'node-1',
        allocatedDevices: 1,
        allocatedCores: 100,
        allocatedMem: 1024,
        type: 'NVIDIA',
        podUid,
        nodeUid: 'node-1',
        namespace: 'default',
        deviceIds: ['gpu-1'],
        images: name === 'multi-image-worker'
          ? [
              'example.invalid/worker:latest',
              'example.invalid/sidecar:latest',
            ]
          : [name === 'long-image-worker'
              ? longImageReference
              : 'example.invalid/worker:latest'],
      }
    } else if (pathname === '/v1/container') {
      const name = requestURL.searchParams.get('name') ?? ''
      const podUid = requestURL.searchParams.get('podUid') ?? ''
      const requestKey = `container:${podUid}:${name}`
      countRequest(requestKey)
      if (maybeWriteErrorOverride(res, [requestKey])) return
      payload = name === 'missing-worker'
        ? {
            name: '',
            status: '',
            appName: '',
            nodeName: '',
            allocatedDevices: 0,
            allocatedCores: 0,
            allocatedMem: 0,
            type: '',
            createTime: '',
            startTime: '',
            endTime: '',
            podUid: '',
            nodeUid: '',
            resourcePool: '',
            flavor: '',
            priority: '',
            namespace: '',
            deviceIds: [],
            images: [],
          }
        : {
            name,
            status: 'success',
            appName: name === 'long-image-worker' ? detailPodName : 'job-1',
            nodeName: 'node-1',
            allocatedDevices: 1,
            allocatedCores: 100,
            allocatedMem: 1024,
            type: 'NVIDIA',
            podUid,
            nodeUid: 'node-1',
            namespace: 'default',
            deviceIds: ['gpu-1'],
            images: name === 'multi-image-worker'
              ? [
                  'example.invalid/worker:latest',
                  'example.invalid/sidecar:latest',
                ]
              : [name === 'long-image-worker'
                  ? longImageReference
                  : 'example.invalid/worker:latest'],
          }
    } else if (pathname === '/v1/nodes') {
      payload = {
        code: 0,
        list: [
          {
            name: 'node-1',
            uid: 'node-1',
            ip: '192.0.2.10',
            isExternal: false,
            isReady: true,
            isSchedulable: true,
          },
          {
            name: 'node-readability',
            uid: 'node-readability',
            ip: '192.0.2.11',
            isExternal: false,
            isReady: false,
            isSchedulable: true,
          },
          {
            name: 'node-cordoned',
            uid: 'node-cordoned',
            ip: '192.0.2.12',
            isExternal: false,
            isReady: true,
            isSchedulable: false,
          },
        ],
        total: 3,
      }
    } else if (pathname === '/api/v1/nodes') {
      const nodes = [
        {
          name: 'node-1',
          uid: 'node-1',
          ip: '192.0.2.10',
          isExternal: false,
          isReady: true,
          isSchedulable: true,
          providers: ['NVIDIA'],
          coreAllocationPercent: 40,
          computeUtilizationPercent: 40,
          memoryAllocationPercent: 25,
          memoryUsagePercent: 25,
        },
        {
          name: 'node-readability',
          uid: 'node-readability',
          ip: '192.0.2.11',
          isExternal: false,
          isReady: false,
          isSchedulable: true,
          providers: ['NVIDIA'],
        },
        {
          name: 'node-cordoned',
          uid: 'node-cordoned',
          ip: '192.0.2.12',
          isExternal: false,
          isReady: true,
          isSchedulable: false,
          providers: ['NVIDIA'],
        },
      ]
      payload = listFixture('nodes', nodes)
    } else if (/^\/api\/v1\/nodes\/[^/]+$/.test(pathname)) {
      const uid = decodeURIComponent(pathname.slice('/api/v1/nodes/'.length))
      const requestKey = `node:${uid}`
      const attempt = countRequest(requestKey)
      if (maybeWriteErrorOverride(res, [requestKey])) return
      if (uid === 'node-retry' && attempt === 1) {
        res.writeHead(503, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 503,
          reason: 'TEMPORARILY_UNAVAILABLE',
          message: 'temporary node lookup failure',
        }))
        return
      }
      payload = {
        uid,
        name: uid,
        ip: '192.0.2.10',
        isSchedulable: uid !== 'node-cordoned',
        isReady: uid !== 'node-readability',
        type: ['NVIDIA'],
        providers: ['NVIDIA'],
        vgpuUsed: 0,
        vgpuTotal: 1,
        coreUsed: 0,
        coreTotal: 100,
        memoryUsed: 0,
        memoryTotal: 16_384,
        cardCnt: 1,
        coreAllocationPercent: 40,
        computeUtilizationPercent: 40,
        memoryAllocationPercent: 25,
        memoryUsagePercent: 25,
        inventoryCoverage: coverageFixture('device', 1),
      }
    } else if (/^\/api\/v1\/nodes\/[^/]+\/containers$/.test(pathname)) {
      const uid = decodeURIComponent(pathname.slice('/api/v1/nodes/'.length, -'/containers'.length))
      payload = {
        code: 0,
        allocationNodeUid: uid,
        items: [{
          name: 'worker',
          podName: 'job-1',
          appName: 'job-1',
          podUid: 'pod-1',
          namespace: 'default',
          nodeName: requestURL.searchParams.get('node_name') || uid,
          nodeUid: uid,
          allocatedMem: 4096,
          allocatedCores: 30,
          devices: [],
        }],
        total: 1,
      }
    } else if (pathname === '/api/v1/overview/inventory') {
      payload = {
        nodes: [
          { name: 'node-1', uid: 'node-1', ready: true, schedulable: true },
          { name: 'node-readability', uid: 'node-readability', ready: false, schedulable: true },
          { name: 'node-cordoned', uid: 'node-cordoned', ready: true, schedulable: false },
        ],
        nodeCoverage: coverageFixture('node', 3),
        devices: [{ node: 'node-1', provider: 'NVIDIA', deviceId: 'gpu-1', model: 'NVIDIA', healthy: true }],
        deviceCoverage: coverageFixture('device', 1),
        summary: {
          computeAllocatedRatio: 0.4,
          computeCapacityRatio: 1,
          memoryAllocatedBytes: 20480 * 1024 * 1024,
          memoryCapacityBytes: 81920 * 1024 * 1024,
          utilizationRatio: 0.4,
          memoryUsedBytes: 20480 * 1024 * 1024,
          memoryPhysicalBytes: 81920 * 1024 * 1024,
        },
      }
    } else if (pathname === '/v1/gpus' || pathname === '/api/v1/devices') {
      payload = {
        code: 0,
        list: [{ uuid: 'gpu-1', type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true }],
        total: 1,
      }
    } else if (pathname === '/v1/containers' || pathname === '/v1/workloads' || pathname === '/api/v1/containers') {
      payload = {
        code: 0,
        items: [{ name: 'worker', podName: 'job-1', appName: 'job-1', podUid: 'pod-1', namespace: 'default', nodeName: 'node-1', status: 'success' }],
        total: 1,
        statusCounts: { all: 1, success: 1 },
      }
    } else if (pathname === '/api/v1/workloads') {
      const status = requestURL.searchParams.get('status') || ''
      const group = workloadGroupFixture()
      const items = status && status !== 'success' ? [] : [group]
      payload = {
        items,
        total: items.length,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { default: 1 },
        nodeCounts: { 'node-1': 1 },
        deviceCounts: { 'gpu-1': 1 },
        namespaceAllocations: [{ namespace: 'default', workloads: 1, memoryMib: '16384', computeCores: 40, coresKnown: true }],
      }
    } else if (pathname.startsWith('/api/v1/workloads/')) {
      const group = workloadGroupFixture()
      payload = {
        summary: group,
        pods: [{
          podUid: 'pod-1',
          name: 'job-1',
          namespace: 'default',
          nodeName: 'node-1',
          nodeUid: 'node-1',
          ready: true,
          pending: false,
          status: 'success',
          representativeContainer: 'worker',
          createTime: '2026-09-12T00:00:00Z',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 40, coresKnown: true, memoryMib: '16384' },
          containers: [{
            name: 'worker',
            kind: 'regular',
            status: 'success',
            allocationState: 'allocated',
            detailSupported: true,
            allocatedMem: 16384,
            allocatedCores: 40,
            allocatedCoresKnown: true,
            devices: [{ id: 'gpu-1', allocatedMem: 16384, allocatedCores: 40 }],
          }],
        }],
        cards: [{ deviceId: 'gpu-1', nodeUid: 'node-1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'NVIDIA', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '16384', podUids: ['pod-1'] }],
        groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-1'] }],
      }
    } else if (pathname === '/api/v1/containers/rankings') {
      payload = {
        byNode: [{ name: 'node-1', nodeUid: 'node-1', count: 1 }],
        byDevice: [{ name: 'gpu-1', nodeUid: 'node-1', count: 1 }],
        byCompute: [{ podUid: 'pod-1', name: 'worker', appName: 'job-1', namespace: 'default', value: 0.4 }],
        byMemory: [{ podUid: 'pod-1', name: 'worker', appName: 'job-1', namespace: 'default', value: 0.4 }],
        byVgpu: [{ podUid: 'pod-1', name: 'worker', appName: 'job-1', namespace: 'default', value: 0.4 }],
      }
    } else if (pathname === '/api/v1/device-config') {
      payload = { state: 'loaded', reason: '', issues: [], ascendModels: [] }
    } else if (pathname === '/api/v1/about') {
      payload = { checkedAt: '2026-11-17T12:00:00Z', kubernetesVersion: 'v1.30.0' }
    } else if (pathname === '/api/v1/telemetry/trends') {
      const scope = requestURL.searchParams.get('scope') || 'cluster'
      const start = requestURL.searchParams.get('start') || new Date((now - 60) * 1000).toISOString().replace('.000Z', 'Z')
      const end = requestURL.searchParams.get('end') || new Date(now * 1000).toISOString().replace('.000Z', 'Z')
      const deviceId = requestURL.searchParams.get('device_id') || ''
      const decodedDeviceId = (() => {
        try {
          return Buffer.from(deviceId, 'base64url').toString('utf8')
        } catch {
          return deviceId
        }
      })()
      if (deviceId === 'gpu-metric-new' || decodedDeviceId.includes('gpu-metric-new')) {
        const requestKey = 'monitor:gpu-metric-new'
        countRequest(requestKey)
        await waitForResponseGate(requestKey)
        if (maybeWriteErrorOverride(res, [requestKey])) return
      }
      const points = [{ at: start, value: 20 }, { at: end, value: 42 }]
      const state = { state: 'known', reason: '', params: {}, source: 'prometheus', scope: 'device', observedAt: end }
      payload = {
        scope,
        start,
        end,
        stepSeconds: 60,
        series: [
          ...[
            'compute_allocation_percent',
            'memory_allocation_percent',
            'compute_utilization_percent',
            'memory_utilization_percent',
          ].map((metric) => ({ metric, unit: 'percent', state, points })),
          ...(scope === 'device'
            ? [
                { metric: 'temperature_celsius', unit: 'celsius', state, points },
                { metric: 'power_watts', unit: 'watts', state, points },
              ]
            : []),
        ],
      }
    }

    if (pathname === '/v1/nodes' && body?.useResourceInventory) Object.assign(payload, listFixture('nodes', payload.list))
    if (pathname === '/v1/node' && requestURL.searchParams.get('useResourceInventory') === 'true') {
      payload.inventoryCoverage = coverageFixture('device', payload.cardCnt)
    }
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify(payload))
  }

  async function start() {
    if (server?.listening) return url
    server = http.createServer((req, res) => {
      handleRequest(req, res).catch((error) => {
        if (!res.headersSent) {
          res.writeHead(500, { 'content-type': 'application/json' })
          res.end(JSON.stringify({ code: 500, message: error.message }))
        }
      })
    })
    await new Promise((resolve, reject) => {
      const onError = (error) => reject(error)
      const onListening = () => {
        server.off('error', onError)
        resolve()
      }
      server.once('error', onError)
      server.listen(0, host, onListening)
    })
    const address = server.address()
    assert.equal(typeof address, 'object')
    url = `http://${host}:${address.port}`
    return url
  }

  async function close() {
    reset()
    if (!server?.listening) {
      server = null
      url = ''
      return
    }
    const targetServer = server
    server = null
    url = ''
    const closed = new Promise((resolve) => targetServer.close(resolve))
    targetServer.closeAllConnections?.()
    await closed
  }

  return {
    get url() {
      return url
    },
    start,
    close,
    reset,
    getRequestCount,
    createResponseGate,
    deleteResponseGate,
    setErrorOverride,
  }
}
