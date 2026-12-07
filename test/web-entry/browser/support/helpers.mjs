import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'

export const basePath = '/gpu-ui/'
export const deepRoute = `${basePath}overview`
export const longImageReference =
  'docker.io/pytorch/pytorch:2.5.1-cuda11.8-cudnn9-runtime@sha256:7aac344854fbc920da85f9abccb8e397a5bf99445553df9f4dfbde18009f4cd3'
export const detailPodName = 'test-sh-65874fcfc4-ppdcc'

export const overviewTrendCount = 1
export const trendPages = [
  ['overview', overviewTrendCount],
  ['nodes/node-1?nodeName=node-1', 1],
  ['accelerators/gpu-1', 1],
  ['workloads/pod-1/containers/worker', 1],
]

export const coverageFixture = (entity, total) => ({ entity, observed: total, total, complete: true })

export const listFixture = (endpoint, list) => endpoint === 'nodes'
  ? { list, inventoryCoverage: coverageFixture('node', list.length) }
  : { list }

// Standalone accelerator management reads physical rows and enriches their columns from registrations.
export const physicalFixture = (rows) => {
  const nodes = Array.from(new Map(rows.map((row) => [row.nodeName, { name: row.nodeName, uid: row.nodeUid }])).values())
  const devices = rows.map((row) => ({
    node: row.nodeName,
    deviceId: row.uuid,
    model: row.type,
    provider: row.vendor,
    healthy: row.health,
    utilizationRatio: row.utilizationRatio,
    memoryUsageRatio: row.memoryUsageRatio,
  }))
  return {
    nodes,
    devices,
    nodeCoverage: coverageFixture('node', nodes.length),
    deviceCoverage: coverageFixture('device', devices.length),
  }
}

export const routePhysicalFixture = (page, rows) =>
  page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: physicalFixture(rows) }))

export const workloadListPattern = /\/api\/v1\/containers(?:$|\?)/
export const workloadGroupListPattern = /\/api\/v1\/workloads(?:$|\?)/
export const isWorkloadSummaryQuery = (url) => Boolean(url.searchParams.get('sort'))

export const workloadGroupFixture = ({
  uid = 'dep-1',
  kind = 'Deployment',
  name = 'job-1',
  apiVersion = 'apps/v1',
  namespace = 'default',
  status = 'success',
  memoryMib = '16384',
  computeCores = 40,
  nodes = [{ uid: 'node-1', name: 'node-1' }],
} = {}) => ({
  owner: { uid, kind, name, apiVersion },
  namespace,
  status,
  pods: 1,
  readyPods: status === 'success' ? 1 : 0,
  pendingPods: status === 'pending' ? 1 : 0,
  abnormalPods: ['error', 'failed', 'not_ready', 'unknown'].includes(status) ? 1 : 0,
  allocated: {
    hasAllocation: Number(memoryMib) > 0,
    cardCount: Number(memoryMib) > 0 ? 1 : 0,
    vgpuCount: Number(memoryMib) > 0 ? 1 : 0,
    computeCores,
    coresKnown: true,
    memoryMib,
  },
  nodes,
  createTime: '2026-09-12T00:00:00Z',
})

export function readWorkloadQuery(route) {
  const url = new URL(route.request().url())
  const params = url.searchParams
  return {
    isInventoryRead: params.get('page_size') === '100',
    isSummaryRead: url.pathname.endsWith('/api/v1/workloads') && isWorkloadSummaryQuery(url),
    filters: {
      ...(params.get('keyword') ? { keyword: params.get('keyword') } : {}),
      ...(params.get('status') ? { status: params.get('status') } : {}),
      ...(params.get('namespace') ? { namespace: params.get('namespace') } : {}),
      ...(params.get('node_name') ? { nodeName: params.get('node_name') } : {}),
      ...(params.get('device_id') ? { deviceId: params.get('device_id') } : {}),
    },
    page: Number(params.get('page') || 1),
    pageSize: Number(params.get('page_size') || 10),
  }
}

export function fulfillWorkloadFixture(route, payload, status = 200) {
  const url = new URL(route.request().url())
  if (url.pathname.endsWith('/api/v1/containers') && Array.isArray(payload.items)) {
    const size = Math.max(1, Math.min(100, Number(url.searchParams.get('page_size') || 10)))
    const start = (Math.max(1, Number(url.searchParams.get('page') || 1)) - 1) * size
    payload = { ...payload, total: payload.items.length, items: payload.items.slice(start, start + size) }
  }
  return route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(payload) })
}

export const localSearchRows = {
  nodes: [
    { name: 'gpu-node-a', uid: 'node-a', ip: '10.0.12.34', type: ['NVIDIA-A100-SXM4-80GB'], isSchedulable: true, isReady: true },
    { name: 'gpu-node-b', uid: 'node-b', ip: '10.0.56.78', type: ['NVIDIA-H100-SXM5-80GB'], isSchedulable: true, isReady: true },
    { name: 'npu-node-c', uid: 'node-c', ip: '10.1.12.9', type: ['Ascend910B4'], isSchedulable: false, isReady: true },
  ],
  gpus: [
    { uuid: 'GPU-f95362fb-79f5-57bb-9972-86156cd5f525', nodeName: 'gpu-node-a', nodeUid: 'node-a', vendor: 'NVIDIA', type: 'NVIDIA-A100-SXM4-80GB', health: true },
    { uuid: 'GPU-0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0', nodeName: 'gpu-node-b', nodeUid: 'node-b', vendor: 'NVIDIA', type: 'NVIDIA-H100-SXM5-80GB', health: true },
    { uuid: '57cd034427925618899c0cfd6c607d98', nodeName: 'npu-node-c', nodeUid: 'node-c', vendor: 'Ascend', type: 'Ascend910B4', health: true },
  ],
}

export const mockLocalSearchLists = async(page, counts = {}) => {
  await routePhysicalFixture(page, localSearchRows.gpus)
  await page.route('**/api/v1/nodes', (route) => {
    counts.nodes = (counts.nodes ?? 0) + 1
    return route.fulfill({ json: listFixture('nodes', localSearchRows.nodes) })
  })
  await page.route('**/api/v1/devices', (route) => {
    counts.gpus = (counts.gpus ?? 0) + 1
    return route.fulfill({ json: listFixture('gpus', localSearchRows.gpus) })
  })
  return counts
}

export async function waitUntil(check, message, timeout = 8_000) {
  const deadline = Date.now() + timeout
  while (Date.now() < deadline) {
    const value = await check()
    if (value) return value
    await delay(50)
  }
  throw new Error(message)
}

export function trackMonitorRequests(page) {
  const requests = []
  page.on('request', (request) => {
    if (request.url().includes('/v1/monitor/query/')) {
      requests.push(request.url())
    }
  })
  return requests
}

export function trackTrendRequests(page) {
  const requests = []
  page.on('request', (request) => {
    const parsed = new URL(request.url())
    if (parsed.pathname.endsWith('/api/v1/telemetry/trends')) {
      requests.push({
        scope: parsed.searchParams.get('scope'),
        range: { start: parsed.searchParams.get('start'), end: parsed.searchParams.get('end') },
        url: request.url(),
      })
    } else if (parsed.pathname.endsWith('/v1/monitor/query/range-vector')) {
      requests.push(request.postDataJSON())
    }
  })
  return requests
}

export function trendRangeButton(page, value) {
  const index = ['1h', '3h', '6h', '24h', '168h', '720h', 'custom'].indexOf(value)
  assert.ok(index >= 0, `Unknown trend preset: ${value}`)
  return page.locator('.trend-time-filter-presets .segmented-control__option').nth(index)
}

export async function selectTrendRange(page, value) {
  const filter = page.locator('.trend-time-filter')
  const button = trendRangeButton(page, value)
  if (await button.isVisible()) return button.click()
  const label = (await button.textContent()).trim()
  await filter.locator('.trend-time-filter-select').click()
  await page.locator('.t-select-option:visible').getByText(label, { exact: true }).click()
}

export function createGate() {
  const { promise, resolve } = Promise.withResolvers()
  return { promise, release: resolve }
}

export const waitForSidebar = (page) => page.locator('.page-aside').evaluate(async(element) => {
  await Promise.all(element.getAnimations().map((animation) => animation.finished))
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
})

export async function settleTimerWindow(page, ms = 600) {
  await page.clock.runFor(ms)
  await page.clock.resume()
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
}

export async function assertNoHorizontalOverflow(page, message = 'Page overflows horizontally') {
  const dimensions = await page.evaluate(() => ({
    document: document.documentElement.scrollWidth,
    viewport: window.innerWidth,
  }))
  assert.ok(dimensions.document <= dimensions.viewport, `${message}: ${JSON.stringify(dimensions)}`)
}

export async function waitForChartGeometry(scope) {
  await waitUntil(async() => scope.locator('canvas').evaluateAll((canvases) =>
    canvases
      .filter((canvas) => canvas.getClientRects().length)
      .every((canvas) => {
        const bounds = canvas.getBoundingClientRect()
        const body = canvas.closest('.metric-chart__body')?.getBoundingClientRect()
        return !body || (Math.abs(bounds.width - body.width) < 1 && Math.abs(bounds.height - body.height) < 1)
      }),
  ), 'Chart canvas did not fit its container size')
}

export async function waitForChartPaint(scope) {
  let previous
  await waitUntil(async() => {
    const frame = await scope.locator('canvas').evaluateAll((canvases) => canvases.filter((canvas) => canvas.getClientRects().length).map((canvas) => {
      const bounds = canvas.getBoundingClientRect()
      const body = canvas.closest('.metric-chart__body')?.getBoundingClientRect()
      return {
        fits: !body || (Math.abs(bounds.width - body.width) < 1 && Math.abs(bounds.height - body.height) < 1),
        image: canvas.toDataURL(),
      }
    }))
    const snapshot = JSON.stringify(frame)
    const settled = frame.every(({ fits }) => fits) && snapshot === previous
    previous = snapshot
    return settled
  }, 'Chart paint did not settle to the current container size')
}

export async function captureTrendScreenshot(page, name) {
  const directory = process.env.WEB_ENTRY_SCREENSHOT_DIR
  if (!directory) return
  await page.evaluate(async() => {
    await document.fonts.ready
    await Promise.all(document.getAnimations()
      .filter((animation) => animation.effect?.getTiming().iterations !== Infinity)
      .map((animation) => animation.finished.catch(() => {})))
  })
  await waitForChartPaint(page)
  await mkdir(directory, { recursive: true })
  await page.screenshot({ path: join(directory, `${name}.png`) })
}

export async function assertRefreshAnimation(page, button, originalIcon) {
  assert.ok(await originalIcon.evaluate((element) => element.isConnected), 'Refreshing must retain the same refresh SVG')
  assert.equal(
    await page.evaluate(() => window.matchMedia('(prefers-reduced-motion: reduce)').matches),
    false,
    'assertRefreshAnimation requires reducedMotion: no-preference'
  )
  const icon = button.locator('.refresh-button__icon')
  const animation = () => icon.evaluate((element) => {
    const style = getComputedStyle(element)
    return [style.animationName, style.animationDuration, style.animationTimingFunction, style.animationIterationCount]
  })
  const [name, ...timing] = await animation()
  assert.match(name, /^refresh-button-spin/, 'Normal motion must immediately play the refresh rotation once busy')
  assert.deepEqual(timing, ['0.9s', 'linear', 'infinite'])
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await waitUntil(async() => (await animation())[0] === 'none', 'Reduced motion must stop the refresh rotation')
  assert.equal(await button.getAttribute('aria-busy'), 'true', 'Reduced motion must retain the busy indication')
  await page.emulateMedia({ reducedMotion: 'no-preference' })
  await waitUntil(async() => (await animation())[0] === name, 'Normal motion must restore the shared rotation')
}

export async function waitForCanvasSettled(canvas, message = 'Canvas animation did not settle', timeout = 8_000) {
  let previous = ''
  const deadline = Date.now() + timeout
  while (Date.now() < deadline) {
    const frame = await canvas.evaluate((el) => (el.width && el.height ? el.toDataURL() : ''))
    if (frame && frame === previous) return
    previous = frame
    await delay(90)
  }
  throw new Error(message)
}

export const findDonutSlicePoint = (canvas, rgb) => canvas.evaluate((el, [tr, tg, tb]) => {
  const ctx = el.getContext('2d')
  const pixels = ctx.getImageData(0, 0, el.width, el.height).data
  const rect = el.getBoundingClientRect()
  const dpr = el.width / rect.width
  let best = null
  let bestLen = 0
  for (let y = 0; y < el.height; y += 1) {
    let start = -1
    for (let x = 0; x < el.width; x += 1) {
      const i = (y * el.width + x) * 4
      const hit = pixels[i + 3] === 255
        && Math.abs(pixels[i] - tr) <= 3
        && Math.abs(pixels[i + 1] - tg) <= 3
        && Math.abs(pixels[i + 2] - tb) <= 3
      if (hit && start < 0) start = x
      if ((!hit || x === el.width - 1) && start >= 0) {
        const end = hit ? x : x - 1
        if (end - start > bestLen) {
          bestLen = end - start
          best = { x: rect.left + ((start + end) / 2) / dpr, y: rect.top + y / dpr }
        }
        start = -1
      }
    }
  }
  return best
}, rgb)

export const measureDonutOuterRadii = (canvas, colorMap = {}) => canvas.evaluate((el, colors) => {
  const ctx = el.getContext('2d')
  const { width, height } = el
  const pixels = ctx.getImageData(0, 0, width, height).data
  const rect = el.getBoundingClientRect()
  const dpr = width / rect.width
  const cx = width / 2
  const cy = height / 2
  const entries = Object.entries(colors)
  let maxOverall = 0
  const maxByKey = Object.fromEntries(entries.map(([key]) => [key, 0]))
  for (let y = 0; y < height; y += 1) {
    for (let x = 0; x < width; x += 1) {
      const i = (y * width + x) * 4
      const a = pixels[i + 3]
      if (a < 40) continue
      const r = pixels[i]
      const g = pixels[i + 1]
      const b = pixels[i + 2]
      if (r >= 240 && g >= 240 && b >= 240) continue
      const dist = Math.hypot(x + 0.5 - cx, y + 0.5 - cy) / dpr
      if (dist > maxOverall) maxOverall = dist
      let bestKey = ''
      let bestDelta = 46
      for (const [key, [tr, tg, tb]] of entries) {
        const delta = Math.max(Math.abs(r - tr), Math.abs(g - tg), Math.abs(b - tb))
        if (delta < bestDelta) {
          bestDelta = delta
          bestKey = key
        }
      }
      if (bestKey && dist > maxByKey[bestKey]) maxByKey[bestKey] = dist
    }
  }
  return { maxOverall, maxByKey }
}, colorMap)
