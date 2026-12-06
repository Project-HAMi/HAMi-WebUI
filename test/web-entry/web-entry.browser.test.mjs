import assert from 'node:assert/strict'
import { mkdir } from 'node:fs/promises'
import http from 'node:http'
import { join } from 'node:path'
import { after, before, test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { chromium } from 'playwright'

import { expectedIconIds } from '../../packages/web/test/expected-icon-catalog.mjs'
import { donutSliceColors } from '../../packages/web/src/metrics/vendor-colors.mjs'
import { launchWebEntry } from './launch-web-entry.mjs'

const host = '127.0.0.1'
const basePath = '/gpu-ui/'
const deepRoute = `${basePath}overview`
const longImageReference =
  'docker.io/pytorch/pytorch:2.5.1-cuda11.8-cudnn9-runtime@sha256:7aac344854fbc920da85f9abccb8e397a5bf99445553df9f4dfbde18009f4cd3'
const detailPodName = 'test-sh-65874fcfc4-ppdcc'
const servers = []
const processes = []
const backendRequestCounts = new Map()
const responseGates = new Map()

let backend
let backendURL
let browser

function countBackendRequest(key) {
  const count = (backendRequestCounts.get(key) ?? 0) + 1
  backendRequestCounts.set(key, count)
  return count
}

function createResponseGate(key) {
  let release
  const promise = new Promise((resolve) => {
    release = resolve
  })
  const gate = { promise, release }
  responseGates.set(key, gate)
  return gate
}

async function waitForResponseGate(key) {
  await responseGates.get(key)?.promise
}

const coverageFixture = (entity, total) => ({ entity, observed: total, total, complete: true })
const listFixture = (endpoint, list) => endpoint === 'nodes'
  ? { list, inventoryCoverage: coverageFixture('node', list.length) }
  : { list }

// Standalone accelerator management reads physical rows and enriches their columns from registrations.
const physicalFixture = rows => {
  const nodes = Array.from(new Map(rows.map(row => [row.nodeName, { name: row.nodeName, uid: row.nodeUid }])).values())
  const devices = rows.map(row => ({ node: row.nodeName, deviceId: row.uuid, model: row.type, provider: row.vendor, healthy: row.health, utilizationRatio: row.utilizationRatio, memoryUsageRatio: row.memoryUsageRatio }))
  return { nodes, devices, nodeCoverage: coverageFixture('node', nodes.length), deviceCoverage: coverageFixture('device', devices.length) }
}
const routePhysicalFixture = (page, rows) => page.route('**/api/v1/overview/inventory', route => route.fulfill({ json: physicalFixture(rows) }))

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

const workloadListPattern = /\/api\/v1\/containers(?:$|\?)/
const workloadGroupListPattern = /\/api\/v1\/workloads(?:$|\?)/
const isWorkloadSummaryQuery = (url) => Boolean(url.searchParams.get('sort'))
const workloadGroupFixture = ({ uid = 'dep-1', kind = 'Deployment', name = 'job-1', apiVersion = 'apps/v1', namespace = 'default', status = 'success', memoryMib = '16384', computeCores = 40, nodes = [{ uid: 'node-1', name: 'node-1' }] } = {}) => ({
  owner: { uid, kind, name, apiVersion },
  namespace,
  status,
  pods: 1,
  readyPods: status === 'success' ? 1 : 0,
  pendingPods: status === 'pending' ? 1 : 0,
  abnormalPods: ['error', 'failed', 'not_ready', 'unknown'].includes(status) ? 1 : 0,
  allocated: { hasAllocation: Number(memoryMib) > 0, cardCount: Number(memoryMib) > 0 ? 1 : 0, vgpuCount: Number(memoryMib) > 0 ? 1 : 0, computeCores, coresKnown: true, memoryMib },
  nodes,
  createTime: '2026-09-12T00:00:00Z',
})

function readWorkloadQuery(route) {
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

function fulfillWorkloadFixture(route, payload, status = 200) {
  const url = new URL(route.request().url())
  if (url.pathname.endsWith('/api/v1/containers') && Array.isArray(payload.items)) {
    const size = Math.max(1, Math.min(100, Number(url.searchParams.get('page_size') || 10)))
    const start = (Math.max(1, Number(url.searchParams.get('page') || 1)) - 1) * size
    payload = { ...payload, total: payload.items.length, items: payload.items.slice(start, start + size) }
  }
  return route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(payload) })
}

function pendingWorkloadFixture(pod) {
  const request = pod.requests[0]
  return {
    name: request.container, appName: pod.name, podUid: pod.uid, namespace: pod.namespace,
    nodeName: '', status: 'pending', pending: true, containerKind: request.containerKind,
    createTime: pod.createdAt, scheduling: pod, request,
  }
}

function escapeAttribute(value) {
  return value.replaceAll('&', '&amp;').replaceAll('"', '&quot;')
}

async function listen(server, port = 0) {
  await new Promise((resolve, reject) => {
    const onError = (error) => reject(error)
    const onListening = () => {
      server.off('error', onError)
      resolve()
    }
    server.once('error', onError)
    server.listen(port, host, onListening)
  })
  servers.push(server)
  const address = server.address()
  assert.equal(typeof address, 'object')
  return `http://${host}:${address.port}`
}

async function closeServer(server) {
  if (!server?.listening) return
  const closed = new Promise((resolve) => server.close(resolve))
  server.closeAllConnections?.()
  await closed
}

async function stopProcess(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  const exited = new Promise((resolve) => child.once('exit', resolve))
  child.kill('SIGTERM')
  await Promise.race([
    exited,
    delay(2_000).then(() => {
      child.kill('SIGKILL')
      return exited
    })
  ])
}

async function waitUntil(check, message, timeout = 8_000) {
  const deadline = Date.now() + timeout
  while (Date.now() < deadline) {
    const value = await check()
    if (value) return value
    await delay(50)
  }
  throw new Error(message)
}

async function startWebEntry({ frameAncestors }) {
  const probe = http.createServer()
  const origin = await listen(probe)
  const address = probe.address()
  await closeServer(probe)

  const logs = []
  const child = launchWebEntry({
    cwd: process.cwd(),
    listenAddress: `${host}:${address.port}`,
    backendURL,
    basePath,
    frameAncestors
  })
  processes.push(child)
  for (const stream of [child.stdout, child.stderr]) {
    stream.on('data', (chunk) => logs.push(String(chunk)))
  }

  await waitUntil(async() => {
    if (child.exitCode !== null || child.signalCode !== null) {
      throw new Error(`Web entry exited during startup:\n${logs.join('')}`)
    }
    try {
      const response = await fetch(`${origin}/health_check`, {
        signal: AbortSignal.timeout(300)
      })
      await response.arrayBuffer()
      return response.ok
    } catch {
      return false
    }
  }, `Timed out starting Web entry:\n${logs.join('')}`)

  return origin
}

function proxyRequest(req, res, targetOrigin) {
  const target = new URL(req.url, targetOrigin)
  const upstream = http.request(target, {
    method: req.method,
    headers: req.headers
  }, (upstreamResponse) => {
    res.writeHead(upstreamResponse.statusCode ?? 502, upstreamResponse.headers)
    upstreamResponse.pipe(res)
  })
  upstream.on('error', () => {
    res.writeHead(502)
    res.end('proxy failure')
  })
  req.pipe(upstream)
}

async function startParent({ iframeURL, proxyTarget, nestedParentURL }) {
  return listen(http.createServer((req, res) => {
    if (req.url === '/parent') {
      const source = nestedParentURL ?? iframeURL
      res.writeHead(200, {
        'content-type': 'text/html; charset=utf-8',
        'cache-control': 'no-store'
      })
      res.end(`<!doctype html><title>Embedding host</title><iframe id="embedded" src="${escapeAttribute(source)}"></iframe>`)
      return
    }
    if (proxyTarget) {
      proxyRequest(req, res, proxyTarget)
      return
    }
    res.writeHead(404)
    res.end('not found')
  }))
}

async function loadAllowedFrame(parentURL, expectedFrameURL, { checkAPI = false } = {}) {
  const page = await browser.newPage()
  const failedAssets = []
  const apiRequests = []
  page.on('request', (request) => {
    if (request.url().includes(`${basePath}api/v1/`) || request.url().includes(`${basePath}api/vgpu/`)) {
      apiRequests.push(request.url())
    }
  })
  page.on('requestfailed', (request) => {
    if (['script', 'stylesheet', 'image'].includes(request.resourceType())) {
      failedAssets.push(`${request.resourceType()}: ${request.url()}`)
    }
  })
  page.on('response', (response) => {
    if (
      ['script', 'stylesheet', 'image'].includes(response.request().resourceType()) &&
      response.status() >= 400
    ) {
      failedAssets.push(`${response.status()}: ${response.url()}`)
    }
  })

  await page.goto(`${parentURL}/parent`, { waitUntil: 'domcontentloaded' })
  const frame = await waitUntil(
    () => page.frames().find((candidate) => candidate.url() === expectedFrameURL),
    `Expected iframe navigation to ${expectedFrameURL}`
  )
  await frame.waitForSelector('#app')
  await frame.waitForFunction(() => document.querySelector('#app')?.childElementCount > 0)
  const svgSprite = await frame.evaluate(() => {
    const root = document.getElementById('__svg__icons__dom__')
    const symbolIDs = Array.from(
      root?.querySelectorAll('symbol') ?? [],
      (symbol) => symbol.id
    )
    const renderedUse = Array.from(document.querySelectorAll('use')).find(
      (use) =>
        (use.getAttribute('href') || use.getAttribute('xlink:href')) ===
        '#icon-dashboard'
    )
    const renderedBox = renderedUse?.getBBox()
    const referencedSymbol = document.getElementById('icon-dashboard')
    return {
      present: Boolean(root),
      referencedSymbolTag: referencedSymbol?.tagName.toLowerCase(),
      renderedHeight: renderedBox?.height ?? 0,
      renderedWidth: renderedBox?.width ?? 0,
      symbolIDs,
      symbolCount: symbolIDs.length,
      uniqueSymbolCount: new Set(symbolIDs).size
    }
  })
  assert.equal(svgSprite.present, true, 'SVG sprite root was not registered')
  assert.deepEqual(
    [...svgSprite.symbolIDs].sort(),
    [...expectedIconIds].sort(),
    'SVG sprite does not match the retained icon catalog'
  )
  assert.equal(
    svgSprite.uniqueSymbolCount,
    svgSprite.symbolCount,
    'SVG sprite contains duplicate symbol IDs'
  )
  assert.equal(svgSprite.referencedSymbolTag, 'symbol')
  assert.ok(svgSprite.renderedWidth > 0, 'Rendered SVG use has no width')
  assert.ok(svgSprite.renderedHeight > 0, 'Rendered SVG use has no height')
  assert.equal(await frame.evaluate(() => new URL(document.baseURI).pathname), basePath)
  if (checkAPI) {
    await waitUntil(() => apiRequests.length > 0, 'SPA did not issue a base-prefixed API request')
  }
  assert.deepEqual(failedAssets, [])
  await page.close()
}

async function assertFrameBlocked(parentURL, targetOrigin) {
  const page = await browser.newPage()
  const targetResponse = page.waitForResponse((response) =>
    response.request().resourceType() === 'document' &&
    response.url().startsWith(`${targetOrigin}${basePath}`)
  )
  await page.goto(`${parentURL}/parent`, { waitUntil: 'domcontentloaded' })
  const response = await targetResponse
  assert.equal(response.status(), 200)
  // Let Chromium apply the framing directive after receiving the document.
  await delay(100)
  assert.equal(
    page.frames().some((frame) => frame.url().startsWith(`${targetOrigin}${basePath}`)),
    false,
    `Browser committed a frame that CSP should block: ${targetOrigin}`
  )
  await page.close()
}

async function assertChartRuntime(target) {
  const page = await browser.newPage({
    viewport: { width: 1440, height: 1000 }
  })
  await page.clock.install()
  const runtimeErrors = []
  let rangeRequests = 0
  let rankingRequests = 0
  page.on('pageerror', (error) => runtimeErrors.push(error.message))
  page.on('request', (request) => {
    if (request.url().includes('/v1/monitor/query/range-vector') || request.url().includes('/api/v1/telemetry/trends')) {
      rangeRequests += 1
    } else if (request.url().includes('/api/v1/containers/rankings')) {
      rankingRequests += 1
    }
  })
  page.on('console', (message) => {
    if (
      ['warning', 'error'].includes(message.type()) &&
      message.text().includes('[ECharts]')
    ) {
      runtimeErrors.push(message.text())
    }
  })

  await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
  await page.waitForFunction(
    () => document.querySelectorAll('.home-bottom-trend-row .echarts canvas').length === 2
  )
  await page.locator('.gpu-distribution .distribution-group').first().waitFor()
  assert.equal(await page.locator('.tab-top-switch').count(), 0, 'The overview must not show the node resource rankings')
  assert.equal(rankingRequests, 0, 'The overview must not fetch workload rankings')

  const gaugeHelp = page.locator('.gauge-card__help').first()
  await gaugeHelp.hover()
  const gaugeTooltip = page.locator('.t-tooltip .t-popup__content').last()
  await gaugeTooltip.waitFor({ state: 'visible' })
  const gaugeTooltipBox = await gaugeTooltip.boundingBox()
  assert.ok(gaugeTooltipBox.width <= 320)
  assert.equal(
    await gaugeTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
    '320px'
  )
  await page.mouse.move(0, 0)

  const distributionHelp = page.locator('.usage-block .metric-help')
  await distributionHelp.scrollIntoViewIfNeeded()
  await distributionHelp.hover()
  const distributionTooltip = page.locator('.t-tooltip .t-popup__content').last()
  await distributionTooltip.waitFor({ state: 'visible' })
  const distributionTooltipBox = await distributionTooltip.boundingBox()
  assert.ok(distributionTooltipBox.width <= 320)
  assert.equal(
    await distributionTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
    '320px'
  )
  await page.mouse.move(0, 0)

  const initialRangeRequests = rangeRequests
  await selectTrendRange(page, '3h')
  await waitUntil(
    () => rangeRequests > initialRangeRequests,
    'Changing the time range did not update the chart data'
  )
  assert.ok(
    await page.locator('.home-bottom-row .echarts canvas').count() >= 2,
    'Trend charts disappeared after an option update'
  )

  await assertTrendRefreshState(page)

  await page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true }).click()
  await page.waitForURL((url) =>
    url.pathname.endsWith('/accelerators') &&
    url.searchParams.get('type') === 'NVIDIA'
  )

  assert.equal(new URL(page.url()).searchParams.has('scope'), false)
  await page.locator('.accelerator-table tbody').getByText('gpu-1').waitFor()

  const previewChart = page.locator('.pie .echarts canvas').first()
  await previewChart.waitFor()
  await page.setViewportSize({ width: 1024, height: 768 })
  await waitUntil(async() => {
    const box = await previewChart.boundingBox()
    return box && box.width > 0 && box.height > 0
  }, 'Preview chart did not survive a resize')
  await waitUntil(async() => previewChart.evaluate(async(canvas) => {
    const frame = canvas.toDataURL()
    await new Promise((resolve) => setTimeout(resolve, 100))
    return frame === canvas.toDataURL()
  }), 'Preview chart animation did not settle')
  const previewLegendItem = page.locator('.nodeCard-legend li').first()
  const legendWeight = () => previewLegendItem.evaluate(
    (element) => getComputedStyle(element).fontWeight
  )
  assert.equal(await legendWeight(), '700', 'The active card type is not bold')
  const previewBox = await previewChart.boundingBox()
  assert.ok(previewBox?.width > 0, 'Preview chart has no width after resize')
  assert.ok(previewBox?.height > 0, 'Preview chart has no height after resize')
  const legendColor = await previewLegendItem.locator('.color-box').evaluate(
    (item) => getComputedStyle(item).backgroundColor.match(/\d+/g).map(Number)
  )
  const paintedSlice = await previewChart.evaluate((canvas, [r, g, b]) => {
    const context = canvas.getContext('2d')
    const pixels = context.getImageData(0, 0, canvas.width, canvas.height).data
    let longestRun = 0
    let point = null

    for (let y = 0; y < canvas.height; y += 1) {
      let runStart = -1
      for (let x = 0; x < canvas.width; x += 1) {
        const index = (y * canvas.width + x) * 4
        const red = pixels[index]
        const green = pixels[index + 1]
        const blue = pixels[index + 2]
        const alpha = pixels[index + 3]
        const inSlice = alpha === 255 && red === r && green === g && blue === b

        if (inSlice && runStart === -1) runStart = x
        if ((!inSlice || x === canvas.width - 1) && runStart !== -1) {
          const runEnd = inSlice ? x : x - 1
          const runLength = runEnd - runStart + 1
          if (runLength > longestRun) {
            longestRun = runLength
            point = { x: (runStart + runEnd) / 2, y }
          }
          runStart = -1
        }
      }
    }

    return point
      ? { ...point, width: canvas.width, height: canvas.height }
      : null
  }, legendColor)
  assert.ok(paintedSlice, 'Preview chart did not paint the active slice')
  await previewChart.click({
    position: {
      x: paintedSlice.x / paintedSlice.width * previewBox.width,
      y: paintedSlice.y / paintedSlice.height * previewBox.height
    }
  })
  await waitUntil(
    async() => (await legendWeight()) === '400',
    'Preview chart click did not clear the active card-type filter'
  )

  // Whole-pixel scrollWidth and clientWidth cannot see a name cut by a fraction of a pixel.
  const legendName = page.locator('.nodeCard-legend .legend-name').first()
  const legendText = legendName.locator('.ellipsis-text')
  const fitLegendName = (cut) => legendName.evaluate((element, cut) => {
    const range = document.createRange()
    range.selectNodeContents(element)
    element.style.flex = 'none'
    element.style.width = `${range.getBoundingClientRect().width - cut}px`
  }, cut)
  await fitLegendName(0)
  await waitUntil(
    async() => (await legendText.getAttribute('tabindex')) === null,
    'A legend name that fits exactly still offers a tooltip'
  )
  await fitLegendName(1 / 64)
  await waitUntil(
    async() => (await legendText.getAttribute('tabindex')) === '0',
    'A legend name cut by a fraction of a pixel cannot be read in full'
  )
  const fullName = (await legendText.textContent()).trim()
  await legendText.focus()
  const legendTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip')
    .filter({ hasText: fullName })
    .last()
  await legendTooltip.waitFor({ state: 'visible' })
  await legendText.press('Escape')
  await legendTooltip.waitFor({ state: 'hidden' })
  await legendName.evaluate((element) => element.removeAttribute('style'))

  assert.deepEqual(runtimeErrors, [])
  await page.close()
}

// A refreshing trend keeps its chart, blocks hover and zoom at once, and shows its
// indicator only once the refresh has lasted past a short delay.
async function assertTrendRefreshState(page) {
  const trend = page.locator('.home-bottom-row .metric-chart').first()
  const canvas = trend.locator('canvas').first()
  const refreshState = () => trend.evaluate((element) => {
    const overlay = element.querySelector('.metric-chart__updating')
    const tooltip = [...element.querySelectorAll('div')]
      .find((node) => node.style.zIndex === '9999999')
    const tooltipStyle = tooltip && getComputedStyle(tooltip)
    return {
      blocking: Boolean(overlay),
      visible: Boolean(overlay?.classList.contains('is-visible')),
      busy: element.getAttribute('aria-busy') === 'true',
      canvas: Boolean(element.querySelector('canvas')),
      refreshError: Boolean(element.querySelector('.metric-chart__refresh--error')),
      bodyHeight: element.querySelector('.metric-chart__body').getBoundingClientRect().height,
      tooltip: Boolean(tooltipStyle && tooltipStyle.display !== 'none' &&
        tooltipStyle.visibility !== 'hidden' && Number(tooltipStyle.opacity) > 0.5)
    }
  })
  const waitForIdle = () => waitUntil(
    async() => !(await refreshState()).busy,
    'The trend chart did not finish refreshing'
  )
  const hoverPlot = async() => {
    const box = await canvas.boundingBox()
    await page.mouse.move(box.x + box.width * 0.5, box.y + box.height * 0.4, { steps: 3 })
  }
  // Clicking without moving the pointer keeps a tooltip up unless the chart hides it.
  const selectRange = (index) => page.evaluate((position) => {
    document.querySelectorAll('.home-bottom-trend-filter .segmented-control__option')[position].click()
  }, index)
  const pauseClock = async() => page.clock.pauseAt(await page.evaluate(() => Date.now() + 1000))

  let mode = 'pass'
  const held = []
  await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, async(route) => {
    if (mode === 'pass') return route.continue()
    await new Promise((release) => held.push(release))
    if (mode === 'fail') return route.fulfill({ status: 500, body: 'injected failure' })
    return route.continue()
  })
  const releaseHeld = () => held.splice(0).forEach((release) => release())

  try {
    await trend.scrollIntoViewIfNeeded()
    await waitForIdle()
    const idleHeight = (await refreshState()).bodyHeight

    // A refresh that finishes inside the delay never shows the indicator.
    await pauseClock()
    await selectRange(2)
    await waitForIdle()
    await page.clock.runFor(400)
    assert.equal((await refreshState()).visible, false, 'A quick refresh flashed the indicator')
    await page.clock.resume()

    // The next refresh starts its own delay, and an open tooltip closes at once.
    await hoverPlot()
    await waitUntil(async() => (await refreshState()).tooltip, 'The trend tooltip did not open')
    await pauseClock()
    mode = 'hold'
    await selectRange(3)
    await waitUntil(async() => (await refreshState()).blocking, 'A refresh did not block the chart')
    // Browser-command latency must not consume the interval we are asserting.
    await page.clock.runFor(249)
    await waitUntil(async() => !(await refreshState()).tooltip, 'An open tooltip stayed up during a refresh')
    assert.equal((await refreshState()).visible, false, 'The indicator showed before its delay')
    await hoverPlot()
    await page.clock.runFor(1)
    await waitUntil(async() => (await refreshState()).visible, 'A slow refresh never showed its indicator')
    const slow = await refreshState()
    assert.equal(slow.canvas, true, 'The previous chart disappeared during a refresh')
    assert.equal(slow.tooltip, false, 'The chart answered hover during a refresh')
    assert.equal(slow.bodyHeight, idleHeight, 'The refresh indicator changed the chart height')
    mode = 'pass'
    releaseHeld()
    await waitForIdle()
    assert.equal((await refreshState()).blocking, false)
    await page.clock.resume()
    await hoverPlot()
    await waitUntil(async() => (await refreshState()).tooltip, 'Hover did not return after a refresh')

    // A failed refresh keeps the previous chart and says so.
    await page.mouse.move(0, 0)
    mode = 'fail'
    await selectRange(1)
    await waitUntil(async() => (await refreshState()).visible, 'A failing refresh never showed its indicator')
    releaseHeld()
    await waitUntil(async() => (await refreshState()).refreshError, 'A failed refresh was not reported')
    const failed = await refreshState()
    assert.equal(failed.blocking, false)
    assert.equal(failed.canvas, true, 'A failed refresh removed the previous chart')
    assert.equal(failed.bodyHeight, idleHeight)
  } finally {
    // A failed assertion must not leave requests held for the rest of the journey.
    mode = 'pass'
    releaseHeld()
    await page.unrouteAll({ behavior: 'wait' })
    await page.clock.resume()
  }
}

function trackMonitorRequests(page) {
  const requests = []
  page.on('request', (request) => {
    if (request.url().includes('/v1/monitor/query/')) {
      requests.push(request.url())
    }
  })
  return requests
}

function trackTrendRequests(page) {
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

// Read local picker values in the browser's zone, independently of the query formatter.
async function localRangeAsUTC(page, values) {
  return page.evaluate((timestamps) => timestamps.map((value) => {
    const [year, month, day, hour, minute, second] = value.split(/[- :]/).map(Number)
    return new Date(year, month - 1, day, hour, minute, second).toISOString().replace('.000Z', 'Z')
  }), values)
}

const overviewTrendCount = 1
const trendPages = [
  ['overview', overviewTrendCount],
  ['nodes/node-1?nodeName=node-1', 1],
  ['accelerators/gpu-1', 1],
  ['workloads/pod-1/containers/worker', 1]
]

function trendRangeButton(page, value) {
  const index = ['1h', '3h', '6h', '24h', '168h', '720h', 'custom'].indexOf(value)
  assert.ok(index >= 0, `Unknown trend preset: ${value}`)
  return page.locator('.trend-time-filter-presets .segmented-control__option').nth(index)
}

async function selectTrendRange(page, value) {
  const filter = page.locator('.trend-time-filter')
  const button = trendRangeButton(page, value)
  if (await button.isVisible()) return button.click()
  const label = (await button.textContent()).trim()
  await filter.locator('.trend-time-filter-select').click()
  await page.locator('.t-select-option:visible').getByText(label, { exact: true }).click()
}

async function waitForChartPaint(scope) {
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

async function captureTrendScreenshot(page, name) {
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

async function stablePopupBounds(popup) {
  let previous
  return waitUntil(async() => {
    const bounds = await popup.boundingBox()
    const snapshot = JSON.stringify(bounds)
    const animating = await popup.evaluate((element) => element.getAnimations({ subtree: true }).some((animation) => animation.playState === 'running'))
    const settled = bounds && !animating && snapshot === previous
    previous = snapshot
    return settled ? bounds : false
  }, 'Popup placement did not settle')
}

async function customTimestampFieldsFit(filter) {
  return filter.locator('.trend-time-filter-custom input').evaluateAll((elements) => elements.length === 2 && elements.every((element) => {
    const width = element.getBoundingClientRect().width
    const context = document.createElement('canvas').getContext('2d')
    const style = getComputedStyle(element)
    context.font = style.font
    return context.measureText(element.value).width <= width - parseFloat(style.paddingLeft) - parseFloat(style.paddingRight)
  }))
}

async function assertRefreshAnimation(page, button, originalIcon) {
  assert.ok(await originalIcon.evaluate((element) => element.isConnected), 'Refreshing must retain the same refresh SVG')
  const icon = button.locator('.refresh-button__icon')
  const animation = () => icon.evaluate((element) => {
    const style = getComputedStyle(element)
    return [style.animationName, style.animationDuration, style.animationTimingFunction, style.animationIterationCount]
  })
  const [name, ...timing] = await animation()
  assert.match(name, /^refresh-button-spin/)
  assert.deepEqual(timing, ['0.9s', 'linear', 'infinite'])
  await page.emulateMedia({ reducedMotion: 'reduce' })
  await waitUntil(async() => (await animation())[0] === 'none', 'Reduced motion must stop the refresh rotation')
  assert.equal(await button.getAttribute('aria-busy'), 'true', 'Reduced motion must retain the busy indication')
  await page.emulateMedia({ reducedMotion: 'no-preference' })
  await waitUntil(async() => (await animation())[0] === name, 'Normal motion must restore the shared rotation')
}

async function assertMissingDetail(target, route) {
  const page = await browser.newPage()
  const monitorRequests = trackMonitorRequests(page)
  const trendRequests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${route}`, { waitUntil: 'domcontentloaded' })
    await page.locator('[data-testid="detail-page-missing"]').waitFor()
    assert.equal(
      await page.locator('[data-testid="detail-page-error"]').count(),
      0
    )
    await delay(100)
    assert.equal(
      monitorRequests.length + trendRequests.length,
      0,
      `Missing detail issued monitor requests: ${route}`
    )
  } finally {
    await page.close()
  }
}

before(async() => {
  backend = http.createServer(async(req, res) => {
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

    if (pathname === '/v1/gpu' || pathname === '/api/v1/device') {
      const uid = (pathname === '/api/v1/device' ? requestURL.searchParams.get('id') : requestURL.searchParams.get('uid')) ?? ''
      const requestKey = `gpu:${uid}`
      countBackendRequest(requestKey)
      await waitForResponseGate(requestKey)
      if (uid === 'gpu-missing') {
        res.writeHead(404, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 404,
          reason: 'RESOURCE_GPU_NOT_FOUND',
          message: 'Accelerator device was not found'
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
      const attempt = countBackendRequest(requestKey)
      if (uid === 'node-retry' && attempt === 1) {
        res.writeHead(503, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 503,
          reason: 'TEMPORARILY_UNAVAILABLE',
          message: 'temporary node lookup failure'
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
        cardCnt: 1
      }
    } else if (/^\/api\/v1\/containers\/[^/]+\/[^/]+$/.test(pathname)) {
      const [, rawPodUid = '', rawName = ''] = pathname.match(/^\/api\/v1\/containers\/([^/]+)\/([^/]+)$/) || []
      const podUid = decodeURIComponent(rawPodUid)
      const name = decodeURIComponent(rawName)
      countBackendRequest(`container:${podUid}:${name}`)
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
              'example.invalid/sidecar:latest'
            ]
          : [name === 'long-image-worker'
              ? longImageReference
              : 'example.invalid/worker:latest']
      }
    } else if (pathname === '/v1/container') {
      const name = requestURL.searchParams.get('name') ?? ''
      const podUid = requestURL.searchParams.get('podUid') ?? ''
      countBackendRequest(`container:${podUid}:${name}`)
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
            images: []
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
                  'example.invalid/sidecar:latest'
                ]
              : [name === 'long-image-worker'
                  ? longImageReference
                  : 'example.invalid/worker:latest']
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
            isSchedulable: true
          },
          {
            name: 'node-readability',
            uid: 'node-readability',
            ip: '192.0.2.11',
            isExternal: false,
            isReady: false,
            isSchedulable: true
          },
          {
            name: 'node-cordoned',
            uid: 'node-cordoned',
            ip: '192.0.2.12',
            isExternal: false,
            isReady: true,
            isSchedulable: false
          }
        ],
        total: 3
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
      const attempt = countBackendRequest(requestKey)
      if (uid === 'node-retry' && attempt === 1) {
        res.writeHead(503, { 'content-type': 'application/json' })
        res.end(JSON.stringify({
          code: 503,
          reason: 'TEMPORARILY_UNAVAILABLE',
          message: 'temporary node lookup failure'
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
        total: 1
      }
    } else if (pathname === '/v1/containers' || pathname === '/v1/workloads' || pathname === '/api/v1/containers') {
      payload = { code: 0, items: [{ name: 'worker', podName: 'job-1', appName: 'job-1', podUid: 'pod-1', namespace: 'default', nodeName: 'node-1', status: 'success' }], total: 1, statusCounts: { all: 1, success: 1 } }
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
        countBackendRequest(requestKey)
        await waitForResponseGate(requestKey)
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
  })
  backendURL = await listen(backend)
  browser = await chromium.launch({ headless: true })
}, { timeout: 30_000 })

after(async() => {
  await browser?.close()
  await Promise.all(processes.map(stopProcess))
  await Promise.all(servers.map(closeServer))
}, { timeout: 30_000 })

test('runtime base path and framing policy work in Chromium', async(t) => {
  await t.test('unset policy preserves cross-origin embedding', async() => {
    const target = await startWebEntry({ frameAncestors: undefined })
    const parent = await startParent({ iframeURL: `${target}${deepRoute}` })
    await loadAllowedFrame(parent, `${target}${deepRoute}`, { checkAPI: true })

    const page = await browser.newPage()
    await page.goto(`${target}${basePath.slice(0, -1)}`, { waitUntil: 'domcontentloaded' })
    await page.waitForSelector('#app')
    await page.waitForFunction(() => document.querySelector('#app')?.childElementCount > 0)
    assert.equal(await page.evaluate(() => new URL(document.baseURI).pathname), basePath)
    await page.close()
  })

  await t.test('empty policy blocks frames but not top-level navigation', async() => {
    const target = await startWebEntry({ frameAncestors: [] })
    const page = await browser.newPage()
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.waitForSelector('#app')
    assert.equal(new URL(page.url()).pathname, deepRoute)
    await page.close()

    const parent = await startParent({ iframeURL: `${target}${deepRoute}` })
    await assertFrameBlocked(parent, target)
  })

  await t.test("'self' allows same-origin and rejects cross-origin parents", async() => {
    const target = await startWebEntry({ frameAncestors: ["'self'"] })
    const sameOriginParent = await startParent({
      iframeURL: deepRoute,
      proxyTarget: target
    })
    await loadAllowedFrame(sameOriginParent, `${sameOriginParent}${deepRoute}`)

    const crossOriginParent = await startParent({ iframeURL: `${target}${deepRoute}` })
    await assertFrameBlocked(crossOriginParent, target)
  })

  await t.test('explicit origin allows only the complete ancestor chain', async() => {
    const parentPortProbe = http.createServer()
    const allowedParent = await listen(parentPortProbe)
    const parentPort = parentPortProbe.address().port
    await closeServer(parentPortProbe)

    const target = await startWebEntry({ frameAncestors: [allowedParent] })
    const allowedParentServer = http.createServer((req, res) => {
      if (req.url !== '/parent') {
        res.writeHead(404)
        res.end('not found')
        return
      }
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' })
      res.end(`<!doctype html><iframe id="embedded" src="${target}${deepRoute}"></iframe>`)
    })
    await listen(allowedParentServer, parentPort)
    await loadAllowedFrame(allowedParent, `${target}${deepRoute}`)

    const unlistedParent = await startParent({ iframeURL: `${target}${deepRoute}` })
    await assertFrameBlocked(unlistedParent, target)

    const topParent = await startParent({
      nestedParentURL: `${allowedParent}/parent`
    })
    await assertFrameBlocked(topParent, target)
  })
}, { timeout: 120_000 })

test('unknown routes render a local, responsive HAMi page', async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const unknownRoute = `${basePath}missing/reports/does-not-exist?source=browser#summary`

  await t.test('the top-level page retains its URL and language controls', async() => {
    const requestedURLs = []
    const page = await browser.newPage({
      locale: 'en-US',
      viewport: { width: 375, height: 667 }
    })
    page.on('request', (request) => requestedURLs.push(request.url()))

    try {
      await page.goto(`${target}${unknownRoute}`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="not-found-page"]').waitFor()
      await page.getByRole('heading', { name: 'Page not found' }).waitFor()

      const currentURL = new URL(page.url())
      assert.equal(
        `${currentURL.pathname}${currentURL.search}${currentURL.hash}`,
        unknownRoute
      )

      const overviewLink = page.locator('[data-testid="not-found-overview-link"]')
      const overviewURL = new URL(await overviewLink.getAttribute('href'), target)
      assert.equal(overviewURL.origin, new URL(target).origin)
      assert.equal(overviewURL.pathname, deepRoute)

      const dimensions = await page.evaluate(() => ({
        body: document.body.scrollWidth,
        document: document.documentElement.scrollWidth,
        viewport: window.innerWidth
      }))
      assert.ok(
        dimensions.body <= dimensions.viewport,
        `404 body overflows horizontally: ${JSON.stringify(dimensions)}`
      )
      assert.ok(
        dimensions.document <= dimensions.viewport,
        `404 document overflows horizontally: ${JSON.stringify(dimensions)}`
      )

      const targetOrigin = new URL(target).origin
      const externalRequests = requestedURLs.filter((requestURL) => {
        const parsed = new URL(requestURL)
        return ['http:', 'https:'].includes(parsed.protocol) && parsed.origin !== targetOrigin
      })
      assert.deepEqual(externalRequests, [])
      assert.equal(requestedURLs.some((url) => url.includes('wallstcn')), false)

      await page.locator('.lang-select-container').click()
      await page.locator('.lang-dropdown-popper [role="menuitemradio"]')
        .filter({ hasText: '中文' })
        .click()
      await page.locator('html[lang="zh-CN"]').waitFor()
      await page.getByRole('heading', { name: '页面未找到' }).waitFor()
      assert.equal(page.url(), `${target}${unknownRoute}`)

      await page.locator('.lang-select-container').click()
      await page.locator('.lang-dropdown-popper [role="menuitemradio"]')
        .filter({ hasText: 'English' })
        .click()
      await page.locator('html[lang="en"]').waitFor()
      await page.getByRole('heading', { name: 'Page not found' }).waitFor()
    } finally {
      await page.close()
    }
  })

  await t.test('the base-prefixed overview link works inside an iframe', async() => {
    const parent = await startParent({ iframeURL: `${target}${unknownRoute}` })
    const page = await browser.newPage({ locale: 'en-US' })

    try {
      await page.goto(`${parent}/parent`, { waitUntil: 'domcontentloaded' })
      const frame = await waitUntil(
        () => page.frames().find((candidate) => candidate.url() === `${target}${unknownRoute}`),
        `Expected iframe navigation to ${target}${unknownRoute}`
      )
      const overviewLink = frame.locator('[data-testid="not-found-overview-link"]')
      await overviewLink.waitFor()
      assert.equal(
        new URL(await overviewLink.getAttribute('href'), target).pathname,
        deepRoute
      )

      await Promise.all([
        frame.waitForURL((url) => url.pathname === deepRoute),
        overviewLink.click()
      ])
      await frame.locator('.home-page-title').waitFor()
    } finally {
      await page.close()
    }
  })
}, { timeout: 60_000 })

test('Escape dismisses the full version before closing the About dialog', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage()
  const fullVersion = 'v2.11.0+test.123'
  try {
    await page.route('**/api/v1/about', route => route.fulfill({
      json: { checkedAt: '2026-11-17T12:00:00Z', kubernetesVersion: fullVersion },
    }))
    await page.goto(`${target}${deepRoute}`)
    await page.locator('.side-about').click()
    const version = page.getByRole('button', { name: fullVersion, exact: true })
    const hint = page.getByRole('tooltip').filter({ hasText: fullVersion })
    await version.focus()
    await hint.waitFor()
    await page.keyboard.press('Escape')
    await hint.waitFor({ state: 'hidden' })
    assert.equal(await version.evaluate(el => el === document.activeElement), true)
    await page.keyboard.press('Escape')
    await page.locator('.about-dialog').waitFor({ state: 'hidden' })
  } finally {
    await page.close()
  }
})

test('About panel vendor tabs show left and right scroll arrows when overflowing and scroll cleanly', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, locale: 'en-US' })
  try {
    await page.emulateMedia({ reducedMotion: 'reduce' })
    await page.route('**/api/v1/about', route => route.fulfill({
      json: { checkedAt: '2026-11-17T12:00:00Z', kubernetesVersion: 'v1.31.0' },
    }))
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await page.locator('.side-about').click()
    await page.locator('.environment-sources').waitFor()

    const prevBtn = page.getByRole('button', { name: 'Scroll vendor tabs left', exact: true })
    const nextBtn = page.getByRole('button', { name: 'Scroll vendor tabs right', exact: true })
    const tablist = page.locator('.environment-sources .source-tabs')
    await prevBtn.waitFor()
    await nextBtn.waitFor()

    assert.equal(await prevBtn.isDisabled(), true, 'Left scroll arrow starts disabled at scrollLeft=0')
    assert.equal(await nextBtn.isDisabled(), false, 'Right scroll arrow starts enabled when vendor tabs overflow')

    // Click next arrow until the far right edge is reached.
    for (let i = 0; i < 6 && !(await nextBtn.isDisabled()); i += 1) {
      await nextBtn.click()
      await waitUntil(async() => (await tablist.evaluate(el => el.scrollLeft)) > 0, 'Expected tablist to scroll right')
    }
    assert.equal(await nextBtn.isDisabled(), true, 'Right scroll arrow disables at the far right end')
    assert.equal(await prevBtn.isDisabled(), false, 'Left scroll arrow enables after scrolling right')

    // Last vendor tab is now visible and selectable inside the tablist bounds.
    const lastTab = tablist.locator('[role="tab"]').last()
    const visibility = await lastTab.evaluate((tab) => {
      const parentRect = tab.parentElement.getBoundingClientRect()
      const rect = tab.getBoundingClientRect()
      return { left: rect.left, right: rect.right, parentLeft: parentRect.left, parentRight: parentRect.right }
    })
    assert.ok(visibility.left >= visibility.parentLeft - 1 && visibility.right <= visibility.parentRight + 1,
      `Last vendor tab should sit cleanly inside tablist bounds: ${JSON.stringify(visibility)}`)
    await lastTab.click()
    assert.equal(await lastTab.getAttribute('aria-selected'), 'true')

    // Pressing Enter on the left scroll arrow until scrollLeft=0 keeps keyboard focus inside the dialog.
    await prevBtn.focus()
    for (let i = 0; i < 6 && !(await prevBtn.isDisabled()); i += 1) {
      await page.keyboard.press('Enter')
    }
    assert.equal(await prevBtn.isDisabled(), true, 'Left scroll arrow disables again at scrollLeft=0')
    assert.equal(await nextBtn.isDisabled(), false, 'Right scroll arrow re-enables at scrollLeft=0')
    assert.equal(
      await page.evaluate(() => Boolean(document.activeElement?.closest('.about-dialog'))),
      true,
      'Keyboard focus must remain inside the About dialog after a scroll arrow disables',
    )

    // Keyboard End/Home from the first tab scrolls to both ends and keeps arrow state in sync.
    const firstTab = tablist.locator('[role="tab"]').first()
    await firstTab.click()
    await firstTab.focus()
    await page.keyboard.press('End')
    await waitUntil(async() => await nextBtn.isDisabled(), 'End key should scroll to the last tab and disable right arrow')
    assert.equal(await lastTab.getAttribute('aria-selected'), 'true')
    await page.keyboard.press('Home')
    await waitUntil(async() => await prevBtn.isDisabled(), 'Home key should scroll back to the first tab and disable left arrow')
    assert.equal(await firstTab.getAttribute('aria-selected'), 'true')

    // Chinese locale exposes localized scroll arrow aria-labels.
    await page.keyboard.press('Escape')
    await page.locator('.about-dialog').waitFor({ state: 'hidden' })
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await page.locator('.side-about').click()
    await page.getByRole('button', { name: '向左滚动厂商标签', exact: true }).waitFor()
    await page.getByRole('button', { name: '向右滚动厂商标签', exact: true }).waitFor()
  } finally {
    await page.close()
  }
})

test('browser language selects English without leaking active Chinese UI text', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })

  try {
    await page.goto(
      `${target}${basePath}workloads`,
      { waitUntil: 'domcontentloaded' }
    )
    const englishButton = page.getByRole('button', { name: 'English', exact: true })
    await englishButton.waitFor()
    assert.equal(await englishButton.getAttribute('aria-pressed'), 'true')
    await page.locator('.workload-table .vgpu-table-name-text-wrap .ellipsis-text')
      .filter({ hasText: 'job-1' })
      .waitFor()

    const requestsCard = page.locator('.workload-top .home-block')
      .filter({ has: page.locator('.title', { hasText: 'Top 5 Workloads by GPU Allocation' }) })
    await requestsCard.locator('.title')
      .filter({ hasText: 'Top 5 Workloads by GPU Allocation' })
      .waitFor()
    await requestsCard.getByRole('button', { name: 'Compute', exact: true }).click()
    const value = requestsCard.locator('.tab-top-value').first()
    await value.waitFor()
    assert.equal((await value.textContent()).trim(), '0.4 card eq.')

    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await page.getByRole('button', { name: 'Switch to 中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.equal(await page.locator('.sidebar.is-collapsed').count(), 1)
    assert.equal(await page.locator('.lang-dropdown-popper:visible').count(), 0)
    await page.getByRole('button', { name: '切换到 English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
    assert.equal(await englishButton.getAttribute('aria-pressed'), 'true')
    assert.equal(page.url(), `${target}${basePath}workloads`)

    await page.goto(`${target}${basePath}401`, { waitUntil: 'domcontentloaded' })
    await page.getByRole('heading', { name: 'Page not found' }).waitFor()
    assert.equal((await page.locator('body').textContent()).includes('页面未找到'), false)
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('workload and detail views keep dense identity content readable', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({
    locale: 'en-US',
    viewport: { width: 1280, height: 900 }
  })
  const podName =
    'distributed-training-pod-with-a-name-long-enough-to-require-ellipsis'
  const workloads = [
    {
      name: 'worker-left',
      appName: podName,
      podUid: 'pod-readable',
      namespace: 'research-space',
      nodeName: 'node-1',
      status: 'success',
      deviceIds: ['gpu-1'],
      allocatedCores: 30,
      allocatedMem: 2048,
      createTime: '2026-08-31T00:00:00Z'
    },
    {
      name: 'worker-right',
      appName: podName,
      podUid: 'pod-readable',
      namespace: 'research-space',
      nodeName: 'node-1',
      status: 'success',
      deviceIds: ['gpu-1'],
      allocatedCores: 30,
      allocatedMem: 2048,
      createTime: '2026-08-31T00:00:00Z'
    },
    {
      name: 'torch-two-gpu',
      appName: 'torch-two-gpu',
      podUid: 'pod-same-name',
      namespace: 'research-space',
      nodeName: 'node-1',
      status: 'success',
      deviceIds: ['gpu-1'],
      allocatedCores: 50,
      allocatedMem: 4096,
      createTime: '2026-08-31T00:00:00Z'
    }
  ]

  await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { code: 0, items: workloads, total: workloads.length }))

  const assertIconGeometry = async(selector, outerSize = [40, 40]) => {
    const boxes = await page.locator(selector).evaluateAll((elements) =>
      elements.map((element) => {
        const icon = element.querySelector('svg')
        const outer = element.getBoundingClientRect()
        const inner = icon?.getBoundingClientRect()
        return {
          outer: [outer.width, outer.height],
          inner: [inner?.width ?? 0, inner?.height ?? 0]
        }
      })
    )
    assert.ok(boxes.length > 0, `No icons matched ${selector}`)
    for (const box of boxes) {
      assert.deepEqual(box.outer, outerSize)
      assert.deepEqual(box.inner, [20, 20])
    }
  }

  const assertNoHorizontalOverflow = async() => {
    const dimensions = await page.evaluate(() => ({
      document: document.documentElement.scrollWidth,
      viewport: window.innerWidth
    }))
    assert.ok(
      dimensions.document <= dimensions.viewport,
      `Page overflows horizontally: ${JSON.stringify(dimensions)}`
    )
  }

  try {
    await page.goto(
      `${target}${basePath}workloads?view=containers`,
      { waitUntil: 'domcontentloaded' }
    )
    const identities = page.locator('.workload-table .workload-identity')
    await identities.first().waitFor()
    assert.equal(await identities.count(), 3)
    assert.equal(
      (await identities.first().locator('.workload-pod-name').textContent()).trim(),
      'distribu…lipsis'
    )
    assert.equal(
      (await identities.first().locator('.workload-container-name').textContent()).trim(),
      'worker-left'
    )
    assert.equal(
      (await identities.nth(1).locator('.workload-container-name').textContent()).trim(),
      'worker-right'
    )
    const sameNameLink = identities.getByRole('link', { name: 'torch-two-gpu', exact: true })
    assert.equal(await sameNameLink.count(), 1)
    assert.equal(await sameNameLink.locator('.workload-pod-name').count(), 0)
    assert.equal(
      (await sameNameLink.locator('.workload-container-name').textContent()).trim(),
      'torch-two-gpu'
    )
    assert.equal(
      (await identities.first().locator('.workload-namespace-label').textContent()).trim(),
      'Namespace:'
    )
    assert.equal(
      (await identities.first().locator('.task-namespace-text').textContent()).trim(),
      'research-space'
    )
    const workloadLink = identities.first().getByRole('link')
    assert.equal(await workloadLink.count(), 1)
    assert.equal(await identities.first().locator('a').count(), 1)
    assert.equal(await workloadLink.getAttribute('aria-label'), `${podName} / worker-left`)
    await identities.first().locator('.workload-container-name .ellipsis-text').hover()
    assert.equal(
      await page.locator('[role="tooltip"].vgpu-long-text-tooltip:visible').count(),
      0
    )
    await sameNameLink.locator('.workload-container-name .ellipsis-text').hover()
    assert.equal(
      await page.locator('[role="tooltip"].vgpu-long-text-tooltip:visible').count(),
      0
    )
    await workloadLink.hover()
    const workloadLinkDecoration = await workloadLink.evaluate((element) => {
      const textRect = (target) => {
        const range = document.createRange()
        range.selectNodeContents(target)
        return range.getBoundingClientRect()
      }
      const label = element.querySelector('.workload-identity-label').getBoundingClientRect()
      const pod = element.querySelector('.workload-pod-name').getBoundingClientRect()
      const podText = element.querySelector('.workload-pod-name .ellipsis-text')
      const separator = element.querySelector('.workload-identity-separator')
      const container = element.querySelector('.workload-container-name').getBoundingClientRect()
      const decoration = getComputedStyle(element.querySelector('.workload-identity-label'), '::after')
      const podTextRect = textRect(podText)
      const separatorTextRect = textRect(separator)
      const containerTextRect = textRect(element.querySelector('.workload-container-name .ellipsis-text'))
      return {
        decorationBottom: decoration.bottom,
        decorationHeight: decoration.height,
        decorationColor: decoration.backgroundColor,
        linkColor: getComputedStyle(element).color,
        labelLeft: label.left,
        labelRight: label.right,
        podLeft: pod.left,
        containerRight: container.right,
        podHasSecondaryOverflow: podText.scrollWidth > podText.clientWidth,
        podTextBottom: podTextRect.bottom,
        separatorTextBottom: separatorTextRect.bottom,
        containerTextBottom: containerTextRect.bottom,
      }
    })
    assert.equal(workloadLinkDecoration.decorationBottom, '0px')
    assert.equal(workloadLinkDecoration.decorationHeight, '1px')
    assert.equal(workloadLinkDecoration.decorationColor, workloadLinkDecoration.linkColor)
    assert.ok(Math.abs(workloadLinkDecoration.labelLeft - workloadLinkDecoration.podLeft) <= 0.5)
    assert.ok(Math.abs(workloadLinkDecoration.labelRight - workloadLinkDecoration.containerRight) <= 0.5)
    assert.equal(workloadLinkDecoration.podHasSecondaryOverflow, false)
    assert.ok(Math.abs(workloadLinkDecoration.podTextBottom - workloadLinkDecoration.separatorTextBottom) <= 0.5)
    assert.ok(Math.abs(workloadLinkDecoration.separatorTextBottom - workloadLinkDecoration.containerTextBottom) <= 0.5)
    const namespaceAlignment = await identities.first().locator('.workload-namespace-line')
      .evaluate((element) => {
        const textRect = (target) => {
          const range = document.createRange()
          range.selectNodeContents(target)
          return range.getBoundingClientRect()
        }
        const label = textRect(element.querySelector('.workload-namespace-label'))
        const value = textRect(element.querySelector('.task-namespace-text .ellipsis-text'))
        return {
          topDelta: Math.abs(label.top - value.top),
          bottomDelta: Math.abs(label.bottom - value.bottom),
        }
      })
    assert.ok(namespaceAlignment.topDelta <= 0.5)
    assert.ok(namespaceAlignment.bottomDelta <= 0.5)
    const sameNameLayout = await sameNameLink.evaluate((element) => {
      const label = element.querySelector('.workload-identity-label').getBoundingClientRect()
      const container = element.querySelector('.workload-container-name').getBoundingClientRect()
      return {
        leftDelta: Math.abs(label.left - container.left),
        rightDelta: Math.abs(label.right - container.right),
      }
    })
    assert.ok(sameNameLayout.leftDelta <= 0.5)
    assert.ok(sameNameLayout.rightDelta <= 0.5)
    const firstRowLayout = await identities.first().locator('xpath=ancestor::tr')
      .evaluate((element) => ({ rowHeight: element.getBoundingClientRect().height }))
    assert.ok(
      firstRowLayout.rowHeight <= 76,
      `Workload row is too tall: ${JSON.stringify(firstRowLayout)}`
    )
    const primaryLayout = await identities.first().locator('.workload-identity-primary')
      .evaluate((element) => {
        const pod = element.querySelector('.workload-pod-name').getBoundingClientRect()
        const separator = element.querySelector('.workload-identity-separator').getBoundingClientRect()
        const container = element.querySelector('.workload-container-name').getBoundingClientRect()
        return {
          podToSeparator: separator.x - (pod.x + pod.width),
          separatorToContainer: container.x - (separator.x + separator.width),
        }
      })
    assert.ok(primaryLayout.podToSeparator >= 0 && primaryLayout.podToSeparator <= 7)
    assert.ok(primaryLayout.separatorToContainer >= 0 && primaryLayout.separatorToContainer <= 7)
    const containerLayout = await identities.first().locator('.workload-container-name .ellipsis-text')
      .evaluate((element) => ({
        clientWidth: element.clientWidth,
        scrollWidth: element.scrollWidth,
        flexShrink: getComputedStyle(element.closest('.workload-container-name')).flexShrink,
      }))
    assert.equal(containerLayout.clientWidth, containerLayout.scrollWidth)
    assert.equal(containerLayout.flexShrink, '0')
    await page.getByRole('columnheader', { name: 'Accelerator Configuration' }).waitFor()
    await assertIconGeometry('.task-name-icon-card')

    const podText = identities.first().locator('.ellipsis-text').first()
    await podText.hover()
    const podTooltip = page.locator('[role="tooltip"]').filter({ hasText: podName }).last()
    await podTooltip.waitFor({ state: 'visible' })
    assert.equal((await podTooltip.textContent()).trim(), podName)

    await page.goto(
      `${target}${basePath}workloads/pod-long-image/containers/long-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const detailIdentityRows = page.locator('.basic-info-summary .summary-item').filter({
      has: page.locator('.summary-identity-value')
    })
    await detailIdentityRows.first().waitFor()
    assert.equal(await detailIdentityRows.count(), 2)
    assert.equal(
      (await detailIdentityRows.nth(0).locator('.summary-identity-value').textContent()).trim(),
      detailPodName
    )
    assert.equal(
      (await detailIdentityRows.nth(1).locator('.summary-identity-value').textContent()).trim(),
      'long-image-worker'
    )
    assert.equal(await detailIdentityRows.locator('.ellipsis-text').count(), 0)
    const detailIdentityAlignment = await detailIdentityRows.evaluateAll((rows) =>
      rows.map((row) => {
        const label = row.querySelector('.summary-item-label').getBoundingClientRect()
        const value = row.querySelector('.summary-identity-value').getBoundingClientRect()
        return {
          centerDelta: Math.abs((label.top + label.bottom) / 2 - (value.top + value.bottom) / 2),
          overflowWrap: getComputedStyle(row.querySelector('.summary-identity-value')).overflowWrap,
        }
      })
    )
    for (const layout of detailIdentityAlignment) {
      assert.ok(layout.centerDelta <= 0.5, JSON.stringify(layout))
      assert.equal(layout.overflowWrap, 'anywhere')
    }
    const imageReference = page.locator('.summary-item-image .ellipsis-text')
    await imageReference.waitFor()
    assert.equal((await imageReference.textContent()).trim(), longImageReference)
    const imageLayout = await imageReference.evaluate((element) => {
      const style = getComputedStyle(element)
      return {
        clientWidth: element.clientWidth,
        overflow: style.overflow,
        scrollWidth: element.scrollWidth,
        textOverflow: style.textOverflow,
        whiteSpace: style.whiteSpace
      }
    })
    assert.equal(imageLayout.overflow, 'hidden')
    assert.equal(imageLayout.textOverflow, 'ellipsis')
    assert.equal(imageLayout.whiteSpace, 'nowrap')
    assert.ok(imageLayout.scrollWidth > imageLayout.clientWidth)
    await imageReference.hover()
    const imageTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip')
      .filter({ hasText: longImageReference })
      .last()
    await imageTooltip.waitFor({ state: 'visible' })
    assert.equal((await imageTooltip.textContent()).trim(), longImageReference)
    const imageTooltipBox = await imageTooltip.boundingBox()
    assert.ok(imageTooltipBox.width <= 320)
    assert.equal(
      await imageTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
      '320px'
    )
    await assertNoHorizontalOverflow()

    await page.goto(
      `${target}${basePath}workloads/pod-short-image/containers/short-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const shortImageReference = page.locator('.summary-item-image .ellipsis-text')
    await shortImageReference.waitFor()
    assert.equal(
      (await shortImageReference.textContent()).trim(),
      'example.invalid/worker:latest'
    )
    const shortImageLayout = await shortImageReference.evaluate((element) => ({
      clientWidth: element.clientWidth,
      cursor: getComputedStyle(element).cursor,
      scrollWidth: element.scrollWidth,
    }))
    assert.equal(shortImageLayout.clientWidth, shortImageLayout.scrollWidth)
    assert.notEqual(shortImageLayout.cursor, 'help')
    await shortImageReference.hover()
    await page.waitForTimeout(400)
    assert.equal(
      await page.locator('[role="tooltip"]:visible')
        .filter({ hasText: 'example.invalid/worker:latest' })
        .count(),
      0
    )

    await page.goto(
      `${target}${basePath}workloads/pod-multi-image/containers/multi-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const multiImageReference = page.locator('.summary-item-image .image-reference')
    await multiImageReference.waitFor()
    assert.equal(
      (await multiImageReference.textContent()).trim(),
      'example.invalid/worker:latest +1'
    )
    await page.mouse.move(0, 0)
    await multiImageReference.focus()
    const multiImageTooltip = page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'example.invalid/sidecar:latest' })
      .last()
    await multiImageTooltip.waitFor({ state: 'visible' })
    assert.equal(
      (await multiImageTooltip.textContent()).trim(),
      'example.invalid/worker:latest\nexample.invalid/sidecar:latest'
    )

    await multiImageReference.hover()
    await page.mouse.move(0, 0)
    assert.equal(await multiImageTooltip.isVisible(), true)
    await multiImageReference.press('Tab')
    await multiImageTooltip.waitFor({ state: 'hidden' })

    await multiImageReference.hover()
    await multiImageTooltip.waitFor({ state: 'visible' })
    await multiImageReference.focus()
    await multiImageReference.press('Tab')
    assert.equal(await multiImageTooltip.isVisible(), true)
    await page.mouse.move(0, 0)
    await multiImageTooltip.waitFor({ state: 'hidden' })

    await page.setViewportSize({ width: 300, height: 900 })
    await multiImageReference.focus()
    await multiImageTooltip.waitFor({ state: 'visible' })
    const narrowImageTooltipBox = await multiImageTooltip.boundingBox()
    assert.ok(narrowImageTooltipBox.width <= 268, JSON.stringify(narrowImageTooltipBox))
    await multiImageReference.press('Escape')
    await multiImageTooltip.waitFor({ state: 'hidden' })
    await page.setViewportSize({ width: 1280, height: 900 })

    await page.goto(
      `${target}${basePath}nodes`,
      { waitUntil: 'domcontentloaded' }
    )
    const nodeTable = page.locator('.node-table')
    await nodeTable.getByRole('columnheader', { name: 'Status' }).waitFor()
    assert.equal(await nodeTable.getByRole('columnheader', { name: 'Readiness' }).count(), 0)
    assert.equal(await nodeTable.getByRole('columnheader', { name: 'Scheduling' }).count(), 0)
    const readyRow = nodeTable.getByRole('row').filter({ hasText: 'node-1' })
    const notReadyRow = nodeTable.getByRole('row').filter({ hasText: '192.0.2.11' })
    assert.equal((await readyRow.textContent()).includes('Schedulable'), true)
    assert.equal(
      await readyRow.getByRole('button', { name: 'View node scheduling status details' }).count(),
      0
    )
    const listStatusHelp = notReadyRow.getByRole('button', {
      name: 'View node scheduling status details',
    })
    assert.equal(
      await listStatusHelp.count(),
      1,
      `Expected help only for the abnormal row: ${(await notReadyRow.textContent()).trim()}`
    )
    await listStatusHelp.hover()
    const listStatusTooltip = page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is not in the Ready state' })
      .last()
    await listStatusTooltip.waitFor({ state: 'visible' })
    const listStatusTooltipBox = await listStatusTooltip.boundingBox()
    assert.ok(listStatusTooltipBox.width <= 320)
    assert.equal(
      await listStatusTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
      '320px'
    )

    await page.goto(
      `${target}${basePath}nodes/node-1?nodeName=node-1`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Schedulable'
    )
    const schedulableHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    assert.equal(await schedulableHelp.count(), 0)

    await page.goto(
      `${target}${basePath}nodes/node-readability?nodeName=node-readability`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Temporarily Unschedulable'
    )
    const notReadyHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    await notReadyHelp.hover()
    await page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is not in the Ready state' })
      .last()
      .waitFor({ state: 'visible' })
    const nodeSummaryLabels = (await page.locator('.summary-item-label').allTextContents())
      .map((value) => value.trim())
    assert.equal(nodeSummaryLabels.includes('Scheduling'), false)
    assert.equal(nodeSummaryLabels.includes('Readiness'), false)
    assert.deepEqual(
      (await page.locator('.resource-card-footer-label').allTextContents())
        .map((value) => value.trim()),
      ['Alloc Rate', 'Utilization', 'Alloc Rate', 'Usage Rate']
    )
    // The resource cards follow their panel's width: compact beside the sidebar at 1280 px, full size with more room.
    const resourcePanelWidth = () => page.locator('.node-workload-panel').evaluate((element) => element.clientWidth)
    const compactPanelWidth = await resourcePanelWidth()
    await assertIconGeometry('.resource-card-icon', [32, 32])
    await page.setViewportSize({ width: 1600, height: 900 })
    await waitUntil(
      async() => (await resourcePanelWidth()) > compactPanelWidth + 100,
      'The node resource panel did not widen with the viewport'
    )
    await assertIconGeometry('.resource-card-icon', [40, 40])
    await page.setViewportSize({ width: 1280, height: 900 })
    await waitUntil(
      async() => (await resourcePanelWidth()) === compactPanelWidth,
      'The node resource panel did not return to its 1280 px width'
    )
    const rateTiles = page.locator('.resource-overview-card').first()
      .locator('.resource-card-rate-wrap')
    const rateTileBoxes = await rateTiles.evaluateAll((elements) =>
      elements.map((element) => {
        const box = element.getBoundingClientRect()
        const title = element.querySelector('.resource-card-footer-title')
          .getBoundingClientRect()
        const value = element.querySelector('.resource-card-footer-value')
          .getBoundingClientRect()
        return {
          x: box.x,
          y: box.y,
          width: box.width,
          height: box.height,
          titleCenterY: title.y + title.height / 2,
          valueCenterY: value.y + value.height / 2,
        }
      })
    )
    assert.equal(rateTileBoxes.length, 2)
    assert.ok(Math.abs(rateTileBoxes[0].x - rateTileBoxes[1].x) < 1)
    assert.ok(rateTileBoxes[0].y + rateTileBoxes[0].height <= rateTileBoxes[1].y)
    for (const tile of rateTileBoxes) {
      assert.ok(Math.abs(tile.titleCenterY - tile.valueCenterY) < 2)
    }
    await assertNoHorizontalOverflow()

    await page.goto(
      `${target}${basePath}nodes/node-cordoned?nodeName=node-cordoned`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Temporarily Unschedulable'
    )
    const cordonedHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    await cordonedHelp.hover()
    await page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is cordoned' })
      .last()
      .waitFor({ state: 'visible' })

    await page.goto(
      `${target}${basePath}accelerators/gpu-1`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.deepEqual(
      (await page.locator('.resource-card-footer-label').allTextContents())
        .map((value) => value.trim()),
      [
        'Allocated',
        'Used',
        'Allocated',
        'Used'
      ]
    )
    await assertIconGeometry('.resource-card-icon')
    await assertNoHorizontalOverflow()
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('GPU resource cards stay compact across panel widths and languages', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  let deviceMode = 'hami-core'
  let longValues = false
  await page.route('**/api/v1/device?**', async(route) => {
    const response = await route.fetch()
    const device = await response.json()
    return route.fulfill({
      json: {
        ...device,
        vendor: 'NVIDIA',
        mode: deviceMode,
        coreUsed: 85,
        coreTotal: 100,
        coreUnknownCount: 0,
        coreUsedKnown: true,
        memoryUsed: (longValues ? 2048.75 : 512.25) * 1024,
        memoryTotal: 1024.5 * 1024,
        utilizationRatio: 0.6425,
        memoryUsedBytes: String(Math.round(128.25 * 1024 * 1024)),
        memoryPhysicalBytes: String(Math.round(2048.5 * 1024 * 1024)),
      },
    })
  })
  const inspectLayout = () => page.locator('.resource-overview-cards').evaluate((element) => {
    const rect = (node) => {
      const { x, y, width, height, right, bottom } = node.getBoundingClientRect()
      return { x, y, width, height, right, bottom }
    }
    const overview = element.closest('.resource-overview-layout')
    const gauge = overview.querySelector('.resource-slot-card')
    return {
      ...rect(element),
      width: element.clientWidth,
      scrollWidth: element.scrollWidth,
      overview: { ...rect(overview), scrollWidth: overview.scrollWidth },
      gauge: gauge ? rect(gauge) : null,
      gaugeContent: gauge ? rect(gauge.querySelector('.resource-slot-gauge')) : null,
      itemCount: element.children.length,
      cards: [...element.querySelectorAll('.resource-card')].map((card) => ({
        ...rect(card),
        rows: [...card.querySelectorAll('.resource-card-footer-item')].map((row) => {
          const title = row.querySelector('.resource-card-footer-title')
          const value = row.querySelector('.resource-card-footer-value')
          return {
            ...rect(row),
            title: rect(title),
            value: rect(value),
            titleFits: title.scrollWidth <= title.clientWidth + 1,
            valueFits: value.scrollWidth <= value.clientWidth + 1,
          }
        }),
      })),
    }
  })
  const toggleSidebar = async(name) => {
    await page.getByRole('button', { name, exact: true }).click()
    await page.locator('.page-aside').evaluate(async(element) => {
      await Promise.all(element.getAnimations().map((animation) => animation.finished))
    })
  }
  const assertLayout = async(context) => {
    const layout = await inspectLayout()
    assert.equal(layout.itemCount, 2, `${context}: gauge must not replace either resource card`)
    assert.equal(layout.cards.length, 2)
    assert.ok(layout.scrollWidth <= layout.width + 1, `${context}: resource cards overflow`)
    assert.ok(layout.overview.scrollWidth <= layout.overview.width + 1, `${context}: resource overview overflows`)
    assert.equal(Boolean(layout.gauge), deviceMode === 'hami-core', `${context}: slot gauge does not follow the sharing mode`)
    if (!layout.gauge) {
      assert.ok(Math.abs(layout.x - layout.overview.x) < 1 && Math.abs(layout.width - layout.overview.width) < 1,
        `${context}: hidden slot gauge leaves an empty column`)
    } else if (layout.overview.width >= 900) {
      assert.ok(layout.gauge.right <= layout.x, `${context}: gauge overlaps resource cards`)
      assert.ok(Math.abs(layout.gauge.y - layout.y) < 1 && Math.abs(layout.gauge.height - layout.height) < 1,
        `${context}: gauge and resource cards do not align in the wide layout`)
    } else {
      assert.ok(layout.gauge.bottom <= layout.y, `${context}: narrow layout does not place the gauge above both cards`)
      assert.ok(layout.gauge.height <= 150, `${context}: narrow gauge leaves excessive vertical space`)
      assert.ok(Math.abs(layout.gaugeContent.x + layout.gaugeContent.width / 2 -
        (layout.overview.x + layout.overview.width / 2)) < 1, `${context}: narrow gauge is not centered`)
    }
    const rows = layout.cards.flatMap((card) => card.rows)
    assert.equal(rows.length, 4)
    const narrow = layout.overview.width < 320
    if (!narrow) {
      assert.ok(Math.max(...rows.map((row) => row.height)) - Math.min(...rows.map((row) => row.height)) < 1,
        `${context}: metric rows have different heights`)
    }
    for (const row of rows) {
      if (narrow) {
        assert.ok(row.value.y >= row.title.bottom, `${context}: narrow metric row does not separate its label and reading`)
      } else {
        assert.ok(row.height <= 25 && row.value.y < row.title.bottom - 1,
          `${context}: metric row expands into separate label and value lines`)
        assert.ok(row.title.right <= row.value.x + 1, `${context}: label overlaps values`)
      }
      assert.ok(row.titleFits && row.valueFits, `${context}: metric text is clipped`)
      assert.ok(row.title.x >= row.x - 1 && row.title.right <= row.right + 1 &&
        row.value.x >= row.x - 1 && row.value.right <= row.right + 1,
      `${context}: metric content escapes its row`)
      assert.ok(row.value.bottom <= row.bottom + 1, `${context}: metric reading escapes its row vertically`)
    }
    const [compute, memory] = layout.cards
    if (page.viewportSize().width >= 1024) {
      assert.ok(Math.abs(compute.y - memory.y) < 1, `${context}: notebook viewport should keep both cards side by side`)
    } else {
      assert.ok(memory.y >= compute.bottom, `${context}: narrow viewport should stack complete cards`)
    }
    if (Math.abs(compute.y - memory.y) < 1) {
      assert.ok(Math.abs(compute.width - memory.width) < 1, `${context}: resource card widths differ`)
      assert.ok(Math.abs(compute.rows[0].y - memory.rows[0].y) < 1,
        `${context}: resource card rows are vertically misaligned`)
    }
  }
  try {
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    assert.equal(
      (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
      '512.3 GiB (50%)'
    )
    await page.locator('.resource-overview-layout .workload-progress-ring').waitFor()
    for (const language of ['en', 'zh-CN']) {
      if (language === 'zh-CN') await page.getByRole('button', { name: '中文', exact: true }).click()
      await page.locator(`html[lang="${language}"]`).waitFor()
      for (const [width, height] of [[1024, 768], [1280, 800], [1366, 768], [1440, 900], [1920, 1080], [768, 900]]) {
        await page.setViewportSize({ width, height })
        await assertLayout(`${language}, ${width}px, expanded`)
        await toggleSidebar(language === 'en' ? 'Collapse sidebar' : '收起侧栏')
        await assertLayout(`${language}, ${width}px, collapsed`)
        await toggleSidebar(language === 'en' ? 'Expand sidebar' : '展开侧栏')
      }
      for (const mode of ['hami-core', 'mig']) {
        deviceMode = mode
        longValues = true
        await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
        await page.locator('.resource-card-footer-metric').filter({ hasText: '2048.8 GiB' }).waitFor()
        assert.equal(
          (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
          '2048.8 GiB (199.98%)',
          `${language}, ${mode}: overallocated memory must keep its full value and percentage`
        )
        for (const width of [1024, 600]) {
          await page.setViewportSize({ width, height: 900 })
          await assertLayout(`${language}, ${mode}, ${width}px, expanded, long values`)
        }
        await toggleSidebar(language === 'en' ? 'Collapse sidebar' : '收起侧栏')
        for (const width of [375, 390]) {
          await page.setViewportSize({ width, height: 900 })
          await assertLayout(`${language}, ${mode}, ${width}px, collapsed, long values`)
        }
        await toggleSidebar(language === 'en' ? 'Expand sidebar' : '展开侧栏')
      }
      deviceMode = 'hami-core'
      longValues = false
      await page.setViewportSize({ width: 1366, height: 900 })
      await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
      await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    }
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('device holders omit duplicate shared counts while keeping allocation distribution and workload context', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const shared = { mode: 'hami-core', shape: 'soft', allocatedMem: 4096 }
  const cases = [
    { name: 'occupied shared device', ...shared },
    { name: 'idle shared device', ...shared, empty: true },
    { name: 'overallocated shared memory', ...shared, allocatedMem: 20_480, warning: '4 GiB over the device memory' },
    { name: 'MIG device', mode: 'mig', shape: 'mig', allocatedMem: 5120, template: '1g.5gb', migStart: 0, migSize: 1 },
    { name: 'template device', mode: 'template', shape: 'template', allocatedMem: 4096, template: 'vir01' },
  ]
  let current = cases[0]
  const workload = () => ({
    name: 'worker', appName: 'example-job', podUid: 'pod-split', namespace: 'research',
    nodeName: 'node-1', nodeUid: 'node-1', status: 'success', type: 'NVIDIA',
    deviceIds: ['gpu-1'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: current.allocatedMem,
    devices: [{
      id: 'gpu-1', allocationShape: current.shape, allocatedCores: 25, allocatedCoresKnown: true,
      allocatedMem: current.allocatedMem, template: current.template,
      migStart: current.migStart, migSize: current.migSize,
    }],
  })
  await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpu|device)\?/, (route) => route.fulfill({ json: {
    uuid: 'gpu-1', type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true,
    mode: current.mode, vgpuUsed: current.empty ? 0 : 1, vgpuTotal: 10, coreTotal: 100, memoryTotal: 16_384,
    migProfiles: [{ name: '1g.5gb', placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
  } }))
  await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, {
    items: current.empty ? [] : [workload()],
  }))
  await page.route('**/api/v1/containers/*/*', (route) => route.fulfill({ json: workload() }))
  try {
    for (const scenario of cases) {
      current = scenario
      await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
      const split = page.locator('.device-split-block .device-split[aria-busy="false"]')
      await split.waitFor()
      assert.equal(await split.locator('.split-meter').count(), scenario.mode === 'hami-core' && !scenario.empty ? 2 : 0, `${scenario.name}: shared allocation distribution is missing or idle bars remain`)
      assert.doesNotMatch(await split.textContent(), /Shared by/, `${scenario.name}: duplicate shared count remains`)
      assert.equal(await split.locator('.split-row').count(), scenario.empty ? 0 : 1, scenario.name)
      if (scenario.empty) {
        assert.equal((await split.locator('.device-split__empty').textContent()).trim(), 'No workload holds this device.')
        assert.equal(await split.locator('.device-split__head').count(), 0, 'Idle shared device leaves an empty summary header')
        assert.ok((await split.boundingBox()).height <= 80, 'Idle shared device leaves an oversized empty panel')
      } else {
        const holder = split.locator('.split-row')
        assert.match(await holder.textContent(), /Compute 25%/)
        assert.match(await holder.locator('.split-row__memory').textContent(), /GiB/)
        assert.match(await holder.locator('.split-row__link').getAttribute('href'), /workloads\/pod-split\/containers\/worker$/)
        if (scenario.mode === 'hami-core') {
          await holder.hover()
          assert.equal(await split.locator('.split-meter__part.is-active').count(), 2, 'Holder hover no longer identifies its memory and compute shares')
        }
      }
      if (scenario.warning) {
        assert.equal((await split.locator('.device-split__item.is-warning').textContent()).trim(), scenario.warning)
      } else if (scenario.mode === 'hami-core') {
        assert.equal(await split.locator('.device-split__head').count(), 0, `${scenario.name}: empty summary header remains`)
      }
      if (scenario.mode === 'mig') {
        assert.equal(await split.locator('.split-mig').count(), 1, 'MIG placement diagram was removed')
        assert.match(await split.locator('.device-split__summary').textContent(), /1 instance allocated/)
        assert.match(await split.locator('.device-split__summary').textContent(), /Room for 1g\.5gb ×1/)
        assert.equal((await split.locator('.split-row__slot').textContent()).trim(), 'Slice 0')
      } else if (scenario.mode === 'template') {
        assert.equal(await split.locator('.split-strip').count(), 1, 'Template partition diagram was removed')
        assert.match(await split.locator('.device-split__summary').textContent(), /4 GiB of 16 GiB allocated/)
        assert.match(await split.locator('.split-row__part').textContent(), /vir01/)
      }
    }
    current = cases[0]
    await page.goto(`${target}${basePath}workloads/pod-split/containers/worker`, { waitUntil: 'networkidle' })
    const workloadSplit = page.locator('.workload-split .device-split[aria-busy="false"]')
    await workloadSplit.waitFor()
    assert.match(await workloadSplit.locator('.device-split__summary').textContent(), /Shared by 1 of 10/)
    assert.equal(await workloadSplit.locator('.split-meter').count(), 2, 'Workload detail lost its device allocation context')
    assert.equal(await workloadSplit.locator('.split-row.is-current').count(), 1, 'Current workload is no longer highlighted')
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('runtime language updates the document and TDesign services', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })

  try {
    await page.goto(
      `${target}${basePath}overview`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('html[lang="en"]').waitFor()

    await selectTrendRange(page, 'custom')
    const customInput = page.locator('.trend-time-filter-custom .t-range-input')
    await customInput.click()
    const pickerPopup = page.locator('.trend-time-filter-popup')
    await pickerPopup.waitFor({ state: 'visible' })
    await pickerPopup.locator('.t-date-picker__footer button').filter({ hasText: 'Confirm' }).click()
    await pickerPopup.waitFor({ state: 'hidden' })

    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await customInput.click()
    await pickerPopup.waitFor({ state: 'visible' })
    await pickerPopup.locator('.t-date-picker__footer button').filter({ hasText: '确定' }).click()
    await pickerPopup.waitFor({ state: 'hidden' })

    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('compact Top5 switches retain sorted data, keyboard operation and readable bilingual headers', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } })
  const rowValues = [[7, 31, 18], [42, 9, 26], [14, 6, 21], [1, 33, 12]]
  const buildSeries = (prefix, values) => values.map((value, i) => ({ label: `${prefix}-${i}`, value }))
  const nodeTabs = rowValues.map((values) => buildSeries('node', values))
  const nodeRankingRows = [0, 1, 2].map((i) => ({
    uid: `node-${i}`,
    name: `node-${i}`,
    providers: ['NVIDIA'],
    isReady: true,
    isSchedulable: true,
    coreAllocationPercent: rowValues[0][i],
    computeUtilizationPercent: rowValues[1][i],
    memoryAllocationPercent: rowValues[2][i],
    memoryUsagePercent: rowValues[3][i],
  }))
  await page.route('**/api/v1/nodes', route => route.fulfill({ json: listFixture('nodes', nodeRankingRows) }))
  const deviceTabs = rowValues.map((values) => buildSeries('device_uuid', values))
  const physicalCards = [0, 1, 2].map(i => ({
    uuid: `device_uuid-${i}`,
    nodeName: 'worker',
    nodeUid: 'uid',
    vendor: 'NVIDIA',
    type: 'A100',
    health: i !== 1,
    coreUsed: rowValues[0][i],
    coreTotal: 100,
    utilizationRatio: rowValues[1][i] / 100,
    memoryUsed: rowValues[2][i],
    memoryTotal: 100,
    memoryUsageRatio: rowValues[3][i] / 100,
  }))
  await routePhysicalFixture(page, physicalCards)
  const module = { ...physicalCards[0], uuid: 'module-only', vendor: 'Ascend', type: 'Ascend910C', coreUsed: 100, memoryUsed: 100 }
  await page.route('**/api/v1/devices', route => route.fulfill({ json: { list: [...physicalCards, module] } }))
  const workloadRankRequests = []
  await page.route(workloadGroupListPattern, (route) => {
    const url = new URL(route.request().url())
    const sort = url.searchParams.get('sort')
    const pageSize = url.searchParams.get('page_size')
    if (sort) workloadRankRequests.push({ sort, pageSize })
    const list = sort === 'compute'
      ? rowValues[0].map((value, i) => workloadGroupFixture({ uid: `wl-${i}`, name: `workload-${i}`, computeCores: value * 100, memoryMib: '1024' }))
      : rowValues[1].map((value, i) => workloadGroupFixture({ uid: `wl-${i}`, name: `workload-${i}`, computeCores: 100, memoryMib: String(value * 1024) }))
    return route.fulfill({ json: { items: list, total: list.length, namespaceAllocations: [{ namespace: 'default', workloads: list.length, memoryMib: '81920', computeCores: 150, coresKnown: true }] } })
  })
  const workloadTabs = [
    [buildSeries('workload', rowValues[1]), buildSeries('workload', rowValues[0])],
  ]
  const requests = trackMonitorRequests(page)
  try {
    for (const [path, tabGroups] of [
      ['nodes', [nodeTabs.slice(0, 2), nodeTabs.slice(2)]],
      ['accelerators', [deviceTabs.slice(0, 2), deviceTabs.slice(2)]],
      ['workloads', workloadTabs]
    ]) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'networkidle' })
      const cards = page.locator('.home-block').filter({ has: page.locator('.tab-top-switch') })
      assert.equal(await cards.count(), tabGroups.length)
      if (path === 'accelerators') {
        // One abnormal card in the table, but all three physical cards still compete in each ranking.
        await page.getByRole('button', { name: /^(Abnormal|异常) 1$/ }).click()
        await waitUntil(async() => await page.locator('.accelerator-table tbody tr').count() === 1, 'health tab did not filter the table')
      }
      const beforeSwitch = requests.length
      for (const [cardIndex, options] of tabGroups.entries()) {
        const card = cards.nth(cardIndex)
        const buttons = card.locator('.tab-top-switch button')
        assert.equal(await buttons.count(), options.length)
        for (const [index, series] of options.entries()) {
          await buttons.nth(index).press(index % 2 ? 'Space' : 'Enter')
          assert.equal(await buttons.nth(index).getAttribute('aria-pressed'), 'true')
          const expected = series.slice().sort((left, right) => right.value - left.value)
          const rows = card.locator('.tab-top-item')
          await waitUntil(async() => await rows.count() === expected.length, 'Top5 switch did not show its data')
          assert.deepEqual(await rows.locator('.tab-top-value').evaluateAll((elements) => elements.map((element) => Number(element.textContent.match(/[\d.]+/)[0]))), expected.map((item) => item.value))
          for (const [position, item] of expected.entries()) {
            const name = await rows.nth(position).evaluate((element) => element.querySelector('.workload-top__name')?.getAttribute('title') || element.querySelector('.tab-top-name')?.getAttribute('title'))
            assert.ok(name.includes(item.label), `${path}: switching metrics changed value-to-name ordering: ${JSON.stringify({ cardIndex, index, position, name, expected: item.label })}`)
          }
        }
      }
      assert.equal(requests.length, beforeSwitch, 'Switching between loaded Top5 views must not issue monitoring requests')
      if (path === 'workloads') {
        assert.ok(workloadRankRequests.some((r) => r.sort === 'memory' && r.pageSize === '5'), `Expected memory Top5 request with page_size=5, got ${JSON.stringify(workloadRankRequests)}`)
        assert.ok(workloadRankRequests.some((r) => r.sort === 'compute' && r.pageSize === '5'), `Expected compute Top5 request with page_size=5, got ${JSON.stringify(workloadRankRequests)}`)
      }
      const originalLanguage = await page.locator('html').getAttribute('lang')
      for (const language of [originalLanguage, originalLanguage === 'en' ? 'zh-CN' : 'en']) {
        if (await page.locator('html').getAttribute('lang') !== language) {
          await page.getByRole('button', { name: language === 'en' ? 'English' : '中文', exact: true }).click()
          await page.waitForLoadState('networkidle')
        }
        for (const width of [1280, 1366]) {
          await page.setViewportSize({ width, height: 900 })
          const headers = await cards.locator('.home-block-header').evaluateAll((elements) => elements.map((header) => {
            const title = header.querySelector('.title')
            const group = header.querySelector('.tab-top-switch')
            const titleBox = title.getBoundingClientRect()
            const groupBox = group.getBoundingClientRect()
            const box = header.getBoundingClientRect()
            return {
              title: title.textContent.trim(), label: group.getAttribute('aria-label'), height: groupBox.height,
              titleFits: title.scrollWidth <= title.clientWidth + 1,
              groupFits: groupBox.left >= box.left && groupBox.right <= box.right + 1,
              separated: groupBox.top >= titleBox.bottom || titleBox.top >= groupBox.bottom || groupBox.left >= titleBox.right,
              fontSizes: [...group.querySelectorAll('button')].map((button) => getComputedStyle(button).fontSize)
            }
          }))
          for (const header of headers) {
            assert.ok(header.titleFits && header.groupFits && header.separated, `${path} ${language} ${width}: clipped Top5 header ${JSON.stringify(header)}`)
            assert.equal(header.label, header.title)
            assert.equal(header.height, 30)
            assert.ok(header.fontSizes.every((size) => size === '13px'))
          }
          if (path === 'nodes' || path === 'workloads') {
            await cards.first().scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `p7-${path}-${language}-${width}-compact-top5`)
          }
        }
      }
    }
  } finally {
    await page.close()
  }
})

test('workload rankings stay anchored independently of list filters and container expansion', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  const groups = [
    workloadGroupFixture({ uid: 'wl-research', name: 'llm-training-long-name', namespace: 'research', memoryMib: '65536', computeCores: 100 }),
    workloadGroupFixture({ uid: 'wl-production', name: 'vllm-gateway', namespace: 'production', memoryMib: '32768', computeCores: 60 }),
    workloadGroupFixture({ uid: 'wl-worker', name: 'embed-worker', namespace: 'default', memoryMib: '16384', computeCores: 40 }),
  ]
  const containers = [
    { name: 'main', appName: 'llm-training-0', podUid: 'pod-research', namespace: 'research' },
    { name: 'main', appName: 'vllm-gateway-0', podUid: 'pod-production', namespace: 'production' },
    { name: 'worker', appName: 'embed-worker-0', podUid: 'pod-worker', namespace: 'default' },
  ].map((item) => ({ ...item, nodeName: 'node-1', status: 'success', deviceIds: ['gpu-1'], createTime: '2026-09-12T00:00:00Z' }))
  let filteredRequests = 0
  let computeTopRequests = 0
  const sortedSummaryRequests = []
  await page.route(workloadGroupListPattern, (route) => {
    const url = new URL(route.request().url())
    const sort = url.searchParams.get('sort')
    if (sort) {
      sortedSummaryRequests.push({ sort, keyword: url.searchParams.get('keyword') || '' })
      if (sort === 'compute') computeTopRequests += 1
      return route.fulfill({
        json: {
          items: groups,
          total: groups.length,
          namespaceAllocations: [
            { namespace: 'research', workloads: 1, memoryMib: '65536', computeCores: 100, coresKnown: true },
            { namespace: 'production', workloads: 1, memoryMib: '32768', computeCores: 60, coresKnown: true },
            { namespace: 'default', workloads: 1, memoryMib: '16384', computeCores: 40, coresKnown: true },
          ],
          clusterCapacity: { memoryMib: '163840', computeCores: 200 },
        },
      })
    }
    const keyword = (url.searchParams.get('keyword') || '').toLowerCase()
    if (keyword) filteredRequests += 1
    const items = keyword ? groups.filter((item) => item.owner.name.toLowerCase().includes(keyword)) : groups
    return route.fulfill({ json: { items, total: items.length } })
  })
  await page.route(workloadListPattern, (route) => {
    const query = readWorkloadQuery(route)
    const keyword = (query.filters.keyword || '').toLowerCase()
    const items = keyword ? containers.filter((item) => item.name.toLowerCase().includes(keyword) || item.appName.toLowerCase().includes(keyword)) : containers
    return fulfillWorkloadFixture(route, { code: 0, items, total: items.length })
  })

  try {
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    assert.equal(computeTopRequests, 0, 'Compute Top5 must lazy-load only when switched')
    const topItems = page.locator('.workload-top .tab-top-item')
    await topItems.first().waitFor()
    assert.equal(await topItems.count(), 3)

    const search = page.getByRole('textbox', { name: 'Name or namespace', exact: true })
    await search.fill('embed')
    await search.press('Enter')
    await waitUntil(() => filteredRequests > 0, 'Workload name filter did not issue a request')
    await waitUntil(async() => await page.locator('.workload-table tbody tr').count() === 1, 'Filtered workload rows did not replace the previous list')
    assert.equal(await topItems.count(), 3, 'Top5 cards stay independent of table search')

    // Triggering lazy Compute Top5 while table search "embed" is active must still omit keyword.
    await page.locator('.workload-top__item .tab-top-switch').getByRole('button', { name: 'Compute', exact: true }).click()
    await waitUntil(() => computeTopRequests > 0, 'Compute Top5 did not lazy-load on switch')
    assert.ok(sortedSummaryRequests.every((req) => req.keyword === ''), `Sorted summary requests must omit table keyword: ${JSON.stringify(sortedSummaryRequests)}`)

    // Namespace buttons preserve native button role + aria-pressed inside listitem wrappers, and Top5 names are keyboard-reachable RouterLinks.
    const nsButtons = page.locator('.ns-dist__list [role="listitem"] > button.ns-dist__row')
    assert.equal(await nsButtons.count(), 3)
    assert.equal(await nsButtons.first().getAttribute('role'), null)
    assert.equal(await nsButtons.first().getAttribute('aria-pressed'), 'false')
    const secondRankLink = topItems.nth(1).locator('a.workload-top__link')
    await secondRankLink.waitFor()
    assert.match((await secondRankLink.getAttribute('href')) || '', /\/workloads\/wl-production$/)

    // Toggling Container view flattens only the table while keeping the AI Workloads top cards anchored.
    const toggle = page.getByRole('switch', { name: 'Container view', exact: true })
    await toggle.click()
    await waitUntil(() => new URL(page.url()).searchParams.get('view') === 'containers', 'Container view must switch URL to view=containers')
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
    assert.equal(await topItems.count(), 3, 'Top5 cards stay anchored in expanded container view')
    await page.locator('.workload-table').getByRole('link', { name: 'embed-worker-0 / worker', exact: true }).waitFor()
    assert.ok(sortedSummaryRequests.every((req) => req.keyword === ''), `Sorted summary requests after view switch must omit keyword: ${JSON.stringify(sortedSummaryRequests)}`)

    const dimensions = await page.evaluate(() => ({
      document: document.documentElement.scrollWidth, viewport: window.innerWidth
    }))
    assert.ok(dimensions.document <= dimensions.viewport, JSON.stringify(dimensions))
    await secondRankLink.focus()
    await page.keyboard.press('Enter')
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/wl-production'))
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('workload list exposes deterministic loading, empty, error and refresh states', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const responses = []
  let receivedRequests = 0
  let completedRequests = 0

  const enqueue = (handler) => responses.push(handler)
  const fulfill = (route, items, status = 200) => fulfillWorkloadFixture(route, status === 200
      ? { code: 0, items, total: Array.isArray(items) ? items.length : 0 }
      : { code: status, message: 'temporary list failure' }, status)
  const workload = (name) => ({
    name,
    appName: '',
    podUid: `pod-${name}`,
    nodeName: 'node-1',
    namespace: 'default',
    status: 'success',
    deviceIds: ['gpu-1'],
    allocatedCores: 100,
    allocatedMem: 1024,
    createTime: '2026-08-31T00:00:00Z'
  })
  const createGate = () => {
    let release
    const promise = new Promise((resolve) => {
      release = resolve
    })
    return { promise, release }
  }

  await page.route(workloadListPattern, async(route) => {
    const handler = responses.shift()
    assert.ok(handler, 'Workload list issued an unexpected request')
    receivedRequests += 1
    await handler(route)
    completedRequests += 1
  })

  const initialGate = createGate()
  // Only the workload table reads /api/v1/containers; rankings come from /api/v1/containers/rankings.
  const initialResponse = async(route) => {
    await initialGate.promise
    await fulfill(route, { invalid: true })
  }
  enqueue(initialResponse)

  try {
    await page.goto(
      `${target}${basePath}workloads?view=containers`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('[data-testid="stateful-table-skeleton"]').waitFor()
    assert.equal(
      await page.locator('.stateful-table').getAttribute('aria-busy'),
      'true'
    )

    await waitUntil(() => receivedRequests === 1, 'Initial table request did not start')
    initialGate.release()
    await page.locator('[data-testid="stateful-table-error"]').waitFor()
    await page.getByText('The server returned an invalid list response. Please try again.')
      .waitFor()

    enqueue((route) => fulfill(route, [], 503))
    await page.locator('[data-testid="stateful-table-retry"]').click()
    await page.getByText('Failed to load this resource. Please try again.').waitFor()

    enqueue((route) => fulfill(route, []))
    await page.locator('[data-testid="stateful-table-retry"]').click()
    await page.locator('[data-testid="stateful-table-empty"]').waitFor()
    assert.equal(
      await page.locator('[data-testid="stateful-table-error"]').count(),
      0
    )

    const refreshButton = page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true })
    const refreshIcon = await refreshButton.locator('.refresh-button__icon').elementHandle()
    enqueue((route) => fulfill(route, [workload('stable-worker')]))
    await refreshButton.click()
    await page.locator('.workload-table .ellipsis-text')
      .filter({ hasText: 'stable-worker' })
      .waitFor()

    const tableOffsetFromToolbar = () => page.locator('.workload-table').evaluate((table) => (
      table.getBoundingClientRect().top -
      document.querySelector('.table-toolbar').getBoundingClientRect().bottom
    ))
    const readyTableOffset = await tableOffsetFromToolbar()
    const assertTablePosition = async() => {
      const offset = await tableOffsetFromToolbar()
      assert.ok(
        Math.abs(offset - readyTableOffset) < 0.5,
        `Refreshing moved the table: ${readyTableOffset}px to ${offset}px below the toolbar`
      )
    }

    const failedRefreshGate = createGate()
    enqueue(async(route) => {
      await failedRefreshGate.promise
      await fulfill(route, [], 503)
    })
    await refreshButton.click()
    await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'attached' })
    assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'true')
    assert.equal(await refreshButton.isEnabled(), true)
    await assertRefreshAnimation(page, refreshButton, refreshIcon)
    await assertTablePosition()
    await page.locator('.workload-table .ellipsis-text')
      .filter({ hasText: 'stable-worker' })
      .waitFor()

    failedRefreshGate.release()
    await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
    await page.locator('.workload-table .ellipsis-text')
      .filter({ hasText: 'stable-worker' })
      .waitFor()

    enqueue((route) => fulfill(route, [workload('fixed-worker')]))
    await page.locator('[data-testid="stateful-table-refresh-error"] .t-button').click()
    await page.locator('.workload-table .ellipsis-text')
      .filter({ hasText: 'fixed-worker' })
      .waitFor()
    await assertTablePosition()

    const slowRefreshGate = createGate()
    enqueue(async(route) => {
      await slowRefreshGate.promise
      await fulfill(route, [workload('stale-worker')])
    })
    const requestsBeforeRace = receivedRequests
    await refreshButton.click()
    await waitUntil(
      () => receivedRequests === requestsBeforeRace + 1,
      'The slow list refresh did not start'
    )
    await assertTablePosition()

    enqueue((route) => fulfill(route, [workload('newest-worker')]))
    await refreshButton.click()
    await page.locator('.workload-table .ellipsis-text')
      .filter({ hasText: 'newest-worker' })
      .waitFor()
    await assertTablePosition()

    const completedBeforeSlowRelease = completedRequests
    slowRefreshGate.release()
    await waitUntil(
      () => completedRequests === completedBeforeSlowRelease + 1,
      'The slow list refresh did not settle'
    )
    assert.equal(
      await page.locator('.workload-table .ellipsis-text')
        .filter({ hasText: 'newest-worker' })
        .count(),
      1
    )
    assert.equal(
      await page.locator('.workload-table .ellipsis-text')
        .filter({ hasText: 'stale-worker' })
        .count(),
      0
    )
    assert.equal(responses.length, 0)
  } finally {
    initialGate.release()
    await page.close()
  }
}, { timeout: 60_000 })

test('detail loading shells follow each page layout and container breakpoints', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const fixtures = [
    { name: 'node', route: 'nodes/node-1?nodeName=node-1', api: /\/api\/v1\/nodes\/[^/?]+$/, charts: 2, legendCounts: [2, 2], shells: '.node-overview-panel',
      groups: { '.node-overview-panel': 2, '.node-system-resource-cards > li': 2 } },
    { name: 'card', route: 'accelerators/gpu-1', api: /\/api\/v1\/device\?/, charts: 4, legendCounts: [2, 2, 0, 0], shells: '.node-block, .resource-overview-block',
      groups: { '.fact-identities > .fact': 2, '.device-facts__grid > .fact': 2, '.fact--sensors > .fact__sensor': 2, '.resource-overview-cards > li': 2 } },
    { name: 'workload', route: 'workloads/pod-1/containers/worker', api: /\/api\/v1\/containers\/[^/]+\/[^/?]+$/,
      charts: 2, legendCounts: [0, 0], shells: '.basic-info-block, .workload-overview', groups: { '.basic-info-cards > .basic-info-card': 4, '.workload-overview .row-card': 5 } },
  ]
  const viewports = [
    { width: 1920 }, { width: 1440 }, { width: 1366 }, { width: 1280 },
    { width: 1024 }, { width: 600 }, { width: 1440, collapsed: true }, { width: 375, collapsed: true },
  ]
  for (const locale of ['en-US', 'zh-CN']) {
    for (const fixture of fixtures) {
      await t.test(`${fixture.name} ${locale}`, async() => {
        const page = await browser.newPage({ locale, viewport: { width: 1440, height: 1000 } })
        let release
        const gate = new Promise((resolve) => { release = resolve })
        const errors = []
        page.on('pageerror', (error) => errors.push(error.message))
        await page.route(fixture.api, async(route) => {
          const response = await route.fetch()
          await gate
          if (fixture.name === 'card') {
            await route.fulfill({ response, json: { ...await response.json(), mode: 'hami-core' } })
          } else {
            await route.fulfill({ response })
          }
        })
        const configure = async({ width, collapsed = false }) => {
          await page.setViewportSize({ width, height: 1000 })
          const buttonName = locale === 'zh-CN'
            ? (collapsed ? '收起侧栏' : '展开侧栏')
            : (collapsed ? 'Collapse sidebar' : 'Expand sidebar')
          const toggle = page.getByRole('button', { name: buttonName, exact: true })
          if (await toggle.count()) await toggle.click()
          await page.locator('.page-aside').evaluate(async(element) => {
            await Promise.all(element.getAnimations().map((animation) => animation.finished))
            await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
          })
          await waitForChartPaint(page)
        }
        const geometry = async() => {
          const groups = {}
          for (const [selector, count] of Object.entries(fixture.groups)) {
            const elements = page.locator(`.detail-page-state ${selector}`)
            assert.equal(await elements.count(), count, `${fixture.name}: ${selector} count`)
            groups[selector] = await elements.evaluateAll((items) => {
              const firstTop = items[0].getBoundingClientRect().top
              return items.map((item) => {
                const { x, top, width } = item.getBoundingClientRect()
                return { x, y: top - firstTop, width }
              })
            })
          }
          const charts = page.locator('.detail-page-state .metric-chart__body')
          assert.equal(await charts.count(), fixture.charts)
          if (await page.locator('[data-testid="detail-page-skeleton"]').count()) {
            const rows = await charts.evaluateAll((items) => items.map((item) => ({
              count: item.querySelectorAll('.t-skeleton__row').length,
              width: item.getBoundingClientRect().width,
            })))
            assert.deepEqual(rows.map(({ count }) => count), rows.map(({ width }, index) =>
              1 + (fixture.legendCounts[index] ? (width < 360 ? fixture.legendCounts[index] : 1) : 0)),
            'Loading charts must reserve the same horizontal or stacked legends as ready charts')
          }
          const chartSizes = await charts.evaluateAll((items) => items.map((item) => {
            const { x, width, height } = item.getBoundingClientRect()
            return { x, width, height }
          }))
          assert.ok(chartSizes.every(({ height }) => height === 250), 'Each loading and ready chart reserves 250px')
          const shells = await page.locator('.detail-page-state').locator(fixture.shells).evaluateAll((items) => items.map((item) => {
            const style = getComputedStyle(item)
            const title = item.querySelector(':scope > .home-block-header > .title')
            const content = item.querySelector(':scope > .home-block-content')
            const first = content?.firstElementChild
            return {
              title: title?.textContent.trim(),
              padding: [style.paddingTop, style.paddingRight, style.paddingBottom, style.paddingLeft],
              border: style.borderTopWidth,
              radius: style.borderTopLeftRadius,
              titleHeight: title?.getBoundingClientRect().height,
              titleGap: first && title ? first.getBoundingClientRect().top - title.getBoundingClientRect().bottom : null,
            }
          }))
          assert.equal(shells.length, 2, 'Basic information and resource overview must retain their own panels')
          for (const shell of shells) {
            assert.ok(shell.title, `${fixture.name}: a loading panel lost its known section title`)
            assert.deepEqual(shell.padding, ['12px', '16px', '16px', '16px'], `${fixture.name}: detail panel spacing drifted`)
            assert.equal(shell.border, '1px')
            assert.equal(shell.radius, '12px')
            assert.equal(shell.titleHeight, 28, `${fixture.name}: section title height differs from the detail convention`)
            assert.equal(shell.titleGap, 8, `${fixture.name}: section title and content must share the existing 8px gap`)
          }
          const filterSpacing = await page.locator('.detail-page-state .trend-time-filter').evaluate((element) => {
            const style = getComputedStyle(element)
            return [style.marginTop, style.marginBottom]
          })
          return { groups, chartSizes, shells, filterSpacing }
        }
        try {
          await page.goto(`${target}${basePath}${fixture.route}`, { waitUntil: 'domcontentloaded' })
          await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
          assert.equal(await page.locator('[data-testid="detail-page-skeleton"] [inert]').count(), 1)
          const pending = []
          for (const viewport of viewports) {
            await configure(viewport)
            pending.push(await geometry())
            if (viewport.width === 1280) await captureTrendScreenshot(page, `skeleton-${fixture.name}-${locale}-1280`)
          }
          release()
          await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
          for (const [index, viewport] of viewports.entries()) {
            await configure(viewport)
            if (fixture.name === 'card') {
              const mode = page.locator('.fact__mode > span').filter({ hasText: 'HAMi-core' })
              const lines = await mode.evaluate(el => el.getBoundingClientRect().height / parseFloat(getComputedStyle(el).lineHeight))
              assert.equal(lines, 1, `Split mode wraps at ${viewport.width}px in ${locale}`)
            }
            const resolved = await geometry()
            assert.deepEqual(resolved.shells, pending[index].shells, `${fixture.name} ${locale} ${viewport.width}: known panel geometry changes after loading`)
            assert.deepEqual(resolved.filterSpacing, pending[index].filterSpacing, `${fixture.name}: time controls change spacing after loading`)
            for (const [selector, boxes] of Object.entries(resolved.groups)) {
              for (const [card, box] of boxes.entries()) {
                // Content can wrap after it arrives; compare row membership rather than guessing its height.
                assert.equal(box.y === 0, pending[index].groups[selector][card].y === 0,
                  `${fixture.name} ${viewport.width}: ${selector} ${card} changes row after loading`)
                // The model and node share the available width according to their names.
                // Preserve the outside edges of that pair as the placeholders resolve.
                if (selector === '.fact-identities > .fact' && boxes[0].y === boxes[1].y) {
                  const was = pending[index].groups[selector][card]
                  const edge = (rect) => card === 0 ? rect.x : rect.x + rect.width
                  assert.ok(Math.abs(edge(box) - edge(was)) <= 1, 'Device identity group shifted after loading')
                  continue
                }
                for (const field of ['x', 'width']) {
                  assert.ok(Math.abs(box[field] - pending[index].groups[selector][card][field]) <= 1,
                    `${fixture.name} ${locale} ${viewport.width}: ${selector} ${card} ${field} differs between loading ${pending[index].groups[selector][card][field]} and ready ${box[field]}`)
                }
              }
            }
            for (const [chart, box] of resolved.chartSizes.entries()) {
              assert.ok(Math.abs(box.width - pending[index].chartSizes[chart].width) <= 1,
                `${fixture.name} ${viewport.width}: chart column width changes after loading`)
            }
            if (viewport.width === 1280) await captureTrendScreenshot(page, `ready-${fixture.name}-${locale}-1280`)
          }
          assert.deepEqual(errors, [])
        } finally {
          release()
          await page.close()
        }
      })
    }
  }
})

test('detail pages expose truthful asynchronous resource states', async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })

  await t.test('delayed card detail shows a busy skeleton before monitoring starts', async() => {
    const requestKey = 'gpu:gpu-delayed'
    const gate = createResponseGate(requestKey)
    const page = await browser.newPage()
    const monitorRequests = trackMonitorRequests(page)
    const trendRequests = trackTrendRequests(page)
    try {
      await page.goto(
        `${target}${basePath}accelerators/gpu-delayed`,
        { waitUntil: 'domcontentloaded' }
      )
      await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
      await waitUntil(
        () => (backendRequestCounts.get(requestKey) ?? 0) > 0,
        'Delayed card detail request did not reach the backend'
      )
      assert.equal(
        await page.locator('.detail-page-state').getAttribute('aria-busy'),
        'true'
      )
      assert.equal(
        monitorRequests.length + trendRequests.length,
        0,
        'Monitoring started before the card identity resolved'
      )

      gate.release()
      await page.locator('[data-testid="detail-page-skeleton"]').waitFor({
        state: 'detached'
      })
      assert.equal(
        await page.locator('.detail-page-state').getAttribute('aria-busy'),
        'false'
      )
      await page.locator('.layout-title').filter({ hasText: 'gpu-delayed' }).waitFor()
      await waitUntil(
        () => trendRequests.length > 0,
        'Trends did not start after the card detail resolved'
      )
      assert.equal(monitorRequests.length, 0, 'Card detail must not issue legacy monitor queries')
    } finally {
      gate.release()
      responseGates.delete(requestKey)
      await page.close()
    }
  })

  await t.test('zero-value card and task replies are missing, not malformed', async(t) => {
    await t.test('card', () => assertMissingDetail(
      target,
      `${basePath}accelerators/gpu-missing`
    ))
    await t.test('task', () => assertMissingDetail(
      target,
      `${basePath}workloads/pod-missing/containers/missing-worker`
    ))
  })

  await t.test('a failed node detail can be retried', async() => {
    const requestKey = 'node:node-retry'
    const initialAttempts = backendRequestCounts.get(requestKey) ?? 0
    const page = await browser.newPage()
    try {
      await page.goto(
        `${target}${basePath}nodes/node-retry?nodeName=node-retry`,
        { waitUntil: 'domcontentloaded' }
      )
      await page.locator('[data-testid="detail-page-error"]').waitFor()
      assert.equal(
        (backendRequestCounts.get(requestKey) ?? 0) - initialAttempts,
        1
      )

      await page.locator('[data-testid="detail-page-retry"]').click()
      await page.locator(
        '.detail-page-state[data-detail-state="ready"]'
      ).waitFor()
      await page.locator('.layout-title').filter({ hasText: 'node-retry' }).waitFor()
      assert.equal(
        (backendRequestCounts.get(requestKey) ?? 0) - initialAttempts,
        2
      )
    } finally {
      await page.close()
    }
  })

  await t.test('route changes never expose metrics from the previous card', async() => {
    const requestKey = 'gpu:gpu-metric-new'
    const gate = createResponseGate(requestKey)
    const page = await browser.newPage()
    try {
      await page.goto(
        `${target}${basePath}accelerators/gpu-metric-old`,
        { waitUntil: 'domcontentloaded' }
      )
      await page.locator(
        '.detail-page-state[data-detail-state="ready"]'
      ).waitFor()
      await page.waitForFunction(() =>
        [...document.querySelectorAll('.resource-card-footer-percent')]
          .some((element) => element.textContent?.trim() !== '--')
      )

      await page.evaluate(async() => {
        const app = document.querySelector('#app')?.__vue_app__
        await app?.config.globalProperties.$router.push(
          '/accelerators/gpu-metric-new'
        )
      })
      await page.locator('.layout-title').filter({ hasText: 'gpu-metric-new' }).waitFor()
      await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
      await waitUntil(
        () => (backendRequestCounts.get(requestKey) ?? 0) > 0,
        'New card detail request did not reach the backend'
      )

      assert.equal(await page.locator('.resource-card-footer-percent').count(), 0)

      gate.release()
      await page.locator(
        '.detail-page-state[data-detail-state="ready"]'
      ).waitFor()
      await page.waitForFunction(() =>
        [...document.querySelectorAll('.resource-card-footer-percent')]
          .some((element) => element.textContent?.trim() !== '--')
      )
    } finally {
      gate.release()
      responseGates.delete(requestKey)
      await page.close()
    }
  })

  await t.test('detail page header separator adapts to locale', async() => {
    const page = await browser.newPage({ locale: 'en-US' })
    try {
      await page.goto(
        `${target}${basePath}accelerators/gpu-metric-old`,
        { waitUntil: 'domcontentloaded' }
      )
      const title = page.locator('.layout-title')
      await title.filter({ hasText: ': gpu-metric-old' }).waitFor()
      assert.equal((await title.textContent())?.includes('\uff1a'), false)

      await page.getByRole('button', { name: '中文', exact: true }).click()
      await page.locator('html[lang="zh-CN"]').waitFor()
      await title.filter({ hasText: '\uff1agpu-metric-old' }).waitFor()
    } finally {
      await page.close()
    }
  })
}, { timeout: 90_000 })

test('ECharts runtime renders, updates and handles interaction in Chromium', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  await assertChartRuntime(target)
}, { timeout: 60_000 })

test('trend pages request each series once on mount and once when refreshing a preset', async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const [route, expectedCount] of trendPages) {
    await t.test(route, async() => {
      const page = await browser.newPage({ locale: 'en-US' })
      await page.clock.install({ time: Date.now() })
      const requests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
        assert.equal(requests.length, expectedCount, 'Mount must preserve the parent range')
        const initialEnd = requests[0].range.end
        await page.clock.setSystemTime(Date.now() + 61_000)
        await selectTrendRange(page, '1h')
        await page.waitForLoadState('networkidle')
        assert.equal(requests.length, expectedCount * 2, 'Reselecting a preset must publish once')
        assert.notEqual(requests.at(-1).range.end, initialEnd)

        await selectTrendRange(page, '3h')
        await page.waitForLoadState('networkidle')
        assert.equal(requests.length, expectedCount * 3, 'Changing presets must publish once')

        const selected = trendRangeButton(page, '3h')
        for (const [index, key] of ['Enter', 'Space'].entries()) {
          await page.clock.setSystemTime(Date.now() + 120_000 + index * 61_000)
          await selected.press(key)
          await page.waitForLoadState('networkidle')
          assert.equal(requests.length, expectedCount * (4 + index), `${key} must refresh once`)
        }
      } finally {
        await page.close()
      }
    })
  }
}, { timeout: 60_000 })

test('all trend pages send the same UTC seconds across browser time zones', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const timezoneId of ['UTC', 'Asia/Shanghai', 'America/New_York']) {
    for (const [route, seriesCount] of trendPages) {
      await t.test(`${timezoneId}: ${route}`, async() => {
        const page = await browser.newPage({ locale: 'en-US', timezoneId })
        await page.clock.setFixedTime(new Date('2026-10-07T12:00:00.987Z'))
        const requests = trackTrendRequests(page)
        try {
          await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
          assert.equal(requests.length, seriesCount)
          for (const request of requests) {
            const expected = request.scope
              ? { start: '2026-10-07T11:00:00Z', end: '2026-10-07T12:00:00Z' }
              : { start: '2026-10-07T11:00:00Z', end: '2026-10-07T12:00:00Z', step: '1m' }
            assert.deepEqual(request.range, expected)
          }
          await page.clock.setFixedTime(new Date('2026-10-07T12:01:01.999Z'))
          await page.getByRole('button', { name: 'Refresh trends', exact: true }).click()
          await page.waitForLoadState('networkidle')
          assert.equal(requests.length, seriesCount * 2)
          for (const request of requests.slice(seriesCount)) {
            const expected = request.scope
              ? { start: '2026-10-07T11:01:01Z', end: '2026-10-07T12:01:01Z' }
              : { start: '2026-10-07T11:01:01Z', end: '2026-10-07T12:01:01Z', step: '1m' }
            assert.deepEqual(request.range, expected)
          }
        } finally {
          await page.close()
        }
      })
    }
  }
})

test('local custom ranges preserve UTC instants through refresh and cancellation in standard and daylight time', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const cases = [
    { timezoneId: 'UTC', now: '2026-10-07T12:00:00Z', local: ['2026-10-06 10:12:34', '2026-10-06 11:23:45'], utc: ['2026-10-06T10:12:34Z', '2026-10-06T11:23:45Z'] },
    { timezoneId: 'Asia/Shanghai', now: '2026-10-07T12:00:00Z', local: ['2026-10-06 18:12:34', '2026-10-06 19:23:45'], utc: ['2026-10-06T10:12:34Z', '2026-10-06T11:23:45Z'] },
    { timezoneId: 'America/New_York', now: '2026-10-07T12:00:00Z', local: ['2026-10-06 06:12:34', '2026-10-06 07:23:45'], utc: ['2026-10-06T10:12:34Z', '2026-10-06T11:23:45Z'] },
    { timezoneId: 'America/New_York', now: '2026-01-07T12:00:00Z', local: ['2026-01-06 05:12:34', '2026-01-06 06:23:45'], utc: ['2026-01-06T10:12:34Z', '2026-01-06T11:23:45Z'] },
    { timezoneId: 'America/New_York', now: '2026-03-09T12:00:00Z', local: ['2026-03-08 01:30:00', '2026-03-08 03:30:00'], utc: ['2026-03-08T06:30:00Z', '2026-03-08T07:30:00Z'] }
  ]
  // Overview and workload exercise both active range builders. Other trend pages
  // share the overview hook and are covered by the time-zone matrix above.
  for (const fixture of cases) {
    for (const [route, seriesCount] of [trendPages[0], trendPages[3]]) {
      await t.test(`${fixture.timezoneId} ${fixture.now}: ${route}`, async() => {
        const page = await browser.newPage({ locale: 'en-US', timezoneId: fixture.timezoneId })
        await page.clock.install({ time: new Date(fixture.now) })
        const requests = trackTrendRequests(page)
        try {
          await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
          await selectTrendRange(page, 'custom')
          const filter = page.locator('.trend-time-filter')
          const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
          const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
          await start.click()
          await page.locator('.trend-time-filter-popup:visible').getByText(`Local time · ${fixture.timezoneId}`, { exact: true }).waitFor()
          await start.fill(fixture.local[0])
          await end.click()
          await end.fill(fixture.local[1])
          await end.press('Enter')
          await page.waitForLoadState('networkidle')
          assert.equal(requests.length, seriesCount * 2)
          assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
          for (const request of requests.slice(seriesCount)) {
            assert.deepEqual([request.range.start, request.range.end], fixture.utc)
          }
          await start.click()
          await start.fill('2025-01-01 01:02:03')
          await page.locator(route === 'overview' ? '.home-page-title' : '.layout-title').first().click()
          await waitUntil(async() => await start.inputValue() === fixture.local[0], 'Leaving a local draft must restore the applied range')
          assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
          assert.equal(requests.length, seriesCount * 2, 'Canceling a local draft must not query')
          await page.clock.setSystemTime(new Date(new Date(fixture.now).getTime() + 61_999))
          await start.click()
          await start.fill('2025-01-01 01:02:03')
          await filter.getByRole('button', { name: 'Refresh trends', exact: true }).click()
          await page.waitForLoadState('networkidle')
          assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
          assert.equal(requests.length, seriesCount * 3, 'Custom refresh must discard the draft and query once')
          for (const request of requests.slice(seriesCount * 2)) {
            assert.deepEqual([request.range.start, request.range.end], fixture.utc)
          }
        } finally {
          await page.close()
        }
      })
    }
  }
})

test('explicit trend refresh advances relative ranges once and blocks repeat requests on every trend page', { timeout: 60_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const [route, seriesCount] of trendPages) {
    await t.test(route, async() => {
      const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' })
      await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
      const requests = trackTrendRequests(page)
      const held = []
      let hold = true
      try {
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
        const refresh = page.getByRole('button', { name: 'Refresh trends', exact: true })
        const refreshIcon = await refresh.locator('.refresh-button__icon').elementHandle()
        assert.equal(requests.length, seriesCount)
        assert.equal(await refresh.isEnabled(), true)
        await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, async(route) => {
          if (hold) await new Promise((release) => held.push(release))
          await route.continue()
        })
        await page.clock.setSystemTime(new Date('2026-10-07T12:01:01Z'))
        await refresh.click()
        await waitUntil(() => held.length === seriesCount, 'Refresh did not start exactly one batch of trend requests')
        assert.equal(requests.length, seriesCount * 2)
        assert.equal(await refresh.isDisabled(), true, 'Refresh must be disabled while trend requests are pending')
        assert.equal(await refresh.getAttribute('aria-busy'), 'true')
        if (route === 'overview') await assertRefreshAnimation(page, refresh, refreshIcon)
        for (const request of requests.slice(seriesCount)) {
          assert.deepEqual([request.range.start, request.range.end], ['2026-10-07T11:01:01Z', '2026-10-07T12:01:01Z'])
        }
        const bounds = await refresh.boundingBox()
        await page.mouse.click(bounds.x + bounds.width / 2, bounds.y + bounds.height / 2)
        await page.keyboard.press('Enter')
        await page.keyboard.press('Space')
        assert.equal(requests.length, seriesCount * 2, 'Mouse and keyboard activation while busy must not start another batch')
        hold = false
        held.splice(0).forEach((release) => release())
        await waitUntil(() => refresh.isEnabled(), 'Refresh did not become available after every trend request completed')
        await page.waitForLoadState('networkidle')
        assert.equal(await refresh.isEnabled(), true)
        for (const [index, key] of ['Enter', 'Space'].entries()) {
          await page.clock.setSystemTime(new Date(`2026-10-07T12:0${index + 2}:02Z`))
          if (key === 'Enter') {
            await refresh.focus()
            await page.keyboard.down(key)
            await waitUntil(() => requests.length === seriesCount * (3 + index), 'Keyboard refresh did not request one batch')
            await waitUntil(() => refresh.isEnabled(), 'The first Enter refresh must finish before testing key repeat')
            await page.waitForLoadState('networkidle')
            await refresh.focus()
            await page.keyboard.down(key)
            await page.keyboard.up(key)
          } else {
            await refresh.press(key)
            // A page that was already idle can report networkidle before this key's requests start.
            await waitUntil(() => requests.length >= seriesCount * (3 + index), 'Keyboard refresh did not start every series')
          }
          await page.waitForLoadState('networkidle')
          assert.equal(requests.length, seriesCount * (3 + index), `${key} must refresh exactly once, including a held key after the response`)
          assert.equal(requests.at(-1).range.end, `2026-10-07T12:0${index + 2}:02Z`)
          assert.equal(await trendRangeButton(page, '1h').getAttribute('aria-pressed'), 'true')
        }
      } finally {
        hold = false
        held.splice(0).forEach((release) => release())
        await page.close()
      }
    })
  }
})

test('explicit custom refresh cancels drafts, preserves applied dates and can retry after failure', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' })
  await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    const refresh = filter.getByRole('button', { name: 'Refresh trends', exact: true })
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await start.click()
    await start.fill(applied[0])
    await end.click()
    await end.fill(applied[1])
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 2)
    for (const width of [960, 1000, 1024]) {
      await filter.evaluate(async(element, width) => {
        element.style.width = `${width}px`
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      }, width)
      assert.ok(await customTimestampFieldsFit(filter), `Full timestamps must remain readable at the ${width}px container boundary`)
      assert.equal(requests.length, overviewTrendCount * 2, 'Resizing custom controls must not query')
    }
    await filter.evaluate((element) => { element.style.width = '' })

    await page.clock.setSystemTime(new Date('2026-10-07T12:05:00Z'))
    await start.click()
    await start.fill('2026-10-02 01:02:03')
    await refresh.click()
    await page.locator('.trend-time-filter-popup:visible').waitFor({ state: 'hidden' })
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 3, 'Refreshing a custom range must request once without applying the draft')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    assert.equal(await trendRangeButton(page, 'custom').getAttribute('aria-pressed'), 'true')
    assert.equal(await page.locator('.t-message').count(), 0)
    for (const request of requests.slice(overviewTrendCount * 2)) assert.deepEqual([request.range.start, request.range.end], await localRangeAsUTC(page, applied))

    let fail = true
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, (route) => fail
      ? route.fulfill({ status: 500, body: 'injected refresh failure' })
      : route.continue())
    await refresh.press('Enter')
    await page.locator('.metric-chart__refresh--error').first().waitFor()
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 4)
    assert.equal(await refresh.isEnabled(), true, 'A failed refresh must allow another attempt')
    fail = false
    await refresh.press('Space')
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 5, 'Retry must request exactly one batch')
    assert.equal(await page.locator('.metric-chart__refresh--error').count(), 0)
    await waitUntil(() => refresh.isEnabled(), 'A completed retry must enable refresh again')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    for (const request of requests.slice(overviewTrendCount * 3)) assert.deepEqual([request.range.start, request.range.end], await localRangeAsUTC(page, applied))
    await captureTrendScreenshot(page, 'p7-custom-refresh-applied')
  } finally {
    await page.close()
  }
})

test('responsive trend controls fit all trend pages without fetching on resize, language or sidebar changes', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const [route, expectedCount] of trendPages) {
    await t.test(route, async() => {
      const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } })
      const requests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
        const filter = page.locator('.trend-time-filter')
        for (const language of ['en', 'zh-CN']) {
          if (language === 'zh-CN') await page.getByRole('button', { name: '中文', exact: true }).click()
          await page.locator(`html[lang="${language}"]`).waitFor()
          for (const width of [1280, 1366, 1440, 1920]) {
            await page.setViewportSize({ width, height: 900 })
            for (const collapsed of [false, true]) {
              if (collapsed) await page.getByRole('button', { name: language === 'en' ? 'Collapse sidebar' : '收起侧栏', exact: true }).click()
              await page.locator('.page-aside').evaluate(async(element) => {
                await Promise.all(element.getAnimations().map((animation) => animation.finished))
              })
              const context = `${route}, ${language}, ${width}px, ${collapsed ? 'collapsed' : 'expanded'}`
              const layout = await filter.evaluate((element) => {
                const rect = (node) => {
                  const { x, y, width, height, right, bottom } = node.getBoundingClientRect()
                  return { x, y, width, height, right, bottom }
                }
                const group = element.querySelector('.trend-time-filter-presets')
                const select = element.querySelector('.trend-time-filter-select')
                const visible = (node) => node && node.getBoundingClientRect().width > 0
                const buttons = [...group.querySelectorAll('.segmented-control__option')]
                const selected = group.querySelector('[aria-pressed="true"]')
                const indicator = group.querySelector('.segmented-control__indicator')
                const refresh = element.querySelector('.trend-time-filter-refresh')
                return {
                  ...rect(element), clientWidth: element.clientWidth, scrollWidth: element.scrollWidth,
                  group: { ...rect(group), visible: visible(group), background: getComputedStyle(group).backgroundColor },
                  selectVisible: visible(select),
                  refresh: { ...rect(refresh), label: refresh.getAttribute('aria-label') },
                  buttons: buttons.map((button) => ({ ...rect(button), fontSize: getComputedStyle(button).fontSize, labelFits: button.scrollWidth <= button.clientWidth + 1 })),
                  selectedBackground: getComputedStyle(indicator).backgroundColor,
                  selected: buttons.indexOf(selected)
                }
              })
              assert.ok(layout.scrollWidth <= layout.clientWidth + 1 && layout.right <= width + 1, `${context}: selector overflows`)
              assert.notEqual(layout.group.visible, layout.selectVisible, `${context}: exactly one preset entry must be visible`)
              assert.equal(layout.selected, 0)
              assert.ok(layout.refresh.width >= 28 && Math.abs(layout.refresh.right - layout.right) <= 1, `${context}: refresh must remain at the right edge`)
              assert.equal(layout.refresh.label, language === 'en' ? 'Refresh trends' : '刷新趋势')
              if (layout.group.visible) {
                assert.equal(layout.buttons.length, 7)
                assert.notEqual(layout.group.background, 'rgba(0, 0, 0, 0)', `${context}: presets need a filled background`)
                assert.notEqual(layout.group.background, layout.selectedBackground, `${context}: selected range needs a distinct fill`)
                assert.equal(layout.selectedBackground, 'rgb(255, 255, 255)')
                for (const button of layout.buttons) {
                  assert.ok(button.x >= layout.x - 1 && button.right <= layout.right + 1 && button.labelFits, `${context}: a preset is clipped or requires horizontal scrolling`)
                  assert.ok(button.height >= 24 && button.height <= 32, `${context}: presets must retain the shared segmented-control height`)
                  assert.equal(button.fontSize, '14px', `${context}: labels must not shrink to fit`)
                }
              }
              assert.equal(requests.length, expectedCount, `${context}: presentation changes must not fetch trends`)
              if (route === 'overview' && ((language === 'en' && width === 1280 && !collapsed) || (language === 'zh-CN' && width === 1920 && collapsed))) {
                await captureTrendScreenshot(page, `p7-${language}-${width}-${collapsed ? 'collapsed' : 'expanded'}`)
              }
              if (collapsed) await page.getByRole('button', { name: language === 'en' ? 'Expand sidebar' : '展开侧栏', exact: true }).click()
            }
          }
        }
        await page.waitForLoadState('networkidle')
        assert.equal(requests.length, expectedCount, 'The complete layout matrix must retain the applied range')
      } finally {
        await page.close()
      }
    })
  }
})

test('narrow trend presets preserve selection, keyboard focus and exactly one refresh per activation', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' })
  await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    const selected = trendRangeButton(page, '1h')
    const presets = filter.getByRole('group', { name: 'Time range', exact: true })
    for (const [name, label] of [
      ['1 Hour', '1h'], ['3 Hours', '3h'], ['6 Hours', '6h'], ['24 Hours', '24h'],
      ['7 Days', '7d'], ['30 Days', '30d'], ['Custom', 'Custom']
    ]) {
      assert.equal((await presets.getByRole('button', { name, exact: true }).innerText()).trim(), label)
    }
    await selected.focus()
    await filter.evaluate((element) => { element.style.width = '600px' })
    const narrow = filter.locator('.trend-time-filter-select')
    const input = narrow.getByRole('textbox', { name: 'Time range', exact: true })
    await narrow.waitFor()
    assert.equal(await input.getAttribute('aria-description'), '1 Hour')
    await waitUntil(async() => await narrow.evaluate((element) => element.contains(document.activeElement)), 'Narrow mode must retain focus on the visible preset entry')
    assert.equal(requests.length, overviewTrendCount)
    await filter.evaluate((element) => { element.style.width = '900px' })
    await selected.waitFor()
    await waitUntil(async() => await selected.evaluate((element) => element === document.activeElement || element.contains(document.activeElement)), 'Wide mode must return focus to the selected preset')
    assert.equal(requests.length, overviewTrendCount)
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await input.press('Enter')
    const options = page.locator('.t-select-option:visible')
    await options.first().waitFor()
    await stablePopupBounds(page.locator('.t-popup:visible').filter({ has: page.locator('.t-select-option') }))
    await captureTrendScreenshot(page, 'p7-en-360-preset-menu')
    assert.deepEqual((await options.allTextContents()).map((label) => label.trim()), (await filter.locator('.segmented-control__option').allTextContents()).map((label) => label.trim()))
    assert.equal(requests.length, overviewTrendCount, 'Opening presets must not refresh')
    await input.press('Escape')
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(requests.length, overviewTrendCount, 'Escape must not refresh')
    assert.ok(await narrow.evaluate((element) => element.contains(document.activeElement)))

    await input.press('Space')
    await options.first().waitFor()
    for (let index = 0; index < 4; index += 1) await input.press('ArrowDown')
    await input.press('Enter')
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 2, 'A keyboard selection must publish once')
    assert.equal(new Date(requests.at(-1).range.end) - new Date(requests.at(-1).range.start), 24 * 60 * 60 * 1000)

    const initialEnd = requests.at(-1).range.end
    await page.clock.setSystemTime(new Date('2026-10-07T12:01:01Z'))
    await selectTrendRange(page, '24h')
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 3, 'Reselecting the current dropdown item must refresh once')
    assert.notEqual(requests.at(-1).range.end, initialEnd)
    await filter.evaluate((element) => { element.style.width = '900px' })
    await trendRangeButton(page, '24h').waitFor()
    await waitUntil(async() => await trendRangeButton(page, '24h').evaluate((element) => element === document.activeElement), 'Returning to wide mode must focus the current non-default preset')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await waitUntil(async() => await narrow.evaluate((element) => element.contains(document.activeElement)), 'Returning to narrow mode must preserve selector focus')
    await narrow.click()
    await options.first().waitFor()
    await input.press('Tab')
    await page.keyboard.press('Tab')
    await filter.evaluate((element) => { element.style.width = '900px' })
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(await filter.evaluate((element) => element.contains(document.activeElement)), false, 'Closing a hidden dropdown after Tab must not pull focus back')
    assert.equal(requests.length, overviewTrendCount * 3, 'Hiding an open dropdown must not select an option')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await narrow.click()
    await options.first().waitFor()
    await page.locator('.home-page-title').click()
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(requests.length, overviewTrendCount * 3, 'Outside dismissal must not refresh')
    await filter.evaluate((element) => { element.style.width = '900px' })
    await trendRangeButton(page, '24h').waitFor()
    assert.equal(await trendRangeButton(page, '24h').getAttribute('aria-pressed'), 'true')
    assert.equal(await filter.evaluate((element) => element.contains(document.activeElement)), false, 'Resizing after clicking the page title must not steal focus back')
    assert.equal(requests.length, overviewTrendCount * 3, 'Returning to wide mode must preserve the selected range')
    await captureTrendScreenshot(page, 'p7-preset-keyboard-wide')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    const refresh = filter.getByRole('button', { name: 'Refresh trends', exact: true })
    const [filterBounds, refreshBounds] = await Promise.all([filter.boundingBox(), refresh.boundingBox()])
    assert.ok(Math.abs(refreshBounds.x + refreshBounds.width - filterBounds.x - filterBounds.width) <= 1, 'Compact refresh must stay at the right edge')
    await page.clock.setSystemTime(new Date('2026-10-07T12:02:02Z'))
    await refresh.click()
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 4, 'Compact refresh must publish exactly once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], ['2026-10-06T12:02:02Z', '2026-10-07T12:02:02Z'])
  } finally {
    await page.close()
  }
})

test('custom trend drafts survive resizing and narrow calendars keep confirmation reachable', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' })
  await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    let start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    let end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = [await start.inputValue(), await end.inputValue()]
    await start.click()
    const startElement = await start.elementHandle()
    const rawDraft = '2026-10-03 10:12:'
    await start.fill(rawDraft)
    for (const width of [600, 360, 900, 360]) {
      await filter.evaluate(async(element, width) => {
        element.style.width = `${width}px`
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      }, width)
      assert.ok(await startElement.evaluate((element) => element.isConnected && element === document.activeElement), 'Resizing must keep the same focused date input')
      assert.equal(await start.inputValue(), rawDraft, 'Resizing must retain incomplete text exactly')
      assert.equal(await end.inputValue(), applied[1])
      assert.equal(requests.length, overviewTrendCount)
    }
    await page.getByRole('button', { name: 'Switch to 中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    start = filter.getByRole('textbox', { name: '开始时间', exact: true })
    end = filter.getByRole('textbox', { name: '结束时间', exact: true })
    await waitUntil(async() => await start.inputValue() === applied[0], 'Clicking the language button must cancel an unconfirmed draft')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    assert.equal(requests.length, overviewTrendCount, 'Changing language must not apply the canceled draft')

    await start.click()
    await start.fill(rawDraft)
    await filter.evaluate((element) => { element.style.width = '100%' })
    const panel = page.locator('.trend-time-filter-popup:visible')
    for (const width of [390, 1440, 375]) {
      await page.setViewportSize({ width, height: 844 })
      await stablePopupBounds(panel)
      assert.equal(await start.inputValue(), rawDraft, 'Changing calendar height must not turn scroll anchoring into a time edit')
      assert.ok(await start.evaluate((element) => element === document.activeElement), 'Viewport changes must not steal date-input focus')
    }
    const selected = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await start.fill(selected[0])
    await end.click()
    await end.fill(selected[1])
    await panel.waitFor()
    await panel.getByText('本地时间 · UTC', { exact: true }).waitFor()
    const confirm = panel.getByRole('button', { name: '确定', exact: true })
    for (const [width, height] of [[390, 844], [375, 667]]) {
      await page.setViewportSize({ width, height })
      const bounds = await stablePopupBounds(panel)
      await captureTrendScreenshot(page, `p7-zh-${width}-calendar-bounds`)
      assert.ok(bounds.x >= 0 && bounds.y >= 0 && bounds.x + bounds.width <= width + 1 && bounds.y + bounds.height <= height + 1, `Calendar leaves ${width}x${height} viewport: ${JSON.stringify(bounds)}`)
      await confirm.scrollIntoViewIfNeeded()
      assert.ok(await confirm.evaluate((element) => {
        const rect = element.getBoundingClientRect()
        return rect.x >= 0 && rect.y >= 0 && rect.right <= innerWidth && rect.bottom <= innerHeight &&
          element.contains(document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2))
      }), `Calendar confirmation must be visible and unobstructed at ${width}x${height}`)
    }
    assert.equal(requests.length, overviewTrendCount, 'Narrow calendar drafts must not submit early')
    await confirm.click()
    await panel.waitFor({ state: 'hidden' })
    await page.waitForLoadState('networkidle')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, selected))
    assert.equal(requests.length, overviewTrendCount * 2, 'Narrow confirmation must apply exactly once')
    assert.ok(await end.evaluate((element) => element === document.activeElement))
    await waitUntil(async() => await end.evaluate((element) => getComputedStyle(element.closest('.t-input')).backgroundColor) === 'rgb(242, 243, 255)', 'Narrow focused input must retain the accepted light-blue fill')
    assert.ok(await customTimestampFieldsFit(filter), 'Narrow fields must show complete timestamps without horizontal scrolling')
    await captureTrendScreenshot(page, 'p7-zh-375-custom-applied')

    await end.click()
    await panel.waitFor()
    const beforeWheel = await end.inputValue()
    await panel.locator('.t-time-picker__panel-body-scroll').nth(1).hover()
    await page.mouse.wheel(0, 60)
    await waitUntil(async() => await end.inputValue() !== beforeWheel, 'Real mouse wheel must still edit the time')
    const afterWheel = await end.inputValue()
    assert.ok(Number.isFinite(new Date(afterWheel).getTime()))
    assert.equal(requests.length, overviewTrendCount * 2, 'Wheel editing must not submit before confirmation')
    await confirm.click()
    await waitUntil(() => requests.length === overviewTrendCount * 3, 'Confirming a wheel edit must fetch exactly once')
    assert.equal(requests.at(-1).range.end, (await localRangeAsUTC(page, [afterWheel]))[0])
  } finally {
    await page.close()
  }
})

test('workload status segments keep same-selection no-op behavior when shared controls emit activation', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const groupRequests = []
  const containerRequests = []
  page.on('request', (request) => {
    const parsed = new URL(request.url())
    if (parsed.pathname.endsWith('/api/v1/workloads') && !isWorkloadSummaryQuery(parsed)) {
      groupRequests.push(readWorkloadQuery({ request: () => request }))
    } else if (parsed.pathname.endsWith('/api/v1/containers') && parsed.searchParams.get('page_size') !== '100') {
      containerRequests.push(readWorkloadQuery({ request: () => request }))
    }
  })
  try {
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const segments = page.locator('.workload-status-filter')
    const selected = segments.locator('[aria-pressed="true"]')
    const initialCount = groupRequests.length
    assert.ok(initialCount > 0)
    await selected.click()
    await selected.press('Enter')
    await selected.press('Space')
    await page.waitForLoadState('networkidle')
    assert.equal(groupRequests.length, initialCount, 'Activating the current workload status must remain a no-op')
    const next = segments.locator('[aria-pressed="false"]').first()
    await next.click()
    await page.waitForLoadState('networkidle')
    assert.equal(groupRequests.length, initialCount + 1, 'Changing the workload status must request once')
    assert.ok(groupRequests.at(-1).filters.status)
    await segments.locator('[aria-pressed="true"]').click()
    await page.waitForLoadState('networkidle')
    assert.equal(groupRequests.length, initialCount + 1)

    // Switching to Container view keeps the same no-op contract on /api/v1/containers.
    await page.getByRole('switch', { name: 'Container view', exact: true }).click()
    await page.waitForLoadState('networkidle')
    const initialContainers = containerRequests.length
    assert.ok(initialContainers > 0)
    await segments.locator('[aria-pressed="true"]').click()
    await page.waitForLoadState('networkidle')
    assert.equal(containerRequests.length, initialContainers)
  } finally {
    await page.close()
  }
})

test('custom trend dates apply exact input and restore the applied range on cancellation or invalid input', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 }, timezoneId: 'America/Argentina/Buenos_Aires' })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    assert.equal(await start.getAttribute('aria-label'), 'Start Time')
    assert.equal(await end.getAttribute('aria-label'), 'End Time')
    assert.ok(await start.inputValue())
    assert.ok(await end.inputValue())
    assert.equal(requests.length, overviewTrendCount)

    const inputBackground = (input) => input.evaluate((element) => getComputedStyle(element.closest('.t-input')).backgroundColor)
    const title = page.locator('.home-page-title')
    const restingBackgrounds = await Promise.all([inputBackground(start), inputBackground(end)])
    for (const [index, input] of [start, end].entries()) {
      await input.hover()
      await waitUntil(async() => await inputBackground(input) === 'rgb(242, 243, 255)', 'An enabled date input must use a light brand hover background')
      await title.hover()
      await waitUntil(async() => await inputBackground(input) === restingBackgrounds[index], 'Leaving an unfocused date input must restore its background')
    }
    await start.click()
    const panel = page.locator('.trend-time-filter-popup:visible')
    const timezone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
    const timezoneNote = panel.getByText(`Local time · ${timezone}`, { exact: true })
    await timezoneNote.waitFor()
    await page.setViewportSize({ width: 375, height: 667 })
    await stablePopupBounds(panel)
    const [noteBounds, confirmBounds] = await Promise.all([
      timezoneNote.boundingBox(),
      panel.getByRole('button', { name: 'Confirm', exact: true }).boundingBox()
    ])
    assert.ok(noteBounds.x >= 0 && noteBounds.y >= 0 && noteBounds.x + noteBounds.width <= 375 && noteBounds.y + noteBounds.height <= 667, 'The complete long timezone note must remain inside the narrow viewport')
    assert.ok(noteBounds.x + noteBounds.width <= confirmBounds.x || noteBounds.y + noteBounds.height <= confirmBounds.y, 'The timezone note must not overlap calendar confirmation')
    assert.ok(await panel.getByRole('button', { name: 'Confirm', exact: true }).evaluate((element) => {
      const rect = element.getBoundingClientRect()
      return rect.x >= 0 && rect.y >= 0 && rect.right <= innerWidth && rect.bottom <= innerHeight &&
        element.contains(document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2))
    }), 'Long timezone text must leave confirmation visible and unobstructed')
    await page.setViewportSize({ width: 1366, height: 900 })
    await stablePopupBounds(panel)
    await waitUntil(async() => await inputBackground(start) === 'rgb(242, 243, 255)', 'The focused start input must not look disabled')
    const originalStart = await start.inputValue()
    await start.press('ControlOrMeta+A')
    assert.deepEqual(await start.evaluate((element) => [element.selectionStart, element.selectionEnd]), [0, originalStart.length])
    await start.press('ArrowRight')
    await start.press('Backspace')
    await start.press(originalStart.at(-1))
    assert.equal(await start.inputValue(), originalStart, 'Keyboard editing must preserve the entered timestamp')
    await title.hover()
    await start.press('Tab')
    assert.ok(await end.evaluate((element) => element === document.activeElement), 'Tab must move from start to end')
    await waitUntil(async() => await inputBackground(end) === 'rgb(242, 243, 255)', 'The focused end input must not look disabled')
    await end.press('Tab')
    assert.ok(await filter.getByRole('button', { name: 'Refresh trends', exact: true }).evaluate((element) => element === document.activeElement), 'Tab from the end input must go directly to refresh')
    await title.click()
    await waitUntil(async() => JSON.stringify(await Promise.all([inputBackground(start), inputBackground(end)])) === JSON.stringify(restingBackgrounds), 'Blurring the picker must restore both input backgrounds')
    assert.equal(requests.length, overviewTrendCount, 'Hover, focus, selection, and unchanged typing must not request another range')

    await start.click()
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount, 'Confirming unchanged visible seconds must not refetch')

    const selected = ['2025-09-01 10:12:34', '2025-09-01 11:23:45']
    await start.click()
    await start.fill(selected[0])
    await end.click()
    await end.fill(selected[1])
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(requests.length, overviewTrendCount * 2)
    assert.equal(await page.locator('.t-message').count(), 0, 'Valid Enter must not show a warning')
    assert.deepEqual(
      [requests.at(-1).range.start, requests.at(-1).range.end],
      ['2025-09-01T13:12:34Z', '2025-09-01T14:23:45Z']
    )

    await start.click()
    await start.fill('2025-08-01 01:02:03')
    await page.locator('.home-page-title').click()
    await waitUntil(async() => await start.inputValue() === selected[0], 'Cancel did not restore the applied start')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(requests.length, overviewTrendCount * 2)

    await start.fill('')
    await page.locator('.home-page-title').click()
    assert.equal(await start.inputValue(), selected[0])
    assert.equal(requests.length, overviewTrendCount * 2)

    await end.fill('2999-01-01 00:00:00')
    await end.press('Enter')
    await page.locator('.t-message').filter({ hasText: 'End time cannot be in the future. The previous range has been restored.' }).waitFor()
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(requests.length, overviewTrendCount * 2)

    await start.fill('2025-10-01 00:00:00')
    await end.press('Enter')
    await page.locator('.t-message').filter({ hasText: 'End time must be after start time. The previous range has been restored.' }).waitFor()
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(requests.length, overviewTrendCount * 2)

    await selectTrendRange(page, '3h')
    await page.waitForLoadState('networkidle')
    assert.equal(await page.locator('.t-message').count(), 0, 'Changing presets must clear the range warning')
    assert.equal(await filter.getByRole('status').textContent(), '')
    await selectTrendRange(page, 'custom')
    assert.deepEqual(
      await localRangeAsUTC(page, [await start.inputValue(), await end.inputValue()]),
      [requests.at(-1).range.start, requests.at(-1).range.end]
    )
    assert.equal(requests.length, overviewTrendCount * 3)

    for (const locale of ['en', 'zh-CN']) {
      if (locale === 'zh-CN') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
        assert.equal(await filter.getByRole('textbox', { name: '开始时间', exact: true }).getAttribute('aria-label'), '开始时间')
        assert.equal(await filter.getByRole('textbox', { name: '结束时间', exact: true }).getAttribute('aria-label'), '结束时间')
      }
      for (const width of [1280, 1366, 1440]) {
        await page.setViewportSize({ width, height: 900 })
        const dimensions = await filter.evaluate((element) => ({
          width: element.clientWidth,
          content: element.scrollWidth,
          right: element.getBoundingClientRect().right
        }))
        assert.ok(dimensions.content <= dimensions.width + 1, `${locale} filter overflows at ${width}`)
        assert.ok(dimensions.right <= width, `${locale} filter leaves the viewport at ${width}`)
      }
    }
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('custom trend Enter rejects empty and malformed input with one warning and preserves keyboard cancellation', async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const name of ['empty start', 'empty end', 'malformed start']) {
    await t.test(name, async() => {
      const page = await browser.newPage({ locale: 'en-US' })
      await page.clock.install({ time: new Date('2026-10-06T12:00:00.123Z') })
      const requests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
        const filter = page.locator('.trend-time-filter')
        await selectTrendRange(page, 'custom')
        const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
        const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
        const applied = [await start.inputValue(), await end.inputValue()]
        assert.equal(requests.length, overviewTrendCount)
        await page.clock.setSystemTime(new Date('2026-10-06T12:01:01.123Z'))

        const input = name === 'empty end' ? end : start
        await input.click()
        const panel = page.locator('.t-date-range-picker__panel-container:visible')
        await panel.waitFor()
        await input.fill(name === 'malformed start' ? 'not-a-date' : '')
        await input.press('Enter')
        await panel.waitFor({ state: 'hidden' })
        await page.waitForLoadState('networkidle')
        assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
        assert.equal(requests.length, overviewTrendCount, 'Invalid Enter must not change the chart range')
        const warning = page.locator('.t-message')
        assert.equal(await warning.count(), 1, 'One Enter must show exactly one warning')
        assert.equal(await warning.textContent(), 'The time range is incomplete or invalid. The previous range has been restored.')
        assert.equal(await filter.getByRole('status').textContent(), await warning.textContent())
        assert.equal(await filter.getByRole('status').getAttribute('aria-atomic'), 'true')
        assert.equal(await filter.locator('.t-is-error, [aria-invalid="true"]').count(), 0, 'Restored valid inputs must not have error styling')

        if (name === 'malformed start') {
          await start.fill('2025-08-01 01:02:03')
          await start.press('Tab')
          await end.press('Tab')
          await waitUntil(async() => await start.inputValue() === applied[0], 'Tabbing away after malformed Enter must discard the next draft')
          assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
          assert.equal(await panel.count(), 0)
          assert.equal(requests.length, overviewTrendCount)
        }
      } finally {
        await page.close()
      }
    })
  }
}, { timeout: 60_000 })

test('custom trend warnings preserve aligned controls and chart position in both languages', async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const locale of ['en-US', 'zh-CN']) {
    await t.test(locale, async() => {
      const page = await browser.newPage({ locale, viewport: { width: 1440, height: 900 } })
      const requests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
        const filter = page.locator('.trend-time-filter')
        const chinese = locale === 'zh-CN'
        await selectTrendRange(page, 'custom')
        const start = filter.getByRole('textbox', { name: chinese ? '开始时间' : 'Start Time', exact: true })
        const end = filter.getByRole('textbox', { name: chinese ? '结束时间' : 'End Time', exact: true })
        const applied = [await start.inputValue(), await end.inputValue()]
        const geometry = () => filter.evaluate((element) => {
          const rect = (target) => {
            const bounds = target.getBoundingClientRect()
            return { top: bounds.top + window.scrollY, height: bounds.height }
          }
          return {
            filter: rect(element),
            radio: rect(element.querySelector('.trend-time-filter-presets')),
            picker: rect(element.querySelector('.trend-time-filter-custom')),
            chart: rect(document.querySelector('.home-bottom-row')),
            width: element.clientWidth,
            content: element.scrollWidth,
            right: element.getBoundingClientRect().right
          }
        })
        for (const width of [1280, 1366, 1440]) {
          await page.setViewportSize({ width, height: 900 })
          // ECharts throttles resizing; measure feedback after the surrounding layout settles.
          let previousGeometry
          let stableSince = Date.now()
          const before = await waitUntil(async() => {
            const current = await geometry()
            const currentGeometry = JSON.stringify(current)
            if (currentGeometry !== previousGeometry) {
              previousGeometry = currentGeometry
              stableSince = Date.now()
            }
            return Date.now() - stableSince >= 200 ? current : false
          }, `${locale} layout did not settle at ${width}`)
          if (Math.abs(before.radio.top - before.picker.top) <= 1) {
            assert.ok(Math.abs(before.radio.height - before.picker.height) <= 1, `${locale} control heights differ at ${width}`)
          } else {
            assert.ok(before.picker.top >= before.radio.top + before.radio.height, `${locale} wrapped picker overlaps presets at ${width}`)
          }
          assert.ok(before.content <= before.width + 1, `${locale} filter overflows at ${width}`)
          assert.ok(before.right <= width, `${locale} filter leaves the viewport at ${width}`)

          await end.fill('2999-01-01 00:00:00')
          await end.press('Enter')
          const warning = page.locator('.t-message')
          await warning.waitFor()
          const expected = chinese
            ? '结束时间不能晚于当前时间，已恢复原范围。'
            : 'End time cannot be in the future. The previous range has been restored.'
          assert.equal(await warning.textContent(), expected)
          assert.equal(await warning.count(), 1)
          assert.equal(await filter.getByRole('status').textContent(), expected)
          assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
          assert.equal(requests.length, overviewTrendCount, 'Rejected edits must not fetch another range')
          assert.equal(await filter.locator('.t-is-error, [aria-invalid="true"], .t-input__tips').count(), 0)
          const after = await geometry()
          assert.equal(after.filter.height, before.filter.height, `${locale} rejection changes filter height at ${width}`)
          assert.equal(after.chart.top, before.chart.top, `${locale} rejection moves charts at ${width}`)
          assert.deepEqual(after.radio, before.radio, `${locale} rejection moves preset buttons at ${width}`)
          assert.deepEqual(after.picker, before.picker, `${locale} rejection moves the picker at ${width}`)

          await end.press('Enter')
          await warning.waitFor({ state: 'detached' })
          assert.equal(await filter.getByRole('status').textContent(), '', 'Accepting the restored range clears feedback')
          assert.equal(requests.length, overviewTrendCount, 'Accepting unchanged seconds must not refetch')
        }
      } finally {
        await page.close()
      }
    })
  }
}, { timeout: 60_000 })

test('custom trend warnings repeat without stacking and ignore composing or repeated Enter', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  await page.clock.install({ time: Date.now() })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = [await start.inputValue(), await end.inputValue()]
    const warning = page.locator('.t-message')

    await start.fill('2025-08-01 01:02:03')
    for (const options of [{ isComposing: true }, { keyCode: 229 }, { repeat: true }]) {
      await start.dispatchEvent('keydown', { key: 'Enter', code: 'Enter', ...options })
      assert.equal(await warning.count(), 0)
      assert.equal(requests.length, overviewTrendCount, 'Composition and key repeats must not submit a draft')
      assert.equal(await start.inputValue(), '2025-08-01 01:02:03')
    }
    await page.locator('.home-page-title').click()
    await waitUntil(async() => await start.inputValue() === applied[0], 'Cancel must restore the IME draft')
    // The warning animates across the title and pauses its countdown under the pointer.
    await page.mouse.move(0, 0)

    for (let attempt = 0; attempt < 2; attempt += 1) {
      await start.fill('not-a-date')
      await start.press('Enter')
      await warning.waitFor()
      assert.equal(await warning.count(), 1, 'Repeating the same rejected input must replace its own warning')
      assert.equal(await filter.getByRole('status').textContent(), 'The time range is incomplete or invalid. The previous range has been restored.')
      assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
      assert.equal(requests.length, overviewTrendCount)
    }
    await page.clock.fastForward(5500)
    await warning.waitFor({ state: 'detached' })
    await start.fill('not-a-date')
    await start.press('Enter')
    await warning.waitFor()
    assert.equal(await warning.count(), 1, 'The same error must be explained again after the earlier warning expires')
    assert.equal(requests.length, overviewTrendCount)

    await page.getByRole('link', { name: 'Nodes', exact: true }).click()
    await warning.waitFor({ state: 'detached' })
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('custom trend calendar hover preserves continuous range colors and disabled dates', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', timezoneId: 'UTC' })
  await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
  const requests = trackMonitorRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const panel = page.locator('.trend-time-filter-popup:visible')
    const cells = panel.locator('.t-date-picker__cell:not(.t-date-picker__cell--additional)')
    const readCells = () => cells.evaluateAll((elements) => elements.map((cell) => {
      const inner = cell.querySelector('.t-date-picker__cell-inner')
      const { x, y, width, height } = inner.getBoundingClientRect()
      const before = getComputedStyle(cell, '::before')
      const after = getComputedStyle(cell, '::after')
      return {
        day: cell.textContent.trim(), classes: cell.className, hovered: cell.matches(':hover'),
        bounds: { x, y, width, height }, fill: getComputedStyle(inner).backgroundColor,
        outline: getComputedStyle(inner).boxShadow, color: getComputedStyle(inner).color,
        before: before.backgroundColor, after: after.backgroundColor, opacity: after.opacity
      }
    }))
    for (const [range, hovers] of [
      [['2026-10-03 10:00:00', '2026-10-06 11:00:00'], [['start', '2'], ['start', '3'], ['end', '7'], ['end', '8']]],
      [['2026-10-03 10:00:00', '2026-10-03 11:00:00'], [['start', '2']]],
      [['2026-09-29 10:00:00', '2026-10-03 11:00:00'], [['end', '2']]]
    ]) {
      await start.click()
      await start.fill(range[0])
      await end.click()
      await end.fill(range[1])
      await end.press('Enter')
      await page.waitForLoadState('networkidle')
      assert.deepEqual([await start.inputValue(), await end.inputValue()], range)
      const appliedRequestCount = requests.length
      for (const [editing, date] of hovers) {
        await (editing === 'start' ? start : end).click()
        await panel.waitFor()
        await delay(250) // Opening the other input also transitions endpoint colors.
        const resting = await readCells()
        const day = cells.filter({ hasText: new RegExp(`^${date}$`) })
        await day.hover()
        await delay(250) // Let the range opacity and hover fill settle.
        const hovered = await readCells()
        const hoveredDay = hovered.find((cell) => cell.day === date)
        assert.ok(hoveredDay.hovered, 'The pointer must actually hover the requested day')
        assert.deepEqual(hovered.map((cell) => cell.bounds), resting.map((cell) => cell.bounds), 'Hover moved calendar cells')
        const unchanged = (cell) => cell.day !== date || cell.classes.includes('t-date-picker__cell--active') || cell.classes.includes('t-date-picker__cell--disabled')
        assert.deepEqual(hovered.filter(unchanged).map((cell) => cell.fill), resting.filter(unchanged).map((cell) => cell.fill), 'Hover changed an unhovered, selected, or disabled cell fill')
        const preview = hovered.filter((cell) => cell.classes.includes('t-date-picker__cell--hover-highlight'))
        if (date === '8') {
          assert.ok(hoveredDay.classes.includes('t-date-picker__cell--disabled'))
          assert.equal(preview.length, 0, 'A disabled future date must not preview a range')
          await day.click()
          assert.deepEqual([await start.inputValue(), await end.inputValue()], range)
        } else {
          if (!hoveredDay.classes.includes('t-date-picker__cell--active')) {
            assert.equal(hoveredDay.outline, 'none', 'Pointer hover must not draw a focus-like outline')
            assert.equal(hoveredDay.fill, 'rgba(0, 0, 0, 0)', 'A range preview must not add another hover block')
            assert.equal(hoveredDay.color, 'rgb(0, 82, 217)', 'Hover text must use the brand color')
          }
          const overlap = preview.filter((cell) => cell.classes.includes('t-date-picker__cell--highlight'))
          assert.ok(overlap.length > 0, 'The test must overlap a preview and applied range')
          for (const cell of overlap) {
            assert.equal(cell.after, cell.before, `Day ${cell.day} changes the range color at the endpoint`)
            assert.notEqual(cell.after, 'rgba(0, 0, 0, 0)', 'The preview must bridge the endpoint with a solid color')
            assert.equal(cell.opacity, '1')
          }
        }
        assert.equal(requests.length, appliedRequestCount, 'Hover or a disabled click submitted a range')
        await panel.locator('.t-date-picker__header').hover()
        await delay(250)
        assert.deepEqual((await readCells()).map((cell) => cell.fill), resting.map((cell) => cell.fill), 'Leaving the calendar must restore the resting fills')
        await page.locator('.home-page-title').click()
        await panel.waitFor({ state: 'hidden' })
        assert.deepEqual([await start.inputValue(), await end.inputValue()], range)
      }
    }
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('calendar confirmation applies one range and canceled calendar edits keep it', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } })
  const requests = trackTrendRequests(page)
  await page.clock.install({ time: new Date('2026-10-06T12:00:00.123Z') })
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    await start.click()
    const panel = page.locator('.t-date-range-picker__panel-container:visible')
    const day = (text) => panel.locator('.t-date-picker__cell:not(.t-date-picker__cell--additional)').filter({ hasText: new RegExp(`^${text}$`) })
    assert.ok((await day('7').getAttribute('class')).includes('t-date-picker__cell--disabled'))
    await day('1').click()
    await end.click()
    await day('2').click()
    await panel.locator('.t-time-picker__panel-body-scroll').first().getByText('04', { exact: true }).click()
    await waitUntil(async() => (await end.inputValue()).includes(' 04:'), 'Time column selection did not update the draft')
    assert.equal(requests.length, overviewTrendCount, 'Calendar drafts must not fetch before confirmation')
    const selected = [await start.inputValue(), await end.inputValue()]
    assert.ok(selected[0].startsWith('2026-10-01 '), JSON.stringify(selected))
    assert.ok(selected[1].startsWith('2026-10-02 '), JSON.stringify(selected))
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 2)
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, selected))
    assert.equal(await panel.count(), 0, 'Confirm must finish editing and close the calendar')
    assert.ok(await end.evaluate((element) => element === document.activeElement), 'Confirm must return keyboard focus to the date input')

    await start.click()
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await waitUntil(async() => await panel.count() === 0, 'Confirming an unchanged range must also close the calendar')
    assert.equal(requests.length, overviewTrendCount * 2, 'Confirming the applied range must not fetch again')

    await start.fill('2025-08-01 01:02:03')
    await start.press('Tab')
    await end.press('Tab')
    await waitUntil(async() => await start.inputValue() === selected[0], 'Tabbing away after Confirm must discard unconfirmed input')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(await panel.count(), 0)
    assert.equal(requests.length, overviewTrendCount * 2)

    await start.click()
    await end.click()
    await day('3').click()
    const nextSelected = [await start.inputValue(), await end.inputValue()]
    assert.ok(nextSelected[1].startsWith('2026-10-03 '), JSON.stringify(nextSelected))
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await page.waitForLoadState('networkidle')
    assert.equal(requests.length, overviewTrendCount * 3, 'A new calendar range after Confirm must apply once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, nextSelected))
    assert.equal(await panel.count(), 0)

    await start.click()
    await day('4').click()
    await page.locator('.home-page-title').click()
    await waitUntil(async() => await start.inputValue() === nextSelected[0], 'Calendar cancellation did not restore the applied range')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], nextSelected)
    assert.equal(requests.length, overviewTrendCount * 3)
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('custom trend end days start at the visible start and reversed or future submits are rejected', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 900 }, timezoneId: 'UTC' })
  const requests = trackTrendRequests(page)
  await page.clock.install({ time: new Date('2026-10-06T12:30:20Z') })
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const panel = page.locator('.t-date-range-picker__panel-container:visible')
    const day = (text) => panel.locator('.t-date-picker__cell:not(.t-date-picker__cell--additional)').filter({ hasText: new RegExp(`^${text}$`) })
    const disabledDays = () => panel.locator('.t-date-picker__cell--disabled:not(.t-date-picker__cell--additional)').allTextContents()
    const column = (index) => panel.locator('.t-time-picker__panel-body-scroll').nth(index)
    const confirm = () => panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    const inputs = async() => [await start.inputValue(), await end.inputValue()]
    const focused = (input) => input.evaluate((element) => element === document.activeElement)
    const warning = (text) => page.locator('.t-message').filter({ hasText: text }).waitFor()
    const future = Array.from({ length: 25 }, (_, index) => String(index + 7))
    let applied = ['2026-10-02 10:00:00', '2026-10-04 12:00:00']
    await start.fill(applied[0])
    await end.fill(applied[1])
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    assert.deepEqual(await inputs(), applied)
    let count = requests.length

    await end.click()
    await panel.waitFor()
    await waitUntil(async() => (await disabledDays()).length === 26, 'End days before the start day must be disabled')
    assert.deepEqual(await disabledDays(), ['1', ...future])
    for (const [index, items] of [[0, 24], [1, 60], [2, 60]]) {
      assert.equal(await column(index).locator('.t-time-picker__panel-body-scroll-item').count(), items, 'Time columns must keep every item')
      assert.equal(await column(index).evaluate((element) => getComputedStyle(element).scrollbarWidth), 'none', 'Time columns must not show a native scrollbar')
    }
    for (const name of ['year', 'month']) {
      await panel.locator(`.t-date-picker__header-controller-${name}`).click()
      const list = panel.locator(`.t-date-picker__header-controller-${name}-popup > .t-popup__content`)
      await list.waitFor()
      assert.equal(await list.evaluate((element) => getComputedStyle(element).scrollbarWidth), 'none', `The ${name} list must not show a native scrollbar`)
      await panel.locator(`.t-date-picker__header-controller-${name}`).click()
      await list.waitFor({ state: 'hidden' })
    }
    await day('1').click()
    assert.deepEqual(await inputs(), applied, 'A disabled end day must not be selectable')
    await start.click()
    await waitUntil(async() => (await disabledDays()).length === 25, 'Start days must only exclude the future')
    assert.deepEqual(await disabledDays(), future)

    await day('5').click()
    await confirm()
    await waitUntil(async() => await end.inputValue() === '', 'The first Confirm of a start after the end must clear the end')
    assert.equal(await start.inputValue(), '2026-10-05 10:00:00')
    assert.ok(await focused(end), 'Focus must move to the cleared end')
    await waitUntil(async() => (await disabledDays()).length === 29, 'End days before the new start must be disabled')
    assert.deepEqual(await disabledDays(), ['1', '2', '3', '4', ...future])
    assert.equal(requests.length, count)
    await day('6').click()
    await confirm()
    await page.waitForLoadState('networkidle')
    applied = ['2026-10-05 10:00:00', '2026-10-06 12:00:00']
    assert.deepEqual(await inputs(), applied)
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], ['2026-10-05T10:00:00Z', '2026-10-06T12:00:00Z'])
    assert.equal(await panel.count(), 0)
    count = requests.length

    await end.click()
    await day('5').click()
    await column(0).getByText('09', { exact: true }).click()
    await waitUntil(async() => await end.inputValue() === '2026-10-05 09:00:00', 'The start day must stay selectable for the end')
    await confirm()
    await waitUntil(async() => await start.inputValue() === '', 'The first Confirm of a same-day reversed end must clear the start')
    await day('5').click()
    await confirm()
    await warning('End time must be after start time. The previous range has been restored.')
    assert.deepEqual(await inputs(), applied, 'A same-day reversed range must not be applied')
    assert.equal(requests.length, count)

    await end.fill(applied[0])
    await end.press('Enter')
    await warning('End time must be after start time. The previous range has been restored.')
    assert.deepEqual(await inputs(), applied, 'A zero-length range must not be applied')
    assert.equal(requests.length, count)

    await end.click()
    await panel.waitFor()
    assert.equal(await panel.locator('.t-is-disabled').count(), 0, 'Time columns must not disable items the wheel can still land on')
    await column(0).hover()
    await page.mouse.wheel(0, 100)
    await waitUntil(async() => await end.inputValue() > '2026-10-06 12:30:20', 'A wheel over future hours must select the hour it stops on')
    await confirm()
    await warning('End time cannot be in the future. The previous range has been restored.')
    assert.deepEqual(await inputs(), applied, 'A future end must not be applied')
    assert.equal(requests.length, count)
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('workload status labels stay concise while accessible help explains container evidence', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const statuses = ['waiting', 'success', 'not_ready', 'error', 'closed', 'failed', 'terminating', 'unknown']
  const details = {
    waiting: { containerState: 'Waiting', reason: 'ContainerCreating', ready: false, restartCount: 0, podPhase: 'Pending' },
    success: { containerState: 'Running', ready: true, restartCount: 0, podReady: 'True', podPhase: 'Running' },
    recovered: { containerState: 'Running', ready: true, restartCount: 3, podReady: 'False', lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
    not_ready: { containerState: 'Running', ready: false, restartCount: 0, podPhase: 'Running', podReady: 'False', podReadyReason: 'ContainersNotReady', podReadyMessage: 'worker is not ready' },
    error: { containerState: 'Waiting', reason: 'ImagePullBackOff', message: 'registry returned <unauthorized>\n'.repeat(100), ready: false, restartCount: 0 },
    crashloop: { containerState: 'Waiting', reason: 'CrashLoopBackOff', lastTerminationReason: 'Error', lastExitCode: 42, restartCount: 5, message: 'Back-off restarting failed container main in pod webui-demo-crashloop', podReadyReason: 'ContainersNotReady', podReadyMessage: 'containers with unready status: [main]' },
    closed: { containerState: 'Terminated', reason: 'Completed', exitCode: 0, restartCount: 0, podPhase: 'Succeeded' },
    failed: { containerState: 'Terminated', reason: 'Error', exitCode: 1, restartCount: 0, podPhase: 'Failed' },
    terminating: { containerState: 'Running', ready: true, restartCount: 0, podPhase: 'Running' },
    unknown: { podPhase: 'Unknown', podReady: 'Unknown' },
  }
  const workloads = [...statuses, 'crashloop', 'legacy', 'recovered'].map((code) => ({
    name: `worker-${code}`,
    appName: `pod-${code}`,
    podUid: `uid-${code}`,
    namespace: 'default',
    nodeName: 'node-1',
    nodeUid: 'node-1',
    status: code === 'legacy' ? 'failed' : code === 'recovered' ? 'success' : code === 'crashloop' ? 'error' : code,
    ...(code === 'legacy' ? {} : { statusDetail: details[code] }),
    deviceIds: ['gpu-1'],
    allocatedDevices: 1,
    allocatedCores: 100,
    allocatedMem: 1024,
    createTime: '2026-08-31T00:00:00Z',
  }))
  const fulfill = (route, payload) => fulfillWorkloadFixture(route, { code: 0, ...payload })
  const requestedStatuses = []
  await page.route(workloadListPattern, (route) => {
    const query = readWorkloadQuery(route)
    const status = query.filters.status
    if (!query.isInventoryRead) requestedStatuses.push(status)
    const items = status === 'abnormal'
      ? workloads.filter((item) => ['not_ready', 'error', 'failed', 'unknown'].includes(item.status))
      : status ? workloads.filter((item) => item.status === status) : workloads
    const statusCounts = { all: workloads.length }
    for (const [key, codes] of Object.entries({ waiting: ['waiting'], success: ['success'], abnormal: ['not_ready', 'error', 'failed', 'unknown'] })) {
      statusCounts[key] = workloads.filter((item) => codes.includes(item.status)).length
    }
    return fulfill(route, { items, statusCounts })
  })
  await page.route('**/api/v1/containers/*/*', (route) => {
    const [, rawPodUid = '', rawName = ''] = new URL(route.request().url()).pathname.match(/\/api\/v1\/containers\/([^/]+)\/([^/]+)$/) || []
    const workload = workloads.find((item) => item.name === decodeURIComponent(rawName) && item.podUid === decodeURIComponent(rawPodUid))
    assert.ok(workload, 'Unexpected workload details identity')
    return fulfill(route, workload)
  })

  try {
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-table [data-workload-status="not_ready"]').waitFor()
    assert.deepEqual(
      (await page.locator('.workload-table .workload-status__label').allTextContents()).map((value) => value.trim()),
      ['Starting', 'Running', 'Abnormal', 'Abnormal', 'Completed', 'Abnormal', 'Terminating', 'Abnormal', 'Abnormal', 'Abnormal']
    )
    // The recovered workload is on page two with the default ten-row page size.
    assert.equal(await page.locator('.workload-table .workload-status .metric-help').count(), 8)
    const assertRunningAppearance = async(status, expectedTextColor) => {
      const appearance = await status.evaluate((element) => {
        const icon = element.querySelector('.workload-status__icon')
        const use = icon?.querySelector('use')
        const box = icon?.getBoundingClientRect()
        return {
          icon: use?.getAttribute('href') || use?.getAttribute('xlink:href'),
          size: [box?.width, box?.height],
          textColor: getComputedStyle(element.querySelector('.workload-status__label')).color,
        }
      })
      assert.deepEqual(appearance, {
        icon: '#icon-status-schedulable', size: [16, 16], textColor: expectedTextColor,
      })
    }
    const healthyStatus = page.locator('.workload-table [data-workload-status="success"]').first()
    await assertRunningAppearance(healthyStatus, 'rgb(0, 0, 0)')
    assert.equal(await healthyStatus.locator('.metric-help').count(), 0)
    assert.equal(await page.locator('.workload-table [data-workload-status="closed"] .metric-help').count(), 0)
    for (const code of ['not_ready', 'error', 'failed', 'unknown']) {
      const icon = page.locator(`.workload-table [data-workload-status="${code}"] .workload-status__icon use`).first()
      assert.equal(await icon.evaluate((element) => element.getAttribute('href') || element.getAttribute('xlink:href')), '#icon-status-unschedulable')
    }

    const help = page.locator('.workload-table [data-workload-status="not_ready"] .metric-help')
    const tooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'Started, but not ready yet.' }).last()
    await help.hover()
    await tooltip.waitFor({ state: 'visible' })
    assert.equal((await tooltip.textContent()).trim(), 'Started, but not ready yet.')
    assert.equal(await tooltip.evaluate((element) => getComputedStyle(element).whiteSpace), 'pre-line')
    assert.ok((await tooltip.boundingBox()).width <= 320)
    await help.focus()
    await help.press('Escape')
    await tooltip.waitFor({ state: 'hidden' })
    await page.mouse.move(0, 0)
    await page.getByPlaceholder('Name or namespace').focus()
    await help.focus()
    await tooltip.waitFor({ state: 'visible' })
    await help.press('Escape')
    await tooltip.waitFor({ state: 'hidden' })

    const imageErrorHelp = page.locator('.workload-table [data-workload-status="error"] .metric-help').first()
    await imageErrorHelp.focus()
    const errorTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'Image pull failed; retrying.' }).last()
    await errorTooltip.waitFor({ state: 'visible' })
    assert.equal((await errorTooltip.textContent()).trim(), 'Image pull failed; retrying.')
    assert.equal(await errorTooltip.locator('unauthorized').count(), 0)
    assert.ok((await errorTooltip.boundingBox()).height <= 80)
    await imageErrorHelp.press('Escape')

    const crashHelp = page.locator('.workload-table [data-workload-status="error"] .metric-help').nth(1)
    await crashHelp.focus()
    const crashTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'The program keeps exiting; retrying.' }).last()
    await crashTooltip.waitFor({ state: 'visible' })
    assert.equal((await crashTooltip.textContent()).trim(), 'The program keeps exiting; retrying.\nLast exit code: 42\nRestart count: 5')
    assert.ok((await crashTooltip.boundingBox()).height <= 120)
    await crashHelp.press('Escape')

    const statusTabs = page.getByRole('group', { name: 'Status', exact: true })
    const tabLabels = async() => (await statusTabs.getByRole('button').allTextContents()).map((label) => label.replace(/\s+/g, ' ').trim())
    await waitUntil(async() => (await tabLabels()).at(-1) === 'Abnormal 6', 'Status tabs did not show the four lifecycle filters with counts')
    assert.deepEqual(await tabLabels(), ['All 11', 'Pending 0', 'Starting 1', 'Running 2', 'Abnormal 6'])
    assert.equal(await statusTabs.getByRole('button', { name: /^All/ }).getAttribute('aria-pressed'), 'true')
    await statusTabs.getByRole('button', { name: /^Abnormal/ }).click()
    await waitUntil(async() => await page.locator('.workload-table .workload-status').count() === 6, 'Abnormal group did not include all error, failed, not-ready and unconfirmed containers')
    assert.equal(requestedStatuses.at(-1), 'abnormal')
    assert.deepEqual(await page.locator('.workload-table .workload-status').evaluateAll((elements) => elements.map((element) => element.dataset.workloadStatus)), ['not_ready', 'error', 'failed', 'unknown', 'error', 'failed'])

    for (const [label, filter, codes] of [
      ['Starting', 'waiting', ['waiting']],
      ['Running', 'success', ['success', 'success']],
      ['All', undefined, workloads.slice(0, 10).map((item) => item.status)],
    ]) {
      await statusTabs.getByRole('button', { name: new RegExp(`^${label}\\b`) }).click()
      assert.equal(await statusTabs.getByRole('button', { name: new RegExp(`^${label}\\b`) }).getAttribute('aria-pressed'), 'true')
      await waitUntil(async() => await page.locator('.workload-table .workload-status').count() === codes.length, `${label} filter returned unexpected workloads`)
      assert.equal(requestedStatuses.at(-1), filter)
      assert.deepEqual(await page.locator('.workload-table .workload-status').evaluateAll((elements) => elements.map((element) => element.dataset.workloadStatus)), codes)
    }

    // Opening a workload and returning keeps the selected status tab.
    await statusTabs.getByRole('button', { name: /^Running/ }).click()
    await waitUntil(() => new URL(page.url()).searchParams.get('status') === 'success', 'The selected status was not kept in the address')
    await page.locator('.workload-table').getByRole('link', { name: 'pod-success / worker-success', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/uid-success/containers/worker-success'))
    const requestsBeforeReturn = requestedStatuses.length
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await statusTabs.getByRole('button', { name: /^Running/ }).getAttribute('aria-pressed') === 'true', 'Returning from a workload reset the status tab')
    await waitUntil(() => requestedStatuses.slice(requestsBeforeReturn).includes('success'), 'The restored status was not requested')
    await waitUntil(async() => await page.locator('.workload-table .workload-status').count() === 2, 'The restored status did not filter the table')

    await page.goto(
      `${target}${basePath}workloads/uid-success/containers/worker-success`,
      { waitUntil: 'domcontentloaded' }
    )
    const headerStatus = page.locator('.layout-header-title-run-state .workload-status')
    await headerStatus.waitFor()
    assert.equal((await headerStatus.locator('.workload-status__label').textContent()).trim(), 'Running')
    await assertRunningAppearance(headerStatus, 'rgb(50, 69, 88)')
    assert.equal(await headerStatus.locator('.metric-help').count(), 0)

    await page.goto(
      `${target}${basePath}workloads/uid-recovered/containers/worker-recovered`,
      { waitUntil: 'domcontentloaded' }
    )
    await headerStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const recoveredTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'This container is ready, but the overall Pod is not ready.' }).last()
    await recoveredTooltip.waitFor({ state: 'visible' })
    assert.equal((await recoveredTooltip.textContent()).trim(), 'This container is ready, but the overall Pod is not ready.\nLast exit code: 137\nRestart count: 3')

    await page.goto(
      `${target}${basePath}workloads/uid-legacy/containers/worker-legacy`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.layout-header-title-run-state [data-workload-status="failed"]').waitFor()
    await page.locator('.layout-header-title-run-state .metric-help').focus()
    await page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'Reported as Abnormal; no further details.' })
      .last().waitFor({ state: 'visible' })
  } finally {
    await page.close()
  }
}, { timeout: 60_000 })

test('distribution legends keep each name and its count on one line', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
  const legends = {
    'count by (device_type)': [['NVIDIA-A100-SXM4-80GB', 59], ['Ascend910B3', 42], ['NVIDIA-H100-SXM5-80GB', 24], ['DCU', 12345]],
    'count by (provider)': [['Ascend', 13], ['NVIDIA', 11], ['Hygon', 2], ['Metax', 1]],
  }
  const devices = legends['count by (device_type)'].flatMap(([type, count]) =>
    Array.from({ length: Math.min(count, 125) }, (_, index) => ({
      type, uuid: type + index, nodeName: 'worker', nodeUid: 'node-uid', vendor: 'NVIDIA', health: true,
      coreUsed: 0, coreTotal: 100, memoryUsed: 0, memoryTotal: 100,
    })))
  await routePhysicalFixture(page, devices)
  await page.route('**/api/v1/devices', route => route.fulfill({ json: { list: devices } }))
  const legendNodes = legends['count by (provider)'].flatMap(([provider, count]) =>
    Array.from({ length: count }, (_, index) => ({
      name: `${provider.toLowerCase()}-node-${index}`,
      uid: `${provider.toLowerCase()}-${index}`,
      providers: [provider],
      isReady: true,
      isSchedulable: true,
      coreAllocationPercent: Math.max(0, 100 - index),
      computeUtilizationPercent: 40,
      memoryAllocationPercent: 50,
      memoryUsagePercent: 25,
    })))
  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', legendNodes) }))
  const legendRows = () => page.locator('.nodeCard-legend li').evaluateAll((items) => items.map((item) => {
    const text = item.querySelector('.ellipsis-text')
    const range = document.createRange()
    range.selectNodeContents(text)
    const name = text.getBoundingClientRect()
    const row = item.getBoundingClientRect()
    const count = item.querySelector('.legend-count')
    const countBox = count.getBoundingClientRect()
    return {
      name: text.textContent.trim(),
      nameHeight: name.height,
      height: row.height,
      sameLine: Math.abs(name.top + name.bottom - countBox.top - countBox.bottom) < 2,
      countInside: countBox.left >= row.left - 0.5 && countBox.right <= row.right + 0.5,
      countInset: row.right - countBox.right,
      countWhole: count.scrollWidth <= count.clientWidth,
      cut: range.getBoundingClientRect().width - name.width > 0.001,
      focusable: text.getAttribute('tabindex') === '0',
    }
  }))

  try {
    for (const path of ['accelerators', 'nodes']) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'domcontentloaded' })
      // 1334 puts two English Top5 titles of different lengths on either side of the width that fits a title and its switch.
      for (const [width, height] of [[1280, 800], [1334, 768], [1512, 982], [1024, 768]]) {
        await page.setViewportSize({ width, height })
        await page.locator('.nodeCard-legend li').nth(3).waitFor()
        // Only a name the browser cuts takes focus; the check follows the resize.
        await waitUntil(
          async() => (await legendRows()).every((row) => row.cut === row.focusable),
          `${path} ${width}: focus does not follow which names are cut`
        )
        const rows = await legendRows()
        for (const row of rows) {
          assert.ok(row.nameHeight <= 18.5 && row.height <= 28 && row.sameLine && row.countInside && row.countWhole, `${path} ${width}: ${JSON.stringify(row)}`)
        }
        const insets = rows.map((row) => row.countInset)
        assert.ok(Math.max(...insets) - Math.min(...insets) < 0.5, `${path} ${width}: counts do not share a right edge`)
        await page.locator('.preview .tab-top-item').nth(1).waitFor()
        const cards = await page.locator('.preview > li').evaluateAll((items) => items.map((item) => ({
          top: Math.round(item.getBoundingClientRect().top),
          header: item.querySelector('.tab-top-switch')?.closest('.home-block-header').getBoundingClientRect().height,
          switchTop: item.querySelector('.tab-top-switch')?.getBoundingClientRect().top,
          firstItemTop: item.querySelector('.tab-top-item')?.getBoundingClientRect().top,
        })))
        if (width === 1512) {
          assert.equal(new Set(cards.map((card) => card.top)).size, 1, `${path} ${width}: the distribution and Top5 cards wrapped`)
        }
        const [, firstTop5, secondTop5] = cards
        if (firstTop5.top === secondTop5.top) {
          assert.ok(
            firstTop5.header === secondTop5.header &&
              Math.abs(firstTop5.switchTop - secondTop5.switchTop) < 0.5 &&
              Math.abs(firstTop5.firstItemTop - secondTop5.firstItemTop) < 0.5,
            `${path} ${width}: Top5 headers side by side differ ${JSON.stringify(cards)}`
          )
        }
      }
    }
  } finally {
    await page.close()
  }
})

test('unconfigured accelerator allocation rates stay unavailable', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  const device = (uuid, fields) => ({
    uuid, type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true,
    coreTotal: 100, coreUsed: 0, coreUsedKnown: true, memoryTotal: 24576, memoryUsed: 0, vgpuTotal: 10, vgpuUsed: 0,
    ...fields,
  })
  const devices = [
    device('unc-idle', { type: 'Ascend910', unconfigured: true, memoryTotal: 32768 }),
    device('unc-used', { type: 'Ascend910', unconfigured: true, memoryTotal: 32768, coreUsed: 30, memoryUsed: 8192, vgpuUsed: 1 }),
    device('cfg-idle', {}),
    device('share-unk', { coreUsedKnown: false, memoryUsed: 4096, vgpuUsed: 1 }),
    // The API does not send isExternal today; this guards the existing frontend branch only.
    device('external', { isExternal: true }),
  ]
  await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { code: 0, list: devices, total: devices.length } }))
  await routePhysicalFixture(page, devices)
  const rateCells = (uuid) => page.locator('.accelerator-table').evaluate((table, uuid) => {
    const headers = [...table.querySelectorAll('thead th')].map((th) => th.textContent.trim())
    const row = [...table.querySelectorAll('tbody tr')].find((tr) => tr.textContent.includes(uuid))
    const cell = (title) => row?.querySelectorAll('td')[headers.indexOf(title)]
    const read = (td) => ({ text: td?.textContent.trim(), ring: Boolean(td?.querySelector('.t-progress')) })
    return { compute: read(cell('Compute Allocation')), memory: read(cell('Memory Allocation')) }
  }, uuid)

  try {
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    await page.locator('.accelerator-table tbody tr', { hasText: 'external' }).waitFor()
    const notCounted = { text: '--', ring: false }
    // An unconfigured device has no schedulable capacity, so neither rate reads as a real 0%.
    assert.deepEqual(await rateCells('unc-idle'), { compute: notCounted, memory: notCounted })
    assert.deepEqual(await rateCells('unc-used'), { compute: notCounted, memory: notCounted })
    // A configured device with nothing allocated keeps its real zero.
    assert.deepEqual(await rateCells('cfg-idle'), { compute: { text: '0%', ring: true }, memory: { text: '0%', ring: true } })
    // An unknown compute share hides only the compute rate.
    assert.deepEqual(await rateCells('share-unk'), { compute: notCounted, memory: { text: '16.67%', ring: true } })
    assert.deepEqual(await rateCells('external'), { compute: notCounted, memory: notCounted })
  } finally {
    await page.close()
  }
})

test('overview links GPU sections to the default accelerator list and model rows to a filtered list', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  try {
    await page.goto(target + deepRoute)
    for (const [section, label] of [
      ['.home-gpu-metrics', 'View all GPU resources'],
      ['.model-summary', 'View all GPUs across models'],
    ]) {
      const header = page.locator(section + ' .home-block-header')
      const all = header.getByRole('link', { name: label, exact: true })
      assert.equal(await all.innerText(), 'All')
      assert.equal(await all.getAttribute('href'), basePath + 'accelerators')
      await all.click()
      await page.waitForURL(url => url.pathname + url.search === basePath + 'accelerators')
      await page.goBack()
    }
    for (const [resource, suffix, label] of [
      ['nodes', 'nodes', 'View all nodes'],
      ['gpus', 'accelerators', 'View all GPUs'],
      ['workloads', 'workloads', 'View all workloads'],
    ]) {
      await page.locator(`[role="tab"][id$="-${resource}"]`).click()
      const all = page.getByRole('tabpanel').getByRole('link', { name: label, exact: true })
      assert.equal(await all.innerText(), 'All')
      assert.equal(await all.getAttribute('href'), basePath + suffix)
      await all.click()
      await page.waitForURL(url => url.pathname + url.search === basePath + suffix)
      await page.goBack()
    }
    const model = page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true })
    await model.click()
    await page.waitForURL(url => url.pathname === basePath + 'accelerators' &&
      !url.searchParams.has('scope') && url.searchParams.get('type') === 'NVIDIA')
  } finally {
    await page.close()
  }
})

test('overview details fetch verified device links on demand and keep missing readings separate', async() => {
  const target = await startWebEntry({})
  const page = await browser.newPage({ locale: 'en-US' })
  let lists = 0
  const node = { name: 'training-prod-h100-sxm5-80gb-us-central1-a-worker-00000001', uid: 'worker-uid', ready: true, schedulable: true, physicalDevices: 8 }
  const devices = Array.from({ length: 8 }, (_, i) => ({
    node: node.name, provider: 'NVIDIA', deviceId: `gpu-${i}`, model: 'A100', healthy: i > 0,
    utilizationRatio: 0, memoryUsageRatio: i === 0 ? null : 0.5
  }))
  await page.route('**/api/v1/overview/inventory', route => route.fulfill({ json: {
    nodes: [node], devices, nodeCoverage: coverageFixture('node', 1), deviceCoverage: coverageFixture('device', 8)
  } }))
  await page.route('**/api/v1/devices', route => {
    lists++
    return route.fulfill({ json: { list: devices.map(d => ({
      nodeName: node.name, nodeUid: node.uid, uuid: d.deviceId, vendor: d.provider
    })) } })
  })
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const distribution = page.locator('.gpu-distribution')
    const compute = distribution.locator('.metric-cell').first()
    const memory = distribution.locator('.metric-cell').nth(1)
    assert.equal(await compute.locator('.dot-chart button').count(), 1)
    assert.match(await compute.innerText(), /8 GPUs/)
    assert.match(await memory.innerText(), /1 GPU without data/)
    assert.equal(lists, 0, 'Aggregates must not read the legacy list to paint')
    await compute.locator('.dot-chart button').click()
    const details = distribution.locator('.device-list')
    await details.getByRole('link', { name: 'gpu-0', exact: true }).waitFor()
    assert.equal(await details.getByRole('link', { name: node.name, exact: true }).count(), 1)
    assert.equal(await details.getByRole('link', { name: /^gpu-/ }).count(), 8)
    assert.equal(lists, 1)
    await page.locator('.home-page-title > span').click()
    await details.waitFor({ state: 'detached' })
    await page.setViewportSize({ width: 320, height: 568 })
    const trigger = page.locator('.issues-trigger')
    const bounds = await trigger.boundingBox()
    assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= 320, 'The issue trigger must fit before clicking or scrolling')
    await trigger.click()
    const issues = page.getByRole('dialog')
    await issues.getByRole('link', { name: node.name, exact: true }).waitFor()
    assert.match(await issues.innerText(), /1.*GPU/i)
    await page.keyboard.press('Escape')
    await issues.waitFor({ state: 'hidden' })
    await trigger.click()
    await issues.getByRole('link', { name: node.name, exact: true }).waitFor()
    assert.ok(await issues.evaluate(el => el === document.activeElement), 'Reopening during dismissal must restore the dialog and focus')
    await issues.getByRole('link', { name: node.name, exact: true }).hover()
    const hint = page.getByRole('tooltip').filter({ hasText: node.name })
    await hint.waitFor()
    await waitUntil(() => hint.evaluate(el => {
      const box = el.getBoundingClientRect()
      return box.left >= 0 && box.right <= innerWidth &&
        box.top >= 0 && box.bottom <= innerHeight &&
        el.contains(document.elementFromPoint(box.right - 6, box.bottom - 6))
    }), 'The full name must be visible above the dialog and fit the narrow viewport')
  } finally {
    await page.close()
  }
})

test('overview retains keyboard focus when a refresh removes a reading or an incident', async() => {
  const target = await startWebEntry({})
  const page = await browser.newPage({ locale: 'en-US' })
  const nodes = ['worker-a', 'worker-b'].map(name => ({ name, uid: name + '-uid', ready: true, schedulable: true }))
  const devices = nodes.map((node, i) => ({
    node: node.name, provider: 'NVIDIA', deviceId: 'gpu-' + i, model: 'A100',
    healthy: false, utilizationRatio: i === 0 ? 0.25 : 0.75, memoryUsageRatio: 0.42,
  }))
  const inventoryPath = '**/api/v1/overview/inventory'
  await page.route(inventoryPath, route => route.fulfill({ json: {
    nodes, devices, nodeCoverage: coverageFixture('node', 2), deviceCoverage: coverageFixture('device', 2),
  } }))
  async function refresh() {
    await Promise.all([
      page.waitForResponse(inventoryPath),
      page.evaluate(() => document.dispatchEvent(new Event('visibilitychange'))),
    ])
  }
  const focused = locator => locator.evaluate(el => el === document.activeElement)
  try {
    await page.goto(target + deepRoute)
    const compute = page.locator('.metric-cell').first()
    const reading = percent => compute.getByRole('button', { name: new RegExp(percent + '%') })
    const details = page.locator('.device-list')
    await reading(25).press('Enter')
    assert.ok(await focused(details.getByRole('heading')))
    devices[0].utilizationRatio = 0.26
    await refresh()
    await details.waitFor({ state: 'detached' })
    assert.ok(await focused(reading(26)), 'Continue in the same model and metric')

    // A refresh with the keyboard already elsewhere must leave it there.
    await reading(26).press('Enter')
    const trigger = page.locator('.issues-trigger')
    await trigger.focus()
    devices[0].utilizationRatio = 0.27
    await refresh()
    await details.waitFor({ state: 'detached' })
    assert.ok(await focused(trigger))

    await trigger.press('Enter')
    const dialog = page.getByRole('dialog')
    const nodeLink = name => dialog.getByRole('link', { name, exact: true })
    await nodeLink('worker-a').focus()
    devices[0].healthy = true
    await refresh()
    await nodeLink('worker-a').waitFor({ state: 'detached' })
    assert.ok(await focused(nodeLink('worker-b')), 'Continue at the remaining incident')
    await page.keyboard.press('Escape')
    assert.ok(await focused(trigger))
  } finally {
    await page.close()
  }
})

test('overview issue status opens details only for unhealthy devices or unready nodes', async() => {
  const target = await startWebEntry({})
  const page = await browser.newPage({ locale: 'en-US' })
  const header = page.locator('.home-page-title')
  const trigger = header.getByRole('button')
  const healthy = header.locator('.issues-healthy')
  const dialog = page.getByRole('dialog')
  const inventoryPath = '**/api/v1/overview/inventory'
  const initialResponse = Promise.withResolvers()
  const node = { name: 'worker', uid: 'worker-uid', ready: true, schedulable: true }
  const gpu = { node: node.name, provider: 'NVIDIA', deviceId: 'gpu-1', model: 'A100', healthy: true }
  const snapshot = (nodes, devices, nodeComplete = true, deviceComplete = true) => ({
    nodes, devices,
    nodeCoverage: { ...coverageFixture('node', nodes.length), complete: nodeComplete },
    deviceCoverage: { ...coverageFixture('device', devices.length), complete: deviceComplete },
  })
  let reply = null
  let legacyReads = 0
  let pendingLookup
  await page.route(inventoryPath, async(route) => {
    await initialResponse.promise
    await route.fulfill(reply ? { json: reply } : { status: 503, json: {} })
  })
  await page.route('**/api/v1/devices', async route => {
    legacyReads++
    if (pendingLookup) await pendingLookup.promise
    await route.fulfill({ json: { code: 0, list: [{ uuid: gpu.deviceId, vendor: gpu.provider, nodeName: node.name, nodeUid: node.uid }] } })
  })
  async function nextSnapshot(next) {
    reply = next
    await Promise.all([page.waitForResponse(inventoryPath), page.clock.fastForward(30_000)])
    await page.waitForLoadState('networkidle')
  }
  async function checkStatic(text) {
    await header.getByText(text, { exact: true }).waitFor()
    assert.equal(await trigger.count(), 0)
    assert.equal(await healthy.count(), 0)
    assert.equal(await dialog.count(), 0)
  }
  const isFocused = locator => locator.evaluate(el => el === document.activeElement)
  async function checkHealthy(label) {
    await healthy.waitFor()
    assert.equal(await header.getByRole('img', { name: label, exact: true }).count(), 1)
    assert.equal(await trigger.count(), 0)
    const priorReads = legacyReads
    await healthy.focus()
    assert.ok(await isFocused(healthy))
    await healthy.press('Enter')
    await healthy.click()
    await page.waitForLoadState('networkidle')
    assert.equal(await dialog.count(), 0)
    assert.equal(legacyReads, priorReads, 'Checking healthy status must not fetch device details')
  }

  try {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    await checkStatic('Loading status')
    initialResponse.resolve()
    await checkStatic('Status unavailable')
    await page.waitForLoadState('networkidle')

    // Coverage gaps are not evidence of a node or device fault.
    for (const [nodeComplete, deviceComplete] of [
      [false, false],
      [false, true],
      [true, false],
    ]) {
      await nextSnapshot(snapshot([node], [gpu], nodeComplete, deviceComplete))
      await checkHealthy('No node or device issues detected')
    }
    await nextSnapshot(snapshot([node], [{ ...gpu, healthy: null }]))
    await checkHealthy('No node or device issues detected')
    await nextSnapshot(snapshot([node], [{ ...gpu, healthy: false }]))
    await trigger.getByText('1 node with issues', { exact: true }).waitFor()
    assert.equal(await dialog.count(), 0)
    await nextSnapshot(snapshot([], []))
    await trigger.waitFor({ state: 'detached' })
    assert.equal(await header.innerText(), await header.locator(':scope > span').first().innerText())
    assert.equal(await header.locator('[tabindex="0"], button').count(), 0)

    await nextSnapshot(snapshot([node], [gpu]))
    await checkHealthy('No node or device issues detected')
    // Both cards and their unready node constitute a single affected node.
    await nextSnapshot(snapshot([{ ...node, ready: false, schedulable: false }], [
      { ...gpu, healthy: false }, { ...gpu, deviceId: 'gpu-2', healthy: false },
    ], true, false))
    assert.equal(legacyReads, 0)
    assert.ok(await isFocused(trigger), 'Transfer focus from the healthy indicator to the incident trigger')
    const main = page.locator('.content-body')
    const headerY = (await header.boundingBox()).y
    const triggerY = (await trigger.boundingBox()).y
    await main.evaluate(el => { el.scrollTop = 240 })
    assert.ok(await main.evaluate(el => el.scrollTop > 0), 'The shared page body must scroll the overview')
    assert.equal((await header.boundingBox()).y, headerY)
    assert.equal((await trigger.boundingBox()).y, triggerY)
    await trigger.getByText('1 node with issues', { exact: true }).click()
    await dialog.waitFor()
    assert.doesNotMatch(await dialog.innerText(), /inventory incomplete/i)
    const nodeLink = dialog.getByRole('link', { name: 'worker', exact: true })
    await nodeLink.hover()
    await page.clock.runFor(500)
    assert.equal(await page.getByRole('tooltip').filter({ hasText: /^worker$/ }).count(), 0, 'A fully visible node name needs no tooltip')
    assert.match(await dialog.innerText(), /2 unhealthy GPUs/)
    await waitUntil(() => legacyReads > 0, 'Opening issue details should resolve device links')

    await dialog.locator('.issue-disclosure').click()
    const deviceLink = dialog.getByRole('link', { name: gpu.deviceId, exact: true })
    await deviceLink.waitFor()
    pendingLookup = Promise.withResolvers()
    const refreshing = page.waitForRequest('**/api/v1/devices')
    await page.clock.fastForward(30_000)
    await refreshing
    assert.ok(await deviceLink.isVisible(), 'A pending lookup must preserve the link for the same device')
    pendingLookup.resolve()
    await page.waitForLoadState('networkidle')

    // Poll while the dialog is still open; recovery closes the obsolete details.
    await nextSnapshot(snapshot([node], [gpu]))
    await dialog.waitFor({ state: 'hidden' })
    assert.ok(await isFocused(healthy), 'Return focus from the recovered incident to the healthy indicator')
    await checkHealthy('No node or device issues detected')
    await page.locator('.gpu-distribution').getByText('1 GPU without data').first().waitFor()
    await nextSnapshot(snapshot([{ ...node, schedulable: false }], [gpu]))
    await checkHealthy('No node or device issues detected')
    assert.equal(await page.getByRole('link', { name: 'Temporarily Unschedulable: 1', exact: true }).count(), 1,
      'Paused scheduling remains in the node summary, without becoming an incident')
    await nextSnapshot(snapshot([], []))
    assert.ok(await header.evaluate(el => el.contains(document.activeElement)), 'Retain focus at the title when the trigger disappears')

    reply = snapshot([node], [gpu])
    await page.context().addCookies([{ name: 'language', value: 'zh', url: target }])
    await page.reload({ waitUntil: 'networkidle' })
    await checkHealthy('未发现节点与设备异常')
  } finally {
    pendingLookup?.resolve()
    initialResponse.resolve()
    await page.close()
  }
})

test('overview workload count matches the workload list total', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  const containerQueries = []
  let legacyContainerRequests = 0
  let reply = 'empty'
  const respond = (route) => {
    if (reply === 'failed') return route.fulfill({ status: 500, json: { code: 500, message: 'injected failure' } })
    if (reply === 'empty') return route.fulfill({ json: { code: 0, items: [], total: 0, statusCounts: {} } })
    if (reply === 'no total') return route.fulfill({ json: { code: 0, items: [row] } })
    // One row on the page, while the list counts 68 across all pages.
    return route.fulfill({
      json: { code: 0, items: [row], total: 68, statusCounts: { all: 68, pending: 6, success: 60, abnormal: 2 } },
    })
  }
  await page.route('**/api/vgpu/v1/containers**', (route) => {
    legacyContainerRequests += 1
    const items = Array.from({ length: 62 }, (_, index) => ({ name: `worker-${index}`, podUid: `pod-${index}`, namespace: 'default' }))
    return route.fulfill({ json: { code: 0, items, total: items.length } })
  })
  const row = workloadGroupFixture({ uid: 'dep-1', name: 'worker' })
  await page.route(workloadGroupListPattern, (route) => {
    const url = new URL(route.request().url())
    if (!url.searchParams.get('sort')) {
      containerQueries.push(Object.fromEntries(url.searchParams))
    }
    return respond(route)
  })
  const workloadTab = page.locator('[role="tab"][id$="-workloads"]')
  const cardCount = () => workloadTab.locator('.resource-tab__count').innerText()

  try {
    await page.goto(`${target}${basePath}overview`, { waitUntil: 'domcontentloaded' })
    assert.equal(await cardCount(), '0', 'An empty list is a real zero')

    reply = 'no total'
    await page.reload({ waitUntil: 'domcontentloaded' })
    assert.equal(await cardCount(), '—', 'A reply without a total must not read as a number')

    reply = 'counted'
    containerQueries.length = 0
    legacyContainerRequests = 0
    await page.reload({ waitUntil: 'domcontentloaded' })
    assert.equal(await cardCount(), '68')
    assert.deepEqual(containerQueries, [{ page: '1', page_size: '1' }])
    assert.equal(legacyContainerRequests, 0, 'The overview must not read the legacy container endpoint')

    await workloadTab.click()
    const panel = page.getByRole('tabpanel')
    assert.deepEqual(await panel.locator('.resource-status__count').allTextContents(), ['60', '2', '6'])
    await panel.getByRole('link', { name: 'View all workloads', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads'))
    const listTotal = page.locator('.table-plus-pagination-total')
    await listTotal.waitFor()
    await waitUntil(async() => /\b68\b/.test(await listTotal.textContent()), 'The workload list behind the card counts the same total')
    assert.match(await listTotal.textContent(), /\b68\b/, 'The list behind the card counts the same total')

    reply = 'failed'
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname.endsWith('/overview'))
    assert.equal(await cardCount(), '—', 'A failed total must not read as a number')
  } finally {
    await page.close()
  }
})

test('resource names navigate while decorative table icons do not', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, {
      items: [{
        name: 'worker', appName: 'job-1', podUid: 'pod-icon', namespace: 'default', nodeName: 'node-1',
        status: 'success', deviceIds: ['gpu-1'], allocatedCores: 10, allocatedMem: 256,
      }, {
        name: 'unidentified', appName: 'unidentified', namespace: 'default', status: 'success',
      }],
      total: 2,
  }))
  const cases = [
    {
      path: 'nodes',
      icon: '.node-table .node-name-icon-card',
      name: 'node-1',
      detail: 'nodes/node-1?nodeName=node-1',
    },
    {
      path: 'accelerators',
      icon: '.accelerator-table .card-id-cell-icon',
      name: 'gpu-1',
      detail: 'accelerators/gpu-1?nodeUid=node-1',
    },
    {
      path: 'workloads',
      icon: '.workload-table .task-name-icon-card',
      name: 'job-1',
      detail: 'workloads/dep-1',
    },
    {
      path: 'workloads?view=containers',
      icon: '.workload-table .task-name-icon-card',
      name: 'job-1 / worker',
      detail: 'workloads/pod-icon/containers/worker',
    },
  ]

  try {
    for (const entry of cases) {
      const listURL = `${target}${basePath}${entry.path}`
      await page.goto(listURL, { waitUntil: 'domcontentloaded' })
      const icon = page.locator(entry.icon).first()
      await icon.waitFor()
      await icon.click()
      await delay(100)
      assert.equal(page.url(), listURL, `${entry.path}: a decorative icon navigated`)
      assert.notEqual(await icon.evaluate((element) => getComputedStyle(element).cursor), 'pointer')
      const cell = icon.locator('..')
      assert.equal(await cell.evaluate((element) => getComputedStyle(element).columnGap), '10px')
      const name = cell.getByRole('link', { name: entry.name, exact: true })
      assert.equal(await name.getAttribute('href'), basePath + entry.detail)
      assert.ok(await name.evaluate((element) => parseFloat(getComputedStyle(element, '::after').width) > 0))
      if (entry.path === 'workloads?view=containers') {
        const plainName = page.locator('.workload-identity-primary').filter({ hasText: 'unidentified' })
        assert.equal(await plainName.evaluate((element) => element.tagName), 'SPAN')
        assert.equal(await plainName.evaluate((element) => getComputedStyle(element, '::after').content), 'none')
      }
      await name.focus()
      await name.press('Enter')
      await page.waitForURL(`${target}${basePath}${entry.detail}`)
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    }
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

test('earlier addresses redirect to the renamed routes', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const cases = [
    ['', 'overview'],
    ['admin/vgpu', 'nodes'],
    ['admin/vgpu/monitor/overview', 'overview'],
    ['admin/vgpu/node/admin?schedulingEligibility=unschedulable', 'nodes?schedulingEligibility=unschedulable'],
    ['admin/vgpu/node/admin/node-1?nodeName=node-1', 'nodes/node-1?nodeName=node-1'],
    ['admin/vgpu/card/admin?type=NVIDIA', 'accelerators?type=NVIDIA'],
    ['admin/vgpu/card/admin/gpu-1', 'accelerators/gpu-1'],
    ['admin/vgpu/task/admin?status=pending', 'workloads?status=pending'],
    ['admin/vgpu/task/admin/detail?name=worker&podUid=pod-icon', 'workloads/pod-icon/containers/worker'],
    ['admin/vgpu/task/admin/detail?name=worker', 'workloads'],
  ]
  try {
    for (const [from, to] of cases) {
      await page.goto(`${target}${basePath}${from}`, { waitUntil: 'domcontentloaded' })
      await page.waitForURL((url) => url.href === `${target}${basePath}${to}`)
      await page.locator('.side-link[aria-current="page"]').waitFor()
    }
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

test('one workload table combines pending requests and allocations with shared filters and pagination', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  const makePod = (index) => ({
    name: `pending-${String(index).padStart(2, '0')}`, namespace: 'research', uid: `pending-uid-${index}`,
    createdAt: '2026-09-12T00:00:00Z', schedulerName: 'hami-scheduler', nodeName: '',
    stage: 'waiting', reasonCodes: ['CardInsufficientMemory'], reasonSource: 'hami',
    condition: { status: 'False', reason: 'Unschedulable', message: '1/1 CardInsufficientMemory <b>resource feedback</b>', transitionAt: '2026-09-12T00:00:00Z' },
    requests: [{ container: 'main', containerKind: 'regular', resources: [
      { name: 'nvidia.com/gpu', value: '1', kind: 'count', unit: '' },
      { name: 'nvidia.com/gpucores', value: '1', kind: 'core', unit: '%' },
      { name: 'nvidia.com/gpumem', value: '32768', kind: 'memory', unit: 'MiB' },
    ] }], gates: [], constraints: [], allocatedContainers: [], preallocated: false,
  })
  const pods = Array.from({ length: 23 }, (_, index) => makePod(index))
  pods[1].reasonCodes = ['NodeAffinity']
  pods[1].reasonSource = 'kubernetes'
  pods[2].stage = 'gated'
  pods[2].reasonCodes = ['SchedulingGated']
  pods[2].gates = ['example.com/controller-hold']
  pods[3].schedulerName = 'other-scheduler'
  pods[3].reasonCodes = ['NoFeedback']
  pods[3].condition = null
  const listQueries = []
  let detailRequests = 0
  let detailMode = 'forbidden'
  let releaseDetail
  const firstDetail = new Promise((resolve) => { releaseDetail = resolve })
  const reply = (route, payload, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(payload) })
  const allocatedRow = { name: 'main', appName: 'already-bound', podUid: 'bound-uid', namespace: 'research', nodeName: 'node-1', status: 'error', deviceIds: ['gpu-1'], allocatedCores: 1, allocatedMem: 64 }
  await page.route(workloadListPattern, (route) => {
    const query = readWorkloadQuery(route)
    if (!query.isInventoryRead) listQueries.push(query)
    const rows = [allocatedRow, ...pods.map(pendingWorkloadFixture)]
    if (detailMode === 'bound') rows[1] = { ...allocatedRow, appName: pods[0].name, podUid: pods[0].uid, status: 'waiting' }
    const filters = query.filters || {}
    const filtered = rows.filter((row) => (!filters.keyword || row.appName.includes(filters.keyword) || row.name.includes(filters.keyword))
      && (!filters.status || row.status === filters.status)
      && (!filters.nodeName || row.nodeName === filters.nodeName))
    return fulfillWorkloadFixture(route, { items: filtered })
  })
  await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
    detailRequests += 1
    const parsed = new URL(route.request().url())
    const [, rawNamespace = '', rawName = ''] = parsed.pathname.match(/\/api\/v1\/scheduling\/pods\/([^/]+)\/([^/]+)$/) || []
    const query = parsed.searchParams
    assert.equal(query.get('uid'), pods[0].uid)
    assert.equal(decodeURIComponent(rawNamespace), 'research')
    assert.equal(decodeURIComponent(rawName), pods[0].name)
    if (detailRequests === 1) await firstDetail
    if (detailMode === 'recreated') return reply(route, { reason: 'POD_RECREATED', message: 'Pod was recreated' }, 409)
    if (detailMode === 'gone') return reply(route, { reason: 'POD_NOT_FOUND', message: 'Pod was deleted' }, 404)
    return reply(route, {
      pod: detailMode === 'bound' ? { ...pods[0], nodeName: 'node-1', stage: 'bound', reasonCodes: [], allocatedContainers: ['main'] } : pods[0],
      events: detailMode === 'bound' ? [{ uid: 'old-event', reason: 'FilteringFailed', type: 'Warning', source: 'hami-scheduler', message: 'Historical CardInsufficientMemory <b>literal evidence</b>', lastObservedAt: '2026-09-12T00:00:00Z', count: 17 }] : [],
      eventStatus: detailMode === 'bound' ? 'available' : 'forbidden',
      eventsIncomplete: false, eventsFetchedAt: '2026-09-12T01:00:00Z',
    })
  })
  try {
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
    const table = page.locator('.workload-table')
    await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor()
    const pendingEntry = table.getByRole('button', { name: 'pending-00 / main', exact: true })
    await pendingEntry.waitFor()
    assert.equal(await page.getByRole('tab').count(), 0, 'Lifecycle states must not split into separate views')
    assert.equal(await page.locator('.table-toolbar').count(), 1)
    assert.equal(await table.getByText('only-preallocated', { exact: true }).count(), 0)
    assert.equal(await page.locator('.task-admin-top-wrap').isVisible(), true)
    assert.equal(await table.locator('tbody tr').count(), 10)
    const rowHeights = await table.locator('tbody tr').evaluateAll((rows) => rows.map((row) => row.getBoundingClientRect().height))
    assert.ok(Math.max(...rowHeights) - Math.min(...rowHeights) < 1, `Mixed lifecycle rows have different heights: ${rowHeights}`)
    const pendingRow = table.locator('tbody tr').filter({ has: page.getByRole('button', { name: 'pending-00 / main', exact: true }) })
    assert.match(await pendingRow.innerText(), /Pending/)
    const resourceValues = await pendingRow.locator('.task-gpu-cell-info > span').allTextContents()
    assert.deepEqual(resourceValues, ['1', '0.01', '32 GiB'])
    assert.doesNotMatch(await pendingRow.locator('.task-gpu-cell').innerText(), /Request|Allocated|Compute|Memory|GPU/)
    const resourceRows = await table.locator('.task-gpu-cell').evaluateAll((cells) => cells.map((cell) => ({
      segments: cell.querySelectorAll('.task-gpu-cell-info > span').length,
      height: cell.getBoundingClientRect().height,
    })))
    assert.ok(resourceRows.every((cell) => cell.segments === 3 && cell.height === resourceRows[0].height))
    assert.equal(detailRequests, 0)
    await pendingRow.getByRole('button', { name: 'View workload status details' }).hover()
    const pendingTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'Insufficient allocatable GPU memory' }).last()
    await pendingTooltip.waitFor()
    assert.match(await pendingTooltip.innerText(), /Waiting for (less than a minute|\d+[mhd])/)
    assert.equal(detailRequests, 0, 'Hover or listing must not query Events')
    await page.getByRole('listitem').filter({ hasText: /^2$/ }).click()
    await table.getByRole('button', { name: 'pending-09 / main', exact: true }).waitFor()
    assert.ok(listQueries.some((query) => query.page === 2))
    const search = page.getByRole('textbox', { name: 'Name or namespace', exact: true })
    await search.fill('pending-00')
    await search.press('Enter')
    await pendingEntry.waitFor()
    assert.equal(await table.locator('tbody tr').count(), 1)
    assert.equal(listQueries.at(-1).page, 1, 'Applying a filter must reset the shared page')
    await search.fill('')
    await search.press('Enter')
    await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor()
    // This backend omits status counts, so the tabs show labels only.
    const statusTabs = page.getByRole('group', { name: 'Status', exact: true })
    assert.deepEqual((await statusTabs.getByRole('button').allTextContents()).map((label) => label.trim()), ['All', 'Pending', 'Starting', 'Running', 'Abnormal'])
    await statusTabs.getByRole('button', { name: 'Pending', exact: true }).click()
    await waitUntil(() => listQueries.at(-1)?.filters?.status === 'pending', 'The shared status filter did not request pending workloads')
    await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor({ state: 'hidden' })
    assert.equal(await table.locator('[data-workload-status="pending"]').count(), 10)
    assert.equal(detailRequests, 0, 'Filtering must not read Events')
    await statusTabs.getByRole('button', { name: 'All', exact: true }).click()
    await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor()
    await pendingEntry.click()
    const dialog = page.getByRole('dialog', { name: 'Scheduling information', exact: true })
    await dialog.waitFor()
    await waitUntil(() => detailRequests === 1, 'Opening the selected Pod did not request its scheduling detail')
    await dialog.locator('.scheduling-summary').waitFor()
    await dialog.getByRole('button', { name: 'Close scheduling information', exact: true }).waitFor()
    assert.match(await dialog.locator('.scheduling-summary').innerText(), /Insufficient allocatable GPU memory/)
    releaseDetail()
    await dialog.getByText('Event access is not permitted. The Pod scheduling condition is still available.', { exact: true }).waitFor()
    assert.match(await dialog.locator('.scheduling-summary').innerText(), /Insufficient allocatable GPU memory/)
    // Scheduler does not show a defensive help icon; Esc on remaining help tooltips closes the tooltip first.
    assert.equal(await dialog.getByRole('button', { name: 'Scheduler', exact: true }).count(), 0)
    await dialog.getByText('hami-scheduler', { exact: true }).waitFor()
    const recordsSummary = dialog.locator('summary').filter({ hasText: 'Original scheduling records' })
    await recordsSummary.click()
    await dialog.getByRole('button', { name: 'Condition transition time', exact: true }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'changed status' }).last().waitFor({ state: 'visible' })
    await page.keyboard.press('Escape')
    await delay(300)
    assert.equal(await dialog.isVisible(), true, 'Esc on a help tooltip closed the drawer')
    await recordsSummary.click()
    detailMode = 'bound'
    await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
    await dialog.locator('.scheduling-summary[data-scheduling-stage="bound"]').waitFor()
    assert.doesNotMatch(await dialog.locator('.scheduling-summary').innerText(), /Insufficient|CardInsufficientMemory/)
    await dialog.getByRole('link', { name: 'View workload details for main', exact: true }).waitFor()
    await table.getByRole('link', { name: 'pending-00 / main', exact: true }).waitFor()
    assert.equal(await table.getByRole('button', { name: 'pending-00 / main', exact: true }).count(), 0, 'Binding must replace the pending row, not add another identity')
    await dialog.locator('summary').filter({ hasText: 'Original scheduling records' }).click()
    await dialog.getByText('Historical CardInsufficientMemory <b>literal evidence</b>', { exact: true }).waitFor()
    assert.equal(await dialog.locator('pre b').count(), 0, 'Original messages must remain text')
    detailMode = 'recreated'
    await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
    await dialog.getByRole('alert').filter({ hasText: 'A new Pod has been created with the same name' }).waitFor()
    assert.equal(await dialog.locator('.scheduling-summary').count(), 0)
    detailMode = 'gone'
    await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
    await dialog.getByRole('alert').filter({ hasText: 'This Pod no longer exists' }).waitFor()
    await page.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    assert.equal(detailRequests, 4)
  } finally {
    releaseDetail()
    await page.close()
  }
}, { timeout: 60_000 })

test('a GPU container assigned without HAMi allocation opens diagnosis with its real startup status', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const pod = {
    name: 'native-assigned', namespace: 'research', uid: 'native-assigned-uid',
    schedulerName: 'default-scheduler', nodeName: 'node-1', stage: 'bound', allocatedContainers: [],
    reasonCodes: [], requests: [{ container: 'main', containerKind: 'regular', resources: [
      { name: 'nvidia.com/gpu', kind: 'count', value: '1' },
    ] }],
  }
  const row = {
    ...pendingWorkloadFixture(pod), pending: false, nodeName: 'node-1', status: 'error',
    statusDetail: { containerState: 'Waiting', reason: 'CreateContainerError', ready: false, restartCount: 0, podPhase: 'Pending' },
  }
  let eventRequests = 0
  await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: [row] }))
  await page.route('**/api/v1/scheduling/pods/*/*?*', (route) => {
    eventRequests += 1
    assert.equal(new URL(route.request().url()).searchParams.get('uid'), pod.uid)
    return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ pod, events: [], eventStatus: 'empty' }) })
  })
  try {
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
    const table = page.locator('.workload-table')
    const entry = table.getByRole('button', { name: 'native-assigned / main', exact: true })
    await entry.waitFor()
    assert.equal(await table.locator('[data-workload-status="error"] .workload-status__label').innerText(), 'Abnormal')
    assert.deepEqual(await table.locator('.task-gpu-cell-info > span').allTextContents(), ['1', '--', '--'])
    assert.equal(eventRequests, 0)
    await entry.click()
    const dialog = page.getByRole('dialog', { name: 'Scheduling information', exact: true })
    await dialog.getByText('Assigned to a node, but no HAMi GPU allocation record was found for this container.', { exact: true }).waitFor()
    await dialog.getByText('default-scheduler', { exact: true }).waitFor()
    assert.equal(await dialog.getByRole('link', { name: /View workload details/ }).count(), 0)
    assert.doesNotMatch(await dialog.locator('.scheduling-summary').innerText(), /Insufficient|previous scheduling failures/)
    await waitUntil(() => eventRequests === 1, 'Opening the assigned container did not request its evidence')
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

test('node and GPU detail pages do not fetch cluster-wide pending Pods', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  let schedulingRequests = 0
  page.on('request', (request) => { if (request.url().includes('/v1/scheduling/')) schedulingRequests += 1 })
  try {
    for (const path of ['nodes/node-1?nodeName=node-1', 'accelerators/gpu-1']) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.equal(await page.locator('.scheduling-tabs').count(), 0)
      assert.equal(schedulingRequests, 0)
    }
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

const allocationNode = { uid: '4fbeb06d-b761-47cb-ba21-6b94cee70023', name: 'allocation-node-001' }
const allocationDeviceIDs = Array.from({ length: 8 }, (_, index) => `GPU-c4ac69${String(index + 1).padStart(2, '0')}-dad4-5833-a440-68ebcad8e1cf`)

function nodeAllocationFixture(count = 8) {
  const devices = allocationDeviceIDs.slice(0, count).map((uuid) => ({
    uuid, nodeUid: allocationNode.uid, nodeName: allocationNode.name, nodeAllocationComplete: true,
    type: 'NVIDIA-A100-SXM4-80GB-with-a-long-inventory-model-name', vendor: 'NVIDIA',
    mode: 'hami-core', unconfigured: false, health: true,
    vgpuUsed: 2, vgpuTotal: 10, memoryUsed: 12288, memoryTotal: 81920,
    coreUsed: 30, coreTotal: 100, coreUsedKnown: true,
  }))
  const containers = ['worker-0', 'worker-1'].map((name, index) => ({
    name, appName: 'eight-device-job', podUid: '57d04cdc-7597-4585-bd2d-63d562b9863b', namespace: 'research',
    nodeUid: allocationNode.uid, nodeName: allocationNode.name, status: 'success',
    deviceIds: devices.map(({ uuid }) => uuid),
    devices: devices.map(({ uuid }) => ({
      id: uuid, allocatedMem: (index + 1) * 4096, allocatedCores: (index + 1) * 10,
      allocatedCoresKnown: true, allocationShape: 'soft',
    })),
  }))
  return { devices, containers: count ? containers : [] }
}

async function installNodeAllocationFixture(page, state) {
  const requests = []
  page.on('request', (request) => {
    const parsed = new URL(request.url())
    const path = parsed.pathname
    if (/\/api\/v1\/(?:devices|nodes\/[^/]+\/containers)$/.test(path)) {
      requests.push({
        path: path.endsWith('/devices') ? '/devices' : '/containers',
        query: Object.fromEntries(parsed.searchParams),
      })
    }
  })
  await page.route(`**/api/v1/nodes/${allocationNode.uid}`, (route) => route.fulfill({ json: {
    ...allocationNode, ip: '192.0.2.30', isReady: true, isSchedulable: true,
    inventoryCoverage: coverageFixture('device', state.devices.length),
    type: ['NVIDIA'], providers: ['NVIDIA'], cardCnt: state.devices.length,
    vgpuUsed: state.devices.length * 2, vgpuTotal: state.devices.length * 10,
    coreUsed: state.devices.length * 30, coreTotal: state.devices.length * 100,
    memoryUsed: state.devices.length * 12288, memoryTotal: state.devices.length * 81920,
  } }))
  await page.route('**/api/v1/devices?*', (route) => route.fulfill({ json: {
    code: 0, list: state.devices, total: state.devices.length,
  } }))
  await page.route(`**/api/v1/nodes/${allocationNode.uid}/containers?*`, (route) => route.fulfill({
    status: state.containerStatus ?? 200,
    json: state.containerPayload ?? { code: 0, allocationNodeUid: allocationNode.uid, items: state.containers, total: state.containers.length },
  }))
  return requests
}

function assertNodeAllocationRequests(requests) {
  assert.deepEqual(requests.map(({ path }) => path).sort(), ['/containers', '/devices'], 'Node allocation must use two batch requests without per-device detail or workload requests')
  assert.deepEqual(requests.find(({ path }) => path === '/devices').query, { node_name: allocationNode.name, node_uid: allocationNode.uid })
  assert.deepEqual(requests.find(({ path }) => path === '/containers').query, { node_name: allocationNode.name })
}

test('node device allocation uses two node-scoped batches and shows at most four devices initially', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const state = nodeAllocationFixture()
  const requests = await installNodeAllocationFixture(page, state)
  try {
    for (const count of [0, 1, 4, 5, 8]) {
      Object.assign(state, nodeAllocationFixture(count))
      const start = requests.length
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=incorrect-url-name`, { waitUntil: 'networkidle' })
      const section = page.getByRole('region', { name: 'Device allocation', exact: true })
      await section.waitFor()
      const cards = section.locator('article[data-device-id]:visible')
      assert.equal(await cards.count(), Math.min(count, 4), `Node with ${count} devices has the wrong initial visible count`)
      if (!count) await section.getByText('No device records for this node', { exact: true }).waitFor()
      assertNodeAllocationRequests(requests.slice(start))
      const expand = section.getByRole('button', { name: `Show ${count - 4} more ${count === 5 ? 'device' : 'devices'}`, exact: true })
      assert.equal(await expand.count(), count > 4 ? 1 : 0)
      if (count) {
        const deviceLink = cards.first().getByRole('link', { name: `View device ${allocationDeviceIDs[0]}`, exact: true })
        assert.equal(await deviceLink.getAttribute('href'), `${basePath}accelerators/${allocationDeviceIDs[0]}?nodeUid=${allocationNode.uid}`)
        assert.match(await cards.first().textContent(), /2 workloads/)
        assert.doesNotMatch(await cards.first().textContent(), /[·•]/)
      }
      if (count > 4) {
        await expand.click()
        assert.equal(await cards.count(), count)
        await section.getByRole('button', { name: 'Show fewer', exact: true }).click()
        assert.equal(await cards.count(), 4)
        assertNodeAllocationRequests(requests.slice(start))
      }
    }
  } finally {
    await page.close()
  }
}, { timeout: 45_000 })

test('node device allocation keyboard expansion and occupancy drawer preserve identity and focus', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
  const state = nodeAllocationFixture()
  const requests = await installNodeAllocationFixture(page, state)
  try {
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
    const section = page.getByRole('region', { name: 'Device allocation', exact: true })
    const expand = section.getByRole('button', { name: 'Show 4 more devices', exact: true })
    await expand.focus()
    await expand.press('Enter')
    const fifth = section.locator(`article[data-device-id="${allocationDeviceIDs[4]}"]`)
    const fifthLink = fifth.getByRole('link', { name: `View device ${allocationDeviceIDs[4]}`, exact: true })
    await waitUntil(() => fifthLink.evaluate((element) => element === document.activeElement), 'Keyboard expansion did not focus the first newly revealed device')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 8)
    const opener = fifth.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[4]}`, exact: true })
    const earlyEscape = await opener.evaluate(async(button) => {
      button.focus()
      button.click()
      // Flush Vue's render and nextTick focus while staying ahead of TDesign's
      // deferred open timer, the same opening window that lost Escape in CI.
      await Promise.resolve()
      await Promise.resolve()
      const dialog = document.querySelector('.node-occupancy-drawer')
      const focusedBeforeEscape = document.activeElement === dialog
      const openBeforeEscape = dialog.classList.contains('t-drawer--open')
      document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
      await Promise.resolve()
      await Promise.resolve()
      const dismissedBeforeTimers = dialog.getAttribute('aria-hidden') === 'true' && !dialog.hasAttribute('role')
      // Drain the already queued visibility updates before checking that an
      // older open callback cannot leave the dismissed drawer open again.
      await new Promise((resolve) => setTimeout(resolve, 0))
      return {
        focusedBeforeEscape,
        openBeforeEscape,
        dismissedBeforeTimers,
        openAfterTimers: dialog.classList.contains('t-drawer--open'),
        contentAfterTimers: Boolean(dialog.querySelector('.node-occupancy')),
      }
    })
    assert.deepEqual(earlyEscape, {
      focusedBeforeEscape: true,
      openBeforeEscape: false,
      dismissedBeforeTimers: true,
      openAfterTimers: false,
      contentAfterTimers: false,
    }, 'Escape during the focused opening phase must dismiss the drawer without a deferred reopen')
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Early Escape did not restore the originating device occupancy entry')
    await opener.click()
    const drawer = page.getByRole('dialog', { name: 'Device occupancy', exact: true })
    await drawer.waitFor()
    assert.match(await drawer.textContent(), new RegExp(allocationDeviceIDs[4]))
    for (const container of state.containers) {
      const link = drawer.locator(`a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`)
      assert.equal(await link.count(), 1, 'Every distinct container must retain its real workload destination')
    }
    const meters = drawer.locator('.split-meters')
    await meters.waitFor()
    assert.deepEqual((await meters.locator('.split-meter__value').allTextContents()).map((value) => value.trim()), ['12 GiB / 80 GiB', '30% / 100%'], 'The drawer must show the same memory and compute allocations as the device card')
    const readParts = () => meters.locator('.split-meter__track').evaluateAll((tracks) => tracks.map((track) =>
      Array.from(track.querySelectorAll('.split-meter__part')).map((part) => ({
        active: part.classList.contains('is-active'),
        fill: getComputedStyle(part).backgroundColor,
        visible: part.getBoundingClientRect().width > 0,
      }))))
    const restingParts = await readParts()
    assert.deepEqual(restingParts.map((parts) => parts.length), [2, 2], 'Both quota bars must retain the two distinct workload allocations')
    assert.ok(restingParts.flat().every((part) => part.visible && !part.active))
    await captureTrendScreenshot(page, 'node-device-allocation-drawer')
    for (const [index, container] of state.containers.entries()) {
      const destination = `a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`
      const link = drawer.locator(destination)
      const holder = drawer.locator('.split-row').filter({ has: page.locator(destination) })
      await holder.hover()
      await waitUntil(async() => (await readParts()).every((parts, trackIndex) => parts.every((part, partIndex) =>
        part.active === (partIndex === index) && (partIndex === index ? part.fill !== restingParts[trackIndex][partIndex].fill : part.fill === restingParts[trackIndex][partIndex].fill))), 'Hover must highlight only the selected workload in both allocation bars')
      if (!index) await captureTrendScreenshot(page, 'node-device-allocation-drawer-highlight')
      await drawer.locator('.device-split__device').hover()
      await waitUntil(async() => JSON.stringify(await readParts()) === JSON.stringify(restingParts), 'Leaving a workload must restore both allocation bars')
      await link.focus()
      await waitUntil(async() => (await readParts()).every((parts) => parts.every((part, partIndex) => part.active === (partIndex === index))), 'Keyboard focus must identify the same workload segments as pointer hover')
      await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).focus()
      await waitUntil(async() => JSON.stringify(await readParts()) === JSON.stringify(restingParts), 'Moving keyboard focus out of a workload must clear the segment highlight')
    }
    await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).focus()
    await page.keyboard.press('Shift+Tab')
    assert.equal(await drawer.evaluate((element) => element.contains(document.activeElement)), true, 'Reverse tabbing escaped the modal drawer')
    await page.keyboard.press('Tab')
    assert.equal(await drawer.evaluate((element) => element.contains(document.activeElement)), true, 'Tabbing past the last drawer link escaped to the page')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Escape did not restore the originating device occupancy entry')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 8)
    await opener.press('Enter')
    await drawer.waitFor()
    await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).click()
    await drawer.waitFor({ state: 'hidden' })
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Closing the drawer did not restore its entry')
    const collapse = section.getByRole('button', { name: 'Show fewer', exact: true })
    await collapse.focus()
    await collapse.press('Enter')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 4)
    await waitUntil(() => section.getByRole('button', { name: 'Show 4 more devices', exact: true }).evaluate((element) => element === document.activeElement), 'Collapsing lost the surviving expansion control focus')
    assertNodeAllocationRequests(requests)
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

test('node device allocation remains readable in Chinese and English across common widths', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const state = nodeAllocationFixture(4)
  Object.assign(state.devices[1], {
    mode: 'mig', memoryUsed: 51200, coreUsed: 56,
    migProfiles: [
      { name: '3g.40gb', placements: [{ start: 0, size: 4 }] },
      { name: '1g.10gb', placements: [{ start: 4, size: 1 }, { start: 5, size: 1 }, { start: 6, size: 1 }] },
    ],
  })
  for (const [index, container] of state.containers.entries()) {
    Object.assign(container.devices[1], {
      allocationShape: 'mig', allocatedMem: index ? 10240 : 40960,
      allocatedCores: index ? 14 : 42, template: index ? '1g.10gb' : '3g.40gb',
      migStart: index ? 4 : 0, migSize: index ? 1 : 4,
    })
  }
  Object.assign(state.devices[3], {
    type: 'NVIDIA H100', mode: 'mig', vgpuUsed: 1, memoryUsed: 81920, coreUsed: 100,
    migProfiles: [{ name: '7g.80gb', placements: [{ start: 0, size: 8 }] }],
  })
  Object.assign(state.containers[0].devices[3], {
    allocationShape: 'mig', allocatedMem: 81920, allocatedCores: 100,
    template: '7g.80gb', migStart: 0, migSize: 8,
  })
  state.containers[1].devices = state.containers[1].devices.filter((device) => device.id !== allocationDeviceIDs[3])
  state.containers[1].deviceIds = state.containers[1].deviceIds.filter((id) => id !== allocationDeviceIDs[3])
  for (const locale of ['zh-CN', 'en-US']) {
    const page = await browser.newPage({ locale, viewport: { width: 1366, height: 900 } })
    await installNodeAllocationFixture(page, state)
    try {
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
      const section = page.getByRole('region', { name: locale === 'zh-CN' ? '设备分配' : 'Device allocation', exact: true })
      await section.waitFor()
      assert.equal(await section.locator('article[data-device-id]:visible').count(), 4)
      assert.match(await section.locator(`article[data-device-id="${allocationDeviceIDs[1]}"]`).textContent(), /3g\.40gb/)
      const layouts = [1280, 1366, 1440, 1920, 390].map((width) => ({ width, collapsed: false }))
      layouts.push({ width: 390, collapsed: true })
      for (const { width, collapsed } of layouts) {
        await page.setViewportSize({ width, height: 900 })
        if (collapsed) {
          await page.getByRole('button', { name: locale === 'zh-CN' ? '收起侧栏' : 'Collapse sidebar', exact: true }).click()
          await waitUntil(async() => (await section.boundingBox()).width > 250, 'The collapsed sidebar did not release space for narrow node details')
        }
        await section.scrollIntoViewIfNeeded()
        const geometry = await section.evaluate((element) => {
          const rect = element.getBoundingClientRect()
          const cards = Array.from(element.querySelectorAll('article[data-device-id]')).filter((card) => card.getClientRects().length).map((card) => {
            const box = card.getBoundingClientRect()
            const name = card.querySelector('.device-split__name')
            const mode = card.querySelector('.device-split__mode')
            const nameBox = name.getBoundingClientRect()
            const modeBox = mode.getBoundingClientRect()
            return {
              x: box.x, y: box.y, right: box.right, bottom: box.bottom,
              nameSingleLine: nameBox.height <= Number.parseFloat(getComputedStyle(name).lineHeight) + 1,
              nameVisible: nameBox.width > 0,
              modeOnNameLine: Math.abs(nameBox.top + nameBox.height / 2 - modeBox.top - modeBox.height / 2) < 1,
              overflow: card.scrollWidth > card.clientWidth + 1,
              overflowingContent: Array.from(card.querySelectorAll('*')).filter((child) => {
                const style = getComputedStyle(child)
                return child.getClientRects().length && child.scrollWidth > child.clientWidth + 1 && style.overflowX === 'visible'
              }).map((child) => ({
                selector: child.className, clientWidth: child.clientWidth, scrollWidth: child.scrollWidth,
                text: child.textContent.trim().slice(0, 80),
              })),
              escapedActions: Array.from(card.querySelectorAll('a, button')).some((action) => {
                const actionBox = action.getBoundingClientRect()
                return actionBox.left < box.left - 1 || actionBox.right > box.right + 1
              }),
            }
          })
          return { left: rect.left, right: rect.right, overflow: element.scrollWidth > element.clientWidth + 1, cards }
        })
        await captureTrendScreenshot(page, `node-device-allocation-${locale}-${width}${collapsed ? '-collapsed-sidebar' : ''}`)
        for (const index of [1, 3]) {
          const migCard = section.locator(`article[data-device-id="${allocationDeviceIDs[index]}"]`)
          const identity = await migCard.locator('.device-split__device').boundingBox()
          const summary = await migCard.locator('.device-split__summary').boundingBox()
          assert.ok(summary && summary.y >= identity.y + identity.height - 1, `${locale} ${index === 1 ? 'long' : 'short'} MIG summary must stay below the device identity at ${width}`)
          assert.ok(Math.abs(summary.x - identity.x) < 1, `${locale} MIG summary must align with the device identity at ${width}`)
        }
        assert.equal(geometry.overflow, false, `${locale} allocation section overflows at ${width}: ${JSON.stringify(geometry)}`)
        for (const card of geometry.cards) {
          assert.equal(card.overflow, false, `${locale} allocation card overflows at ${width}: ${JSON.stringify(card)}`)
          assert.equal(card.nameSingleLine && card.nameVisible && card.modeOnNameLine, true, `${locale} long names must stay on one line beside the mode at ${width}`)
          assert.equal(card.escapedActions, false, `${locale} device or occupancy link escapes its card at ${width}`)
          assert.ok(card.x >= geometry.left - 1 && card.right <= geometry.right + 1)
        }
        if (width >= 1280) {
          assert.ok(Math.abs(geometry.cards[0].y - geometry.cards[1].y) < 1, `Expected two device cards per row at ${width}`)
          assert.ok(geometry.cards[2].y >= geometry.cards[0].bottom)
        } else {
          assert.ok(geometry.cards[1].y >= geometry.cards[0].bottom, 'A narrow allocation section must use a single column')
          const mode = section.locator('.device-split__mode').first().locator('[title]')
          assert.equal(await mode.getAttribute('title'), locale === 'zh-CN' ? 'HAMi-core 模式' : 'HAMi-core mode', 'A truncated mode tag must retain its complete name')
        }
        assert.equal(await section.locator('article[data-device-id]:visible').count(), 4, 'Narrow layouts must retain the default four devices')
        if (width === 1280) {
          const name = section.locator('.device-split__name .ellipsis-text').first()
          assert.equal(await name.evaluate((element) => element.scrollWidth > element.clientWidth && getComputedStyle(element).textOverflow === 'ellipsis'), true, 'A long model must use an end ellipsis rather than displacing its mode')
          const tooltip = page.getByRole('tooltip').filter({ hasText: state.devices[0].type })
          await name.hover()
          await tooltip.waitFor()
          assert.equal((await tooltip.textContent()).trim(), state.devices[0].type, 'Hover must expose the full model name')
          await section.getByRole('heading').hover()
          await tooltip.waitFor({ state: 'hidden' })
          await name.focus()
          await tooltip.waitFor()
          assert.equal((await tooltip.textContent()).trim(), state.devices[0].type, 'Keyboard focus must expose the same full model name')
          await name.press('Escape')
          await tooltip.waitFor({ state: 'hidden' })
          await section.getByRole('button', { name: locale === 'zh-CN' ? '刷新设备分配' : 'Refresh device allocation', exact: true }).focus()
        }
      }
    } finally {
      await page.close()
    }
  }
}, { timeout: 45_000 })

test('node device allocation never turns failed or incomplete holder data into free capacity', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } })
  const state = nodeAllocationFixture(4)
  await installNodeAllocationFixture(page, state)
  try {
    for (const scenario of [
      { label: 'failed request', status: 503, payload: { code: 503, message: 'holder snapshot temporarily unavailable' }, text: 'Allocation data unavailable' },
      { label: 'older server ignores allocation scope', status: 200, payload: { items: state.containers }, text: 'Allocation data unavailable' },
      { label: 'missing items field', status: 200, payload: { code: 0 }, text: 'Allocation data unavailable' },
      { label: 'empty list despite inventory allocations', status: 200, payload: { code: 0, allocationNodeUid: allocationNode.uid, items: [], total: 0 }, text: 'Allocation details are incomplete' },
    ]) {
      state.containerStatus = scenario.status
      state.containerPayload = scenario.payload
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
      const section = page.getByRole('region', { name: 'Device allocation', exact: true })
      const cards = section.locator('article[data-device-id]:visible')
      assert.equal(await cards.count(), 4, `${scenario.label}: device inventory disappeared with its holders`)
      assert.equal(await cards.getByText(scenario.text, { exact: true }).count(), 4, scenario.label)
      assert.equal(await cards.getByText('No allocations', { exact: true }).count(), 0, `${scenario.label}: missing holders appeared idle`)
      assert.equal(await cards.getByText('0 workloads', { exact: true }).count(), 0, `${scenario.label}: an unverified zero looked complete`)
      assert.equal(await cards.locator('.split-meter__track').count(), 0, `${scenario.label}: incomplete snapshots must not draw apparent free capacity`)
      assert.equal(await cards.getByText('12 GiB', { exact: true }).count(), 4, `${scenario.label}: known inventory allocation must remain visible`)
      assert.equal(await cards.getByRole('button', { name: /View occupancy for/ }).count(), 0, `${scenario.label}: no confirmed holders should produce an empty drawer`)
    }
    state.containerStatus = 200
    state.containerPayload = undefined
    const section = page.getByRole('region', { name: 'Device allocation', exact: true })
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await waitUntil(async() => await section.locator('.split-meters').count() === 4, 'A refreshed complete snapshot did not recover allocation meters')
    assert.equal(await section.getByText('2 workloads', { exact: true }).count(), 4)

    Object.assign(state, nodeAllocationFixture(1))
    Object.assign(state.devices[0], { mode: 'mig', vgpuUsed: 1, memoryUsed: 10240, coreUsed: 0 })
    state.containers = [state.containers[0]]
    state.containers[0].devices = [{ id: allocationDeviceIDs[0], allocationShape: 'mig', template: '1g.10gb', allocatedCoresKnown: false }]
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
    const card = section.locator('article[data-device-id]')
    await card.getByText('Allocation details are incomplete', { exact: true }).waitFor()
    assert.equal(await card.getByText('10 GiB', { exact: true }).count(), 1, 'Known inventory memory was discarded with missing allocation fields')
    assert.equal(await card.getByText('1g.10gb', { exact: true }).count(), 1, 'A known MIG profile must survive missing placement metadata')
    assert.equal(await card.locator('.split-mig').count(), 0, 'Missing MIG placement metadata must not produce an invented partition map')
    assert.equal(await card.getByText('0%', { exact: true }).count(), 0, 'An occupied device with unknown compute reservations appeared unallocated')
    await card.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[0]}`, exact: true }).click()
    const drawer = page.getByRole('dialog', { name: 'Device occupancy', exact: true })
    await drawer.waitFor()
    assert.equal((await drawer.locator('.split-row__memory').textContent()).trim(), 'Memory --')
    assert.equal((await drawer.locator('.split-row__compute').textContent()).trim(), 'Compute unknown', 'Missing compute allocation must remain unknown in the holder drawer')
    assert.match(await drawer.locator('.split-row__part').textContent(), /1g\.10gb/)
    assert.equal(await drawer.locator('.split-meters, .split-mig, .split-strip').count(), 0, 'Incomplete holder metadata must not become invented capacity in the drawer')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    state.devices[0].mode = 'hami-core'
    state.containers[0].devices[0].allocationShape = 'soft'
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
    await card.getByText('Allocation details are incomplete', { exact: true }).waitFor()
    await card.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[0]}`, exact: true }).click()
    await drawer.waitFor()
    assert.equal(await drawer.locator('.split-meters').count(), 0, 'Shared workloads with missing quotas must not display fabricated zero allocation bars')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    Object.assign(state, nodeAllocationFixture(1))
    Object.assign(state.devices[0], { nodeAllocationComplete: false, vgpuUsed: 1, memoryUsed: 2048 })
    state.containers = [state.containers[0]]
    state.containers[0].devices[0].allocatedMem = 2048
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await card.getByText('Known allocated memory', { exact: true }).waitFor()
    assert.equal(await card.getByText('2 GiB', { exact: true }).count(), 1)
    assert.equal(await card.locator('.split-meter__track').count(), 0)
    await card.getByRole('button', { name: /View occupancy for/ }).click()
    await drawer.waitFor()
    assert.equal(await drawer.locator('a[href*="/workloads/"]').count(), 1)
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    state.devices[0].nodeAllocationComplete = true
    Object.assign(state.devices[0], { vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 })
    state.containers = []
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await card.getByText('No allocations', { exact: true }).waitFor()
    assert.equal(await card.locator('.split-meter__track').count(), 2, 'A complete, genuinely idle device must retain valid zero allocation meters')
  } finally {
    await page.close()
  }
}, { timeout: 45_000 })

test('node device allocation retains the same allocation display when opening device and workload details', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const state = nodeAllocationFixture()
  const requests = await installNodeAllocationFixture(page, state)
  await page.route('**/api/v1/device?**', (route) => {
    const id = new URL(route.request().url()).searchParams.get('id')
    return route.fulfill({ json: state.devices.find((device) => device.uuid === id) || {} })
  })
  await page.route('**/v1/gpu?**', (route) => {
    const uid = new URL(route.request().url()).searchParams.get('uid')
    return route.fulfill({ json: state.devices.find((device) => device.uuid === uid) || {} })
  })
  await page.route('**/api/v1/containers?*', (route) => fulfillWorkloadFixture(route, { items: state.containers }))
  await page.route('**/api/v1/containers/*/*', (route) => {
    const [, rawPodUid = '', rawName = ''] = new URL(route.request().url()).pathname.match(/\/api\/v1\/containers\/([^/]+)\/([^/]+)$/) || []
    const container = state.containers.find((item) => item.podUid === decodeURIComponent(rawPodUid) && item.name === decodeURIComponent(rawName))
    return route.fulfill({ json: container ? {
      ...container, type: state.devices[0].type,
      allocatedDevices: container.devices.length,
      allocatedMem: container.devices.reduce((sum, allocation) => sum + allocation.allocatedMem, 0),
      allocatedCores: container.devices.reduce((sum, allocation) => sum + allocation.allocatedCores, 0),
    } : {} })
  })
  const allocationDisplay = async(split) => {
    await split.locator('.split-meters').waitFor()
    const values = (await split.locator('.split-meter__value').allTextContents()).map((value) => value.trim())
    const parts = await split.locator('.split-meter__track').evaluateAll((tracks) => tracks.map((track) =>
      Array.from(track.querySelectorAll('.split-meter__part')).filter((part) => part.getBoundingClientRect().width > 0).length))
    return { values, parts }
  }
  try {
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'networkidle' })
    const firstCard = page.getByRole('region', { name: 'Device allocation', exact: true })
      .locator(`article[data-device-id="${allocationDeviceIDs[0]}"]`)
    const nodeSplit = firstCard.locator('.device-split')
    const nodeDisplay = await allocationDisplay(nodeSplit)
    assert.deepEqual(nodeDisplay, { values: ['12 GiB / 80 GiB', '30% / 100%'], parts: [2, 2] })
    assert.equal(await nodeSplit.locator('.split-row').count(), 0, 'The node summary must leave detailed holders in its occupancy drawer')
    assert.ok((await nodeSplit.locator('.device-split__model').textContent()).includes(state.devices[0].type))
    assertNodeAllocationRequests(requests)
    await nodeSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'node-shared-device-split')

    await firstCard.getByRole('link', { name: `View device ${allocationDeviceIDs[0]}`, exact: true }).click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators/${allocationDeviceIDs[0]}` && url.searchParams.get('nodeUid') === allocationNode.uid)
    const deviceSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    assert.deepEqual(await allocationDisplay(deviceSplit), nodeDisplay, 'The device detail changed the allocation values or collapsed the per-holder segments')
    assert.equal(await deviceSplit.locator('.split-row').count(), 2)
    await deviceSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'device-shared-device-split')

    const container = state.containers[0]
    await deviceSplit.locator(`a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`).click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads/${container.podUid}/containers/${container.name}`)
    const workloadSplits = page.locator('.workload-split .device-split[aria-busy="false"]')
    await waitUntil(async() => await workloadSplits.count() === 8, 'The eight-device workload lost one of its allocation displays')
    const workloadSplit = workloadSplits.filter({ has: page.locator(`a[href="${basePath}accelerators/${allocationDeviceIDs[0]}?nodeUid=${allocationNode.uid}"]`) })
    assert.deepEqual(await allocationDisplay(workloadSplit), nodeDisplay, 'The workload detail changed the same device allocation values or segments')
    assert.equal(await workloadSplit.locator('.split-row.is-current').count(), 1, 'The selected container must remain highlighted in its device allocation')
    assert.equal(await workloadSplit.locator('.split-row').count(), 2)
    assert.ok((await workloadSplit.locator('.device-split__model').textContent()).includes(state.devices[0].type))
    await workloadSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'workload-shared-device-split')
  } finally {
    await page.close()
  }
}, { timeout: 30_000 })

test('closing a scheduling diagnosis prevents its delayed response from replacing another Pod', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const pods = ['first', 'second'].map((name, index) => ({
    name, namespace: 'research', uid: `switch-${index}`, stage: 'waiting',
    schedulerName: 'hami-scheduler', reasonCodes: [index ? 'NodeAffinity' : 'CardInsufficientMemory'],
    reasonSource: index ? 'kubernetes' : 'hami', requests: [{ container: 'main', containerKind: index ? 'sidecar' : 'init', resources: [{ name: 'nvidia.com/gpu', value: '1', kind: 'count' }] }],
  }))
  let releaseFirst
  const delayed = new Promise((resolve) => { releaseFirst = resolve })
  const requested = []
  await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: pods.map(pendingWorkloadFixture) }))
  await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
    const uid = new URL(route.request().url()).searchParams.get('uid')
    requested.push(uid)
    if (uid === pods[0].uid) await delayed
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify({
      pod: pods.find((pod) => pod.uid === uid), events: [], eventStatus: 'empty',
    }) })
  })
  try {
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
    const first = page.getByRole('button', { name: 'first / main', exact: true })
    await first.waitFor()
    const workloadTable = page.locator('.workload-table')
    await workloadTable.getByText('Init container', { exact: true }).waitFor()
    await workloadTable.getByText('Restartable init container', { exact: true }).waitFor()
    const rowHeights = await workloadTable.locator('tbody tr').evaluateAll((rows) => rows.map((row) => row.getBoundingClientRect().height))
    assert.ok(Math.max(...rowHeights) - Math.min(...rowHeights) < 1, `Container kind labels changed row heights: ${rowHeights}`)
    await first.click()
    const dialog = page.getByRole('dialog', { name: 'Scheduling information', exact: true })
    await waitUntil(() => requested.length === 1, 'The first Pod request did not start')
    const close = dialog.getByRole('button', { name: 'Close scheduling information', exact: true })
    await close.focus()
    await page.keyboard.press('Enter')
    await dialog.waitFor({ state: 'hidden' })
    await waitUntil(() => first.evaluate((element) => element === document.activeElement), 'Closing did not restore the Pod entry focus')
    await page.getByRole('button', { name: 'second / main', exact: true }).click()
    await dialog.getByRole('heading', { name: 'second', exact: true }).waitFor()
    await waitUntil(() => requested.length === 2, 'The second Pod request did not start')
    await dialog.getByText('No events found. They may not have been recorded yet or may have expired.', { exact: true }).waitFor()
    releaseFirst()
    await delay(150)
    assert.match(await dialog.locator('.scheduling-summary').innerText(), /Node selection or affinity/)
    assert.doesNotMatch(await dialog.locator('.scheduling-summary').innerText(), /Insufficient allocatable GPU memory/)
    assert.equal(await page.locator('.t-notification').count(), 0, 'A canceled diagnosis must not produce a global error toast')
    assert.deepEqual(requested, ['switch-0', 'switch-1'])
  } finally {
    releaseFirst()
    await page.close()
  }
}, { timeout: 30_000 })

// Capture the current canvas frame, including actual rendered text bounds.
// Accumulating text across frames would let obsolete labels hide a regression
// after changing the range or resizing the chart.
async function installTimeAxisFixture(page, valueForIndex = (index) => index === 20 ? null : 20 + index % 35, sampleCount = 61) {
  await page.addInitScript(() => {
    const clearRect = CanvasRenderingContext2D.prototype.clearRect
    CanvasRenderingContext2D.prototype.clearRect = function(...args) {
      this.canvas.drawnTexts = []
      return clearRect.call(this, ...args)
    }
    const fillText = CanvasRenderingContext2D.prototype.fillText
    CanvasRenderingContext2D.prototype.fillText = function(text, x, y, ...args) {
      const metrics = this.measureText(text)
      const transform = this.getTransform()
      const left = x - metrics.actualBoundingBoxLeft
      const right = x + metrics.actualBoundingBoxRight
      const top = y - metrics.actualBoundingBoxAscent
      const bottom = y + metrics.actualBoundingBoxDescent
      const start = new DOMPoint(left, top).matrixTransform(transform)
      const end = new DOMPoint(right, bottom).matrixTransform(transform)
      this.canvas.drawnTexts ??= []
      this.canvas.drawnTexts.push({ text: String(text), x: start.x, y: start.y, right: end.x, bottom: end.y })
      return fillText.call(this, text, x, y, ...args)
    }
  })
  await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, async(route) => {
    const request = route.request()
    if (request.method() === 'GET') {
      const parsed = new URL(request.url())
      const startStr = parsed.searchParams.get('start')
      const endStr = parsed.searchParams.get('end')
      const start = Date.parse(startStr)
      const end = Date.parse(endStr)
      const points = Array.from({ length: sampleCount }, (_, index) => {
        const at = new Date(start + (end - start) * index / (sampleCount - 1)).toISOString().replace('.000Z', 'Z')
        const value = valueForIndex(index)
        return value === null ? { at } : { at, value }
      })
      const state = { state: 'known', reason: '', params: {}, source: 'prometheus', scope: 'device', observedAt: endStr }
      return route.fulfill({
        contentType: 'application/json',
        body: JSON.stringify({
          scope: parsed.searchParams.get('scope') || 'cluster',
          start: startStr,
          end: endStr,
          stepSeconds: 60,
          series: [
            'compute_allocation_percent',
            'memory_allocation_percent',
            'compute_utilization_percent',
            'memory_utilization_percent',
          ].map((metric) => ({ metric, unit: 'percent', state, points })),
        }),
      })
    }
    const { range } = request.postDataJSON()
    const start = Date.parse(range.start)
    const end = Date.parse(range.end)
    const values = Array.from({ length: sampleCount }, (_, index) => ({
      timestamp: start + (end - start) * index / (sampleCount - 1),
      value: valueForIndex(index)
    }))
    await route.fulfill({ contentType: 'application/json', body: JSON.stringify({ code: 0, data: [{ metric: { node: 'node-1' }, values }] }) })
  })
}

// Observe actual canvas painting so a valid option object cannot mask a hover
// rendering regression. Legend symbols are excluded when reading the plot.
async function installTrendSymbolRecorder(page) {
  await page.addInitScript(() => {
    const prototype = CanvasRenderingContext2D.prototype
    const clearRect = prototype.clearRect
    prototype.clearRect = function(...args) {
      this.canvas.drawnCircles = []
      return clearRect.apply(this, args)
    }
    const beginPath = prototype.beginPath
    prototype.beginPath = function(...args) {
      this.currentCircles = []
      return beginPath.apply(this, args)
    }
    const arc = prototype.arc
    prototype.arc = function(x, y, radius, ...args) {
      const transform = this.getTransform()
      const point = new DOMPoint(x, y).matrixTransform(transform)
      this.currentCircles ??= []
      this.currentCircles.push({ x: point.x, y: point.y, radius: radius * Math.hypot(transform.a, transform.b) })
      return arc.call(this, x, y, radius, ...args)
    }
    for (const method of ['stroke', 'fill']) {
      const paint = prototype[method]
      prototype[method] = function(...args) {
        if (this.globalAlpha > 0.99) {
          this.canvas.drawnCircles ??= []
          this.canvas.drawnCircles.push(...(this.currentCircles ?? []))
        }
        return paint.apply(this, args)
      }
    }
  })
}

async function readTrendSymbols(chart) {
  return chart.locator('canvas').evaluateAll((canvases) => canvases.flatMap((canvas) => {
    const box = canvas.getBoundingClientRect()
    const scale = box.width / canvas.width
    return (canvas.drawnCircles ?? [])
      .map((circle) => ({ x: circle.x * scale, y: circle.y * scale, radius: circle.radius * scale }))
      .filter(({ x, y, radius }) => radius >= 2 && radius <= 8 && x >= box.width * 0.07 && y >= 12 && y <= box.height - 25)
  }))
}

test('trend lines reveal hover markers without hiding isolated zero reports on every trend page', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const [route] of trendPages) {
    await t.test(route, async() => {
      const page = await browser.newPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } })
      await page.clock.install({ time: new Date('2026-10-09T04:00:00Z') })
      await installTimeAxisFixture(page, (index) => [30, 32].includes(index) ? null : index === 31 ? 0 : 40)
      await installTrendSymbolRecorder(page)
      try {
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
        const chart = page.locator('.metric-chart').first()
        await chart.scrollIntoViewIfNeeded()
        await page.mouse.move(0, 0)
        const canvas = chart.locator('canvas').first()
        const box = await canvas.boundingBox()
        const plotLeft = box.width * 0.07
        const plotWidth = box.width * 0.93 - 10
        const isolatedX = plotLeft + plotWidth * 31 / 60
        const hoverX = plotLeft + plotWidth * 10 / 60
        await waitUntil(async() => {
          const symbols = await readTrendSymbols(chart)
          return symbols.length > 0 && symbols.every(({ x }) => Math.abs(x - isolatedX) < 2)
        }, `${route}: normal rendering hides the isolated report or adds markers to a continuous line`)
        await captureTrendScreenshot(page, `p8-symbols-${route.split('/')[0]}-normal`)

        await page.mouse.move(box.x + hoverX, box.y + 80)
        await chart.getByText('2026-10-09 11:10:00 UTC+08:00', { exact: true }).waitFor()
        await waitUntil(async() => (await readTrendSymbols(chart)).some(({ x }) => Math.abs(x - hoverX) < 2), `${route}: axis hover did not reveal the corresponding marker`)
        await captureTrendScreenshot(page, `p8-symbols-${route.split('/')[0]}-hover`)

        await page.mouse.move(0, 0)
        await waitUntil(async() => {
          const symbols = await readTrendSymbols(chart)
          return symbols.length > 0 && symbols.every(({ x }) => Math.abs(x - isolatedX) < 2)
        }, `${route}: leaving the chart did not remove hover markers`)
      } finally {
        await page.close()
      }
    })
  }
})

test('sparse month reports remain visible at rest and become plain lines after zooming', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } })
  await page.clock.setFixedTime(new Date('2026-10-09T14:00:00Z'))
  await installTimeAxisFixture(page, (index) => index === 650 ? 0 : (index >= 660 && index <= 672) || index >= 719 ? 40 : null, 721)
  await installTrendSymbolRecorder(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await selectTrendRange(page, '720h')
    await page.waitForLoadState('networkidle')
    const chart = page.locator('.metric-chart').first()
    const canvas = chart.locator('canvas').first()
    for (const width of [1440, 1280]) {
      await page.setViewportSize({ width, height: 900 })
      await chart.scrollIntoViewIfNeeded()
      await page.mouse.move(0, 0)
      await assertTimeAxisLayout(page, `Sparse month ${width}px`)
      const box = await canvas.boundingBox()
      const isolatedX = box.width * 0.07 + (box.width * 0.93 - 10) * 650 / 720
      const latestX = box.width - 10
      await waitUntil(async() => {
        const symbols = await readTrendSymbols(chart)
        return symbols.some(({ x }) => Math.abs(x - isolatedX) < 2)
          && symbols.some(({ x }) => Math.abs(x - latestX) < 2)
          && symbols.every(({ x, radius }) => radius <= 2.1 && (Math.abs(x - isolatedX) < 2 || Math.abs(x - latestX) < 2))
      }, `${width}px: a sparse report disappeared or the short line regained a string of markers`)
      await captureTrendScreenshot(page, `p8-sparse-month-${width}-normal`)
    }
    const box = await canvas.boundingBox()
    await page.mouse.move(box.x + box.width - 10, box.y + 80)
    await chart.getByText('2026-10-09 22:00:00 UTC+08:00', { exact: true }).waitFor()
    await waitUntil(async() => (await readTrendSymbols(chart)).some(({ x, radius }) => x > box.width - 12 && radius > 2.1), 'Hover did not emphasize the latest sparse report')
    await captureTrendScreenshot(page, 'p8-sparse-month-latest-hover')

    let zoomedToLine = false
    const zoomFrames = []
    for (let gesture = 0; gesture < 30; gesture += 1) {
      await page.mouse.move(box.x + box.width - 10, box.y + 80)
      await page.mouse.wheel(0, -300)
      await assertTimeAxisLayout(page, `Sparse month zoom ${gesture + 1}`)
      await page.mouse.move(0, 0)
      await delay(100)
      const symbols = await readTrendSymbols(chart)
      zoomFrames.push({ labels: await readTimeAxisTexts(page), symbols })
      // The isolated zero at the bottom may still be in view. Only the latest
      // continuous fragment at the top should lose its permanent marker.
      if (symbols.every(({ y }) => y > box.height / 2)) {
        zoomedToLine = true
        break
      }
    }
    assert.ok(zoomedToLine, `Zooming did not restore the short continuous report to a plain line: ${JSON.stringify(zoomFrames.slice(-3))}`)
    await chart.getByText('2026-10-09 22:00:00 UTC+08:00', { exact: true }).waitFor({ state: 'hidden' })
    await captureTrendScreenshot(page, 'p8-sparse-month-zoomed-line')
    await page.mouse.move(box.x + box.width - 10, box.y + 80)
    await chart.getByText('2026-10-09 22:00:00 UTC+08:00', { exact: true }).waitFor()
    await chart.getByText('40.00 %', { exact: true }).first().waitFor()
    await waitUntil(async() => (await readTrendSymbols(chart)).some(({ y }) => y < box.height / 2), 'The zoomed fragment has no real report to highlight')
    await captureTrendScreenshot(page, 'p8-sparse-month-zoomed-hover')
  } finally {
    await page.close()
  }
})

async function readChartTexts(page) {
  return page.locator('.metric-chart canvas').first().evaluate((canvas) => {
    const scale = canvas.getBoundingClientRect().width / canvas.width
    return (canvas.drawnTexts ?? [])
      .map((label) => ({ ...label, x: label.x * scale, right: label.right * scale, y: label.y * scale, bottom: label.bottom * scale }))
  })
}

async function readTimeAxisLabels(page) {
  return (await readChartTexts(page)).filter(({ text }) => /^(?:\d{2}:\d{2}|(?:\d{4}-)?\d{2}-\d{2}|UTC[+-]|\d{4}$)/.test(text))
}

async function readTimeAxisTexts(page) {
  return (await readTimeAxisLabels(page)).map(({ text }) => text)
}

async function assertTimeAxisLayout(page, context) {
  const chart = page.locator('.metric-chart').first()
  const canvas = chart.locator('canvas').first()
  // Resizing the viewport precedes ECharts' redraw. Two reads of the same old
  // labels do not establish that the new canvas fits its container.
  await waitForChartPaint(chart)
  let previousFrame
  const labels = await waitUntil(async() => {
    const current = await readTimeAxisLabels(page)
    const frame = JSON.stringify(current)
    const settled = current.length > 0 && frame === previousFrame
    previousFrame = frame
    return settled ? current : false
  }, `${context}: time labels did not settle after resizing`).catch(async(error) => {
    await captureTrendScreenshot(page, `p8-failure-${context.replaceAll('/', '-')}`)
    const state = await canvas.evaluate((element) => ({ width: element.getBoundingClientRect().width, height: element.getBoundingClientRect().height, drawnTexts: element.drawnTexts }))
    throw new Error(`${error.message}: ${JSON.stringify(state)}`)
  })
  const box = await canvas.boundingBox()
  assert.ok(labels.length > 0, `${context}: no time labels rendered`)
  for (const label of labels) {
    assert.ok(label.x >= -0.5 && label.right <= box.width + 0.5, `${context}: ${label.text} clipped`)
    assert.ok(label.y >= 0 && label.bottom <= box.height + 0.5, `${context}: ${label.text} clipped vertically`)
  }
  for (let index = 0; index < labels.length; index += 1) {
    for (const previous of labels.slice(0, index)) {
      const label = labels[index]
      const overlaps = label.x < previous.right && label.right > previous.x && label.y < previous.bottom && label.bottom > previous.y
      assert.equal(overlaps, false, `${context}: ${label.text} overlaps ${previous.text}`)
    }
  }
  const legends = (await readChartTexts(page)).filter(({ text }) => /[A-Za-z\u4e00-\u9fff]/.test(text) && !text.startsWith('UTC'))
  for (const label of labels) {
    for (const legend of legends) {
      const overlaps = label.x < legend.right && label.right > legend.x && label.y < legend.bottom && label.bottom > legend.y
      assert.equal(overlaps, false, `${context}: ${label.text} overlaps legend ${legend.text}`)
    }
  }
  return labels.map(({ text }) => text)
}

test('trend dates stay readable across all trend pages, languages and ordinary widths', { timeout: 240_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const [route] of trendPages) {
    await t.test(route, async() => {
      const page = await browser.newPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1280, height: 900 } })
      const errors = []
      page.on('pageerror', (error) => errors.push(error.message))
      // Off-grid request boundaries must not turn into off-grid tick labels.
      await page.clock.install({ time: new Date('2027-01-01T04:00:37Z') })
      await installTimeAxisFixture(page)
      const requests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'networkidle' })
        const chart = page.locator('.metric-chart').first()
        await chart.scrollIntoViewIfNeeded()
        const setSidebarCollapsed = async(collapsed, language) => {
          const name = language === 'en' ? (collapsed ? 'Collapse sidebar' : 'Expand sidebar') : (collapsed ? '收起侧栏' : '展开侧栏')
          const control = page.getByRole('button', { name, exact: true })
          if (await control.count()) await control.click()
          await page.locator('.page-aside').evaluate(async(element) => { await Promise.all(element.getAnimations().map((animation) => animation.finished)) })
        }
        for (const language of ['en', 'zh-CN']) {
          await page.setViewportSize({ width: 1280, height: 900 })
          await setSidebarCollapsed(false, 'en')
          if (language === 'zh-CN') await page.getByRole('button', { name: '中文', exact: true }).click()
          for (const range of ['1h', '168h', '720h']) {
            await page.setViewportSize({ width: 1280, height: 900 })
            await setSidebarCollapsed(false, language)
            await selectTrendRange(page, range)
            await page.waitForLoadState('networkidle')
            await chart.scrollIntoViewIfNeeded()
            await waitUntil(async() => {
              const labels = await readTimeAxisTexts(page)
              return range === '1h' ? labels.some((text) => /^11:\d{2}$/.test(text)) : labels.some((text) => /(?:2026-)?12-\d{2}/.test(text)) && !labels.some((text) => /^\d{2}:\d{2}/.test(text))
            }, `${route}/${range}: labels did not match the visible time granularity`)
            const count = requests.length
            for (const width of [1280, 1366, 1440, 1920, 390, 320]) {
              await page.setViewportSize({ width, height: 900 })
              // The app keeps its desktop sidebar at phone widths; close it
              // explicitly so this test checks chart layout in usable space.
              await setSidebarCollapsed(width < 600, language)
              await chart.scrollIntoViewIfNeeded()
              const texts = await assertTimeAxisLayout(page, `${route}/${language}/${range}/${width}`)
              assert.ok(texts.length <= 14, 'Time labels became an unreadable wall of text')
              const layout = await chart.evaluate((element) => {
                const body = element.querySelector('.metric-chart__body').getBoundingClientRect()
                return { height: body.height, right: body.right }
              })
              assert.equal(layout.height, 250, `${route}/${width}: labels changed the card height`)
              assert.ok(layout.right <= width + 1, `${route}/${width}: chart overflows`)
              if ([1280, 320].includes(width)) await captureTrendScreenshot(page, `p8-${route.split('/')[0]}-${language}-${range}-${width}`)
            }
            assert.equal(requests.length, count, 'Resizing must not refetch or reset the selected range')
          }
        }
        await page.setViewportSize({ width: 1280, height: 900 })
        await chart.scrollIntoViewIfNeeded()
        await setSidebarCollapsed(true, 'zh-CN')
        await assertTimeAxisLayout(page, `${route}/collapsed sidebar`)
        const box = await chart.locator('canvas').boundingBox()
        await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2)
        await chart.getByText(/2026-12-\d{2} \d{2}:\d{2}:\d{2} UTC\+08:00/).waitFor()
        assert.deepEqual(errors, [])
      } finally {
        await page.close()
      }
    })
  }
})

test('short-window labels show seconds and repeated-hour tooltips show the point offset', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', timezoneId: 'America/New_York', viewport: { width: 1280, height: 900 } })
  await page.clock.install({ time: new Date('2026-11-01T07:00:37Z') })
  await installTimeAxisFixture(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await selectTrendRange(page, '3h')
    await page.waitForLoadState('networkidle')
    const chart = page.locator('.metric-chart').first()
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => (await readTimeAxisTexts(page)).includes('UTC-04:00') && (await readTimeAxisTexts(page)).includes('UTC-05:00'), 'Repeated-hour labels lost their UTC offsets')
    await assertTimeAxisLayout(page, 'DST repeated hour')
    await captureTrendScreenshot(page, 'p8-dst-repeated-hour')
    const box = await chart.locator('canvas').boundingBox()
    await page.mouse.move(box.x + box.width * 0.85, box.y + box.height / 2)
    await chart.getByText(/2026-11-01 01:\d{2}:\d{2} UTC-05:00/).waitFor()
    await selectTrendRange(page, 'custom')
    const filter = page.locator('.trend-time-filter')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    await start.click()
    await start.fill('2026-10-31 12:00:00')
    await start.press('Tab')
    await end.click()
    await end.fill('2026-10-31 12:00:30')
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => (await readTimeAxisTexts(page)).some((text) => /^12:00:\d{2}$/.test(text)), 'Sub-minute axis did not show seconds')
    await assertTimeAxisLayout(page, 'Sub-minute range')
    await captureTrendScreenshot(page, 'p8-short-window-seconds')
  } finally {
    await page.close()
  }
})

test('trend zoom survives responsive resizing without refetching or restoring the full range', { timeout: 45_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } })
  await page.clock.install({ time: new Date('2026-10-09T04:00:37Z') })
  await installTimeAxisFixture(page)
  const requests = trackTrendRequests(page)
  const visibleMinutes = async() => (await readTimeAxisTexts(page))
    .filter((text) => /^\d{2}:\d{2}(?::\d{2})?$/.test(text))
    .map((text) => { const [hour, minute, second = 0] = text.split(':').map(Number); return hour * 60 + minute + second / 60 })
  const span = (values) => Math.max(...values) - Math.min(...values)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    const chart = page.locator('.metric-chart').first()
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => (await visibleMinutes()).length >= 3, 'Full-range time ticks did not render')
    const before = span(await visibleMinutes())
    const count = requests.length
    const box = await chart.locator('canvas').boundingBox()
    await page.mouse.move(box.x + box.width * 0.55, box.y + box.height * 0.4)
    for (let gesture = 0; gesture < 6; gesture += 1) {
      await page.mouse.wheel(0, -300)
      await assertTimeAxisLayout(page, `Wheel zoom ${gesture + 1}`)
    }
    await waitUntil(async() => {
      const values = await visibleMinutes()
      return values.length >= 2 && span(values) < before
    }, 'Wheel zoom did not reduce the visible interval')
    await page.setViewportSize({ width: 1280, height: 900 })
    await chart.scrollIntoViewIfNeeded()
    await assertTimeAxisLayout(page, 'Zoomed chart after resize')
    const after = await visibleMinutes()
    assert.ok(after.length >= 2 && span(after) < before, 'Responsive resizing reset the user zoom')
    assert.equal(requests.length, count, 'Client-side zoom and resizing refetched the range')
  } finally {
    await page.close()
  }
})

async function withCalendarDraftProbe(run) {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({
    locale: 'en-US', timezoneId: 'UTC', viewport: { width: 1440, height: 900 }
  })
  await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
  const requests = trackTrendRequests(page)
  try {
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await selectTrendRange(page, 'custom')
    const filter = page.locator('.trend-time-filter')
    const inputs = [
      filter.getByRole('textbox', { name: 'Start Time', exact: true }),
      filter.getByRole('textbox', { name: 'End Time', exact: true })
    ]
    const panel = page.locator('.trend-time-filter-popup:visible')
    const applied = await Promise.all(inputs.map((input) => input.inputValue()))
    assert.equal(requests.length, overviewTrendCount, 'Opening custom controls must not issue another range batch')
    await run({ page, filter, inputs, panel, applied, requests })
  } finally {
    await page.close()
  }
}

async function openCalendarDraftProbe({ page, inputs, panel }, index, draft, timing) {
  if (timing === 'early') {
    // Control the observed input-before-popup ordering, without altering product code.
    // Advancing the virtual clock is not a wall-clock sleep.
    await page.clock.pauseAt(new Date('2026-10-07T12:05:00Z'))
  }
  await inputs[index].click()
  if (timing === 'ready') await stablePopupBounds(panel)
  await inputs[index].fill(draft)
  assert.equal(await inputs[index].inputValue(), draft)
  if (timing === 'early') {
    assert.equal(await panel.count(), 0, 'The early case must type before the popup is visible')
    await page.clock.resume()
  }
  await stablePopupBounds(panel)
  assert.equal(await inputs[index].inputValue(), draft, 'Opening alone must preserve the typed draft')
}

async function hoverCalendarDraftProbe({ inputs, panel }, index) {
  // End days before the start day are disabled, so the end previews today.
  const day = index === 0 ? '3' : '7'
  const cell = panel
    .locator('.t-date-picker__cell:not(.t-date-picker__cell--additional):not(.t-date-picker__cell--disabled)')
    .filter({ hasText: new RegExp(`^${day}$`) }).first()
  // Real mouse movement exercises the user-visible calendar preview and its exit.
  await cell.hover()
  await inputs[index].hover()
}

test('calendar hover preserves exact incomplete drafts before and after popup initialization', { timeout: 60_000 }, async(t) => {
  for (const index of [0, 1]) {
    for (const timing of ['early', 'ready']) {
      await t.test(`${index === 0 ? 'start' : 'end'} / ${timing}`, async() => {
        await withCalendarDraftProbe(async(context) => {
          const { inputs, applied, requests } = context
          const draft = index === 0 ? '2026-10-03 10:12:' : '2026-10-06 11:23:'
          await openCalendarDraftProbe(context, index, draft, timing)
          await hoverCalendarDraftProbe(context, index)
          assert.equal(await inputs[index].inputValue(), draft, 'Leaving a calendar preview must restore the exact unconfirmed draft')
          assert.equal(await inputs[1 - index].inputValue(), applied[1 - index], 'A draft must not alter the other endpoint')
          assert.ok(await inputs[index].evaluate((element) => element === document.activeElement), 'Calendar hover must retain input focus')
          assert.equal(requests.length, overviewTrendCount, 'Opening, typing and hover must not submit a draft')
        })
      })
    }
  }
})

test('canceling an invalid early calendar draft restores applied dates and cannot revive it on reopen', { timeout: 30_000 }, async() => {
  await withCalendarDraftProbe(async(context) => {
    const { page, inputs, panel, applied, requests } = context
    const draft = 'not-a-date'
    await openCalendarDraftProbe(context, 1, draft, 'early')
    await hoverCalendarDraftProbe(context, 1)
    assert.equal(await inputs[1].inputValue(), draft, 'Unparseable text must survive hover while it is still being edited')
    assert.equal(requests.length, overviewTrendCount)

    await page.locator('.home-page-title').click()
    await page.locator('.trend-time-filter-popup').waitFor({ state: 'hidden' })
    await waitUntil(async() => JSON.stringify(await Promise.all(inputs.map((input) => input.inputValue()))) === JSON.stringify(applied), 'Canceling must restore the applied range')
    assert.equal(requests.length, overviewTrendCount, 'Canceling an invalid draft must not submit')

    await inputs[1].click()
    await stablePopupBounds(panel)
    await hoverCalendarDraftProbe(context, 1)
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), applied, 'A reopened picker must not restore a previously canceled draft')
    assert.equal(requests.length, overviewTrendCount)
  })
})

test('a complete early calendar draft submits its own values exactly once after hover', { timeout: 30_000 }, async() => {
  await withCalendarDraftProbe(async(context) => {
    const { page, inputs, panel, requests } = context
    const selected = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await openCalendarDraftProbe(context, 0, selected[0], 'early')
    await hoverCalendarDraftProbe(context, 0)
    assert.equal(await inputs[0].inputValue(), selected[0])
    await inputs[1].click()
    await inputs[1].fill(selected[1])
    await hoverCalendarDraftProbe(context, 1)
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), selected)
    assert.equal(requests.length, overviewTrendCount, 'Hover must not apply the complete draft early')

    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await panel.waitFor({ state: 'hidden' })
    await page.waitForLoadState('networkidle')
    const expected = await localRangeAsUTC(page, selected)
    assert.equal(requests.length, overviewTrendCount * 2, 'Confirmation must publish exactly one range-query batch')
    for (const request of requests.slice(overviewTrendCount)) {
      assert.deepEqual([request.range.start, request.range.end], expected, 'Confirmed requests must use the typed range, not stale applied dates')
    }
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), selected)
  })
})

test('typing over a calendar preview preserves invalid drafts without selecting a fallback date', { timeout: 30_000 }, async() => {
  await withCalendarDraftProbe(async(context) => {
    const { page, inputs, panel, applied, requests } = context
    const errors = []
    page.on('pageerror', (error) => errors.push(error.message))
    page.on('console', (message) => { if (message.type() === 'error') errors.push(message.text()) })
    await openCalendarDraftProbe(context, 0, '2026-10-03 10:12:34', 'ready')
    const cell = (day) => panel
      .locator('.t-date-picker__cell:not(.t-date-picker__cell--additional):not(.t-date-picker__cell--disabled)')
      .filter({ hasText: new RegExp(`^${day}$`) }).first()
    await cell('3').click()
    await inputs[0].hover()
    assert.equal(await inputs[0].inputValue(), '2026-10-03 10:12:34', 'Leaving a clicked date must retain the selection')
    await inputs[0].focus()
    await cell('4').hover()
    await cell('5').hover()
    await page.keyboard.press('ControlOrMeta+A')
    await page.keyboard.insertText('not-a-date')
    await inputs[0].hover()
    assert.equal(await inputs[0].inputValue(), 'not-a-date', 'Typing while the pointer stays over the calendar must replace the preview')
    assert.equal(await inputs[1].inputValue(), applied[1])
    await inputs[1].click()
    await cell('6').hover()
    await inputs[1].hover()
    assert.equal(await inputs[0].inputValue(), 'not-a-date', 'Hovering the other endpoint must preserve the invalid draft without parsing it')
    assert.equal(await inputs[1].inputValue(), applied[1])
    assert.equal(requests.length, overviewTrendCount, 'Neither a date pick nor invalid text may apply before confirmation')
    assert.deepEqual(errors, [], 'Invalid text must not reach the calendar date parser')
    await page.locator('.home-page-title').click()
    await panel.waitFor({ state: 'hidden' })
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), applied)
  })
})

test('list loading tables reuse visible column geometry and retain rows during refresh', { timeout: 120_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const fixtures = [
    { name: 'node', route: 'nodes', api: /\/api\/v1\/nodes$/, table: '.node-table',
      layout: 'auto', widths: ['', '', '', '', ''], minWidths: ['200px', '200px', '100px', '280px', '280px'] },
    { name: 'card', route: 'accelerators', api: /\/api\/v1\/devices$/, table: '.accelerator-table',
      layout: 'fixed', widths: ['250px', '150px', '170px', '200px', '220px', '180px', '220px', '180px'],
      minWidths: ['', '', '', '', '', '', '', ''] },
    { name: 'workload', route: 'workloads?view=containers', api: workloadListPattern, table: '.workload-table',
      layout: 'auto', widths: ['', '', '', '180px', ''], minWidths: ['', '', '', '', ''] },
  ]
  const viewports = [1440, 600]
  const createGate = () => {
    let release
    const promise = new Promise((resolve) => { release = resolve })
    return { promise, release }
  }
  for (const locale of ['en-US', 'zh-CN']) {
    for (const fixture of fixtures) {
      await t.test(`${fixture.name} ${locale}`, async() => {
        const context = await browser.newContext({ locale, viewport: { width: 1440, height: 1000 } })
        const page = await context.newPage()
        const errors = []
        page.on('pageerror', (error) => errors.push(error.message))
        const initialGate = createGate()
        let gate = initialGate
        let fetched = 0
        await page.route(fixture.api, async(route) => {
          const heldGate = gate
          const response = await route.fetch()
          const payload = await response.json()
          if (fixture.name === 'workload') {
            payload.items = payload.items.map((item) => ({ ...item, createTime: '2026-09-12T00:00:00Z' }))
          }
          fetched += 1
          await heldGate.promise
          await route.fulfill({ response, json: payload })
        })
        const geometry = (selector) => page.locator(selector).evaluate((root) => {
          const table = root.querySelector('table')
          const content = root.querySelector('.t-table__content')
          const shell = root.closest('.stateful-table')
          const toolbar = shell.parentElement.querySelector('.table-toolbar')
          const cols = [...table.querySelectorAll('colgroup col')]
          const headers = [...table.querySelectorAll('thead th')]
          return {
            labels: headers.map((header) => header.textContent.trim()),
            layout: getComputedStyle(table).tableLayout,
            widths: cols.map((col) => col.style.width),
            minWidths: cols.map((col) => col.style.minWidth),
            headerWidths: headers.map((header) => header.getBoundingClientRect().width),
            rowHeight: table.querySelector('tbody tr').getBoundingClientRect().height,
            topOffset: table.getBoundingClientRect().top - toolbar.getBoundingClientRect().bottom,
            shellWidth: shell.getBoundingClientRect().width,
            contentWidth: content.getBoundingClientRect().width,
            overflowX: getComputedStyle(content).overflowX,
            forces720: [root, ...root.querySelectorAll('*')].some((element) => getComputedStyle(element).minWidth === '720px'),
          }
        })
        const configure = async(width) => {
          await page.setViewportSize({ width, height: 1000 })
          await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
        }
        const assertColumnContract = (measured, stage) => {
          const label = `${fixture.name} ${locale} ${stage}`
          assert.equal(measured.labels.length, fixture.widths.length, `${label}: visible column count`)
          assert.equal(measured.layout, fixture.layout, `${label}: table layout`)
          assert.deepEqual(measured.widths, fixture.widths, `${label}: declared column widths`)
          assert.deepEqual(measured.minWidths, fixture.minWidths, `${label}: declared minimum column widths`)
          assert.equal(measured.forces720, false, `${label}: a table descendant forces the old 720px skeleton width`)
          assert.equal(measured.overflowX, 'auto', `${label}: the table owns horizontal scrolling`)
          assert.ok(measured.contentWidth <= measured.shellWidth + 1, `${label}: scroll content escapes its table shell`)
        }
        try {
          await page.goto(`${target}${basePath}${fixture.route}`, { waitUntil: 'domcontentloaded' })
          const skeleton = page.locator('[data-testid="stateful-table-skeleton"]')
          await skeleton.waitFor()
          const placeholderTable = skeleton.locator('.stateful-table__skeleton-table')
          assert.equal(await placeholderTable.getAttribute('inert'), '')
          assert.equal(await placeholderTable.getAttribute('tabindex'), '0')
          await placeholderTable.evaluate((table) => table.focus())
          assert.equal(await skeleton.evaluate((element) => element.contains(document.activeElement)), false,
            'Programmatic focus must not enter an aria-hidden placeholder table')
          const lastToolbarButton = page.locator('.table-toolbar button').last()
          await lastToolbarButton.focus()
          await page.keyboard.press('Tab')
          assert.equal(await skeleton.evaluate((element) => element.contains(document.activeElement)), false,
            'Keyboard navigation must skip the inert placeholder table')
          await waitUntil(() => fetched > 0, `${fixture.name}: the initial backend response was not fetched`)
          const pending = []
          for (const width of viewports) {
            await configure(width)
            const measured = await geometry('.stateful-table__skeleton-table')
            assertColumnContract(measured, `loading ${width}`)
            assert.equal(await skeleton.locator('tbody tr').count(), 5, 'Loading rows are a fixed sample, not the result count')
            assert.ok(measured.rowHeight >= 40, `${fixture.name}: the loading row is smaller than its reserved icon container`)
            pending.push(measured)
            await page.locator('.stateful-table').scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `skeleton-list-${fixture.name}-${locale}-${width}`)
          }
          initialGate.release()
          await page.locator(`${fixture.table} tbody tr`).first().waitFor()
          await skeleton.waitFor({ state: 'hidden' })
          await lastToolbarButton.focus()
          await page.keyboard.press('Tab')
          assert.equal(await page.locator(fixture.table).evaluate((element) => element.contains(document.activeElement)), true,
            'Keyboard navigation must still enter the ready table from the last toolbar button')
          for (const [index, width] of viewports.entries()) {
            await configure(width)
            const resolved = await geometry(fixture.table)
            assertColumnContract(resolved, `ready ${width}`)
            assert.deepEqual(resolved.labels, pending[index].labels, `${fixture.name}: known column labels change after loading`)
            assert.ok(Math.abs(resolved.topOffset - pending[index].topOffset) < 1, `${fixture.name}: the table moves relative to its toolbar after loading`)
            if (fixture.name !== 'workload' || width === 1440) {
              assert.ok(Math.abs(resolved.rowHeight - pending[index].rowHeight) < 1, `${fixture.name} ${locale} ${width}: default row height changes from loading ${pending[index].rowHeight}px to ready ${resolved.rowHeight}px`)
            } else {
              // The narrow auto-layout workload row can wrap unknown text; report it without promising equal height.
              t.diagnostic(`workload ${locale} ${width}: loading row ${pending[index].rowHeight}px, ready row ${resolved.rowHeight}px`)
            }
            await page.locator('.stateful-table').scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `ready-list-${fixture.name}-${locale}-${width}`)
            // Auto-layout columns may grow for real text. Only the fixed-layout card table promises equal widths.
            if (fixture.layout === 'fixed') {
              for (const [column, columnWidth] of resolved.headerWidths.entries()) {
                assert.ok(Math.abs(columnWidth - pending[index].headerWidths[column]) < 1,
                  `card ${locale} ${width}: column ${column} changes width from ${pending[index].headerWidths[column]} to ${columnWidth}`)
              }
            }
          }
          await configure(1440)
          const table = page.locator(fixture.table)
          const existingRow = await table.locator('tbody tr').first().elementHandle()
          const existingText = await table.innerText()
          const settled = await geometry(fixture.table)
          gate = createGate()
          const beforeRefresh = fetched
          const refreshName = locale === 'zh-CN' ? '刷新' : 'Refresh'
          await page.locator('.table-toolbar-right').getByRole('button', { name: refreshName, exact: true }).click()
          await waitUntil(() => fetched > beforeRefresh, `${fixture.name}: refresh did not fetch a response`)
          await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'attached' })
          assert.equal(await skeleton.count(), 0, `${fixture.name}: refresh replaced usable rows with loading placeholders`)
          assert.equal(await existingRow.evaluate((row) => row.isConnected), true, `${fixture.name}: refresh removed the previous row`)
          assert.equal(await table.innerText(), existingText, `${fixture.name}: refresh changed the previous content before a response`)
          assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'true')
          assert.ok(Math.abs((await geometry(fixture.table)).topOffset - settled.topOffset) < 1, `${fixture.name}: refresh moved the existing table`)
          await captureTrendScreenshot(page, `refresh-list-${fixture.name}-${locale}-1440`)
          gate.release()
          await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'detached' })
          assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'false')
          assert.deepEqual(errors, [])
        } finally {
          initialGate.release()
          gate.release()
          await context.close()
        }
      })
    }
  }
})

test('overview loading regions keep page containers while data arrives', { timeout: 60_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const locale of ['en-US', 'zh-CN']) {
    await t.test(locale, async() => {
      const page = await browser.newPage({ locale, viewport: { width: 1280, height: 1000 } })
      let release
      const gate = new Promise((resolve) => { release = resolve })
      await page.route(/\/api\/v1\/(?:overview\/inventory|workloads)(?:\?|$)/, async(route) => {
        const response = await route.fetch()
        await gate
        await route.fulfill({ response })
      })
      const measure = () => page.evaluate(() => {
        const height = (selector) => document.querySelector(selector)?.getBoundingClientRect().height
        return {
          resources: height('.resource-tabs'),
          chart: [...document.querySelectorAll('.metric-chart__body')].map((element) => element.getBoundingClientRect().height),
        }
      })
      try {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
        await page.locator('.card-type-skeleton').waitFor()
        const modelCard = await page.locator('.model-summary').elementHandle()
        assert.equal(await page.locator('[role="tab"][aria-busy="true"]').count(), 3)
        await page.getByRole('tabpanel').locator('.resource-statuses--loading').waitFor()
        const pending = []
        for (const width of [1280, 1366, 1440, 1920, 600]) {
          await page.setViewportSize({ width, height: 1000 })
          await waitForChartPaint(page)
          await delay(50)
          pending.push({ width, ...await measure() })
          if (width === 1280) await captureTrendScreenshot(page, `skeleton-overview-${locale}-1280`)
        }
        release()
        await page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true }).waitFor()
        assert.ok(await modelCard.evaluate(card => card.isConnected), 'The model card container must survive its loading state')
        await page.locator('.gpu-distribution .distribution-group').first().waitFor()
        const ready = []
        for (const width of [1280, 1366, 1440, 1920, 600]) {
          await page.setViewportSize({ width, height: 1000 })
          await waitForChartPaint(page)
          await delay(50)
          ready.push({ width, ...await measure() })
          if (width === 1280) await captureTrendScreenshot(page, `ready-overview-${locale}-1280`)
        }
        t.diagnostic(JSON.stringify({ locale, pending, ready }))
        assert.ok(ready.every((state) => state.chart.every((height) => height === 250)))
        for (const [index, state] of ready.entries()) {
          assert.equal(state.resources, pending[index].resources, 'Resource tabs must reserve their height while loading')
        }
      } finally {
        release()
        await page.close()
      }
    })
  }
})

test('scheduling loading preserves its snapshot and refresh record position', { timeout: 60_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const locale of ['en-US', 'zh-CN']) {
    await t.test(locale, async() => {
      const page = await browser.newPage({ locale, viewport: { width: 1280, height: 1000 } })
      const pod = { name: 'loading-snapshot', namespace: 'research', uid: 'loading-snapshot-uid', stage: 'waiting',
        schedulerName: 'hami-scheduler', reasonCodes: ['CardInsufficientMemory'], reasonSource: 'hami',
        requests: [{ container: 'main', containerKind: 'regular', resources: [{ name: 'nvidia.com/gpu', value: '1', kind: 'count' }] }] }
      let release
      let gate = new Promise((resolve) => { release = resolve })
      let requested = 0
      await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: [pendingWorkloadFixture(pod)] }))
      await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
        requested += 1
        await gate
        await route.fulfill({ json: { pod, events: [], eventStatus: 'empty' } })
      })
      try {
        await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
        await page.getByRole('button', { name: 'loading-snapshot / main', exact: true }).click()
        const dialog = page.getByRole('dialog')
        const records = dialog.locator('.scheduling-records')
        await waitUntil(() => requested === 1, 'Opening the drawer did not request its evidence')
        await dialog.locator('.sd-status-line').waitFor()
        const before = await dialog.locator('.scheduling-summary').innerText()
        assert.ok(before.includes('hami-scheduler'), 'The initial drawer must retain its real list snapshot')
        await captureTrendScreenshot(page, `skeleton-drawer-${locale}-1280`)
        release()
        const refresh = dialog.locator('.sd-header button[aria-busy]')
        await waitUntil(async() => (await refresh.getAttribute('aria-busy')) === 'false', 'Initial evidence did not finish')
        const stable = await records.boundingBox()
        const summary = await dialog.locator('.scheduling-summary').innerText()
        gate = new Promise((resolve) => { release = resolve })
        await refresh.click()
        await waitUntil(() => requested === 2, 'The drawer did not refresh')
        const during = await records.boundingBox()
        assert.equal(await dialog.locator('.scheduling-summary').innerText(), summary)
        t.diagnostic(JSON.stringify({ locale, stableRecordY: stable.y, refreshingRecordY: during.y }))
        assert.ok(Math.abs(stable.y - during.y) < 1, 'Refreshing must not move the existing evidence records')
        await captureTrendScreenshot(page, `refresh-drawer-${locale}-1280`)
        release()
      } finally {
        release()
        await page.close()
      }
    })
  }
})

test('node allocation loading follows identity and both allocation snapshots without inventing results', { timeout: 60_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const { width, first } of [{ width: 1440, first: 'devices' }, { width: 375, first: 'containers' }]) {
    await t.test(`${width}px ${first} first`, async() => {
      const page = await browser.newPage({ locale: 'en-US', viewport: { width, height: 1000 } })
      const requests = await installNodeAllocationFixture(page, nodeAllocationFixture())
      const gates = Object.fromEntries(['node', 'devices', 'containers'].map((key) => {
        let release
        const promise = new Promise((resolve) => { release = resolve })
        return [key, { promise, release, delivered: false }]
      }))
      for (const [key, pattern] of [
        ['node', `**/api/v1/nodes/${allocationNode.uid}`],
        ['devices', '**/api/v1/devices?*'],
        ['containers', `**/api/v1/nodes/${allocationNode.uid}/containers?*`],
      ]) {
        await page.route(pattern, async(route) => {
          await gates[key].promise
          await route.fallback()
          gates[key].delivered = true
        })
      }
      try {
        await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
        if (width === 375) {
          await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
          // Compare allocation layouts at the same content width.
          await page.locator('.page-aside').evaluate(async(aside) => {
            await Promise.all(aside.getAnimations().map((animation) => animation.finished))
          })
        }
        assert.equal(await page.locator('.node-allocation').count(), 0, 'Unknown node identity must not imply four real devices or a split mode')
        assert.equal(requests.length, 0, 'Allocation requests need the resolved node identity')
        await captureTrendScreenshot(page, `skeleton-node-identity-${width}`)

        gates.node.release()
        const section = page.getByRole('region', { name: 'Device allocation', exact: true })
        await section.locator('.node-device--loading').first().waitFor()
        await waitUntil(() => requests.length === 2, 'Resolved node identity did not start the two scoped snapshots')
        assert.equal(await page.locator('.detail-page-state').getAttribute('data-detail-state'), 'ready')
        assert.equal(await section.getAttribute('aria-busy'), 'true')
        assert.equal(await section.locator('.node-device--loading[aria-hidden="true"]').count(), 4)
        assert.equal(await section.locator('article[data-device-id]').count(), 0)
        assert.equal(await section.locator('button[aria-haspopup="dialog"]').count(), 0, 'Sample placeholders cannot expose occupancy actions')
        const placeholderBoxes = await section.locator('.node-device--loading').evaluateAll((items) => items.map((item) => {
          const { x, width } = item.getBoundingClientRect()
          return { x, width }
        }))
        await section.scrollIntoViewIfNeeded()
        await captureTrendScreenshot(page, `skeleton-node-allocation-${width}`)

        gates[first].release()
        await waitUntil(() => gates[first].delivered, 'The first allocation snapshot did not finish')
        assert.equal(await section.getAttribute('aria-busy'), 'true', 'One snapshot cannot establish complete occupancy')
        assert.equal(await section.locator('.node-device--loading').count(), 4)
        assert.equal(await section.locator('.split-meter__part, .split-mig__segment').count(), 0, 'An unfinished holder snapshot must not suggest free capacity')
        gates[first === 'devices' ? 'containers' : 'devices'].release()
        await section.locator('article[data-device-id]').first().waitFor()
        assert.equal(await section.getAttribute('aria-busy'), 'false')
        assert.equal(await section.locator('.node-device--loading').count(), 0)
        assert.equal(await section.locator('article[data-device-id]').count(), 4)
        assert.equal(await section.getByRole('button', { name: 'Show 4 more devices', exact: true }).count(), 1)
        const readyBoxes = await section.locator('article[data-device-id]').evaluateAll((items) => items.map((item) => {
          const { x, width } = item.getBoundingClientRect()
          return { x, width }
        }))
        for (const [index, box] of readyBoxes.entries()) {
          assert.ok(Math.abs(box.x - placeholderBoxes[index].x) < 1 && Math.abs(box.width - placeholderBoxes[index].width) < 1,
            'Known two-column or one-column allocation geometry must not change when snapshots complete')
        }
        assertNodeAllocationRequests(requests)
        await captureTrendScreenshot(page, `ready-node-allocation-${width}`)
      } finally {
        Object.values(gates).forEach((gate) => gate.release())
        await page.unrouteAll({ behavior: 'wait' })
        await page.close()
      }
    })
  }
})

test('chart loading reserves the painted plot and legend rows on narrow hourly and cross-day charts', { timeout: 60_000 }, async(t) => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const { name, now, width } of [
    { name: 'hour-wide', now: '2026-10-07T12:00:00Z', width: 1440 },
    { name: 'hour-narrow', now: '2026-10-07T12:00:00Z', width: 375 },
    { name: 'cross-day-narrow', now: '2026-10-07T00:30:00Z', width: 375 },
  ]) {
    await t.test(name, async() => {
      const page = await browser.newPage({ locale: 'en-US', timezoneId: 'UTC', viewport: { width, height: 1000 } })
      await page.clock.install({ time: new Date(now) })
      await installTimeAxisFixture(page)
      await page.addInitScript(() => {
        const prototype = CanvasRenderingContext2D.prototype
        const clearRect = prototype.clearRect
        prototype.clearRect = function(...args) {
          this.canvas.loadingProbeLines = []
          return clearRect.apply(this, args)
        }
        const beginPath = prototype.beginPath
        prototype.beginPath = function(...args) {
          this.loadingProbePath = []
          return beginPath.apply(this, args)
        }
        for (const method of ['moveTo', 'lineTo']) {
          const original = prototype[method]
          prototype[method] = function(x, y, ...args) {
            const point = new DOMPoint(x, y).matrixTransform(this.getTransform())
            this.loadingProbePath ??= []
            this.loadingProbePath.push({ method, x: point.x, y: point.y })
            return original.call(this, x, y, ...args)
          }
        }
        const stroke = prototype.stroke
        prototype.stroke = function(...args) {
          const path = this.loadingProbePath ?? []
          for (let index = 1; index < path.length; index += 1) {
            const previous = path[index - 1]
            const point = path[index]
            if (point.method === 'lineTo' && Math.abs(point.y - previous.y) < 1 && Math.abs(point.x - previous.x) > this.canvas.width / 2) {
              this.canvas.loadingProbeLines ??= []
              this.canvas.loadingProbeLines.push(point.y)
            }
          }
          return stroke.apply(this, args)
        }
      })
      let release
      const gate = new Promise((resolve) => { release = resolve })
      await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, async(route) => {
        await gate
        await route.fallback()
      })
      try {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
        await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
        const chart = page.locator('.metric-chart').first()
        const plot = chart.locator('.metric-chart__skeleton-plot')
        await plot.waitFor()
        await page.locator('.page-aside').evaluate(async(element) => {
          await Promise.all(element.getAnimations().map((animation) => animation.finished))
          await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
        })
        const pending = await chart.evaluate((element) => {
          const body = element.querySelector('.metric-chart__body').getBoundingClientRect()
          const plot = element.querySelector('.metric-chart__skeleton-plot').getBoundingClientRect()
          const legends = [...element.querySelectorAll('.metric-chart__skeleton-legend .t-skeleton__col')].map((item) => {
            const rect = item.getBoundingClientRect()
            return { top: rect.top - body.top, bottom: rect.bottom - body.top }
          })
          return { width: body.width, height: body.height, plot: { top: plot.top - body.top, bottom: plot.bottom - body.top }, legends }
        })
        assert.equal(pending.height, 250)
        assert.equal(pending.legends.length, pending.width < 360 ? 2 : 1)
        assert.ok(pending.plot.bottom < pending.legends[0].top, 'Loading plot and legend must not overlap')
        assert.ok(pending.legends.at(-1).bottom <= 250, 'Loading legend escapes the chart body')
        await page.emulateMedia({ reducedMotion: 'reduce' })
        const animations = await chart.locator('.t-skeleton__col').evaluateAll((items) => items.map((item) => ({
          self: getComputedStyle(item).animationName,
          gradient: getComputedStyle(item, '::after').animationName,
        })))
        assert.ok(animations.every(({ self, gradient }) => self === 'none' && gradient === 'none'), 'Reduced-motion users must not receive shimmer animations')
        await chart.scrollIntoViewIfNeeded()
        await captureTrendScreenshot(page, `skeleton-chart-${name}`)
        release()
        await chart.locator('canvas').waitFor()
        await assertTimeAxisLayout(page, `loading-parity-${name}`)
        const painted = await chart.locator('canvas').first().evaluate((canvas) => {
          const scale = canvas.getBoundingClientRect().width / canvas.width
          const lines = (canvas.loadingProbeLines ?? []).map((y) => y * scale)
          const texts = (canvas.drawnTexts ?? []).filter(({ text }) => /[A-Za-z]/.test(text) && !text.startsWith('UTC'))
          return {
            plot: { top: Math.min(...lines), bottom: Math.max(...lines) },
            legends: texts.map(({ text, y, bottom }) => ({ text, top: y * scale, bottom: bottom * scale })),
          }
        })
        t.diagnostic(JSON.stringify({ name, pending, painted }))
        assert.ok(Number.isFinite(painted.plot.top), 'The actual chart grid was not painted')
        assert.ok(Math.abs(pending.plot.top - painted.plot.top) <= 1.5 && Math.abs(pending.plot.bottom - painted.plot.bottom) <= 1.5,
          `${name}: loading plot ${JSON.stringify(pending.plot)} differs from painted plot ${JSON.stringify(painted.plot)}`)
        assert.equal(painted.legends.length, 2)
        const paintedRows = pending.width < 360 ? painted.legends : [painted.legends[0]]
        for (const [index, row] of pending.legends.entries()) {
          const actual = paintedRows[index]
          assert.ok(Math.abs((row.top + row.bottom) / 2 - (actual.top + actual.bottom) / 2) <= 4.5,
            `${name}: placeholder legend row ${index} is displaced from its painted label: ${JSON.stringify({ row, actual })}`)
        }
        await captureTrendScreenshot(page, `ready-chart-${name}`)
      } finally {
        release()
        await page.unrouteAll({ behavior: 'wait' })
        await page.close()
      }
    })
  }
})

const listSearchCases = [
  { route: 'nodes', endpoint: 'nodes', local: true, row: { name: 'node-1', uid: 'node-1', ip: '192.0.2.10', type: ['NVIDIA'], isSchedulable: true }, selector: '.node-table' },
  { route: 'accelerators', endpoint: 'devices', local: true, row: { uuid: 'gpu-1', nodeName: 'node-1', type: 'NVIDIA', health: true }, selector: '.accelerator-table' },
  { route: 'workloads', endpoint: 'workloads', field: 'keyword', placeholder: 'Name or namespace', value: 'worker', partial: 'work', row: workloadGroupFixture({ uid: 'dep-worker', name: 'training-worker', namespace: 'default' }), selector: '.workload-table' },
]
// Node and accelerator lists load once and filter locally; only workloads search on the server.
const serverSearchCases = listSearchCases.filter((config) => !config.local)

test('list searches distinguish empty, unmatched and failed results and recover through clear actions', { timeout: 90_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const config of serverSearchCases) {
    const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
    const queries = []
    let inventoryEmpty = true
    await page.route(workloadGroupListPattern, async(route) => {
      const query = readWorkloadQuery(route)
      if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
      if (!query.isInventoryRead) queries.push(query)
      const value = query?.filters?.[config.field]
      if (value === 'fail') return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
      const matches = !value || config.row.owner.name.includes(value) || config.row.namespace.includes(value)
      const rows = !inventoryEmpty && matches ? [config.row] : []
      return route.fulfill({ json: { items: rows, total: rows.length } })
    })
    try {
      await page.goto(`${target}${basePath}${config.route}`, { waitUntil: 'domcontentloaded' })
      const empty = page.getByTestId('stateful-table-empty')
      const search = page.getByPlaceholder(config.placeholder, { exact: true })
      await empty.getByText('No Data', { exact: true }).waitFor()
      await search.fill('unmatched')
      // The keyword searches after a short pause, without Enter.
      await waitUntil(() => queries.at(-1).filters[config.field] === 'unmatched', 'The typed keyword was not searched')
      await empty.getByText('No matching results', { exact: true }).waitFor()

      // A failed new search keeps the last result and its empty-state explanation.
      await search.fill('fail')
      await search.press('Enter')
      await page.getByTestId('stateful-table-refresh-error').waitFor()
      await empty.getByText('No matching results', { exact: true }).waitFor()
      assert.equal(await page.getByTestId('stateful-table-error').count(), 0)

      inventoryEmpty = false
      await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
      await page.locator(`${config.selector} tbody tr`).first().waitFor()
      assert.equal(await search.inputValue(), '')
      assert.equal(queries.at(-1).filters[config.field], undefined)
      assert.equal(await page.getByTestId('stateful-table-refresh-error').count(), 0)
      assert.equal(new URL(page.url()).searchParams.has('q'), false)

      await search.fill('unmatched')
      await search.press('Enter')
      await empty.getByText('No matching results', { exact: true }).waitFor()
      await search.hover()
      await search.locator('..').locator('.t-input__suffix-clear').click()
      await page.locator(`${config.selector} tbody tr`).first().waitFor()
      assert.equal(queries.at(-1).filters[config.field], undefined, 'Clearing the input must fetch immediately')

      await search.fill(config.partial)
      await search.press('Enter')
      await waitUntil(() => queries.at(-1).filters.keyword === config.partial, 'Workload partial keyword was not submitted')
      await page.locator(`${config.selector} tbody tr`).first().waitFor()
      assert.equal(await empty.count(), 0)
      await search.fill(` ${config.value} `)
      await search.press('Enter')
      await page.locator(`${config.selector} tbody tr`).first().waitFor()
      assert.equal(queries.at(-1).filters[config.field], config.value)

      await search.fill('fail')
      await search.press('Enter')
      await page.getByTestId('stateful-table-refresh-error').waitFor()
      assert.equal(await page.locator(`${config.selector} tbody tr`).count(), 1, 'Failure must preserve the previous result')
      await page.reload({ waitUntil: 'domcontentloaded' })
      await page.getByTestId('stateful-table-error').waitFor()
      assert.equal(await empty.count(), 0, 'An initial failed filtered request is an error, not no results')
    } finally {
      await page.close()
    }
  }
})

test('list no-match recovery fits common screen widths in both languages', { timeout: 90_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const locale of ['en-US', 'zh-CN']) {
    for (const config of listSearchCases) {
      const page = await browser.newPage({ locale, viewport: { width: 1366, height: 900 } })
      if (config.endpoint === 'devices') await routePhysicalFixture(page, [])
      await page.route(config.endpoint === 'workloads' ? workloadGroupListPattern : `**/api/v1/${config.endpoint}`, (route) => route.fulfill({ json: config.local ? listFixture(config.endpoint === 'devices' ? 'gpus' : config.endpoint, []) : { items: [], total: 0 } }))
      try {
        await page.goto(`${target}${basePath}${config.route}`, { waitUntil: 'domcontentloaded' })
        await page.getByTestId('stateful-table-empty').waitFor()
        const search = page.locator('.table-toolbar input:not([readonly])').last()
        await search.fill('no-match')
        await search.press('Enter')
        const clearLabel = locale === 'en-US' ? 'Clear filters' : '清除筛选'
        const action = page.getByRole('button', { name: clearLabel, exact: true })
        await action.waitFor()
        for (const width of [1280, 1366, 1440, 1920]) {
          await page.setViewportSize({ width, height: 900 })
          for (const collapsed of [false, true]) {
            if (collapsed) await page.getByRole('button', { name: locale === 'en-US' ? 'Collapse sidebar' : '收起侧栏', exact: true }).click()
            await action.scrollIntoViewIfNeeded()
            const dimensions = await page.evaluate(() => ({ document: document.documentElement.scrollWidth, viewport: window.innerWidth }))
            assert.ok(dimensions.document <= dimensions.viewport, `${config.route} ${locale} ${width}: ${JSON.stringify(dimensions)}`)
            const bounds = await action.boundingBox()
            assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= width, 'Recovery button is clipped')
            if (!collapsed && (width === 1366 || width === 1920)) await captureTrendScreenshot(page, `p5-${config.route}-${locale}-${width}`)
            if (collapsed) await page.getByRole('button', { name: locale === 'en-US' ? 'Expand sidebar' : '展开侧栏', exact: true }).click()
          }
        }
      } finally {
        await page.close()
      }
    }
  }
})

test('clearing list filters removes route filters while the input clear preserves other filters', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const config of [
    { ...listSearchCases[2], query: 'status=pending&nodeName=node-1&deviceId=gpu-1&page=2' },
  ]) {
    const page = await browser.newPage({ locale: 'en-US' })
    const queries = []
    await page.route(workloadGroupListPattern, (route) => {
      const query = readWorkloadQuery(route)
      if (!query.isSummaryRead && !query.isInventoryRead) queries.push(query)
      return route.fulfill({ json: config.local ? listFixture(config.endpoint, []) : { items: [], total: 0 } })
    })
    try {
      await page.goto(`${target}${basePath}${config.route}?${config.query}`, { waitUntil: 'domcontentloaded' })
      const empty = page.getByTestId('stateful-table-empty')
      await empty.getByText('No matching results', { exact: true }).waitFor()
      const search = page.getByPlaceholder(config.placeholder, { exact: true })
      await search.fill('unmatched')
      await search.press('Enter')
      await waitUntil(() => queries.at(-1).filters[config.field] === 'unmatched', 'Search was not applied')
      await search.hover()
      await search.locator('..').locator('.t-input__suffix-clear').click()
      await waitUntil(() => !queries.at(-1).filters[config.field], 'Input was not cleared')
      if (config.field === 'keyword') {
        assert.deepEqual(queries.at(-1).filters, { status: 'pending', nodeName: 'node-1', deviceId: 'gpu-1' })
        assert.equal(queries.at(-1).page, 1)
      }
      await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
      await empty.getByText('No Data', { exact: true }).waitFor()
      await waitUntil(() => new URL(page.url()).search === '', 'Cleared route filters must not return on reload')
      assert.deepEqual(queries.at(-1).filters, {})
      await page.reload({ waitUntil: 'domcontentloaded' })
      await empty.getByText('No Data', { exact: true }).waitFor()
      assert.equal(await empty.getByRole('button').count(), 0)
    } finally {
      await page.close()
    }
  }
})

const localSearchRows = {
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
const localSearchPages = [
  {
    route: 'nodes', endpoint: 'nodes', selector: '.node-table', placeholder: 'Search name, IP or model',
    cases: [['12.3', 1], ['a100sxm4', 1], ['NODE 12', 2], ['h100 npu', 0]],
    linked: { keyword: '12.3', path: '/nodes/node-a' },
    routeQuery: 'schedulingEligibility=temporarilyUnschedulable&q=node', routeRows: 1, kept: 'schedulingEligibility',
  },
  {
    route: 'accelerators', endpoint: 'gpus', selector: '.accelerator-table', placeholder: 'Search device ID, model or node',
    cases: [['f95362fb-79f5', 1], ['79F5', 1], ['node-b', 1], ['ascend 7d98', 1], ['sxm', 2], ['zzz', 0]],
    linked: { keyword: 'f95362fb', path: '/accelerators/GPU-f95362fb-79f5-57bb-9972-86156cd5f525' },
    routeQuery: 'type=NVIDIA-A100-SXM4-80GB&q=gpu', routeRows: 1, kept: 'type',
  },
]
const mockLocalSearchLists = async(page, counts = {}) => {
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

test('node and accelerator keywords match fragments of several fields while typing and survive reload and Back', { timeout: 90_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  for (const config of localSearchPages) {
    const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
    const counts = await mockLocalSearchLists(page)
    try {
      await page.goto(`${target}${basePath}${config.route}`, { waitUntil: 'domcontentloaded' })
      const rows = page.locator(`${config.selector} tbody tr`)
      await waitUntil(async() => await rows.count() === 3, `${config.route}: all rows must load first`)
      const loaded = counts[config.endpoint]
      const search = page.getByPlaceholder(config.placeholder, { exact: true })
      const empty = page.getByTestId('stateful-table-empty')
      for (const [keyword, expected] of config.cases) {
        await search.fill(keyword)
        if (expected) await waitUntil(async() => await empty.count() === 0 && await rows.count() === expected, `${config.route} "${keyword}" must leave ${expected} rows`)
        else await empty.getByText('No matching results', { exact: true }).waitFor()
        await waitUntil(() => new URL(page.url()).searchParams.get('q') === keyword.trim(), `${config.route} "${keyword}" must be in the URL`)
      }
      assert.equal(counts[config.endpoint], loaded, 'Typing must filter locally without requests')

      await search.fill(config.linked.keyword)
      await page.reload({ waitUntil: 'domcontentloaded' })
      await waitUntil(async() => await search.inputValue() === config.linked.keyword && await rows.count() === 1, 'Reload must restore the keyword')
      await rows.first().getByRole('cell').first().getByRole('link').click()
      await waitUntil(() => new URL(page.url()).pathname.endsWith(config.linked.path), 'The row must open its detail page')
      await page.goBack({ waitUntil: 'domcontentloaded' })
      await waitUntil(async() => await search.inputValue() === config.linked.keyword && await rows.count() === 1, 'Back must return to the same filtered list')

      // Filters from a link combine with the keyword; clearing the input keeps them, Clear filters drops all.
      await page.goto(`${target}${basePath}${config.route}?${config.routeQuery}`, { waitUntil: 'domcontentloaded' })
      await waitUntil(async() => await rows.count() === config.routeRows, `${config.route}: route filters and keyword must combine`)
      await search.hover()
      await search.locator('..').locator('.t-input__suffix-clear').click()
      await waitUntil(() => !new URL(page.url()).searchParams.has('q'), 'Clearing the input must drop q')
      assert.equal(new URL(page.url()).searchParams.has(config.kept), true, 'Clearing the input must keep other filters')
      await search.fill('zzz')
      await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
      await waitUntil(async() => await rows.count() === 3 && new URL(page.url()).search === '', 'Clear filters must drop every filter')
      assert.equal(await search.inputValue(), '')
    } finally {
      await page.close()
    }
  }
})

test('node pagination keeps the detail return position and adjusts to filters and a shorter list', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  let nodes = Array.from({ length: 25 }, (_, i) => ({
    ...localSearchRows.nodes[0], name: `gpu-${i + 1}`, uid: `node-${i + 1}`,
  }))
  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', nodes) }))
  const rows = page.locator('.node-table tbody tr')
  const expectPage = async(firstNode, count) => {
    await rows.first().getByText(firstNode, { exact: true }).waitFor()
    assert.equal(await rows.count(), count)
  }
  try {
    await page.goto(`${target}${basePath}nodes?q=gpu&page=2`)
    await expectPage('gpu-11', 10)
    await page.reload()
    await expectPage('gpu-11', 10)
    await page.locator('.table-plus-pagination').getByText('3', { exact: true }).click()
    await expectPage('gpu-21', 5)
    await rows.first().getByRole('link', { name: 'gpu-21', exact: true }).click()
    await page.waitForURL('**/nodes/node-21?*')
    await page.goBack()
    await expectPage('gpu-21', 5)

    nodes = nodes.slice(0, 12)
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await expectPage('gpu-11', 2)
    const search = page.getByPlaceholder('Search name, IP or model', { exact: true })
    await search.fill('GPU ')
    await page.waitForURL((url) => url.searchParams.get('q') === 'GPU')
    await expectPage('gpu-11', 2)
    await search.fill('a100')
    await expectPage('gpu-1', 10)
    assert.equal(await page.locator('.table-plus-pagination-total').innerText(), '12 items')
    const footer = page.locator('.table-plus-pagination')
    await footer.getByText('2', { exact: true }).click()
    await expectPage('gpu-11', 2)
    await footer.getByRole('textbox').click()
    await page.getByText('20 / page', { exact: true }).click()
    await expectPage('gpu-1', 12)
    await page.waitForURL((url) => url.searchParams.get('pageSize') === '20' && !url.searchParams.has('page'))
    await page.reload()
    await expectPage('gpu-1', 12)
  } finally {
    await page.close()
  }
})

test('node rankings open the same node UID as the current table after a node is replaced', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const name = 'gpu-worker'
  let uid = 'old-node'
  let nodeListCalls = 0
  await page.route('**/api/v1/nodes', (route) => {
    nodeListCalls += 1
    return route.fulfill({ json: listFixture('nodes', [
      { name, uid, ip: '192.0.2.2', type: [], providers: ['NVIDIA'], computeUtilizationPercent: 80, isReady: true, isSchedulable: true },
      { name: 'registered', uid: 'registered-uid', ip: '192.0.2.3', type: ['A100'], providers: ['NVIDIA'], isReady: true, isSchedulable: true,
        coreTotal: 100, coreUsed: 0, coreAllocationPercent: 0, memoryTotal: 1024 },
    ]) })
  })
  try {
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    const row = page.locator('.node-table').getByRole('link', { name, exact: true })
    assert.equal(await row.getAttribute('href'), `${basePath}nodes/${uid}?nodeName=${name}`)
    const rows = page.locator('.node-table tbody tr')
    assert.equal(await rows.filter({ has: page.getByRole('link', { name, exact: true }) }).getByText('--', { exact: true }).count(), 2)
    const registered = rows.filter({ has: page.getByRole('link', { name: 'registered', exact: true }) })
    await registered.getByText('0%', { exact: true }).waitFor()
    assert.equal(await registered.getByText('--', { exact: true }).count(), 1, 'An unknown numerator must not become zero')
    const chart = page.locator('.home-block').filter({ has: page.locator('.tab-top-switch') }).first()
    await chart.locator('.tab-top-switch button').nth(1).click()
    const ranking = chart.getByText(name, { exact: true })
    await ranking.waitFor()
    uid = 'replacement-node'
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(async() => (await row.getAttribute('href')).includes(uid), 'Refresh must show the replacement')
    const detailRequest = page.waitForRequest((request) => new URL(request.url()).pathname.endsWith(`/api/v1/nodes/${uid}`))
    await ranking.click()
    await page.waitForURL(`**/nodes/${uid}?nodeName=${name}`)
    await detailRequest
    assert.equal(nodeListCalls, 2, 'Both links must use the same accelerator roster per load or refresh')
  } finally {
    await page.close()
  }
})

test('Ascend node rates and capacity come from one inventory snapshot, with per-node physical allocation history', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const node = { uid: 'ascend-uid', name: 'ascend-host', providers: ['Ascend'], coreAllocationPercent: 29.6875, memoryAllocationPercent: 0,
    computeUtilizationPercent: 25, memoryUsagePercent: 50,
    coreTotal: 800, memoryTotal: 8192, isReady: true, isSchedulable: true }
  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', [node]) }))
  await page.route(`**/api/v1/nodes/${node.uid}`, (route) => route.fulfill({ json: { ...node, inventoryCoverage: coverageFixture('device', 8) } }))
  const trendQueries = []
  page.on('request', (request) => {
    const parsed = new URL(request.url())
    if (parsed.pathname.endsWith('/api/v1/telemetry/trends')) {
      trendQueries.push(Object.fromEntries(parsed.searchParams))
    }
  })
  try {
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    const row = page.locator('.node-table tbody tr').first()
    await row.getByText('29.69%', { exact: true }).waitFor()
    await row.getByText('0%', { exact: true }).waitFor()
    const rankings = page.locator('.tab-top-list')
    await rankings.nth(0).getByText('29.69 %', { exact: true }).waitFor()
    await rankings.nth(1).getByText('0 %', { exact: true }).waitFor()
    await row.getByRole('link', { name: node.name, exact: true }).click()
    const cards = page.locator('.node-system-resource-cards .resource-card')
    await cards.first().getByText('29.69%', { exact: true }).waitFor()
    await cards.last().getByText('0.00%', { exact: true }).waitFor()
    assert.equal(await cards.first().locator('.resource-card-value').innerText(), '8')
    assert.equal(await cards.last().locator('.resource-card-value').innerText(), '8.00 GiB')
    await waitUntil(() => trendQueries.some((q) => q.scope === 'node' && q.node === node.name && q.node_uid === node.uid),
      'Node trends must scope /api/v1/telemetry/trends to the opened node')
    await cards.first().getByText('25.00%', { exact: true }).waitFor()
    await cards.last().getByText('50.00%', { exact: true }).waitFor()
  } finally {
    await page.close()
  }
})

test('node detail distinguishes a removed node from an incomplete inventory or a missing API route', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  let response
  await page.route('**/api/v1/nodes/*', (route) => route.fulfill(response))
  try {
    for (const [status, json, state] of [
      [404, { reason: 'RESOURCE_NODE_NOT_FOUND' }, 'missing'],
      [503, { reason: 'NODE_INVENTORY_UNAVAILABLE' }, 'error'],
      [404, { reason: 'ROUTE_NOT_FOUND' }, 'error'],
      [200, { uid: 'removed-uid', name: 'old-server-node' }, 'error'],
    ]) {
      response = { status, json }
      await page.goto(`${target}${basePath}nodes/removed-uid`)
      await page.getByTestId(`detail-page-${state}`).waitFor()
    }
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: { list: [] } }))
    await page.goto(`${target}${basePath}nodes`)
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await page.getByTestId('stateful-table-empty').count(), 0, 'An older roster cannot confirm there are no nodes')
  } finally {
    await page.close()
  }
})

test('accelerators restore page and node filters from the URL when the data arrives late', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const gpus = Array.from({ length: 25 }, (_, index) => ({ uuid: `GPU-${String(index).padStart(2, '0')}`, nodeName: 'gpu-node-a', nodeUid: 'node-a', vendor: 'NVIDIA', type: 'NVIDIA-A100-SXM4-80GB', health: true }))
  await routePhysicalFixture(page, gpus)
  let release
  const gate = new Promise((resolve) => { release = resolve })
  await page.route('**/api/v1/devices', async(route) => {
    await gate
    return route.fulfill({ json: { list: gpus } })
  })
  await page.route('**/api/v1/nodes', async(route) => {
    await gate
    return route.fulfill({ json: { list: localSearchRows.nodes } })
  })
  try {
    const query = 'type=NVIDIA-A100-SXM4-80GB&nodeName=gpu-node-a&page=3'
    await page.goto(`${target}${basePath}accelerators?${query}`, { waitUntil: 'domcontentloaded' })
    await page.waitForTimeout(500)
    assert.equal(new URL(page.url()).search, `?${query}`, 'Loading must not rewrite the restored filters or page')
    release()
    const rows = page.locator('.accelerator-table tbody tr')
    await waitUntil(async() => await rows.count() === 5, 'Page 3 of 25 rows must show the last 5 rows')
    assert.match(await rows.first().textContent(), /GPU-20/)
    assert.equal(new URL(page.url()).search, `?${query}`, 'The restored page and node must survive the late data')
  } finally {
    await page.close()
  }
})

test('long node filter options show the first matches and keep scoping accurate after changes', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const errors = []
  page.on('pageerror', (error) => errors.push(error.message))
  const nodes = Array.from({ length: 150 }, (_, index) => ({ name: `node-${String(index).padStart(3, '0')}`, uid: `uid-${index}`, ip: `10.0.${index}.1`, type: [index % 3 ? 'NVIDIA-A100-SXM4-80GB' : 'NVIDIA-H100-SXM5-80GB'], isSchedulable: true, isReady: true }))
  await routePhysicalFixture(page, nodes.map(node => ({
    uuid: 'GPU-' + node.name, nodeName: node.name, nodeUid: node.uid, type: node.type[0], vendor: 'NVIDIA', health: true,
  })))
  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: { list: nodes } }))
  await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: nodes.map((node) => ({ uuid: `GPU-${node.name}`, nodeName: node.name, type: node.type[0], health: true })) } }))
  const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
  const popover = page.locator('.filter-popover')
  const searchInput = popover.locator('.filter-popover__search-input')
  const options = popover.locator('.filter-option')
  const hint = popover.locator('.filter-popover__more')
  try {
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await page.locator('.accelerator-table tbody tr').count() > 0, 'Accelerators must load')
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 101, 'All plus the first 100 node options must render')
    assert.equal((await hint.textContent()).trim(), '50 more not shown. Keep typing to narrow the list.')
    await searchInput.fill('10.0.14')
    await waitUntil(async() => await options.count() === 11 && await hint.count() === 0, 'Typing must search every node, not only the rendered ones')

    // Narrow the node scope by model, restore it, then pick a node.
    await popover.locator('.filter-rail-item', { hasText: 'GPU Model' }).click()
    await searchInput.fill('h100')
    await waitUntil(async() => await options.count() === 1, 'One H100 model must remain')
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('type') === 'NVIDIA-H100-SXM5-80GB', 'The model must apply')
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 51, 'H100 scope must leave its 50 nodes and All')
    await popover.locator('.filter-rail-item', { hasText: 'GPU Model' }).click()
    await searchInput.fill('')
    await options.filter({ hasText: 'All GPU Models' }).click()
    await waitUntil(() => !new URL(page.url()).searchParams.has('type'), 'All models must clear the model')
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 101, 'The restored scope must show All plus the first 100 nodes again')
    await searchInput.fill('node-049')
    await waitUntil(async() => await options.count() === 1)
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('nodeName') === 'node-049', 'Picking node-049 must apply')
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    assert.deepEqual(errors, [])
  } finally {
    await page.close()
  }
})

test('workload keywords search after a pause, at once on Enter or clear, and not during IME composition', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const queries = []
  const rows = [
    workloadGroupFixture({ uid: 'dep-a', name: 'Training-Job-worker', namespace: 'team-a' }),
    workloadGroupFixture({ uid: 'dep-b', name: 'inference', namespace: 'team-b' }),
  ]
  await page.route(workloadGroupListPattern, (route) => {
    const query = readWorkloadQuery(route)
    if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
    if (!query.isInventoryRead) queries.push(query)
    const keyword = (query?.filters?.keyword ?? '').toLowerCase()
    const items = rows.filter((row) => !keyword || [row.owner.name, row.namespace].some((field) => field.toLowerCase().includes(keyword)))
    return route.fulfill({ json: { items, total: items.length } })
  })
  const keywords = () => queries.map((query) => query?.filters?.keyword ?? '')
  try {
    // Older links searched with ?name=; they still apply and are rewritten to ?q=.
    await page.goto(`${target}${basePath}workloads?name=TEAM-A`, { waitUntil: 'domcontentloaded' })
    const search = page.getByPlaceholder('Name or namespace', { exact: true })
    const tableRows = page.locator('.workload-table tbody tr')
    await waitUntil(async() => await search.inputValue() === 'TEAM-A' && await tableRows.count() === 1, 'A legacy name link must apply as the keyword')
    await waitUntil(() => new URL(page.url()).searchParams.get('q') === 'TEAM-A' && !new URL(page.url()).searchParams.has('name'), 'The legacy link must move to q')
    assert.equal(keywords().at(-1), 'TEAM-A')

    await search.fill('')
    await search.press('Enter')
    await waitUntil(async() => await tableRows.count() === 2, 'Clearing must restore every workload')
    let count = queries.length
    await search.pressSequentially('infer', { delay: 40 })
    await waitUntil(() => keywords().at(-1) === 'infer', 'Typing must search after a pause')
    assert.equal(queries.length, count + 1, 'Typing must send one request, not one per keystroke')

    count = queries.length
    await search.fill('worker')
    await search.press('Enter')
    await waitUntil(() => keywords().at(-1) === 'worker', 'Enter must search at once')
    await page.waitForTimeout(400)
    assert.equal(queries.length, count + 1, 'Enter must not leave a second delayed request')

    count = queries.length
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })))
    await search.fill('训练')
    await search.dispatchEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true })
    await page.waitForTimeout(400)
    assert.equal(queries.length, count, 'Text being composed must not search')
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '训练' })))
    await waitUntil(() => keywords().at(-1) === '训练', 'Finishing composition must search')

    // A pause already queued before composition starts must not search the half-typed text.
    count = queries.length
    await search.fill('team-')
    await page.waitForTimeout(100)
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })))
    await page.waitForTimeout(400)
    assert.equal(queries.length, count, 'A queued search must not fire during composition')
    await search.fill('team-训')
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '训' })))
    await waitUntil(() => keywords().at(-1) === 'team-训', 'Finishing composition must search the composed text')
    await page.waitForTimeout(400)
    assert.equal(queries.length, count + 1, 'Composition must end with exactly one search')

    await search.hover()
    await search.locator('..').locator('.t-input__suffix-clear').click()
    await waitUntil(() => keywords().at(-1) === '' && !new URL(page.url()).searchParams.has('q'), 'Clearing the input must search at once')
  } finally {
    await page.close()
  }
})

test('long workload device filters keep node scoping and search accurate inside FilterPopover', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const errors = []
  page.on('pageerror', (error) => errors.push(error.message))
  const nodes = ['node-a', 'node-b', 'node-c'].map((name, index) => ({ name, uid: `uid-${name}`, ip: `10.0.${index}.1`, type: ['NVIDIA-A100-SXM4-80GB'], isSchedulable: true, isReady: true }))
  const gpus = Array.from({ length: 150 }, (_, index) => ({ uuid: `GPU-${String(index).padStart(3, '0')}`, nodeName: nodes[Math.floor(index / 50)].name, type: 'NVIDIA-A100-SXM4-80GB', health: true }))
  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: { list: nodes } }))
  await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: gpus } }))
  await page.route(workloadGroupListPattern, (route) => route.fulfill({ json: { items: [], total: 0 } }))
  const filterButton = page.locator('.workload-filters .filter-popover-trigger')
  const popover = page.locator('.filter-popover')
  const searchInput = popover.locator('.filter-popover__search-input')
  const options = popover.locator('.filter-option')
  try {
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 4, 'All node options must load')
    await searchInput.fill('10.0.1')
    await waitUntil(async() => await options.count() === 1, 'One node must match the IP fragment')
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('nodeName') === 'node-b', 'The node must apply')
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 51, 'The node scope must leave its 50 devices and All')
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await options.filter({ hasText: 'All Nodes' }).click()
    await waitUntil(() => !new URL(page.url()).searchParams.has('nodeName'), 'All Nodes must clear the node')
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 101, 'The restored scope must show All plus the first 100 devices')
    await searchInput.fill('GPU-120')
    await waitUntil(async() => await options.count() === 1, 'One device must match')
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('deviceId') === 'GPU-120', 'The matched device must be picked')
    await searchInput.fill('no-such-device')
    await waitUntil(async() => await options.count() === 0, 'Nothing must match')
    await popover.locator('.filter-popover__empty').waitFor()
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    assert.equal(new URL(page.url()).searchParams.get('deviceId'), 'GPU-120', 'Closing with no matches must keep the device')
    assert.deepEqual(errors, [])
  } finally {
    await page.close()
  }
})

test('dropdown searches start from every option after the popup closes', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  await mockLocalSearchLists(page)
  await page.route(workloadGroupListPattern, (route) => route.fulfill({ json: { items: [], total: 0 } }))
  try {
    for (const path of ['workloads', 'accelerators']) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'domcontentloaded' })
      const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
      const popover = page.locator('.filter-popover')
      const searchInput = popover.locator('.filter-popover__search-input')
      const options = popover.locator('.filter-option')
      await filterButton.click()
      await popover.waitFor()
      await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
      await waitUntil(async() => await options.count() === 4, `${path}: all node options must show`)
      await searchInput.fill('56.7')
      await waitUntil(async() => await options.count() === 1)
      await page.keyboard.press('Escape')
      await popover.waitFor({ state: 'hidden' })
      await filterButton.click()
      await popover.waitFor()
      assert.equal(await searchInput.inputValue(), '', `${path}: the reopened input must be empty`)
      await waitUntil(async() => await options.count() === 4, `${path}: the reopened list must show every node`)
      await searchInput.fill('12.9')
      await waitUntil(async() => await options.count() === 1)
      assert.deepEqual(await options.locator('.select-option-label__main').allTextContents(), ['npu-node-c'])
      await page.keyboard.press('Escape')
      await popover.waitFor({ state: 'hidden' })
    }
  } finally {
    await page.close()
  }
})

test('workload filter popover shows how many workloads each node and device would list', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  await mockLocalSearchLists(page)
  let counts = { nodeCounts: { 'gpu-node-a': 3, 'gpu-node-b': 1 }, deviceCounts: { 'GPU-f95362fb-79f5-57bb-9972-86156cd5f525': 2 } }
  await page.route(workloadGroupListPattern, (route) => {
    const query = readWorkloadQuery(route)
    if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
    return route.fulfill({ json: { items: [], total: 0, ...counts } })
  })
  const filterButton = page.locator('.workload-filters .filter-popover-trigger')
  const popover = page.locator('.filter-popover')
  const options = popover.locator('.filter-option')
  const countOf = async(name) => {
    const option = options.filter({ has: page.locator('.select-option-label__main', { hasText: name }) })
    return { text: (await option.locator('.select-option-label__count').textContent())?.trim(), title: await option.locator('.select-option-label__count').getAttribute('title') }
  }
  try {
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 4, 'All node options must load')
    assert.deepEqual(await countOf('gpu-node-a'), { text: '3', title: '3 workloads' })
    assert.deepEqual(await countOf('gpu-node-b'), { text: '1', title: '1 workload' })
    assert.deepEqual(await countOf('npu-node-c'), { text: '0', title: '0 workloads' }, 'A node missing from the counts has no workloads')
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 4, 'All device options must load')
    assert.deepEqual(await countOf('GPU-f95362fb'), { text: '2', title: '2 workloads' })
    assert.deepEqual(await countOf('GPU-0b1c2d3e'), { text: '0', title: '0 workloads' })
    await page.keyboard.press('Escape')

    // Counts follow the latest list response, for example after the status changes.
    counts = { nodeCounts: { 'gpu-node-a': 1 }, deviceCounts: {} }
    await page.getByRole('group', { name: 'Status', exact: true }).getByRole('button', { name: /Abnormal/ }).click()
    await waitUntil(async() => {
      await filterButton.click()
      await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
      const text = (await countOf('gpu-node-a')).text
      await page.keyboard.press('Escape')
      return text === '1'
    }, 'Node counts must follow the new status')

    // Older backends send no counts, and then the options show none.
    counts = {}
    await page.reload({ waitUntil: 'domcontentloaded' })
    await filterButton.click()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 4, 'All node options must load')
    assert.equal(await options.locator('.select-option-label__count').count(), 0)
  } finally {
    await page.close()
  }
})

test('node and accelerator filter popovers show how many rows each option would list', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  await mockLocalSearchLists(page)
  const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
  const popover = page.locator('.filter-popover')
  const options = popover.locator('.filter-option')
  const shown = () => popover.locator('.select-option-label').evaluateAll((labels) => labels.map((label) => {
    const main = label.querySelector('.select-option-label__main')
    const text = document.createRange()
    text.selectNodeContents(main)
    return { label: main.textContent, count: Number(label.querySelector('.select-option-label__count').textContent), cut: text.getBoundingClientRect().width > main.getBoundingClientRect().width }
  }))
  const countsOf = async() => Object.fromEntries((await shown()).map(({ label, count }) => [label, count]))
  try {
    await page.goto(`${target}${basePath}nodes?q=gpu`, { waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await page.locator('.node-table tbody tr').count() === 2, 'The keyword must leave two nodes')
    const nodeStatus = page.getByRole('group', { name: 'Node Status' })
    await nodeStatus.getByRole('button', { name: 'Schedulable 2', exact: true }).waitFor()
    await nodeStatus.getByRole('button', { name: 'Temporarily Unschedulable 0', exact: true }).waitFor()
    await filterButton.click()
    await popover.waitFor()
    await waitUntil(async() => await options.count() === 4, 'Model options must show')
    assert.deepEqual(await countsOf(), { 'NVIDIA-A100-SXM4-80GB': 1, 'NVIDIA-H100-SXM5-80GB': 1, Ascend910B4: 0 })
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })

    // Picking a model drops a node that does not carry it, so that model counts every node.
    await page.goto(`${target}${basePath}accelerators?nodeName=gpu-node-b`, { waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await page.locator('.accelerator-table tbody tr').count() === 1, 'The node must leave one card')
    await filterButton.click()
    await popover.waitFor()
    await waitUntil(async() => await options.count() === 4, 'Model options must show')
    assert.deepEqual(await countsOf(), { 'NVIDIA-A100-SXM4-80GB': 1, 'NVIDIA-H100-SXM5-80GB': 1, Ascend910B4: 1 })
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    await page.locator('.list-keyword-search input').fill('gpu')
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 4, 'Node options must show')
    assert.deepEqual(await countsOf(), { 'gpu-node-a': 1, 'gpu-node-b': 1, 'npu-node-c': 0 })
  } finally {
    await page.close()
  }
})

test('node and accelerator filter counts wait for a loaded list and fit their labels', { timeout: 90_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const zeros = (counts) => Object.fromEntries(Object.keys(counts).map((key) => [key, 0]))
  for (const config of [
    { route: 'nodes', endpoint: 'nodes', loaded: { All: 3, Schedulable: 2, 'Temporarily Unschedulable': 1 } },
    { route: 'accelerators', endpoint: 'gpus', loaded: { All: 3, Normal: 3, Abnormal: 0 } },
  ]) {
    const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
    await mockLocalSearchLists(page)
    let answer = 'hold'
    const held = []
    const isGPU = config.endpoint === 'gpus'
    const fixture = list => isGPU ? physicalFixture(list) : listFixture(config.endpoint, list)
    await page.route(isGPU ? '**/api/v1/overview/inventory' : '**/api/v1/nodes', (route) => {
      if (answer === 'hold') held.push(route)
      else if (answer === 'fail') route.fulfill({ status: 500, json: { message: 'unavailable' } })
      else route.fulfill({ json: fixture(answer === 'empty' ? [] : localSearchRows[config.endpoint]) })
    })
    const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
    const popover = page.locator('.filter-popover')
    const options = popover.locator('.filter-option')
    const shownLabels = () => popover.locator('.select-option-label').evaluateAll((labels) => labels.map((label) => {
      const main = label.querySelector('.select-option-label__main')
      const text = document.createRange()
      text.selectNodeContents(main)
      const count = label.querySelector('.select-option-label__count')
      return { label: main.textContent, count: count ? Number(count.textContent) : null, cut: text.getBoundingClientRect().width > main.getBoundingClientRect().width + 0.01 }
    }))
    const countsShown = () => page.locator('.inventory-list-filters .segmented-control__option').evaluateAll(options =>
      Object.fromEntries(options.filter(el => el.querySelector('.segmented-control__count'))
        .map(el => [el.querySelector('.segmented-control__label').textContent, Number(el.querySelector('.segmented-control__count').textContent)])))
    const release = (list) => Promise.all(held.splice(0).map((route) => route.fulfill(list ? { json: fixture(list) } : { status: 500, json: { message: 'unavailable' } })))
    try {
      await page.goto(`${target}${basePath}${config.route}`, { waitUntil: 'domcontentloaded' })
      await waitUntil(() => held.length > 0, `${config.route}: the list must be requested`)
      assert.deepEqual(await countsShown(), {}, `${config.route}: a loading list has no counts yet`)
      answer = 'fail'
      await release()
      await page.locator('[data-testid="stateful-table-retry"]').waitFor()
      assert.deepEqual(await countsShown(), {}, `${config.route}: a list that failed to load has no counts`)
      answer = 'empty'
      await page.locator('[data-testid="stateful-table-retry"]').click()
      await waitUntil(async() => (await countsShown())[Object.keys(config.loaded)[0]] === 0, `${config.route}: a loaded empty list must count 0`)
      assert.deepEqual(await countsShown(), zeros(config.loaded))
      answer = 'rows'
      await page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true }).click()
      await waitUntil(async() => JSON.stringify(await countsShown()) === JSON.stringify(config.loaded), `${config.route}: loaded rows must be counted`)
      answer = 'fail'
      await page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true }).click()
      await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
      assert.deepEqual(await countsShown(), config.loaded, `${config.route}: a failed refresh keeps the counts of the rows still shown`)

      if (config.route === 'nodes') continue
      await filterButton.click()
      await popover.waitFor()
      await waitUntil(async() => await options.count() > 1, `${config.route}: options must show`)
      assert.deepEqual((await shownLabels()).filter(({ cut }) => cut), [], 'Filter counts must fit beside the model')
      await page.keyboard.press('Escape')
      await popover.waitFor({ state: 'hidden' })
    } finally {
      await page.close()
    }
  }
})

test('model and node filters narrow their options while typing', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  await mockLocalSearchLists(page)
  const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
  const popover = page.locator('.filter-popover')
  const searchInput = popover.locator('.filter-popover__search-input')
  const filterOptions = popover.locator('.filter-option')
  try {
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    const rows = page.locator('.accelerator-table tbody tr')
    await waitUntil(async() => await rows.count() === 3, 'Accelerators must load')
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await filterOptions.count() === 4, 'All node options must load')
    await searchInput.fill('56.7')
    await waitUntil(async() => await filterOptions.count() === 1, 'Typing an IP fragment must leave one node')
    assert.match(await filterOptions.first().textContent(), /gpu-node-b.*10\.0\.56\.78/)
    await filterOptions.first().click()
    await waitUntil(async() => await rows.count() === 1 && new URL(page.url()).searchParams.get('nodeName') === 'gpu-node-b', 'Picking the node must filter and update the URL')
    await page.keyboard.press('Escape')

    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    const nodeRows = page.locator('.node-table tbody tr')
    await waitUntil(async() => await nodeRows.count() === 3, 'Nodes must load')
    await filterButton.click()
    await popover.waitFor()
    await waitUntil(async() => await filterOptions.count() === 4, 'All model options must load')
    await searchInput.fill('H100')
    await waitUntil(async() => await filterOptions.count() === 1, 'Typing a model fragment must leave one model')
    await filterOptions.first().click()
    await waitUntil(async() => await nodeRows.count() === 1 && new URL(page.url()).searchParams.get('type') === 'NVIDIA-H100-SXM5-80GB', 'Picking the model must filter and update the URL')
    await page.keyboard.press('Escape')

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await filterOptions.count() === 4, 'All device options must load')
    await searchInput.fill('h100')
    await waitUntil(async() => await filterOptions.count() === 1, 'Typing a model fragment must leave one device')
    assert.match(await filterOptions.first().textContent(), /GPU-0b1c2d3e.*NVIDIA-H100-SXM5-80GB.*gpu-node-b/)
    // Closing the page while the picked list is still loading would abort that request at the backend.
    const listed = page.waitForResponse((response) => {
      const parsed = new URL(response.url())
      return workloadGroupListPattern.test(parsed.pathname) && parsed.searchParams.get('device_id') === 'GPU-0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0'
    })
    await filterOptions.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('deviceId') === 'GPU-0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0', 'Picking the device must update the URL')
    await listed
  } finally {
    await page.close()
  }
})

test('overview gauges share the initial trend time and advance together on a visible or manual refresh', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', timezoneId: 'UTC' })
  const trendRequests = trackTrendRequests(page)
  const legacyMonitorRequests = trackMonitorRequests(page)
  const inventoryReads = []
  page.on('request', request => {
    const path = new URL(request.url()).pathname
    if (/\/v1\/(?:overview\/inventory|nodes|gpus|summary|device-models|containers|workloads)$/.test(path)) {
      inventoryReads.push(path.replace(basePath, '/'))
    }
  })
  const snapshotInventoryReads = ['/api/v1/overview/inventory', '/api/v1/workloads'].sort()
  const assertInventoryRounds = count => assert.deepEqual(
    inventoryReads.slice().sort(), Array.from({ length: count }, () => snapshotInventoryReads).flat().sort(),
    'Each live snapshot must read compact inventory once and the workload group total once',
  )

  try {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    await page.goto(target + deepRoute, { waitUntil: 'networkidle' })
    assertInventoryRounds(1)
    await waitUntil(() => trendRequests.length === 1, 'Missing initial overview telemetry trends')
    const firstEnd = trendRequests[0].range.end
    assert.equal(trendRequests[0].scope, 'cluster')
    assert.ok(Number.isFinite(Date.parse(firstEnd)))
    await page.clock.fastForward(30_000)
    await waitUntil(() => inventoryReads.length === 4, 'Missing 30s live inventory refresh')
    await page.waitForLoadState('networkidle')
    assertInventoryRounds(2)
    await page.getByRole('button', { name: 'Refresh trends', exact: true }).click()
    await waitUntil(() => trendRequests.length === 2, 'Missing manual overview trends refresh')
    await waitUntil(() => inventoryReads.length === 6, 'Missing manual inventory refresh')
    const manualEnd = trendRequests[1].range.end
    assert.ok(Date.parse(manualEnd) > Date.parse(firstEnd))
    await page.waitForLoadState('networkidle')
    assertInventoryRounds(3)

    await selectTrendRange(page, 'custom')
    const start = page.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = page.getByRole('textbox', { name: 'End Time', exact: true })
    await start.click()
    await start.fill('2026-10-03 10:12:34')
    await end.click()
    await end.fill('2026-10-06 11:23:45')
    await end.press('Enter')
    await page.waitForLoadState('networkidle')
    await page.getByRole('button', { name: 'Refresh trends', exact: true }).click()
    await page.waitForLoadState('networkidle')
    assert.equal(trendRequests.at(-1).range.end, '2026-10-06T11:23:45Z')
    assertInventoryRounds(3)
    assert.deepEqual(legacyMonitorRequests, [], 'Overview must not emit legacy monitor queries')
  } finally {
    await page.close()
  }
})

test('overview, default management, health tabs and model legend share one physical inventory', async() => {
  const target = await startWebEntry({})
  const page = await browser.newPage({ locale: 'en-US' })
  const node = { name: 'worker', uid: 'worker-uid', ready: true, schedulable: true }
  const device = { node: node.name, provider: 'NVIDIA', model: 'A100' }
  const devices = [
    { ...device, deviceId: 'gpu-ok', healthy: true },
    { ...device, deviceId: 'gpu-failed', healthy: false },
    { ...device, deviceId: 'gpu-unknown' },
  ]
  const registration = { nodeName: node.name, nodeUid: node.uid, type: device.model, vendor: device.provider }
  const list = [
    { ...registration, uuid: 'gpu-ok', health: false, isExternal: true },
    { ...registration, uuid: 'gpu-failed', health: false },
    { ...registration, uuid: 'ascend-module', type: 'Ascend910C', vendor: 'Ascend', health: true },
    { ...registration, uuid: 'external', isExternal: true, health: true },
  ]
  let currentDevices = devices
  let complete = true
  await page.route('**/api/v1/overview/inventory', r => r.fulfill({ json: { nodes: [node], devices: currentDevices,
    nodeCoverage: coverageFixture('node', 1), deviceCoverage: { ...coverageFixture('device', currentDevices.length), complete } } }))
  await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpus|devices)$/, r => r.fulfill({ json: { list } }))
  const tabs = page.getByRole('group', { name: 'GPU Status', exact: true })
  const rows = page.locator('.accelerator-table tbody tr')
  try {
    await page.goto(target + deepRoute)
    await page.locator('[role="tab"][id$="-gpus"]').click()
    await page.getByRole('tabpanel').getByRole('link', { name: 'Abnormal: 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-failed', exact: true }).waitFor()
    assert.equal(await rows.count(), 1)
    await page.reload()
    await tabs.getByRole('button', { name: 'Abnormal 1', pressed: true }).waitFor()
    await tabs.getByRole('button', { name: 'Normal 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-ok' }).waitFor()
    await tabs.getByRole('button', { name: 'Unknown 1', exact: true }).click()
    await rows.getByText('gpu-unknown', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link').count(), 0)
    await tabs.getByRole('button', { name: 'All 3' }).click()
    await waitUntil(async() => await rows.count() === 3, 'All physical devices remain available')
    await page.goto(target + basePath + 'accelerators')
    await tabs.getByRole('button', { name: 'All 3', pressed: true }).waitFor()
    assert.equal(await rows.count(), 3)
    assert.equal(await rows.getByText('ascend-module').count(), 0)
    assert.equal(await page.locator('.nodeCard-legend .legend-count').innerText(), '3 (100%)')
    assert.equal(await page.locator('.accelerator-table thead th').count(), 8)
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpus|devices)$/, r => r.fulfill({ status: 503, json: {} }))
    await page.goto(target + basePath + 'accelerators?health=healthy')
    await tabs.getByRole('button', { name: 'Normal 1', pressed: true }).waitFor()
    await rows.getByText('gpu-ok', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link').count(), 0)
    complete = false
    currentDevices = [devices[0]]
    await page.reload()
    await tabs.getByRole('button', { name: 'All 1', exact: true }).waitFor()
    await rows.getByText('gpu-ok', { exact: true }).waitFor()
    currentDevices = []
    await page.reload()
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await tabs.getByRole('button', { name: 'All 0', exact: true }).count(), 0)
  } finally {
    await page.close()
  }
})

test('device details distinguish missing physical health from a failed card and a registration-only module', async() => {
  const target = await startWebEntry({})
  const page = await browser.newPage({ locale: 'en-US' })
  const node = { name: 'worker', uid: 'current-node' }
  const registration = { nodeName: node.name, nodeUid: node.uid, vendor: 'NVIDIA', type: 'A100', health: false }
  const devices = [
    { deviceId: 'missing', node: node.name, provider: 'NVIDIA' },
    { deviceId: 'failed', node: node.name, provider: 'NVIDIA', healthy: false },
    { deviceId: 'normal', node: node.name, provider: 'NVIDIA', healthy: true },
    { deviceId: 'old-node', node: node.name, provider: 'NVIDIA', healthy: true },
  ]
  await page.route('**/api/v1/overview/inventory', r => r.fulfill({ json: { nodes: [node], devices,
    nodeCoverage: coverageFixture('node', 1), deviceCoverage: { entity: 'device', observed: devices.length, complete: false } } }))
  await page.route('**/api/v1/device?**', r => {
    const uuid = new URL(r.request().url()).searchParams.get('id')
    const fields = uuid === 'module' ? { type: 'Ascend910C', vendor: 'Ascend', health: true }
      : uuid === 'old-node' ? { nodeUid: 'previous-node' } : {}
    return r.fulfill({ json: { ...registration, uuid, ...fields } })
  })
  const status = page.locator('.layout-header-title-run-state-label')
  try {
    for (const [id, expected] of [['missing', 'Unknown'], ['failed', 'Abnormal'], ['normal', 'Normal'], ['module', 'Normal'], ['old-node', 'Unknown'], ['unmatched', 'Unknown']]) {
      await page.goto(target + basePath + 'accelerators/' + id)
      await status.filter({ hasText: new RegExp('^' + expected + '$') }).waitFor()
    }
    await page.route('**/api/v1/overview/inventory', r => r.fulfill({ status: 503, json: {} }))
    await page.goto(target + basePath + 'accelerators/failed')
    await status.filter({ hasText: /^Unknown$/ }).waitFor()
  } finally {
    await page.close()
  }
})

test('old physical bookmarks are replaced by the standard accelerator list and keep their filters', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const compactRequests = []
  page.on('request', request => {
    if (new URL(request.url()).pathname.endsWith('/overview/inventory')) compactRequests.push(request.url())
  })
  try {
    await page.goto(target + basePath + 'nodes')
    await page.goto(target + basePath + 'accelerators?scope=physical&type=NVIDIA&q=gpu')
    await page.waitForURL(url => url.pathname === basePath + 'accelerators' && !url.searchParams.has('scope'))
    assert.deepEqual(Object.fromEntries(new URL(page.url()).searchParams), { type: 'NVIDIA', q: 'gpu' })
    await page.locator('.accelerator-table tbody').getByRole('link', { name: 'gpu-1', exact: true }).waitFor()
    await page.locator('.card-admin-top-wrap .pie canvas').waitFor()
    assert.ok(compactRequests.length > 0)
    await page.goBack()
    await page.waitForURL(target + basePath + 'nodes')
  } finally {
    await page.close()
  }
})

test('accelerator detail preserves nodeUid across duplicate-ID navigation and scopes holders and trends', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  const seenDevices = []
  const seenContainers = []
  const seenTrends = []
  const telemetryIdA = Buffer.from('DCU\0node-a\0DCU-3').toString('base64url')
  const telemetryIdB = Buffer.from('DCU\0node-b\0DCU-3').toString('base64url')
  let releaseNodeA
  const gateNodeA = new Promise((resolve) => { releaseNodeA = resolve })

  await page.route('**/api/v1/device?**', async(route) => {
    const params = new URL(route.request().url()).searchParams
    const nodeUid = params.get('node_uid') || ''
    seenDevices.push({ id: params.get('id'), nodeUid })
    if (nodeUid === 'node-a') await gateNodeA
    return route.fulfill({ json: {
      uuid: 'DCU-3',
      type: 'DCU',
      vendor: 'Hygon',
      nodeName: nodeUid === 'node-b' ? 'worker-b' : 'worker-a',
      nodeUid,
      health: true,
      mode: 'hami-core',
      vgpuUsed: 1,
      vgpuTotal: 4,
      coreTotal: 100,
      memoryTotal: 16_384,
      telemetryDeviceId: nodeUid === 'node-b' ? telemetryIdB : telemetryIdA,
    } })
  })
  await page.route('**/api/v1/containers?*', (route) => {
    const params = new URL(route.request().url()).searchParams
    const nodeUid = params.get('node_uid') || ''
    seenContainers.push({ deviceId: params.get('device_id'), nodeUid })
    return fulfillWorkloadFixture(route, {
      items: [{
        name: `worker-${nodeUid}`,
        appName: `job-${nodeUid}`,
        podUid: `pod-${nodeUid}`,
        namespace: 'default',
        nodeName: nodeUid === 'node-b' ? 'worker-b' : 'worker-a',
        nodeUid,
        status: 'success',
        type: 'DCU',
        deviceIds: ['DCU-3'],
        allocatedDevices: 1,
        allocatedCores: 25,
        allocatedMem: 4096,
        devices: [{ id: 'DCU-3', allocationShape: 'soft', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 4096 }],
      }],
    })
  })
  await page.route('**/api/v1/telemetry/trends?**', (route) => {
    const params = new URL(route.request().url()).searchParams
    seenTrends.push({ deviceId: params.get('device_id'), nodeUid: params.get('node_uid') })
    return route.continue()
  })

  try {
    await page.goto(`${target}${basePath}accelerators/DCU-3?nodeUid=node-a`, { waitUntil: 'domcontentloaded' })
    await waitUntil(() => seenDevices.some((item) => item.nodeUid === 'node-a'), 'Pending node-a device request did not start')

    await page.evaluate(async() => {
      const app = document.querySelector('#app')?.__vue_app__
      await app?.config.globalProperties.$router.push('/accelerators/DCU-3?nodeUid=node-b')
    })
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    await page.locator('.device-facts').getByText('worker-b', { exact: true }).waitFor()
    releaseNodeA()
    await delay(100)
    await page.locator('.device-facts').getByText('worker-b', { exact: true }).waitFor()
    await waitUntil(() => seenContainers.some((item) => item.nodeUid === 'node-b'), 'Containers query did not scope to node-b')
    await waitUntil(() => seenTrends.some((item) => item.deviceId === telemetryIdB && item.nodeUid === 'node-b'), 'Trends query did not use node-b telemetryDeviceId')
    assert.ok(!seenTrends.some((item) => item.deviceId === telemetryIdA), 'Stale node-a trends query ran under node-b route')
  } finally {
    releaseNodeA()
    await page.close()
  }
})

test('router recovers once from transient chunk 404 during rolling upgrade and avoids reload loops', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US' })
  let injectTransient404 = false
  let injectPermanent404 = false
  let transientDropped = false
  let documentNavigations = 0
  const preloadedAssets = new Set()

  page.on('request', (request) => {
    if (request.frame() === page.mainFrame() && request.resourceType() === 'document') {
      documentNavigations += 1
    }
  })

  await page.route('**/static/*.js', async(route) => {
    const url = route.request().url()
    if (injectTransient404 && !transientDropped && !preloadedAssets.has(url)) {
      transientDropped = true
      injectTransient404 = false
      return route.fulfill({ status: 404, contentType: 'text/plain; charset=utf-8', body: 'not found' })
    }
    if (injectPermanent404 && !preloadedAssets.has(url)) {
      return route.fulfill({ status: 404, contentType: 'text/plain; charset=utf-8', body: 'not found' })
    }
    preloadedAssets.add(url)
    return route.continue()
  })

  try {
    await page.goto(`${target}${basePath}overview`, { waitUntil: 'networkidle' })
    await page.getByRole('link', { name: 'Nodes', exact: true }).waitFor()

    // Phase 1: a transient 404 on the lazy Nodes chunk recovers via a single controlled reload.
    documentNavigations = 0
    injectTransient404 = true
    await page.getByRole('link', { name: 'Nodes', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/nodes'))
    await page.locator('.node-admin-page').waitFor()
    await waitUntil(() => transientDropped && documentNavigations >= 1, 'Expected one controlled reload on transient chunk 404')
    assert.equal(documentNavigations, 1, 'Transient chunk 404 should trigger exactly one reload')
    await page.waitForLoadState('networkidle')

    // Phase 2: a permanent 404 on the lazy Workloads chunk must trigger at most one reload, never a loop.
    documentNavigations = 0
    injectPermanent404 = true
    await page.getByRole('link', { name: 'Workloads', exact: true }).click()
    await waitUntil(() => documentNavigations === 1, 'Expected a single recovery reload attempt on persistent chunk 404')
    await delay(500)
    assert.equal(documentNavigations, 1, 'Persistent chunk 404 must not enter an infinite reload loop')
  } finally {
    await page.close()
  }
})

test('overview workload count aligns to aggregated /api/v1/workloads summary', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  let sawWorkloadGroupsCall = false
  let sawContainersCall = false

  await page.route(workloadGroupListPattern, (route) => {
    sawWorkloadGroupsCall = true
    return route.fulfill({
      json: {
        items: [workloadGroupFixture({ uid: 'dep-vllm', name: 'vllm-prod' })],
        total: 3,
        statusCounts: { all: 3, success: 1, abnormal: 1, pending: 1, waiting: 0, closed: 0 },
        namespaceCounts: { prod: 3 },
        nodeCounts: { 'node-1': 3 },
        deviceCounts: { 'gpu-1': 3 },
      },
    })
  })
  await page.route(workloadListPattern, (route) => {
    sawContainersCall = true
    return route.continue()
  })

  try {
    await page.goto(`${target}${basePath}overview`, { waitUntil: 'networkidle' })
    await waitUntil(() => sawWorkloadGroupsCall, 'Overview did not fetch /api/v1/workloads')
    assert.equal(sawContainersCall, false, 'Overview should not query legacy container list for workload count')
    await page.locator('.home-inventory').waitFor()
    const workloadsTab = page.locator('.home-inventory [role="tab"]', { hasText: /Workloads/i })
    await workloadsTab.waitFor()
    await waitUntil(async() => (await workloadsTab.locator('.resource-tab__count').textContent())?.trim() === '3', 'Overview Workloads tab did not render total 3')
  } finally {
    await page.close()
  }
})

test('workload group detail renders topology, spec-complete pod inspector without 404s or fake trends, members view, and redirects', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  let trendCalls = 0
  await page.route('**/api/v1/telemetry/trends*', (route) => {
    trendCalls += 1
    return route.continue()
  })

  const detailPayload = {
    summary: {
      owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-train', uid: 'ptj-1' },
      namespace: 'ml-prod',
      status: 'degraded',
      pods: 2,
      readyPods: 1,
      pendingPods: 0,
      abnormalPods: 1,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'n1', name: 'gpu-node-1' }],
      representativePodUid: 'pod-abn',
      representativeContainer: 'log-sidecar',
      createTime: '',
    },
    redirectUid: 'ptj-1',
    groups: [
      { key: 'role:worker', kind: 'role', name: 'worker', newest: false, podUids: ['pod-ok', 'pod-abn'], pendingPods: 0, abnormalPods: 1 },
    ],
    pods: [
      {
        podUid: 'pod-ok',
        name: 'qwen-train-worker-0',
        namespace: 'ml-prod',
        nodeName: 'gpu-node-1',
        nodeUid: 'n1',
        ready: true,
        pending: false,
        status: 'success',
        representativeContainer: 'trainer',
        createTime: '2026-04-01T08:00:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [
          {
            name: 'init-weights', kind: 'init', status: 'closed', allocationState: 'released', detailSupported: false,
            allocatedMem: 0, devices: [],
          },
          {
            name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
            allocatedMem: 8192, allocatedCores: 50, allocatedCoresKnown: true,
            devices: [{ id: 'GPU-12345678-1234-1234-1234-1234567890ab', allocatedMem: 8192, allocatedCores: 50 }],
          },
          {
            name: 'metrics-agent', kind: 'sidecar', status: 'success', allocationState: 'unrequested', detailSupported: false,
            allocatedMem: 0, devices: [],
          },
        ],
      },
      {
        podUid: 'pod-abn',
        name: 'qwen-train-worker-1',
        namespace: 'ml-prod',
        nodeName: 'gpu-node-1',
        nodeUid: 'n1',
        ready: false,
        pending: false,
        status: 'error',
        statusDetail: { reason: 'CrashLoopBackOff' },
        representativeContainer: 'log-sidecar',
        createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'log-sidecar', kind: 'sidecar', status: 'error', statusDetail: { reason: 'CrashLoopBackOff' },
            allocationState: 'unrequested', detailSupported: false, devices: [],
          },
        ],
      },
    ],
    cards: [
      {
        deviceId: 'GPU-12345678-1234-1234-1234-1234567890ab', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '16384',
        podUids: ['pod-ok'],
      },
    ],
  }

  await page.route('**/api/v1/workloads/old-rs-uid*', (route) => route.fulfill({ json: detailPayload }))
  await page.route('**/api/v1/workloads/ptj-1*', (route) => route.fulfill({ json: { ...detailPayload, redirectUid: '' } }))

  try {
    await page.goto(`${target}${basePath}workloads/old-rs-uid`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.topology-canvas').waitFor()
    // Inspector stays hidden until a node is selected.
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Select running Pod: GPU container + released init visible; healthy CPU sidecar collapsed until toggled; only detailSupported links.
    await page.locator('.topology-pod', { hasText: 'qwen-train-worker-0' }).click()
    const inspector = page.locator('.workload-inspector')
    await inspector.waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'trainer' }).count(), 1)
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'init-weights' }).count(), 0)
    assert.equal(await inspector.locator('.inspector-row', { hasText: 'init-weights' }).count(), 1)
    assert.equal(await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).count(), 0)
    await inspector.getByRole('button', { name: /Show 1 CPU container/ }).click()
    await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'metrics-agent' }).count(), 0)

    // Select workload root and click "Locate issue": switches to abnormal Pod with explicit diagnosis strip and no 404 link for CPU sidecar.
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-issue').getByRole('button', { name: 'Locate issue', exact: true }).click()
    await inspector.locator('.inspector-abnormal-strip').waitFor()
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /log-sidecar/)
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /CrashLoopBackOff/)
    assert.equal(await inspector.locator('.inspector-abnormal-strip a').count(), 0)
    await inspector.locator('.inspector-row', { hasText: 'log-sidecar' }).waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'log-sidecar' }).count(), 0)
    // CPU-only scheduled Pod inspector retains its node link in header actions.
    assert.equal(await inspector.locator('.inspector-head__actions a').count(), 1)
    assert.match(await inspector.locator('.inspector-head__actions').textContent(), /gpu-node-1/)

    // Select GPU card inside dashed Node box: full 40-char UUID renders without ellipsis or tooltip when untruncated,
    // uses single-line tooltip when overflowing in a narrow card, Card Inspector omits redundant node link (retained on node box), and zero trend fan-out fires.
    assert.equal(await page.locator('.topology-node-box').count(), 1)
    assert.match(await page.locator('.topology-node-box a.topology-node-box__link').textContent(), /gpu-node-1/)
    await page.setViewportSize({ width: 1440, height: 900 })
    await delay(50)
    const gpuCard = page.locator('.gpu-card', { hasText: 'A100-80GB' })
    const gpuCardId = gpuCard.locator('.gpu-card__id .ellipsis-text')
    const fullGpuUuid = 'GPU-12345678-1234-1234-1234-1234567890ab'
    assert.equal((await gpuCardId.textContent()).trim(), fullGpuUuid)
    assert.equal((await gpuCardId.textContent()).includes('…'), false)
    assert.equal(await gpuCardId.evaluate((el) => el.scrollWidth <= el.clientWidth), true, '40-char GPU UUID must fit without overflow at 1440x900')
    await gpuCardId.hover()
    await delay(380)
    assert.equal(await page.locator('[role="tooltip"].vgpu-long-text-tooltip').count(), 0)
    await page.mouse.move(0, 0)

    await gpuCard.evaluate((el) => { el.style.width = '180px' })
    await delay(50)
    await gpuCardId.hover()
    const cardTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip.vgpu-single-line-tooltip').filter({ hasText: fullGpuUuid }).last()
    await cardTooltip.waitFor({ state: 'visible' })
    assert.equal(await cardTooltip.evaluate((el) => getComputedStyle(el).whiteSpace), 'nowrap')
    await page.mouse.move(0, 0)
    await gpuCard.evaluate((el) => { el.style.width = '' })
    await page.setViewportSize({ width: 1440, height: 1000 })

    await gpuCard.click()
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal(await inspector.locator('.inspector-head__actions a').count(), 1)
    assert.doesNotMatch(await inspector.locator('.inspector-head__actions').textContent(), /gpu-node-1/)
    assert.match(await inspector.locator('.inspector-head__actions a').textContent(), /GPU details/)
    assert.equal((await inspector.locator('.inspector-head__uuid').textContent()).trim(), fullGpuUuid)
    assert.equal(trendCalls, 0, 'Workload detail inspector must not fire telemetry trend requests')

    // Navigating to a workload with ?deviceId=&nodeUid= (e.g. from DeviceSplit peer link) auto-selects that GPU card and can still close cleanly.
    await page.goto(`${target}${basePath}workloads/ptj-1?deviceId=${fullGpuUuid}&nodeUid=n1`, { waitUntil: 'networkidle' })
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    await inspector.getByRole('button', { name: 'Close details', exact: true }).click()
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Switch to Members tab: unsupported pod shows plain text (zero 404) and empty createTime shows "--".
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').waitFor()
    assert.equal(await page.locator('.workload-members-table a[href$="/workloads/pod-ok/containers/trainer"]').count(), 1)
    assert.equal(await page.locator('.workload-members-table a[href*="/pod-abn/"]').count(), 0)
    assert.equal(await page.locator('.workload-members-table').getByText('NaN').count(), 0)
  } finally {
    await page.close()
  }
})

test('pending scheduling drawer stays open on 200, partial compute hides free bar, and view toggle failure clears stale rows', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  let detailFetches = 0
  let failContainers = false

  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [workloadGroupFixture({ uid: 'dep-pend', name: 'pending-train', namespace: 'training', status: 'pending', memoryMib: '0', computeCores: 0 })],
      total: 1,
      statusCounts: { all: 1, pending: 1, waiting: 0, success: 0, abnormal: 0, closed: 0 },
      namespaceCounts: { training: 1 },
      nodeCounts: {},
      deviceCounts: {},
      namespaceAllocations: [
        { namespace: 'training', workloads: 1, memoryMib: '65536', computeCores: 260, coresKnown: true },
        { namespace: 'llm', workloads: 1, memoryMib: '32768', computeCores: 0, coresKnown: false },
      ],
      clusterCapacity: { memoryMib: '327680', computeCores: 400 },
    },
  }))
  await page.route(workloadListPattern, (route) => {
    if (failContainers) return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
    return route.continue()
  })
  await page.route('**/api/v1/workloads/dep-pend*', (route) => {
    detailFetches += 1
    return route.fulfill({
      json: {
        summary: {
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-train', uid: 'dep-pend' },
          namespace: 'training', status: 'pending', pods: 1, readyPods: 0, pendingPods: 1, abnormalPods: 0,
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          nodes: [], createTime: '',
        },
        groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-pend'], pendingPods: 1, abnormalPods: 0 }],
        pods: [{
          podUid: 'pod-pend', name: 'pending-train-0', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          scheduling: { uid: 'pod-pend', name: 'pending-train-0', namespace: 'training', stage: 'unschedulable', schedulerName: 'hami-scheduler' },
          containers: [{ name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false }],
        }],
        cards: [],
      },
    })
  })
  await page.route('**/api/v1/scheduling/pods/training/pending-train-0*', (route) => route.fulfill({
    json: {
      pod: {
        uid: 'pod-pend', name: 'pending-train-0', namespace: 'training', stage: 'unschedulable', schedulerName: 'hami-scheduler',
        condition: { status: 'False', reason: 'Unschedulable', message: 'Insufficient nvidia.com/gpu' },
      },
      eventStatus: 'empty',
      events: [],
      eventsIncomplete: false,
    },
  }))

  try {
    // 1. WorkloadTop partial compute renders unknown hatched segment, never free unallocated segment.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const nsCard = page.locator('.workload-ns-card')
    await nsCard.locator('.ns-dist__free').waitFor()
    await nsCard.getByRole('button', { name: 'Compute', exact: true }).click()
    await nsCard.locator('.ns-dist__unknown').waitFor()
    assert.equal(await nsCard.locator('.ns-dist__free').count(), 0, 'Partial compute must not draw an unallocated free bar')

    // 2. Toggling to Container view when /api/v1/containers fails must clear stale group rows instead of rendering "--" rows.
    failContainers = true
    await page.getByRole('switch', { name: 'Container view', exact: true }).click()
    await page.locator('.stateful-table__feedback').waitFor()
    assert.equal(await page.locator('.workload-table tbody tr').count(), 0, 'Failed view toggle must not keep previous view rows')

    // 3. Opening SchedulingDrawer from WorkloadDetail must stay open after HTTP 200 and not refetch detail.
    await page.goto(`${target}${basePath}workloads/dep-pend`, { waitUntil: 'networkidle' })
    assert.equal(detailFetches, 1)
    await page.locator('.topology-pod', { hasText: 'pending-train-0' }).click()
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const drawer = page.getByRole('dialog')
    await drawer.waitFor()
    await drawer.getByText('No events found. They may not have been recorded yet or may have expired.').waitFor()
    assert.equal(await drawer.isVisible(), true, 'SchedulingDrawer must remain open after a 200 pending response')
    assert.equal(detailFetches, 1, 'Still-pending scheduling fetch must not trigger redundant workload detail refetch')
  } finally {
    await page.close()
  }
})

test('selecting a namespace in WorkloadTop from Container view preserves active filters, stays in Container view, and surfaces refresh error on failure', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  let failContainers = false
  const containerQueries = []

  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [workloadGroupFixture({ uid: 'dep-ok', name: 'train-job', namespace: 'training', status: 'success', memoryMib: '16384', computeCores: 40 })],
      total: 1,
      statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
      namespaceCounts: { training: 1 },
      nodeCounts: { 'node-1': 1 },
      deviceCounts: { 'gpu-1': 1 },
      namespaceAllocations: [
        { namespace: 'training', workloads: 1, memoryMib: '16384', computeCores: 40, coresKnown: true },
      ],
      clusterCapacity: { memoryMib: '81920', computeCores: 100 },
    },
  }))
  await page.route(workloadListPattern, (route) => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('page_size') !== '100') {
      containerQueries.push(Object.fromEntries(url.searchParams))
      if (failContainers) {
        return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
      }
    }
    return fulfillWorkloadFixture(route, {
      items: [{
        name: 'trainer',
        appName: 'train-job-0',
        podUid: 'pod-train-0',
        namespace: 'training',
        nodeName: 'node-1',
        nodeUid: 'node-1',
        status: 'pending',
        allocatedDevices: 1,
        allocatedCores: 40,
        allocatedCoresKnown: true,
        allocatedMem: 16384,
        type: 'A100-80GB',
        vendor: 'NVIDIA',
        deviceIds: ['gpu-1'],
        devices: [{ id: 'gpu-1', allocatedMem: 16384, allocatedCores: 40 }],
      }],
      statusCounts: { all: 1, pending: 1, waiting: 0, success: 0, abnormal: 0 },
      nodeCounts: { 'node-1': 1 },
      deviceCounts: { 'gpu-1': 1 },
    })
  })

  try {
    await page.goto(`${target}${basePath}workloads?view=containers&status=pending&nodeName=node-1&deviceId=gpu-1&q=train`, { waitUntil: 'networkidle' })
    const toggle = page.getByRole('switch', { name: 'Container view', exact: true })
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
    await page.locator('.workload-table').getByRole('link', { name: 'train-job-0 / trainer', exact: true }).waitFor()
    assert.equal(await page.locator('.workload-table tbody tr').count(), 1)
    // UX-P1-14: active device filter tag uses vendor-neutral "Accelerator" label instead of hardcoded "GPU".
    const deviceChip = page.locator('.active-filter-chip', { hasText: 'gpu-1' })
    await deviceChip.waitFor()
    assert.equal((await deviceChip.locator('.active-filter-chip__label').textContent()).trim(), 'Accelerator')

    // UX-P1-13: clicking a namespace row preserves active status/nodeName/deviceId/keyword filters and stays in Container view.
    await page.locator('.workload-ns-card .ns-dist__row', { hasText: 'training' }).click()
    const nsChip = page.locator('.active-filter-chip', { hasText: 'training' })
    await nsChip.waitFor()
    assert.equal((await nsChip.locator('.active-filter-chip__label').textContent()).trim(), 'Namespace')
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
    await waitUntil(() => containerQueries.some((query) => query.namespace === 'training'), 'Expected a container list request with namespace=training')
    const afterClickQuery = containerQueries.findLast((query) => query.namespace === 'training')
    assert.ok(afterClickQuery, 'Expected a recorded container list request with namespace=training')
    assert.equal(afterClickQuery.namespace, 'training')
    assert.equal(afterClickQuery.status, 'pending')
    assert.equal(afterClickQuery.node_name, 'node-1')
    assert.equal(afterClickQuery.device_id, 'gpu-1')
    assert.equal(afterClickQuery.keyword, 'train')

    // Failing /api/v1/containers on namespace filter stays in Container view and surfaces refresh-error alert.
    failContainers = true
    await page.locator('.workload-ns-card .ns-dist__row', { hasText: 'training' }).click()
    await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
  } finally {
    await page.close()
  }
})

test('WorkloadTop handles unconfirmed memory, missing capacity with partial metrics, and refresh failure alerts while preserving data', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  let failSummary = false
  let clusterCapacity = { memoryMib: '327680', computeCores: 400 }

  await page.route(workloadGroupListPattern, (route) => {
    const url = new URL(route.request().url())
    if (failSummary && isWorkloadSummaryQuery(url)) {
      return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
    }
    return route.fulfill({
      json: {
        items: [workloadGroupFixture({ uid: 'dep-ok', name: 'train-job', namespace: 'training', status: 'success', memoryMib: '65536', computeCores: 200 })],
        total: 1,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { training: 1, llm: 1 },
        nodeCounts: { 'node-1': 1 },
        deviceCounts: { 'gpu-1': 1 },
        namespaceAllocations: [
          { namespace: 'training', workloads: 1, memoryMib: '65536', computeCores: 200, coresKnown: true, memoryKnown: true },
          { namespace: 'llm', workloads: 1, memoryMib: '32768', computeCores: 0, coresKnown: false, memoryKnown: false },
        ],
        clusterCapacity,
      },
    })
  })

  try {
    // 1. Unconfirmed memory (memoryKnown: false) hides Unallocated bar, shows unknown remainder & >= prefix.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const nsCard = page.locator('.workload-ns-card')
    await nsCard.locator('.ns-dist__unknown').waitFor()
    assert.equal(await nsCard.locator('.ns-dist__free').count(), 0)
    assert.match(await nsCard.locator('.ns-dist__unknown').textContent(), /Allocated memory is unknown/)
    assert.match(await nsCard.locator('.ns-dist__row', { hasText: 'llm' }).textContent(), /≥32 GiB/)
    assert.match(await nsCard.locator('.ns-dist__center').textContent(), /≥/)

    // 2. Refresh failure after initial load preserves existing Donut & Top5 rows and shows [role="alert"] in both.
    failSummary = true
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await nsCard.locator('[role="alert"]').waitFor()
    const top5Card = page.locator('.tab-top-list')
    await top5Card.locator('[role="alert"]').waitFor()
    assert.match(await nsCard.locator('[role="alert"]').textContent(), /Query failed/)
    assert.match(await top5Card.locator('[role="alert"]').textContent(), /Query failed/)
    assert.equal(await nsCard.locator('.ns-dist__row').count(), 2)
    assert.equal(await top5Card.locator('.tab-top-item').count(), 1)

    // 3. !hasClusterCapacity && hasPartial shows '--' share instead of '≥...%'.
    failSummary = false
    clusterCapacity = null
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const shares = await nsCard.locator('.ns-dist__row .ns-dist__share').allTextContents()
    assert.deepEqual(shares.map((s) => s.trim()), ['--', '--'])

    // 4. Partial overcommitted WorkloadTop renders 'Overcommitted by ≥...'.
    clusterCapacity = { memoryMib: '65536', computeCores: 100 }
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const overRow = nsCard.locator('.ns-dist__foot-row.is-over')
    await overRow.waitFor()
    assert.match(await overRow.textContent(), /Overcommitted by ≥32 GiB/)
  } finally {
    await page.close()
  }
})

test('workload detail enforces pending phase peak, excludes non-running restarts, and distinguishes cardMemoryComplete from co-tenancy', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  const pendingInitPeakPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-init-peak', uid: 'pending-init-peak' },
      namespace: 'training', status: 'pending', pods: 2, readyPods: 0, pendingPods: 2, abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [], createTime: '',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-sc-first', 'pod-init-first'], pendingPods: 2, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'pod-sc-first', name: 'pending-sc-first', namespace: 'training',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'gpu-sidecar', kind: 'sidecar', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '2048', unit: 'MiB' }] },
          },
          {
            name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '8192', unit: 'MiB' }] },
          },
          {
            name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false,
          },
        ],
      },
      {
        podUid: 'pod-init-first', name: 'pending-init-first', namespace: 'training',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '8192', unit: 'MiB' }] },
          },
          {
            name: 'gpu-sidecar', kind: 'sidecar', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '2048', unit: 'MiB' }] },
          },
          {
            name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false,
          },
        ],
      },
    ],
    cards: [],
  }

  const pendingRawPeakPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-raw-peak', uid: 'pending-raw-peak' },
      namespace: 'training', status: 'pending', pods: 3, readyPods: 0, pendingPods: 3, abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [], createTime: '',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-raw-peak', 'pod-raw-qty', 'pod-raw-sum'], pendingPods: 3, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'pod-raw-peak', name: 'pending-raw-peak-0', namespace: 'training',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'amd.com/gpu', value: '8' }] },
          },
          {
            name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'amd.com/gpu', value: '1' }] },
          },
        ],
      },
      {
        podUid: 'pod-raw-qty', name: 'pending-raw-qty', namespace: 'training',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '1Gi' }] },
          },
          {
            name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '8Gi' }] },
          },
        ],
      },
      {
        podUid: 'pod-raw-sum', name: 'pending-raw-sum', namespace: 'training',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '2Gi' }] },
          },
          {
            name: 'helper', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
            request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '8Gi' }] },
          },
        ],
      },
    ],
    cards: [],
  }

  const closedJobPayload = {
    summary: {
      owner: { apiVersion: 'batch/v1', kind: 'Job', name: 'closed-job-restarted', uid: 'closed-job-restarted' },
      namespace: 'batch', status: 'closed', pods: 1, readyPods: 0, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-closed-0'], pendingPods: 0, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-closed-0', name: 'closed-job-restarted-0', namespace: 'batch', nodeName: 'gpu-node-1', nodeUid: 'n1',
      ready: false, pending: false, status: 'closed', representativeContainer: 'runner', createTime: '2026-12-03T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      containers: [{
        name: 'runner', kind: 'regular', status: 'closed', allocationState: 'released', detailSupported: false, devices: [],
        statusDetail: { containerState: 'Terminated', reason: 'Completed', restartCount: 2, lastTerminationReason: 'Error', lastExitCode: 1 },
      }],
    }],
    cards: [],
  }

  const nonRunningRestartPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'non-running-restarts', uid: 'non-running-restarts' },
      namespace: 'lab', status: 'waiting', pods: 3, readyPods: 0, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T10:30:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-wait-0', 'pod-term-0', 'pod-ctr-wait'], pendingPods: 0, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'pod-wait-0', name: 'non-running-wait-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
        ready: false, pending: false, status: 'waiting', representativeContainer: 'worker', createTime: '2026-12-03T10:30:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'waiting', allocationState: 'unrequested', detailSupported: false, devices: [],
          statusDetail: { containerState: 'Waiting', reason: 'PodInitializing', restartCount: 2 },
        }],
      },
      {
        podUid: 'pod-term-0', name: 'non-running-term-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
        ready: false, pending: false, status: 'terminating', representativeContainer: 'worker', createTime: '2026-12-03T10:31:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'terminating', allocationState: 'unrequested', detailSupported: false, devices: [],
          statusDetail: { containerState: 'Running', restartCount: 3 },
        }],
      },
      {
        podUid: 'pod-ctr-wait', name: 'non-running-ctr-wait', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
        ready: false, pending: false, status: 'success', representativeContainer: 'worker', createTime: '2026-12-03T10:32:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'waiting', allocationState: 'unrequested', detailSupported: false, devices: [],
          statusDetail: { containerState: 'Waiting', reason: 'CreateContainerConfigError', restartCount: 1 },
        }],
      },
    ],
    cards: [],
  }

  const incompleteFreePayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'incomplete-free', uid: 'incomplete-free' },
      namespace: 'lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
      nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T11:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-inc-0'], pendingPods: 0, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-inc-0', name: 'incomplete-free-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
      ready: true, pending: false, status: 'success', representativeContainer: 'worker', createTime: '2026-12-03T11:00:00Z',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
      containers: [{
        name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: false,
        allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true,
        devices: [{ id: 'GPU-inc-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
      }],
    }],
    cards: [{
      deviceId: 'GPU-inc-0', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
      cardMemoryComplete: false, otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['pod-inc-0'],
    }],
  }

  const rbacCoTenancyPayload = {
    ...incompleteFreePayload,
    summary: {
      ...incompleteFreePayload.summary,
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'rbac-cotenancy', uid: 'rbac-cotenancy' },
    },
    cards: [{
      deviceId: 'GPU-inc-0', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
      cardMemoryComplete: true, otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['pod-inc-0'],
    }],
  }

  await page.route('**/api/v1/workloads/pending-init-peak*', (route) => route.fulfill({ json: pendingInitPeakPayload }))
  await page.route('**/api/v1/workloads/pending-raw-peak*', (route) => route.fulfill({ json: pendingRawPeakPayload }))
  await page.route('**/api/v1/workloads/closed-job-restarted*', (route) => route.fulfill({ json: closedJobPayload }))
  await page.route('**/api/v1/workloads/non-running-restarts*', (route) => route.fulfill({ json: nonRunningRestartPayload }))
  await page.route('**/api/v1/workloads/incomplete-free*', (route) => route.fulfill({ json: incompleteFreePayload }))
  await page.route('**/api/v1/workloads/rbac-cotenancy*', (route) => route.fulfill({ json: rbacCoTenancyPayload }))

  try {
    // 1. Declaration-order phase peak: [sidecar, init, regular] => 2 cards, 10 GiB vs [init, sidecar, regular] => 1 card, 8 GiB, and raw per-resource peak.
    await page.goto(`${target}${basePath}workloads/pending-init-peak`, { waitUntil: 'networkidle' })
    const scFirstText = await page.locator('.topology-pod', { hasText: 'pending-sc-first' }).locator('.topology-pod__resource').textContent()
    assert.match(scFirstText, /2 cards/)
    assert.match(scFirstText, /10 GiB/)
    const initFirstText = await page.locator('.topology-pod', { hasText: 'pending-init-first' }).locator('.topology-pod__resource').textContent()
    assert.match(initFirstText, /1 card/)
    assert.match(initFirstText, /8 GiB/)
    assert.doesNotMatch(initFirstText, /2 cards|10 GiB/)
    await page.locator('.topology-root').click()
    const inspector = page.locator('.workload-inspector')
    const alertChipsText = await inspector.locator('.inspector-alert__chips').textContent()
    assert.match(alertChipsText, /3 cards/)
    assert.match(alertChipsText, /18 GiB/)

    await page.goto(`${target}${basePath}workloads/pending-raw-peak`, { waitUntil: 'networkidle' })
    const rawPodText = await page.locator('.topology-pod', { hasText: 'pending-raw-peak-0' }).locator('.topology-pod__resource').textContent()
    assert.match(rawPodText, /amd\.com\/gpu: 8/)
    assert.doesNotMatch(rawPodText, /amd\.com\/gpu: [19]\b/)
    const rawQtyText = await page.locator('.topology-pod', { hasText: 'pending-raw-qty' }).locator('.topology-pod__resource').textContent()
    assert.match(rawQtyText, /example\.com\/gpu-memory: 8Gi/)
    assert.doesNotMatch(rawQtyText, /1Gi|9Gi/)
    const rawSumText = await page.locator('.topology-pod', { hasText: 'pending-raw-sum' }).locator('.topology-pod__resource').textContent()
    assert.match(rawSumText, /example\.com\/gpu-memory: 10Gi/)
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-issue').waitFor()
    assert.match(await inspector.locator('.inspector-issue').textContent(), /3 members pending/)

    // 2. Closed Job/Pod and Waiting/Terminating/non-running restarted Pods suppress running-restarted recovery strips.
    await page.goto(`${target}${basePath}workloads/closed-job-restarted`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    assert.doesNotMatch(await inspector.textContent(), /running members? restarted/i)
    await page.locator('.topology-pod', { hasText: 'closed-job-restarted-0' }).click()
    await inspector.locator('.inspector-row', { hasText: 'runner' }).waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    assert.doesNotMatch(await inspector.textContent(), /Running container restarted/)

    await page.goto(`${target}${basePath}workloads/non-running-restarts`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    for (const podName of ['non-running-wait-0', 'non-running-term-0', 'non-running-ctr-wait']) {
      await page.locator('.topology-pod', { hasText: podName }).click()
      await inspector.locator('.inspector-row', { hasText: 'worker' }).waitFor()
      assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    }

    // 3. cardMemoryComplete === false && otherWorkloadCountComplete === false shows 'Other / unattributed', '≥32 GiB / 80 GiB', 'Free ≤ 48 GiB', and GpuCard '≥';
    //    cardMemoryComplete === true && otherWorkloadCountComplete === false shows 'Other / unattributed', '32 GiB / 80 GiB', exact 'Free 48 GiB', and GpuCard without '≥'.
    await page.goto(`${target}${basePath}workloads/incomplete-free`, { waitUntil: 'networkidle' })
    const incGpuCard = page.locator('.gpu-card', { hasText: 'GPU-inc-0' })
    await incGpuCard.waitFor()
    assert.equal((await incGpuCard.locator('.gpu-card__whole').textContent()).trim(), '≥32 GiB / 80 GiB')
    assert.match(await incGpuCard.locator('.gpu-card__usage').getAttribute('title'), /≥32 GiB \/ 80 GiB/)
    assert.match(await incGpuCard.getAttribute('aria-label'), /≥32 GiB \/ 80 GiB/)
    await page.locator('.topology-root').click()
    const incOther = inspector.locator('.inspector-legend__item', { hasText: 'Other / unattributed' })
    await incOther.waitFor()
    assert.match(await incOther.textContent(), /16 GiB/)
    assert.match(await inspector.locator('.inspector-meter__total').first().textContent(), /≥32 GiB \/ 80 GiB/)
    const freeItem = inspector.locator('.inspector-legend__item', { hasText: 'Free' })
    assert.match(await freeItem.textContent(), /≤ 48 GiB/)

    await page.goto(`${target}${basePath}workloads/rbac-cotenancy`, { waitUntil: 'networkidle' })
    const exactGpuCard = page.locator('.gpu-card', { hasText: 'GPU-inc-0' })
    await exactGpuCard.waitFor()
    assert.equal((await exactGpuCard.locator('.gpu-card__whole').textContent()).trim(), '32 GiB / 80 GiB')
    const exactCardTitle = await exactGpuCard.locator('.gpu-card__usage').getAttribute('title')
    assert.match(exactCardTitle, /32 GiB \/ 80 GiB/)
    assert.doesNotMatch(exactCardTitle, /≥/)
    const exactCardAria = await exactGpuCard.getAttribute('aria-label')
    assert.match(exactCardAria, /32 GiB \/ 80 GiB/)
    assert.doesNotMatch(exactCardAria, /≥/)
    await page.locator('.topology-root').click()
    const otherUnattributed = inspector.locator('.inspector-legend__item', { hasText: 'Other / unattributed' })
    await otherUnattributed.waitFor()
    assert.match(await otherUnattributed.textContent(), /16 GiB/)
    assert.equal((await inspector.locator('.inspector-meter__total').first().textContent()).trim(), '32 GiB / 80 GiB')
    const exactFree = inspector.locator('.inspector-legend__item', { hasText: 'Free' })
    assert.match(await exactFree.textContent(), /48 GiB/)
    assert.doesNotMatch(await exactFree.textContent(), /≤/)
  } finally {
    await page.close()
  }
})

test('workload detail surfaces allocation shape, co-tenancy promotion, missing capacity, silent sidecar OOM restarts, and requested_unobserved requests', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  const migProfiles = [
    { name: '1g.10gb', memoryMb: 10240, sliceCount: 1, core: 14, placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) },
    { name: '3g.40gb', memoryMb: 40960, sliceCount: 4, core: 42, placements: [{ start: 0, size: 4 }, { start: 4, size: 4 }] },
  ]
  const eightMixedIds = Array.from({ length: 8 }, (_, idx) => `GPU-mix-${idx}`)
  const mixedPayload = {
    summary: {
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'eight-mixed', uid: 'eight-mixed' },
      namespace: 'training',
      status: 'success',
      pods: 1,
      readyPods: 1,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 8, vgpuCount: 8, computeCores: 714, coresKnown: true, memoryMib: '583680' },
      nodes: [{ uid: 'n-mix', name: 'node-mix' }],
      createTime: '2026-12-03T12:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['eight-mixed'] }],
    pods: [{
      podUid: 'eight-mixed', name: 'eight-mixed', namespace: 'training', nodeName: 'node-mix', nodeUid: 'n-mix',
      ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
      createTime: '2026-12-03T12:00:00Z',
      allocated: { hasAllocation: true, cardCount: 8, vgpuCount: 8, computeCores: 714, coresKnown: true, memoryMib: '583680' },
      containers: [{
        name: 'trainer', kind: 'regular', status: 'success', image: 'nvcr.io/nvidia/pytorch:24.09',
        allocationState: 'allocated', detailSupported: true, allocatedMem: 583680, allocatedCores: 714, allocatedCoresKnown: true,
        devices: eightMixedIds.map((id, idx) => (idx === 7
          ? { id, type: 'A100-80GB', allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1, allocatedMem: 10240, allocatedCores: 14, allocatedCoresKnown: true }
          : { id, type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 81920, allocatedCores: 100, allocatedCoresKnown: true }
        )),
      }],
    }],
    cards: eightMixedIds.map((deviceId, idx) => ({
      deviceId, nodeUid: 'n-mix', nodeName: 'node-mix', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: idx === 7 ? 'mig' : 'hami-core',
      memoryMib: idx === 7 ? '10240' : '81920', memoryTotalMib: '81920', cardMemoryMib: idx === 7 ? '10240' : '81920',
      otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['eight-mixed'],
    })),
  }

  const guardsPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'guards-sts', uid: 'guards-sts' },
      namespace: 'lab',
      status: 'success',
      pods: 5,
      readyPods: 5,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 2, computeCores: 150, coresKnown: true, memoryMib: '81920' },
      nodes: [
        { uid: 'n-ascend', name: 'ascend-node-1' },
        { uid: 'n-hygon', name: 'hygon-node-1' },
        { uid: 'n-cpu', name: 'cpu-node-1' },
      ],
      createTime: '2026-12-03T15:00:00Z',
    },
    groups: [{
      key: 'all', kind: 'all', name: '',
      // Place restarted pod at index 4 (> GROUP_POD_LIMIT=4) to verify collapsed-group auto-expand!
      podUids: ['g-0', 'g-1', 'g-2', 'g-3', 'g-restarted'],
    }],
    pods: [
      {
        podUid: 'g-0', name: 'guards-sts-0', namespace: 'lab', nodeName: 'ascend-node-1', nodeUid: 'n-ascend',
        ready: true, pending: false, status: 'success', representativeContainer: 'train',
        createTime: '2026-12-03T15:00:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 100, coresKnown: true, memoryMib: '65536' },
        containers: [{
          name: 'train', kind: 'regular', status: 'success', image: 'mindspore:2.3',
          allocationState: 'allocated', detailSupported: true, allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true,
          devices: [{ id: 'NPU-1', type: 'Ascend 910B2', allocationShape: 'whole', allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true }],
        }],
      },
      {
        podUid: 'g-1', name: 'guards-sts-1', namespace: 'lab', nodeName: 'hygon-node-1', nodeUid: 'n-hygon',
        ready: true, pending: false, status: 'success', representativeContainer: 'worker',
        createTime: '2026-12-03T15:01:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'success', image: 'dcu:1.0',
          allocationState: 'allocated', detailSupported: true, allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true,
          devices: [{ id: 'DCU-0', type: 'DCU', allocationShape: '', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
        }],
      },
      ...['g-2', 'g-3'].map((uid, i) => ({
        podUid: uid, name: `guards-sts-${i + 2}`, namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu',
        ready: true, pending: false, status: 'success', representativeContainer: 'leader',
        createTime: '2026-12-03T15:02:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{ name: 'leader', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
      })),
      {
        podUid: 'g-restarted', name: 'guards-sts-4', namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu',
        ready: true, pending: false, status: 'success', statusDetail: null,
        representativeContainer: 'leader', createTime: '2026-12-03T15:03:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          { name: 'leader', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] },
          {
            name: 'envoy', kind: 'sidecar', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [],
            statusDetail: { containerState: 'Running', ready: true, restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
          },
        ],
      },
    ],
    cards: [
      {
        deviceId: 'NPU-1', nodeUid: 'n-ascend', nodeName: 'ascend-node-1', vendor: 'Ascend', model: 'Ascend 910B2',
        mode: 'template', memoryMib: '65536', memoryTotalMib: '65536', cardMemoryMib: '65536',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['g-0'],
      },
      {
        deviceId: 'DCU-0', nodeUid: 'n-hygon', nodeName: 'hygon-node-1', vendor: 'Hygon', model: 'DCU',
        mode: '', memoryMib: '16384', memoryTotalMib: '0', cardMemoryMib: '16384',
        otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['g-1'],
      },
    ],
  }

  const mtPayload = {
    summary: {
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'mt-slice-gap', uid: 'mt-slice-gap' },
      namespace: 'mthreads-lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [{ uid: 'n-mt', name: 'mthreads-node-1' }], createTime: '2026-12-03T14:20:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['mt-slice-gap'] }],
    pods: [{
      podUid: 'mt-slice-gap', name: 'mt-slice-gap', namespace: 'mthreads-lab', nodeName: 'mthreads-node-1', nodeUid: 'n-mt',
      ready: true, pending: false, status: 'success', representativeContainer: 'musa-worker',
      createTime: '2026-12-03T14:20:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      containers: [{
        name: 'musa-worker', kind: 'regular', status: 'success', image: 'torch-musa:2.2',
        allocationState: 'requested_unobserved', detailSupported: false, devices: [],
        request: {
          resources: [
            { kind: 'count', value: '1' },
            { kind: 'memory_percentage', value: '50', unit: '%' },
            { kind: 'raw', name: 'mthreads.com/vgpu', value: '1' },
          ],
        },
      }],
    }],
    cards: [],
  }

  // 4. Edge-case payload: over-allocation card, verify co-tenancy clickable, >4 own pods on one card,
  //    truncated split resetting on card switch, CrashLoopBackOff OOMKilled cgroup note, and split GPU/CPU English spacing.
  const edgePods = Array.from({ length: 5 }, (_, i) => ({
    podUid: `e-${i}`, name: `edge-dep-${i}`, namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
    ready: i !== 0, pending: false, status: i === 0 ? 'error' : 'success',
    representativeContainer: 'app', createTime: '2026-12-03T16:00:00Z',
    ...(i === 0 ? {
      statusDetail: {
        containerState: 'Waiting', reason: 'CrashLoopBackOff', restartCount: 4,
        lastTerminationReason: 'OOMKilled', lastExitCode: 137,
      },
    } : {}),
    allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
    containers: [{
      name: 'app', kind: 'regular', status: i === 0 ? 'error' : 'success', image: 'vllm:1.0',
      ...(i === 0 ? {
        statusDetail: {
          containerState: 'Waiting', reason: 'CrashLoopBackOff', restartCount: 4,
          lastTerminationReason: 'OOMKilled', lastExitCode: 137,
        },
      } : {}),
      allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true,
      devices: [{ id: 'GPU-over-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
    }],
  }))
  const edgePayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'edge-dep', uid: 'edge-dep' },
      namespace: 'lab', status: 'degraded', pods: 7, readyPods: 6, pendingPods: 0, abnormalPods: 1,
      allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 6, computeCores: 120, coresKnown: true, memoryMib: '98304' },
      nodes: [
        { uid: 'n-edge-a', name: 'gpu-node-a' },
        { uid: 'n-edge-cpu', name: 'cpu-node-b' },
        { uid: 'n-edge-cpu-2', name: 'cpu-node-c' },
      ],
      createTime: '2026-12-03T16:00:00Z',
    },
    groups: [{
      key: 'all', kind: 'all', name: '',
      podUids: [...edgePods.map((p) => p.podUid), 'e-cpu', 'e-cpu-2'],
      pendingPods: 0, abnormalPods: 1,
    }],
    pods: [
      ...edgePods,
      {
        podUid: 'e-cpu', name: 'edge-dep-cpu', namespace: 'lab', nodeName: 'cpu-node-b', nodeUid: 'n-edge-cpu',
        ready: true, pending: false, status: 'success', representativeContainer: 'router',
        createTime: '2026-12-03T16:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{ name: 'router', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
      },
      {
        podUid: 'e-cpu-2', name: 'edge-dep-cpu-2', namespace: 'lab', nodeName: 'cpu-node-c', nodeUid: 'n-edge-cpu-2',
        ready: true, pending: false, status: 'success', representativeContainer: 'router',
        createTime: '2026-12-03T16:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{ name: 'router', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
      },
    ],
    cards: [
      {
        deviceId: 'GPU-over-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '81920', memoryTotalMib: '81920', cardMemoryMib: '98304',
        otherWorkloadCount: 1, otherWorkloadCountComplete: true, podUids: edgePods.map((p) => p.podUid),
      },
      {
        deviceId: 'GPU-verify-1', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['e-0'],
      },
    ],
  }

  const bareNoDetailPayload = {
    summary: {
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'bare-no-detail', uid: 'bare-no-detail' },
      namespace: 'lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
      nodes: [{ uid: 'n-edge-a', name: 'gpu-node-a' }], createTime: '2026-12-03T16:10:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['bare-no-detail'] }],
    pods: [{
      podUid: 'bare-no-detail', name: 'bare-no-detail', namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
      ready: true, pending: false, status: 'success', representativeContainer: 'worker',
      createTime: '2026-12-03T16:10:00Z',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
      containers: [{
        name: 'worker', kind: 'regular', status: 'success', image: 'cuda:12',
        allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true,
        devices: [{ id: 'GPU-over-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
      }],
    }],
    cards: [{
      deviceId: 'GPU-over-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '16384',
      otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['bare-no-detail'],
    }],
  }

  const singleSharedPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'shared-single-gpu', uid: 'shared-single-gpu' },
      namespace: 'lab', status: 'success', pods: 2, readyPods: 2, pendingPods: 0, abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 2, computeCores: 60, coresKnown: true, memoryMib: '32768' },
      nodes: [{ uid: 'n-edge-a', name: 'gpu-node-a' }], createTime: '2026-12-03T16:20:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['ss-0', 'ss-1'] }],
    pods: [0, 1].map((i) => ({
      podUid: `ss-${i}`, name: `shared-single-gpu-${i}`, namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
      ready: true, pending: false, status: 'success', representativeContainer: 'worker',
      createTime: '2026-12-03T16:20:00Z',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 30, coresKnown: true, memoryMib: '16384' },
      containers: [{
        name: 'worker', kind: 'regular', status: 'success',
        allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 30, allocatedCoresKnown: true,
        devices: [{ id: 'GPU-shared-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 30, allocatedCoresKnown: true }],
      }],
    })),
    cards: [{
      deviceId: 'GPU-shared-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '32768', memoryTotalMib: '81920', cardMemoryMib: '32768',
      otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['ss-0', 'ss-1'],
    }],
  }

  await page.route('**/api/v1/workloads/eight-mixed*', (route) => route.fulfill({ json: mixedPayload }))
  await page.route('**/api/v1/workloads/guards-sts*', (route) => route.fulfill({ json: guardsPayload }))
  await page.route('**/api/v1/workloads/mt-slice-gap*', (route) => route.fulfill({ json: mtPayload }))
  await page.route('**/api/v1/workloads/edge-dep*', (route) => route.fulfill({ json: edgePayload }))
  await page.route('**/api/v1/workloads/bare-no-detail*', (route) => route.fulfill({ json: bareNoDetailPayload }))
  await page.route('**/api/v1/workloads/shared-single-gpu*', (route) => route.fulfill({ json: singleSharedPayload }))
  await page.route('**/api/v1/device?*', (route) => {
    const id = new URL(route.request().url()).searchParams.get('id')
    if (id === 'GPU-mix-7') {
      return route.fulfill({
        json: {
          uuid: 'GPU-mix-7', nodeUid: 'n-mix', nodeName: 'node-mix', vendor: 'NVIDIA', type: 'A100-80GB',
          mode: 'mig', health: true, vgpuUsed: 1, vgpuTotal: 7, coreUsed: 14, coreTotal: 100,
          memoryUsed: 10240, memoryTotal: 81920, migProfiles, temperatureCelsius: 62, powerWatts: 170,
        },
      })
    }
    if (id === 'NPU-1') {
      return route.fulfill({
        json: {
          uuid: 'NPU-1', nodeUid: 'n-ascend', nodeName: 'ascend-node-1', vendor: 'Ascend', type: 'Ascend 910B2',
          mode: 'template', health: true, vgpuUsed: 1, vgpuTotal: 4, coreUsed: 100, coreTotal: 100,
          memoryUsed: 65536, memoryTotal: 65536, temperatureCelsius: 58, powerWatts: 210,
        },
      })
    }
    if (id === 'GPU-over-0' || id === 'GPU-verify-1') {
      return route.fulfill({
        json: {
          uuid: id, nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', type: 'A100-80GB',
          mode: 'hami-core', health: true, vgpuUsed: 5, vgpuTotal: 10, coreUsed: 100, coreTotal: 100,
          memoryUsed: id === 'GPU-over-0' ? 98304 : 32768, memoryTotal: 81920,
        },
      })
    }
    return route.continue()
  })
  await page.route(workloadListPattern, (route) => {
    const devId = new URL(route.request().url()).searchParams.get('device_id')
    if (devId === 'GPU-mix-7') {
      return fulfillWorkloadFixture(route, {
        items: [{
          name: 'trainer', appName: 'eight-mixed', podUid: 'eight-mixed', namespace: 'training',
          nodeName: 'node-mix', nodeUid: 'n-mix', status: 'success', vendor: 'NVIDIA', type: 'A100-80GB',
          deviceIds: ['GPU-mix-7'], allocatedDevices: 1, allocatedCores: 14, allocatedCoresKnown: true, allocatedMem: 10240,
          owner: mixedPayload.summary.owner,
          devices: [{ id: 'GPU-mix-7', allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1, allocatedMem: 10240, allocatedCores: 14, allocatedCoresKnown: true }],
        }],
      })
    }
    if (devId === 'NPU-1') {
      return fulfillWorkloadFixture(route, {
        items: [{
          name: 'train', appName: 'guards-sts-0', podUid: 'g-0', namespace: 'lab',
          nodeName: 'ascend-node-1', nodeUid: 'n-ascend', status: 'success', vendor: 'Ascend', type: 'Ascend 910B2',
          deviceIds: ['NPU-1'], allocatedDevices: 1, allocatedCores: 100, allocatedCoresKnown: true, allocatedMem: 65536,
          owner: guardsPayload.summary.owner,
          devices: [{ id: 'NPU-1', allocationShape: 'whole', allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true }],
        }],
      })
    }
    if (devId === 'GPU-over-0') {
      return route.fulfill({
        json: {
          items: [{
            name: 'app', appName: 'edge-dep-0', podUid: 'e-0', namespace: 'lab',
            nodeName: 'gpu-node-a', nodeUid: 'n-edge-a', status: 'error', vendor: 'NVIDIA', type: 'A100-80GB',
            deviceIds: ['GPU-over-0'], allocatedDevices: 1, allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 16384,
            owner: edgePayload.summary.owner,
            devices: [{ id: 'GPU-over-0', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
          }],
          total: 120,
        },
      })
    }
    if (devId === 'GPU-verify-1') {
      return fulfillWorkloadFixture(route, {
        items: [{
          name: 'app', appName: 'edge-dep-0', podUid: 'e-0', namespace: 'lab',
          nodeName: 'gpu-node-a', nodeUid: 'n-edge-a', status: 'error', vendor: 'NVIDIA', type: 'A100-80GB',
          deviceIds: ['GPU-verify-1'], allocatedDevices: 1, allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 16384,
          owner: edgePayload.summary.owner,
          devices: [{ id: 'GPU-verify-1', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
        }],
      })
    }
    return route.continue()
  })

  try {
    // 1. Topology cards stay free of mode/co-tenancy text clutter; Card Inspector uses clean UUID header + aligned facts strip + DeviceSplit.
    await page.goto(`${target}${basePath}workloads/eight-mixed`, { waitUntil: 'networkidle' })
    await page.locator('.gpu-card', { hasText: 'GPU-mix-7' }).waitFor()
    assert.equal(await page.locator('.topology-node-box__summary').count(), 0, 'Node boxes must not render verbose mode/co-tenancy headers')
    assert.equal(await page.locator('.gpu-card__allocation').count(), 0, 'GPU cards must not render redundant mode/co-tenancy text')
    await page.locator('.topology-root').click()
    const inspector = page.locator('.workload-inspector')
    await inspector.locator('.inspector-panel--allocation').waitFor()
    const mixedShapesText = await inspector.locator('.inspector-panel__shapes').textContent()
    assert.match(mixedShapesText, /7 × HAMi-core/)
    assert.match(mixedShapesText, /1 × MIG 1g\.10gb/)

    await page.locator('.gpu-card', { hasText: 'GPU-mix-7' }).click()
    await inspector.locator('.device-split__summary').waitFor()
    assert.equal(await inspector.locator('.inspector-head__top .t-tag').count(), 0, 'Card Inspector must not duplicate mode in a tag')
    assert.equal((await inspector.locator('.inspector-head__uuid').textContent()).trim(), 'GPU-mix-7')
    const migFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(migFactsText, /MIG 1g\.10gb/)
    assert.match(migFactsText, /62 ℃/)
    assert.match(migFactsText, /170 W/)
    assert.match(await inspector.locator('.device-split__summary').textContent(), /estimated per profile independently/)
    assert.equal((await inspector.textContent()).includes('·'), false, 'Inspector must not render visible middle dots')

    // 2. Ascend ModeTemplate + ShapeWhole, Hygon unknown capacity guard, and silent Running sidecar OOM
    //    with collapsed-group auto-expand + Members table Restarts jump.
    await page.goto(`${target}${basePath}workloads/guards-sts`, { waitUntil: 'networkidle' })
    const npuCard = page.locator('.gpu-card', { hasText: 'NPU-1' })
    const dcuCard = page.locator('.gpu-card', { hasText: 'DCU-0' })
    await npuCard.waitFor()
    assert.equal(await dcuCard.locator('.gpu-card__bar').count(), 0, 'Capacity-unknown card must suppress the progress bar')
    assert.match(await dcuCard.textContent(), /Capacity unknown/)

    // Ascend Card Inspector shows Whole card alongside distinct Template split subtext and NPU wording without comma soup.
    await npuCard.click()
    await inspector.locator('.inspector-facts').waitFor()
    await inspector.locator('.inspector-fact--sensor').first().waitFor()
    const npuFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(npuFactsText, /Whole card/)
    assert.match(npuFactsText, /Template split/)
    assert.match(npuFactsText, /Temperature.*58 ℃/)
    assert.match(npuFactsText, /Power.*210 W/)
    assert.equal((await inspector.locator('.inspector-head__actions a').textContent()).trim(), 'NPU details')
    assert.equal((await inspector.locator('.inspector-section--split .inspector-section__title').textContent()).trim(), 'Split and sharing on this NPU')

    // Root Inspector surfaces silent Running restarts, graphical co-tenancy/node panels, and auto-expands collapsed Pod on click.
    await page.locator('.topology-root').click()
    const recoveryStrip = inspector.locator('.inspector-recovery-strip')
    await recoveryStrip.waitFor()
    const recoveryStyle = await recoveryStrip.evaluate((el) => {
      const style = window.getComputedStyle(el)
      return { bg: style.backgroundColor, border: style.borderTopColor }
    })
    assert.deepEqual(recoveryStyle, { bg: 'rgb(247, 249, 252)', border: 'rgb(230, 236, 242)' }, 'Recovery alert must share neutral alert surface without pastel override')
    const rootText = await inspector.textContent()
    assert.match(rootText, /1 running member restarted/)
    assert.match(rootText, /3 total/)
    assert.match(rootText, /1 OOMKilled/)
    assert.match(rootText, /Some card capacities unknown/)
    assert.equal(rootText.includes('API Version'), false)
    assert.equal(rootText.includes('·'), false)
    await recoveryStrip.getByRole('button', { name: 'Locate member' }).click()
    // Group auto-expanded so guards-sts-4 is visible and selected!
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()
    await inspector.locator('.inspector-recovery-strip').waitFor()
    const podInspectorText = await inspector.textContent()
    assert.match(podInspectorText, /Running container restarted/)
    assert.match(podInspectorText, /envoy/)
    assert.match(podInspectorText, /OOMKilled/)
    assert.match(podInspectorText, /3 restarts/)
    assert.match(podInspectorText, /exit 137/)
    assert.match(podInspectorText, /host memory or \/dev\/shm cgroup kill, not CUDA VRAM exhaustion/)
    const envoyRowText = await inspector.locator('.inspector-row', { hasText: 'envoy' }).textContent()
    assert.match(envoyRowText, /3 restarts/)
    assert.match(envoyRowText, /OOMKilled/)
    assert.match(envoyRowText, /exit 137/)

    // Members table shows conditional Restarts column and clicking it jumps to Topology + selects that Pod.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').getByRole('button', { name: '3 restarts' }).click()
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()

    // 3. Bare Running Pod requested_unobserved surfaces its declared resource request pill (including memory_percentage + raw).
    await page.goto(`${target}${basePath}workloads/mt-slice-gap`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const mtRow = inspector.locator('.inspector-row', { hasText: 'musa-worker' })
    await mtRow.waitFor()
    const mtPill = mtRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    await mtPill.waitFor()
    assert.deepEqual(
      await mtPill.locator('.task-gpu-cell-info > span').allInnerTexts(),
      ['1', '--', '50%', 'mthreads.com/vgpu: 1']
    )
    assert.equal(
      await mtPill.getAttribute('title'),
      'Requested: 1 card, compute unknown, 50% memory, mthreads.com/vgpu: 1'
    )

    // 4. Over-allocation card warning, clickable co-tenancy verify segment, >2 own pods (+3), truncated reset on card switch,
    //    CrashLoopBackOff OOMKilled cgroup note, and structured node table.
    await page.goto(`${target}${basePath}workloads/edge-dep`, { waitUntil: 'networkidle' })
    const overCard = page.locator('.gpu-card', { hasText: 'GPU-over-0' })
    await overCard.waitFor()
    assert.match(await overCard.locator('.gpu-card__whole.is-warning').textContent(), /Card reserved 96 GiB \/ 80 GiB/)

    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-overview').waitFor()
    const edgeOverviewText = await inspector.locator('.inspector-overview').textContent()
    assert.match(edgeOverviewText, /Shared1\(1 other\)/)
    assert.match(edgeOverviewText, /Verify1/)
    assert.match(edgeOverviewText, /gpu-node-a/)
    assert.match(edgeOverviewText, /cpu-node-b/)
    assert.match(edgeOverviewText, /CPU only/)

    // Clicking GPU-over-0 shows >2 own pods (+3), concise HAMi-core without mode echo, and DeviceSplit truncation notice.
    await overCard.click()
    await inspector.locator('.device-split__summary .is-warning').waitFor()
    const overFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(overFactsText, /HAMi-core(?! mode)/)
    assert.match(await inspector.locator('.inspector-card-members').textContent(), /\+3/)
    assert.match(await inspector.locator('.device-split__summary').textContent(), /120/)

    // Switching to non-truncated GPU-verify-1 via Root Inspector Verify legend button clears stale truncated notice.
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-legend__btn', { hasText: 'Verify' }).click()
    await inspector.locator('.device-split__summary').waitFor()
    assert.doesNotMatch(await inspector.locator('.device-split__summary').textContent(), /120|truncated/i, 'Truncated notice must clear on non-truncated card')

    // CrashLoopBackOff with lastTerminationReason=OOMKilled shows cgroup /dev/shm note.
    await page.locator('.topology-pod', { hasText: 'edge-dep-0' }).click()
    await inspector.locator('.inspector-abnormal-strip').waitFor()
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /host memory or \/dev\/shm cgroup kill, not CUDA VRAM exhaustion/)

    // 5. Single-container bare Pod with detailSupported=false still shows unified allocated decimal compute/memory pill.
    await page.goto(`${target}${basePath}workloads/bare-no-detail`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const bareRow = inspector.locator('.inspector-row', { hasText: 'worker' })
    await bareRow.waitFor()
    const barePill = bareRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    await barePill.waitFor()
    assert.deepEqual(
      await barePill.locator('.task-gpu-cell-info > span').allInnerTexts(),
      ['1', '0.5', '16 GiB']
    )
    assert.equal(
      await barePill.getAttribute('title'),
      '1 card, 0.5 card-equiv compute, 16 GiB memory'
    )

    // 5b. Two members sharing one GPU surface structured sharing status in Node placement table in EN & ZH.
    await page.goto(`${target}${basePath}workloads/shared-single-gpu`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-panel--nodes').waitFor()
    assert.match(await inspector.locator('.inspector-panel--nodes').textContent(), /gpu-node-a.*2 sharing/)

    // 6. Chinese locale preserves concise aligned tiles, graphical bars, and non-duplicated HAMi-core label.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await inspector.locator('.inspector-panel--nodes').waitFor()
    assert.match(await inspector.locator('.inspector-panel--nodes').textContent(), /gpu-node-a.*2 成员共用/)
    await page.goto(`${target}${basePath}workloads/guards-sts`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-overview').waitFor()
    const zhOverview = await inspector.locator('.inspector-overview').textContent()
    assert.match(zhOverview, /Ascend 910B2/)
    assert.match(zhOverview, /DCU/)
    assert.match(zhOverview, /1 × 整卡/)
    assert.match(zhOverview, /仅本负载/)
    assert.match(zhOverview, /状态未知/)
    await page.locator('.gpu-card', { hasText: 'NPU-1' }).click()
    await inspector.locator('.inspector-facts').waitFor()
    const zhNpuFacts = await inspector.locator('.inspector-facts').textContent()
    assert.match(zhNpuFacts, /整卡/)
    assert.match(zhNpuFacts, /模板切分/)
    assert.equal((await inspector.locator('.inspector-head__actions a').textContent()).trim(), '查看 NPU 详情')
    assert.equal((await inspector.locator('.inspector-section--split .inspector-section__title').textContent()).trim(), '这张卡的切分与共享')

    await page.goto(`${target}${basePath}workloads/edge-dep`, { waitUntil: 'networkidle' })
    await page.locator('.gpu-card', { hasText: 'GPU-over-0' }).click()
    await inspector.locator('.inspector-facts').waitFor()
    const zhHamiFacts = await inspector.locator('.inspector-facts').textContent()
    assert.match(zhHamiFacts, /HAMi-core(?!\s*模式)/)
  } finally {
    await page.close()
  }
})

test('workload detail unifies decimal resource pills and unready running Pod cues', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  const unreadyPillPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'unready-pill-dep', uid: 'unready-pill-dep' },
      namespace: 'serving',
      status: 'success',
      statusDetail: { podReady: 'False' },
      pods: 2,
      readyPods: 1,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
      nodes: [{ uid: 'n-up', name: 'gpu-node-up' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{
      key: 'rs-a',
      kind: 'replicaset',
      name: 'unready-pill-dep-rs',
      podUids: ['pod-unready-run', 'pod-pending-dec'],
    }],
    pods: [
      {
        podUid: 'pod-unready-run',
        name: 'unready-pill-dep-0',
        namespace: 'serving',
        nodeName: 'gpu-node-up',
        nodeUid: 'n-up',
        ready: false,
        pending: false,
        status: 'success',
        statusDetail: { podReady: 'False' },
        representativeContainer: 'server',
        createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        containers: [
          {
            name: 'server',
            kind: 'regular',
            status: 'success',
            statusDetail: { podReady: 'False' },
            image: 'registry.example.com/vllm:latest',
            allocationState: 'allocated',
            detailSupported: true,
            allocatedMem: 16384,
            allocatedCores: 50,
            allocatedCoresKnown: true,
            devices: [{ id: 'GPU-up-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
          },
          {
            name: 'sidecar-pending',
            kind: 'sidecar',
            status: 'pending',
            allocationState: 'requested_unobserved',
            detailSupported: false,
            request: {
              resources: [
                { kind: 'count', value: '1' },
                { kind: 'core', value: '25', unit: '%' },
                { kind: 'memory', value: '4096', unit: 'MiB' },
              ],
            },
          },
        ],
      },
      {
        podUid: 'pod-pending-dec',
        name: 'unready-pill-dep-1',
        namespace: 'serving',
        ready: false,
        pending: true,
        status: 'pending',
        representativeContainer: 'server',
        createTime: '2026-12-05T10:01:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [
          {
            name: 'server',
            kind: 'regular',
            status: 'pending',
            allocationState: 'requested_unobserved',
            detailSupported: false,
            request: {
              resources: [
                { kind: 'count', value: '1' },
                { kind: 'core', value: '40', unit: '%' },
                { kind: 'memory', value: '8192', unit: 'MiB' },
              ],
            },
          },
        ],
      },
    ],
    cards: [{
      deviceId: 'GPU-up-0',
      nodeUid: 'n-up',
      nodeName: 'gpu-node-up',
      vendor: 'NVIDIA',
      model: 'A100-80GB',
      mode: 'hami-core',
      memoryMib: '16384',
      memoryTotalMib: '81920',
      cardMemoryMib: '16384',
      cardMemoryComplete: true,
      otherWorkloadCount: 0,
      otherWorkloadCountComplete: true,
      podUids: ['pod-unready-run'],
    }],
  }

  const unknownReadyPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'unknown-ready-dep', uid: 'unknown-ready-dep' },
      namespace: 'serving',
      status: 'success',
      statusDetail: { podReady: 'Unknown' },
      pods: 1,
      readyPods: 0,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
      nodes: [{ uid: 'n-up', name: 'gpu-node-up' }],
      createTime: '2026-12-05T10:02:00Z',
    },
    groups: [{
      key: 'all',
      kind: 'all',
      name: '',
      podUids: ['pod-unknown-ready'],
    }],
    pods: [{
      podUid: 'pod-unknown-ready',
      name: 'unknown-ready-dep-0',
      namespace: 'serving',
      nodeName: 'gpu-node-up',
      nodeUid: 'n-up',
      ready: false,
      pending: false,
      status: 'success',
      statusDetail: { podReady: 'Unknown' },
      representativeContainer: 'server',
      createTime: '2026-12-05T10:02:00Z',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
      containers: [{
        name: 'server',
        kind: 'regular',
        status: 'success',
        statusDetail: { podReady: 'Unknown' },
        allocationState: 'allocated',
        detailSupported: true,
        allocatedMem: 16384,
        allocatedCores: 50,
        allocatedCoresKnown: true,
        devices: [{ id: 'GPU-up-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
      }],
    }],
    cards: [{
      deviceId: 'GPU-up-0',
      nodeUid: 'n-up',
      nodeName: 'gpu-node-up',
      vendor: 'NVIDIA',
      model: 'A100-80GB',
      mode: 'hami-core',
      memoryMib: '16384',
      memoryTotalMib: '81920',
      cardMemoryMib: '16384',
      cardMemoryComplete: true,
      otherWorkloadCount: 0,
      otherWorkloadCountComplete: true,
      podUids: ['pod-unknown-ready'],
    }],
  }

  await page.route('**/api/v1/workloads/unready-pill-dep*', (route) => route.fulfill({ json: unreadyPillPayload }))
  await page.route('**/api/v1/workloads/unknown-ready-dep*', (route) => route.fulfill({ json: unknownReadyPayload }))

  try {
    await page.goto(`${target}${basePath}workloads/unready-pill-dep`, { waitUntil: 'networkidle' })

    // 1. Header WorkloadGroupStatus keeps Running + non-green icon + 1/2 + group-scoped readiness ? help tooltip.
    const headerGroupStatus = page.locator('.workload-group-status')
    await headerGroupStatus.waitFor()
    const headerIconHref = await headerGroupStatus.locator('svg use').first().evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(headerIconHref || '', /#icon-status-unmanaged$/)
    assert.equal((await headerGroupStatus.locator('.workload-group-status__ready').textContent()).trim(), '1/2')
    await headerGroupStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const enHeaderTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Workload Pods are running, but some Pods are not ready yet.',
    }).last()
    await enHeaderTip.waitFor({ state: 'visible' })

    // 2. Topology unready Running Pod renders unmanaged status icon, "Not ready" sublabel, and Pod-scoped readiness tooltip.
    const unreadyPod = page.locator('.topology-pod', { hasText: 'unready-pill-dep-0' })
    await unreadyPod.waitFor()
    const unreadyUseHref = await unreadyPod.locator('svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(unreadyUseHref || '', /#icon-status-unmanaged$/)
    assert.equal((await unreadyPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), 'Not ready')
    assert.match(await unreadyPod.locator('.topology-pod__name').getAttribute('title'), /Pod containers are running, but the Pod is not ready yet\./)

    // 3. Topology pending Pod formats compute as decimal card-equiv instead of %.
    const pendingPod = page.locator('.topology-pod', { hasText: 'unready-pill-dep-1' })
    const pendingResText = await pendingPod.locator('.topology-pod__resource').textContent()
    assert.match(pendingResText, /0\.4 card-equiv compute/)
    assert.match(pendingResText, /8 GiB/)
    assert.doesNotMatch(pendingResText, /40%/)

    // 4. WorkloadInspector Group member table uses unified .task-gpu-cell / .task-gpu-cell--requested decimal pills + Pod-scoped unready status.
    await page.locator('.topology-group__head').click()
    const inspector = page.locator('.workload-inspector')
    const groupAllocRow = inspector.locator('tbody tr', { hasText: 'unready-pill-dep-0' })
    await groupAllocRow.waitFor()
    const groupMemberIcon = await groupAllocRow.locator('.workload-status svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(groupMemberIcon || '', /#icon-status-unmanaged$/)
    await groupAllocRow.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    const groupAllocPill = groupAllocRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    assert.deepEqual(await groupAllocPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.5', '16 GiB'])
    assert.equal(await groupAllocPill.getAttribute('title'), '1 card, 0.5 card-equiv compute, 16 GiB memory')

    const groupReqRow = inspector.locator('tbody tr', { hasText: 'unready-pill-dep-1' })
    const groupReqPill = groupReqRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    assert.deepEqual(await groupReqPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.4', '8 GiB'])
    assert.equal(await groupReqPill.getAttribute('title'), 'Requested: 1 card, 0.4 card-equiv compute, 8 GiB memory')

    // 5. WorkloadInspector Pod header + containers table use Pod-scoped unready status and unified .task-gpu-cell pills.
    await unreadyPod.click()
    const podHeadStatus = inspector.locator('.inspector-head__top .workload-status[data-workload-status="success"]')
    await podHeadStatus.waitFor()
    const podHeadIcon = await podHeadStatus.locator('svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(podHeadIcon || '', /#icon-status-unmanaged$/)
    await podHeadStatus.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    const serverContainerRow = inspector.locator('.inspector-row', { hasText: 'server' })
    await serverContainerRow.waitFor()
    assert.deepEqual(
      await serverContainerRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested) .task-gpu-cell-info > span').allInnerTexts(),
      ['1', '0.5', '16 GiB']
    )
    const sidecarRow = inspector.locator('.inspector-row', { hasText: 'sidecar-pending' })
    const sidecarPill = sidecarRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    assert.deepEqual(await sidecarPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.25', '4 GiB'])
    assert.equal(await sidecarPill.getAttribute('title'), 'Requested: 1 card, 0.25 card-equiv compute, 4 GiB memory')

    // 6. WorkloadMembersTable uses Pod-scoped unready status and unified .task-gpu-cell / .task-gpu-cell--requested decimal pills.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    const membersTable = page.locator('.workload-members-table')
    await membersTable.waitFor()
    const memberAllocRow = membersTable.locator('tbody tr', { hasText: /dep-0/ })
    const memberAllocPill = memberAllocRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    await memberAllocPill.waitFor()
    const memberIcon = await memberAllocRow.locator('.workload-status svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(memberIcon || '', /#icon-status-unmanaged$/)
    await memberAllocRow.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    assert.deepEqual(await memberAllocPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.5', '16 GiB'])
    const memberReqPill = membersTable.locator('tbody tr', { hasText: /dep-1/ }).locator('.task-gpu-cell.task-gpu-cell--requested')
    await memberReqPill.waitFor()
    assert.deepEqual(await memberReqPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.4', '8 GiB'])

    // 7. Chinese locale localizes "未就绪", group- vs Pod-scoped readiness tooltips, and decimal card-equiv compute label.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await page.getByRole('button', { name: '拓扑', exact: true }).click()
    await unreadyPod.waitFor()
    assert.equal((await unreadyPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), '未就绪')
    assert.match(await unreadyPod.locator('.topology-pod__name').getAttribute('title'), /Pod 内容器已运行，但 Pod 整体尚未就绪。/)
    assert.match(await pendingPod.locator('.topology-pod__resource').textContent(), /0\.4 卡等效算力/)
    await headerGroupStatus.getByRole('button', { name: '查看工作负载状态说明' }).focus()
    const zhHeaderTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: '工作负载内 Pod 已运行，但部分 Pod 尚未就绪。',
    }).last()
    await zhHeaderTip.waitFor({ state: 'visible' })

    // 8. Unknown podReadiness surfaces scoped readinessUnknown on header ? help (group) and Topology pod cue (pod).
    await page.goto(`${target}${basePath}workloads/unknown-ready-dep`, { waitUntil: 'networkidle' })
    const unknownPod = page.locator('.topology-pod', { hasText: 'unknown-ready-dep-0' })
    await unknownPod.waitFor()
    assert.equal((await unknownPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), '未就绪')
    assert.match(await unknownPod.locator('.topology-pod__name').getAttribute('title'), /Pod 内容器已运行，但 Pod 整体就绪状态未知。/)
    assert.equal((await headerGroupStatus.locator('.workload-group-status__ready').textContent()).trim(), '0/1')
    const unknownGroupIcon = await headerGroupStatus.locator('svg use').first().evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(unknownGroupIcon || '', /#icon-status-unmanaged$/)
    await headerGroupStatus.getByRole('button', { name: '查看工作负载状态说明' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: '工作负载内 Pod 已运行，但部分 Pod 的就绪状态未知。',
    }).last().waitFor({ state: 'visible' })
  } finally {
    await page.close()
  }
})

test('pending group forwards scheduling feedback and creation wait across list, detail, members, and inspector', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  const createdAt = '2026-12-05T10:00:00Z'
  await page.clock.setFixedTime(new Date('2026-12-05T10:25:00Z'))
  const schedulingSummary = {
    uid: 'pod-pend-sched',
    name: 'pending-sched-dep-0',
    namespace: 'training',
    stage: 'waiting',
    schedulerName: 'hami-scheduler',
    reasonCodes: ['CardInsufficientMemory'],
  }
  const pendingSummary = {
    owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-sched-dep', uid: 'pending-sched-dep' },
    namespace: 'training',
    status: 'pending',
    pods: 1,
    readyPods: 0,
    pendingPods: 1,
    abnormalPods: 0,
    allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
    nodes: [],
    createTime: createdAt,
    scheduling: schedulingSummary,
  }
  const pendingDetailPayload = {
    summary: pendingSummary,
    groups: [{
      key: 'rs-0',
      kind: 'replicaset',
      name: 'pending-sched-dep-rs',
      podUids: ['pod-pend-sched'],
    }],
    pods: [{
      podUid: 'pod-pend-sched',
      name: 'pending-sched-dep-0',
      namespace: 'training',
      ready: false,
      pending: true,
      status: 'pending',
      representativeContainer: 'trainer',
      createTime: createdAt,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: schedulingSummary,
      containers: [{
        name: 'trainer',
        kind: 'regular',
        status: 'pending',
        allocationState: 'requested_unobserved',
        detailSupported: false,
        request: {
          resources: [
            { kind: 'count', value: '1' },
            { kind: 'memory', value: '32768', unit: 'MiB' },
          ],
        },
      }],
    }],
    cards: [],
  }

  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [pendingSummary],
      total: 1,
      statusCounts: { all: 1, pending: 1, waiting: 0, success: 0, abnormal: 0, closed: 0 },
      namespaceCounts: { training: 1 },
      nodeCounts: {},
      deviceCounts: {},
      namespaceAllocations: [],
      clusterCapacity: { memoryMib: '81920', computeCores: 100 },
    },
  }))
  await page.route('**/api/v1/workloads/pending-sched-dep*', (route) => route.fulfill({ json: pendingDetailPayload }))

  try {
    // 1. /workloads Group list forwards WorkloadGroupSummary.scheduling & createTime into ? help tooltip.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const listRow = page.locator('.workload-table tbody tr', { hasText: 'pending-sched-dep' })
    await listRow.waitFor()
    await listRow.getByRole('button', { name: 'View workload status details' }).focus()
    const listTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await listTip.waitFor({ state: 'visible' })
    const listTipText = await listTip.innerText()
    assert.match(listTipText, /Waiting for 25m/)
    assert.doesNotMatch(listTipText, /No scheduling feedback is available yet/)

    // 2. WorkloadDetail header forwards summary.scheduling & createTime into ? help tooltip.
    await page.goto(`${target}${basePath}workloads/pending-sched-dep`, { waitUntil: 'networkidle' })
    const headerStatus = page.locator('.workload-group-status')
    await headerStatus.waitFor()
    await headerStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const detailTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await detailTip.waitFor({ state: 'visible' })
    const detailTipText = await detailTip.innerText()
    assert.match(detailTipText, /Waiting for 25m/)
    assert.doesNotMatch(detailTipText, /No scheduling feedback is available yet/)

    // 3. WorkloadInspector Group member sub-table forwards pod.scheduling & createTime.
    await page.locator('.topology-group__head').click()
    const inspector = page.locator('.workload-inspector')
    const groupRow = inspector.locator('tbody tr', { hasText: 'pending-sched-dep-0' })
    await groupRow.waitFor()
    await groupRow.getByRole('button', { name: 'View workload status details' }).focus()
    const groupTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await groupTip.waitFor({ state: 'visible' })
    assert.match(await groupTip.innerText(), /Waiting for 25m/)

    // 4. WorkloadInspector Pod header forwards pod.scheduling & createTime.
    await page.locator('.topology-pod', { hasText: 'pending-sched-dep-0' }).click()
    const podHeadStatus = inspector.locator('.inspector-head__top .workload-status[data-workload-status="pending"]')
    await podHeadStatus.waitFor()
    await podHeadStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const podTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await podTip.waitFor({ state: 'visible' })
    assert.match(await podTip.innerText(), /Waiting for 25m/)

    // 5. WorkloadMembersTable forwards pod.scheduling & createTime.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    const membersTable = page.locator('.workload-members-table')
    const memberRow = membersTable.locator('tbody tr', { hasText: /dep-0/ })
    await memberRow.waitFor()
    await memberRow.getByRole('button', { name: 'View workload status details' }).focus()
    const memberTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await memberTip.waitFor({ state: 'visible' })
    assert.match(await memberTip.innerText(), /Waiting for 25m/)
  } finally {
    await page.close()
  }
})

test('PR 2 compact topology distinguishes 40/41 unready from 41/41 all ready and preserves narrow pod suffixes', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const makeCompactPods = (readyCount, total = 41) => Array.from({ length: total }, (_, idx) => ({
    podUid: `compact-pod-${idx}`,
    name: `compact-worker-${idx}`,
    namespace: 'prod',
    nodeName: 'node-1',
    nodeUid: 'n1',
    ready: idx < readyCount,
    pending: false,
    status: 'success',
    representativeContainer: 'worker',
    allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
    containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
  }))
  const compactPayload = (readyCount) => {
    const pods = makeCompactPods(readyCount, 41)
    return {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'compact-train', uid: `compact-${readyCount}` },
        namespace: 'prod',
        status: readyCount === 41 ? 'success' : 'waiting',
        pods: 41,
        readyPods: readyCount,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 41, computeCores: 410, coresKnown: true, memoryMib: '41984' },
        nodes: [{ uid: 'n1', name: 'node-1' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: pods.map((p) => p.podUid), pendingPods: 0, abnormalPods: 0 }],
      pods,
      cards: [{
        deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '41984', memoryTotalMib: '81920', cardMemoryMib: '41984',
        podUids: pods.map((p) => p.podUid),
      }],
    }
  }
  const nodeLostPods = [
    ...makeCompactPods(39, 39),
    {
      podUid: 'compact-pod-39',
      name: 'compact-worker-39',
      namespace: 'prod',
      nodeName: 'node-lost',
      nodeUid: 'n2',
      ready: true,
      pending: false,
      status: 'unknown',
      representativeContainer: 'worker',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'unknown', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-1', allocatedMem: 1024 }] }],
    },
    {
      podUid: 'compact-pod-40',
      name: 'compact-worker-40',
      namespace: 'prod',
      nodeName: 'node-1',
      nodeUid: 'n1',
      ready: false,
      pending: false,
      status: 'success',
      representativeContainer: 'worker',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
    },
  ]
  const nodeLostCompactPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'compact-nodelost', uid: 'compact-nodelost' },
      namespace: 'prod',
      status: 'degraded',
      pods: 41,
      readyPods: 40,
      pendingPods: 0,
      abnormalPods: 1,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 41, computeCores: 410, coresKnown: true, memoryMib: '41984' },
      nodes: [{ uid: 'n1', name: 'node-1' }, { uid: 'n2', name: 'node-lost' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: nodeLostPods.map((p) => p.podUid), pendingPods: 0, abnormalPods: 1 }],
    pods: nodeLostPods,
    cards: [{
      deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '40960', memoryTotalMib: '81920', cardMemoryMib: '40960',
      podUids: nodeLostPods.filter((p) => p.nodeUid === 'n1').map((p) => p.podUid),
    }],
  }
  const suffixPodA = 'my-very-long-inference-deployment-7f8d9c4b6-b6jp5'
  const suffixPodB = 'my-very-long-inference-deployment-7f8d9c4b6-lzqdf'
  const narrowSuffixPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'kserve-infer', uid: 'kserve-infer' },
      namespace: 'serving',
      status: 'success',
      pods: 2,
      readyPods: 2,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 2, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'n1', name: 'node-1' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'rs', kind: 'replicaset', name: 'kserve-infer-7f8d9c4b6', podUids: ['p-a', 'p-b'], pendingPods: 0, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'p-a', name: suffixPodA, namespace: 'serving', nodeName: 'node-1', nodeUid: 'n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'vllm',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 25, coresKnown: true, memoryMib: '4096' },
        containers: [{ name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] }],
      },
      {
        podUid: 'p-b', name: suffixPodB, namespace: 'serving', nodeName: 'node-1', nodeUid: 'n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'vllm',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 25, coresKnown: true, memoryMib: '4096' },
        containers: [{ name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] }],
      },
    ],
    cards: [{
      deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '8192',
      podUids: ['p-a', 'p-b'],
    }],
  }

  for (const locale of ['en-US', 'zh-CN']) {
    const page = await browser.newPage({ locale, viewport: { width: 1280, height: 800 } })
    await page.route('**/api/v1/workloads/compact-40*', (route) => route.fulfill({ json: compactPayload(40) }))
    await page.route('**/api/v1/workloads/compact-41*', (route) => route.fulfill({ json: compactPayload(41) }))
    await page.route('**/api/v1/workloads/compact-nodelost*', (route) => route.fulfill({ json: nodeLostCompactPayload }))
    await page.route('**/api/v1/workloads/kserve-infer*', (route) => route.fulfill({ json: narrowSuffixPayload }))
    try {
      // F01: 40/41 must show unready count and NOT "All ready" / "全部就绪".
      await page.goto(`${target}${basePath}workloads/compact-40`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '40/41')
      const compact40Text = (await page.locator('.topology-group__compact').textContent()).trim()
      if (locale === 'zh-CN') {
        assert.match(compact40Text, /1 个成员未就绪/)
        assert.doesNotMatch(compact40Text, /全部就绪/)
      } else {
        assert.match(compact40Text, /1 member unready/)
        assert.doesNotMatch(compact40Text, /All ready/)
      }

      // F01: 41/41 must show "All ready" / "全部就绪" and no unready count.
      await page.goto(`${target}${basePath}workloads/compact-41`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '41/41')
      const compact41Text = (await page.locator('.topology-group__compact').textContent()).trim()
      assert.equal(await page.locator('.topology-group__compact .is-unready').count(), 0)
      if (locale === 'zh-CN') {
        assert.match(compact41Text, /全部就绪/)
      } else {
        assert.match(compact41Text, /All ready/)
      }

      // Round 1.5 Finding 3: NodeLost (ready: true, abnormal) + unready running worker-40 shows BOTH abnormal and 1 unready.
      await page.goto(`${target}${basePath}workloads/compact-nodelost`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      const nodeLostText = (await page.locator('.topology-group__compact').textContent()).trim()
      if (locale === 'zh-CN') {
        assert.match(nodeLostText, /1 个成员异常/)
        assert.match(nodeLostText, /1 个成员未就绪/)
      } else {
        assert.match(nodeLostText, /1 member abnormal/)
        assert.match(nodeLostText, /1 member unready/)
      }

      if (locale === 'en-US') {
        // P2-14: Narrow desktop viewport preserves prefix + suffix visually, full accessible textContent, getByRole exact name, and single :title tooltip.
        await page.goto(`${target}${basePath}workloads/kserve-infer`, { waitUntil: 'networkidle' })
        for (const [podName, expectedTail] of [[suffixPodA, '-b6jp5'], [suffixPodB, '-lzqdf']]) {
          const podBtn = page.getByRole('button', { name: new RegExp(podName) })
          await podBtn.waitFor()
          const nameEl = podBtn.locator('.topology-pod__name')
          assert.equal((await nameEl.textContent()).trim(), podName)
          assert.equal(await nameEl.getAttribute('title'), `${podName} (node-1)`)
          assert.equal(await podBtn.locator('[title]').count(), 1)
          const tailMetrics = await podBtn.evaluate((btn) => {
            const nameBox = btn.querySelector('.topology-pod__name').getBoundingClientRect()
            const tail = btn.querySelector('.topology-pod__name-tail')
            const tailBox = tail.getBoundingClientRect()
            return {
              tailText: tail.textContent,
              tailVisible: tail.scrollWidth <= tail.clientWidth + 1 && tailBox.right <= nameBox.right + 1,
            }
          })
          assert.equal(tailMetrics.tailText, expectedTail)
          assert.equal(tailMetrics.tailVisible, true)
        }
      }
    } finally {
      await page.close()
    }
  }
})

test('PR 2 handles nodeUid forwarding, single-fetch redirectUid, pending resourceNames hint, neutral topology copy, and error guard', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  let oldRsCalls = 0
  let ptjCalls = 0
  let releaseValidDetail
  const gateValidDetail = new Promise((resolve) => { releaseValidDetail = resolve })

  const redirectPayload = {
    summary: {
      owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-redirect', uid: 'ptj-1' },
      namespace: 'ml-prod',
      status: 'success',
      pods: 1,
      readyPods: 1,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'uid-n2', name: 'node-2' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    redirectUid: 'ptj-1',
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-1'], pendingPods: 0, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-1', name: 'qwen-redirect-0', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
      ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
    }],
    cards: [{
      deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
      mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192',
      podUids: ['pod-1'],
    }],
  }

  const npuPendingPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'npu-pending', uid: 'npu-pending' },
      namespace: 'npu',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-npu-pend'], pendingPods: 1, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-npu-pend', name: 'npu-pending-0', namespace: 'npu', ready: false, pending: true, status: 'pending',
      representativeContainer: 'npu-worker', createTime: '2026-12-05T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: null,
      containers: [{
        name: 'npu-worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
        request: {
          resources: [
            { kind: 'core', value: '50', unit: '%' },
            { kind: 'raw', name: 'huawei.com/Ascend910', value: '1', unit: '' },
          ],
        },
      }],
    }],
    cards: [],
  }

  const cpuPendingPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'mpi-launcher', uid: 'cpu-pending' },
      namespace: 'cpu',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-cpu-pend'], pendingPods: 1, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-cpu-pend', name: 'mpi-launcher-0', namespace: 'cpu', ready: false, pending: true, status: 'pending',
      representativeContainer: 'launcher', createTime: '2026-12-05T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: null,
      containers: [{ name: 'launcher', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false }],
    }],
    cards: [],
  }

  await page.route('**/api/v1/nodes', (route) => route.fulfill({
    json: {
      list: [
        { name: 'node-1', uid: 'uid-n1', ip: '10.0.0.1', isSchedulable: true, isReady: true },
        { name: 'node-2', uid: 'uid-n2', ip: '10.0.0.2', isSchedulable: true, isReady: true },
      ],
    },
  }))
  await page.route('**/api/v1/devices', (route) => route.fulfill({
    json: {
      list: [
        { uuid: 'GPU-dup', nodeName: 'node-1', nodeUid: 'uid-n1', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
        { uuid: 'GPU-dup', nodeName: 'node-2', nodeUid: 'uid-n2', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
      ],
    },
  }))
  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [
        workloadGroupFixture({
          uid: 'dep-dup',
          name: 'qwen-dup',
          namespace: 'ml-prod',
          nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
        }),
      ],
      total: 1,
      statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
      namespaceCounts: { 'ml-prod': 1 },
      nodeCounts: { 'node-1': 1, 'node-2': 1 },
      deviceCounts: { 'GPU-dup': 1 },
    },
  }))
  await page.route('**/api/v1/workloads/old-rs-uid*', (route) => {
    oldRsCalls += 1
    return route.fulfill({ json: redirectPayload })
  })
  await page.route('**/api/v1/workloads/ptj-1*', (route) => {
    ptjCalls += 1
    return route.fulfill({ json: { ...redirectPayload, redirectUid: '' } })
  })
  await page.route('**/api/v1/workloads/npu-pending*', (route) => route.fulfill({ json: npuPendingPayload }))
  await page.route('**/api/v1/workloads/cpu-pending*', (route) => route.fulfill({ json: cpuPendingPayload }))
  await page.route('**/api/v1/workloads/missing-404*', (route) => route.fulfill({
    status: 404,
    json: { code: 404, reason: 'WORKLOAD_GROUP_NOT_FOUND', message: 'not found' },
  }))
  await page.route('**/api/v1/workloads/error-500*', (route) => route.fulfill({
    status: 500,
    json: { code: 500, reason: 'INTERNAL', message: 'boom' },
  }))
  await page.route('**/api/v1/workloads/delayed-valid*', async(route) => {
    await gateValidDetail
    return route.fulfill({ json: { ...redirectPayload, redirectUid: '', summary: { ...redirectPayload.summary, owner: { ...redirectPayload.summary.owner, uid: 'delayed-valid' } } } })
  })

  try {
    // R2.2 (1): Node+Card filter forwards nodeUid; ambiguous deviceId without nodeName omits nodeUid.
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup&nodeName=node-2`, { waitUntil: 'networkidle' })
    const scopedHref = await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).getAttribute('href')
    assert.match(scopedHref, /deviceId=GPU-dup/)
    assert.match(scopedHref, /nodeUid=uid-n2/)

    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup`, { waitUntil: 'networkidle' })
    const ambiguousHref = await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).getAttribute('href')
    assert.match(ambiguousHref, /deviceId=GPU-dup/)
    assert.doesNotMatch(ambiguousHref, /nodeUid=/)

    // R2.2 (2): redirectUid issues exactly 1 request (0 second request to ptj-1), and retry fetches canonical ptj-1.
    await page.goto(`${target}${basePath}workloads/old-rs-uid`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.topology-canvas').waitFor()
    assert.equal(oldRsCalls, 1)
    assert.equal(ptjCalls, 0)
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(() => ptjCalls === 1, 'Retry/Refresh after redirect must fetch canonical UID ptj-1')
    await page.locator('.topology-canvas').waitFor()

    // F04: Neutral topology labels ("Accelerators", "Accelerators in Use", "1 card") + vendor-aware Card Inspector ("NPU details" / "GPU details").
    const colTitles = await page.locator('.topology-col__title').allTextContents()
    assert.equal(colTitles.some((txt) => txt.trim() === 'Accelerators in Use'), true)
    assert.equal(colTitles.some((txt) => /GPUs in Use/.test(txt)), false)
    const rootSummaryText = await page.locator('.topology-root__summary').textContent()
    assert.match(rootSummaryText, /Accelerators/)
    assert.doesNotMatch(rootSummaryText, /\bGPUs\b/)
    assert.equal((await page.locator('.topology-node-box__count').textContent()).trim(), '1 card')
    await page.locator('.gpu-card', { hasText: 'Ascend-910B2' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-head__actions a').textContent(), /NPU details/)

    // Also verify F04 neutral topology copy in zh-CN + NVIDIA GPU details contrast.
    const zhPage = await browser.newPage({ locale: 'zh-CN', viewport: { width: 1440, height: 1000 } })
    await zhPage.route('**/api/v1/workloads/ptj-1*', (route) => route.fulfill({
      json: {
        ...redirectPayload,
        redirectUid: '',
        cards: [
          ...redirectPayload.cards,
          {
            deviceId: 'GPU-nv-0', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'NVIDIA', model: 'A100',
            mode: 'hami-core', memoryMib: '0', memoryTotalMib: '81920', cardMemoryMib: '8192', podUids: [],
          },
        ],
      },
    }))
    try {
      await zhPage.goto(`${target}${basePath}workloads/ptj-1`, { waitUntil: 'networkidle' })
      const zhCols = await zhPage.locator('.topology-col__title').allTextContents()
      assert.equal(zhCols.some((txt) => txt.trim() === '占用的算力卡'), true)
      assert.equal(zhCols.some((txt) => /占用的 GPU/.test(txt)), false)
      const zhRootSummary = await zhPage.locator('.topology-root__summary').textContent()
      assert.match(zhRootSummary, /算力卡/)
      assert.doesNotMatch(zhRootSummary, /关联 GPU/)
      assert.equal((await zhPage.locator('.topology-node-box__count').textContent()).trim(), '2 卡')
      await zhPage.locator('.gpu-card', { hasText: 'Ascend-910B2' }).click()
      assert.match(await zhPage.locator('.workload-inspector .inspector-head__actions a').textContent(), /NPU 详情/)
      await zhPage.locator('.gpu-card', { hasText: 'A100' }).click()
      assert.match(await zhPage.locator('.workload-inspector .inspector-head__actions a').textContent(), /GPU 详情/)

      // Verify partial status with 0 ready pods renders "部分运行 0/2" instead of contradictory "部分就绪 0/2".
      await zhPage.route('**/api/v1/workloads/mpi-zero-ready*', (route) => route.fulfill({
        json: {
          ...redirectPayload,
          redirectUid: '',
          summary: {
            ...redirectPayload.summary,
            owner: { apiVersion: 'kubeflow.org/v1', kind: 'MPIJob', name: 'mpi-allreduce', uid: 'mpi-zero-ready' },
            status: 'partial',
            pods: 2,
            readyPods: 0,
            pendingPods: 1,
            abnormalPods: 0,
          },
        },
      }))
      await zhPage.goto(`${target}${basePath}workloads/mpi-zero-ready`, { waitUntil: 'networkidle' })
      const partialZeroText = (await zhPage.locator('.layout-header-title-run-state').textContent()).trim()
      assert.match(partialZeroText, /部分运行/)
      assert.doesNotMatch(partialZeroText, /部分就绪/)
      assert.match(partialZeroText, /0\/2/)
    } finally {
      await zhPage.close()
    }

    // R2.3: Accelerator-requesting pending Pod without scheduling shows scheduling.resourceNames hint; CPU-only pending Pod does NOT.
    await page.goto(`${target}${basePath}workloads/npu-pending`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const npuRootNote = page.locator('.workload-inspector .inspector-alert__note')
    await npuRootNote.waitFor()
    assert.match(await npuRootNote.textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'npu-pending-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/cpu-pending`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)
    await page.locator('.topology-pod', { hasText: 'mpi-launcher-0' }).click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)

    // P2-13: SegmentedControl hidden on 404/error states, visible during loading and ready.
    await page.goto(`${target}${basePath}workloads/missing-404`, { waitUntil: 'networkidle' })
    await page.locator('[data-testid="detail-page-missing"]').waitFor({ state: 'visible' })
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 0)

    await page.goto(`${target}${basePath}workloads/error-500`, { waitUntil: 'networkidle' })
    await page.locator('[data-testid="detail-page-error"]').waitFor({ state: 'visible' })
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 0)

    const navPromise = page.goto(`${target}${basePath}workloads/delayed-valid`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-detail-page .segmented-control').waitFor({ state: 'visible' })
    releaseValidDetail()
    await navPromise
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 1)
  } finally {
    await page.close()
  }
})

test('PR 2 covers overview workload help copy, multi-node +1 keyboard access, and container view bookmark cleanup', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })

  for (const locale of ['en-US', 'zh-CN']) {
    const page = await browser.newPage({ locale, viewport: { width: 1440, height: 1000 } })
    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: {
        items: [
          workloadGroupFixture({
            uid: 'dep-multi',
            name: 'multi-node-job',
            namespace: 'prod',
            nodes: [{ uid: 'uid-a', name: 'node-a' }, { uid: 'uid-b', name: 'node-b' }],
          }),
        ],
        total: 1,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { prod: 1 },
        nodeCounts: { 'node-a': 1, 'node-b': 1 },
        deviceCounts: {},
      },
    }))
    try {
      // F02: Overview workload status help describes workload groups (not containers) and "Other" is not linked to status=pending.
      await page.goto(`${target}${basePath}overview`, { waitUntil: 'networkidle' })
      const workloadTabName = locale === 'zh-CN' ? /工作负载/ : /Workloads/
      await page.locator('.resource-tab', { hasText: workloadTabName }).click()
      const activePanel = page.locator('.resource-panel.is-active')
      const helpBtn = activePanel.locator('.resource-panel__heading .metric-help')
      await helpBtn.focus()
      const tipText = (await page.locator('.t-tooltip .t-popup__content').last().textContent()).trim()
      if (locale === 'zh-CN') {
        assert.match(tipText, /按工作负载分组统计/)
        assert.doesNotMatch(tipText, /按容器统计/)
      } else {
        assert.match(tipText, /Counts workload groups/)
        assert.doesNotMatch(tipText, /Counts containers/)
      }
      assert.equal(await activePanel.locator('a[href*="status=pending"]').count(), 0)
    } finally {
      await page.close()
    }
  }

  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })
  const containerQueries = []
  const groupQueries = []
  await page.route(workloadGroupListPattern, (route) => {
    const url = new URL(route.request().url())
    if (!url.searchParams.get('sort')) {
      groupQueries.push(Object.fromEntries(url.searchParams))
    }
    return route.fulfill({
      json: {
        items: [
          workloadGroupFixture({
            uid: 'dep-multi',
            name: 'multi-node-job',
            namespace: 'prod',
            nodes: [{ uid: 'uid-a', name: 'node-a' }, { uid: 'uid-b', name: 'node-b' }],
          }),
        ],
        total: 1,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { prod: 1 },
        nodeCounts: { 'node-a': 1, 'node-b': 1 },
        deviceCounts: {},
      },
    })
  })
  await page.route(workloadListPattern, (route) => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('page_size') !== '100') {
      containerQueries.push(Object.fromEntries(url.searchParams))
    }
    return fulfillWorkloadFixture(route, { items: [], total: 0 })
  })

  try {
    // F03: Multi-node +1 expands on Enter/Space, Tab enters node link, Esc closes & returns focus.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const moreBtn = page.locator('.workload-node-more').first()
    await moreBtn.waitFor()
    await moreBtn.focus()
    await page.keyboard.press('Enter')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'true')
    const popupLinks = page.locator('.workload-nodes-popup__list .workload-nodes-popup__item--link')
    await popupLinks.first().waitFor({ state: 'visible' })
    await page.keyboard.press('Tab')
    const focusedFirstLink = await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('workload-nodes-popup__item--link')))
    assert.equal(focusedFirstLink, true)
    await page.keyboard.press('Escape')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'false')
    await page.locator('.workload-nodes-popup__list').waitFor({ state: 'hidden' })
    const focusedTriggerAfterEsc = await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('workload-node-more')))
    assert.equal(focusedTriggerAfterEsc, true)

    await page.keyboard.press('Space')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'true')
    await popupLinks.first().waitFor({ state: 'visible' })
    await page.keyboard.press('Escape')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'false')

    // F05: Bookmark ?view=containers&status=closed&namespace=prod&q=npu clears status=closed while preserving other filters.
    await page.goto(`${target}${basePath}workloads?view=containers&status=closed&namespace=prod&q=npu`, { waitUntil: 'networkidle' })
    await waitUntil(() => !new URL(page.url()).searchParams.has('status'), 'Container view bookmark must strip status=closed from URL')
    const cleanedUrl = new URL(page.url())
    assert.equal(cleanedUrl.searchParams.get('view'), 'containers')
    assert.equal(cleanedUrl.searchParams.get('namespace'), 'prod')
    assert.equal(cleanedUrl.searchParams.get('q'), 'npu')
    const lastContainerReq = containerQueries.at(-1)
    assert.equal(lastContainerReq.status, undefined)
    assert.equal(lastContainerReq.namespace, 'prod')
    assert.equal(lastContainerReq.keyword, 'npu')

    // Groups view preserves status=closed.
    await page.goto(`${target}${basePath}workloads?view=groups&status=closed&namespace=prod`, { waitUntil: 'networkidle' })
    const groupUrl = new URL(page.url())
    assert.equal(groupUrl.searchParams.get('status'), 'closed')
    assert.equal(groupQueries.at(-1).status, 'closed')
  } finally {
    await page.close()
  }
})

test('Round 1.5 covers filtered redirect back/revisit, Ascend memory-only vs terminating hints, FilterPopover keyboard flow, and Container Namespace facet', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  let oldRsCalls = 0
  let ptjCalls = 0
  const containerQueries = []
  const redirectDetailPayload = {
    summary: {
      owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-dup', uid: 'ptj-1' },
      namespace: 'ml-prod',
      status: 'success',
      pods: 1,
      readyPods: 1,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'uid-n2', name: 'node-2' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    redirectUid: 'ptj-1',
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-1'], pendingPods: 0, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-1', name: 'qwen-dup-0', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
      ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
    }],
    cards: [{
      deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
      mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192',
      podUids: ['pod-1'],
    }],
  }
  const ascendMemOnlyPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'ascend-mem-only', uid: 'ascend-mem-only' },
      namespace: 'npu',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-ascend-mem'], pendingPods: 1, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-ascend-mem', name: 'ascend-mem-only-0', namespace: 'npu', ready: false, pending: true, status: 'pending',
      representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: null,
      containers: [{
        name: 'worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
        request: { resources: [{ name: 'huawei.com/Ascend910B3-memory', kind: 'memory', value: '16384', unit: 'MiB' }] },
      }],
    }],
    cards: [],
  }
  const terminatingUnboundPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'term-unbound', uid: 'term-unbound' },
      namespace: 'gpu',
      status: 'terminating',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-term'], pendingPods: 1, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-term', name: 'term-unbound-0', namespace: 'gpu', ready: false, pending: true, status: 'terminating',
      representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: null,
      containers: [{
        name: 'worker', kind: 'regular', status: 'terminating', allocationState: 'requested_unobserved', detailSupported: false,
        request: { resources: [{ name: 'nvidia.com/gpu', kind: 'count', value: '1', unit: '' }] },
      }],
    }],
    cards: [],
  }
  const amdUnboundPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'amd-unbound', uid: 'amd-unbound' },
      namespace: 'amd',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-amd'], pendingPods: 1, abnormalPods: 0 }],
    pods: [{
      podUid: 'pod-amd', name: 'amd-unbound-0', namespace: 'amd', ready: false, pending: true, status: 'pending',
      representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: null,
      containers: [{
        name: 'worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
        request: { resources: [{ name: 'amd.com/gpu', kind: 'count', value: '1', unit: '' }] },
      }],
    }],
    cards: [],
  }
  const multiCardPayload = {
    summary: {
      owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-multi', uid: 'ptj-multi' },
      namespace: 'ml-prod',
      status: 'success',
      pods: 2,
      readyPods: 2,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 2, computeCores: 100, coresKnown: true, memoryMib: '16384' },
      nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-m1', 'pod-m2'], pendingPods: 0, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'pod-m1', name: 'qwen-multi-0', namespace: 'ml-prod', nodeName: 'node-1', nodeUid: 'uid-n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
      },
      {
        podUid: 'pod-m2', name: 'qwen-multi-1', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
        ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
      },
    ],
    cards: [
      {
        deviceId: 'GPU-dup', nodeUid: 'uid-n1', nodeName: 'node-1', vendor: 'Ascend', model: 'Ascend-910B2',
        mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192', podUids: ['pod-m1'],
      },
      {
        deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
        mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192', podUids: ['pod-m2'],
      },
    ],
  }

  await page.route('**/api/v1/nodes', (route) => route.fulfill({
    json: {
      list: [
        { name: 'node-1', uid: 'uid-n1', ip: '10.0.0.1', isSchedulable: true, isReady: true },
        { name: 'node-2', uid: 'uid-n2', ip: '10.0.0.2', isSchedulable: true, isReady: true },
      ],
    },
  }))
  await page.route('**/api/v1/devices', (route) => route.fulfill({
    json: {
      list: [
        { uuid: 'GPU-dup', nodeName: 'node-1', nodeUid: 'uid-n1', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
        { uuid: 'GPU-dup', nodeName: 'node-2', nodeUid: 'uid-n2', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
      ],
    },
  }))
  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [
        workloadGroupFixture({
          uid: 'old-rs-uid',
          name: 'qwen-dup',
          namespace: 'ml-prod',
          nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
        }),
      ],
      total: 1,
      statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
      namespaceCounts: { default: 1, stable: 1 },
      nodeCounts: { 'node-1': 1, 'node-2': 1 },
      deviceCounts: { 'GPU-dup': 1 },
    },
  }))
  await page.route(workloadListPattern, (route) => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('page_size') !== '100') {
      containerQueries.push(Object.fromEntries(url.searchParams))
    }
    return fulfillWorkloadFixture(route, {
      items: [
        {
          name: 'c-stable', appName: 'stable-app', podUid: 'p-stable', namespace: 'stable',
          nodeName: 'node-1', nodeUid: 'uid-n1', status: 'success',
          allocatedDevices: 1, allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192,
          type: 'A100', vendor: 'NVIDIA', deviceIds: ['GPU-1'], devices: [{ id: 'GPU-1', allocatedMem: 8192 }],
        },
        {
          name: 'c-work', appName: 'work-app', podUid: 'p-work', namespace: 'work',
          nodeName: 'node-2', nodeUid: 'uid-n2', status: 'success',
          allocatedDevices: 1, allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192,
          type: 'A100', vendor: 'NVIDIA', deviceIds: ['GPU-2'], devices: [{ id: 'GPU-2', allocatedMem: 8192 }],
        },
      ],
      total: 2,
    })
  })
  await page.route('**/api/v1/workloads/old-rs-uid*', (route) => {
    oldRsCalls += 1
    return route.fulfill({ json: redirectDetailPayload })
  })
  await page.route('**/api/v1/workloads/ptj-1*', (route) => {
    ptjCalls += 1
    return route.fulfill({ json: { ...redirectDetailPayload, redirectUid: '' } })
  })
  await page.route('**/api/v1/workloads/ptj-multi*', (route) => route.fulfill({ json: multiCardPayload }))
  await page.route('**/api/v1/workloads/ascend-mem-only*', (route) => route.fulfill({ json: ascendMemOnlyPayload }))
  await page.route('**/api/v1/workloads/amd-unbound*', (route) => route.fulfill({ json: amdUnboundPayload }))
  await page.route('**/api/v1/workloads/term-unbound*', (route) => route.fulfill({ json: terminatingUnboundPayload }))

  try {
    // Finding 1: Filtered workload click redirecting old-rs-uid -> ptj-1 preserves GPU selection & inspector with single fetch,
    // and back/revisit to /workloads/old-rs-uid redirects cleanly to ptj-1 (never stuck on old-rs-uid).
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup&nodeName=node-2`, { waitUntil: 'networkidle' })
    await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1') && url.searchParams.get('deviceId') === 'GPU-dup' && url.searchParams.get('nodeUid') === 'uid-n2')
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(oldRsCalls, 1)
    assert.equal(ptjCalls, 0)

    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads'))
    await page.goto(`${target}${basePath}workloads/old-rs-uid?deviceId=GPU-dup&nodeUid=uid-n2`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(oldRsCalls, 2)
    assert.equal(ptjCalls, 0)

    // Edge-case 2: Navigating Back on the same mounted WorkloadDetail instance clears stale selection & inspector.
    await page.goto(`${target}${basePath}workloads/ptj-multi?deviceId=GPU-dup`, { waitUntil: 'networkidle' })
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 0)
    assert.equal(await page.locator('.workload-inspector').count(), 0)
    await page.evaluate(async() => {
      window.__sameWorkloadDetailInstance = 'ptj-multi-spa'
      const app = document.querySelector('#app')?.__vue_app__
      await app?.config.globalProperties.$router.push('/workloads/ptj-multi?deviceId=GPU-dup&nodeUid=uid-n2')
    })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-multi') && url.searchParams.get('nodeUid') === 'uid-n2')
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.evaluate(() => window.__sameWorkloadDetailInstance), 'ptj-multi-spa')
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(await page.locator('.topology-node-box', { hasText: 'node-2' }).locator('.gpu-card.is-selected').count(), 1)
    assert.equal(await page.locator('.topology-node-box', { hasText: 'node-1' }).locator('.gpu-card.is-selected').count(), 0)
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-multi') && !url.searchParams.has('nodeUid'))
    await page.locator('.workload-inspector').waitFor({ state: 'detached' })
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.evaluate(() => window.__sameWorkloadDetailInstance), 'ptj-multi-spa')
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 0)
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Finding 2: Memory-only Ascend & active unbound amd.com/gpu pending Pods show scheduling.resourceNames hint; terminating nvidia.com/gpu unbound Pod does NOT.
    await page.goto(`${target}${basePath}workloads/ascend-mem-only`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-alert__note').waitFor()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'ascend-mem-only-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/amd-unbound`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-alert__note').waitFor()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'amd-unbound-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/term-unbound`, { waitUntil: 'networkidle' })
    const termPodCard = page.locator('.topology-pod', { hasText: 'term-unbound-0' })
    await termPodCard.waitFor()
    assert.equal((await termPodCard.locator('.topology-pod__sub').textContent()).trim(), 'Terminating')
    assert.equal(await termPodCard.locator('.topology-pod__sub.is-pending').count(), 0)
    assert.equal(await termPodCard.locator('.topology-pod__resource.is-warning').count(), 0)
    assert.equal((await termPodCard.locator('.topology-pod__resource').textContent()).trim(), 'No accelerator')
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)
    await termPodCard.click()
    await page.locator('.workload-inspector').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert').count(), 0)

    // Finding 5 & Edge-case 1: /workloads?view=containers unions namespaceCounts (default, stable) with tableData namespaces (work).
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'networkidle' })
    await page.locator('.workload-filters .filter-popover-trigger').click()
    const wfPopover = page.locator('.filter-popover')
    await wfPopover.waitFor()
    await wfPopover.locator('.filter-rail-item', { hasText: 'Namespace' }).click()
    await wfPopover.getByRole('option', { name: /^default\b/ }).waitFor()
    await wfPopover.getByRole('option', { name: /^stable\b/ }).waitFor()
    const workOpt = wfPopover.getByRole('option', { name: 'work', exact: true })
    await workOpt.waitFor()
    await workOpt.click()
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'work', 'Container view must allow filtering by table-derived work namespace')
    await waitUntil(() => containerQueries.some((query) => query.namespace === 'work'), 'Expected a container list request with namespace=work')
    const workQuery = containerQueries.findLast((query) => query.namespace === 'work')
    assert.equal(workQuery.namespace, 'work')
  } finally {
    await page.close()
  }

  // Finding 4: FilterPopover keyboard flow on Accelerators (Enter -> focus inside dialog, Tab cycling past last option stays inside, Esc returns focus, ArrowDown+Enter filters).
  const accelPage = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  await mockLocalSearchLists(accelPage)
  try {
    await accelPage.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    const trigger = accelPage.locator('.table-toolbar .filter-popover-trigger')
    await trigger.focus()
    await accelPage.keyboard.press('Enter')
    const dialog = accelPage.locator('[role="dialog"].filter-popover')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement))), 'Focus must move inside FilterPopover dialog')
    const focusableCount = await dialog.locator('button:not([disabled]), input:not([disabled])').count()
    for (let step = 0; step < focusableCount + 2; step += 1) {
      await accelPage.keyboard.press('Tab')
      const tabInsideDialog = await accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement)))
      assert.equal(tabInsideDialog, true, `Tab step ${step} must keep focus inside FilterPopover dialog`)
    }
    await accelPage.keyboard.press('Shift+Tab')
    const shiftTabInsideDialog = await accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement)))
    assert.equal(shiftTabInsideDialog, true)
    await accelPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    const focusReturned = await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger')))
    assert.equal(focusReturned, true)

    await accelPage.keyboard.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    const searchInput = dialog.locator('.filter-popover__search-input')
    await searchInput.fill('a100')
    await accelPage.keyboard.press('ArrowDown')
    await accelPage.keyboard.press('Enter')
    await waitUntil(() => new URL(accelPage.url()).searchParams.get('type') === 'NVIDIA-A100-SXM4-80GB', 'ArrowDown + Enter must filter accelerators to NVIDIA-A100-SXM4-80GB')
    assert.equal(await accelPage.locator('.accelerator-table tbody tr').count(), 1)

    // F03 live regression: immediately reopen after Esc (0ms and 150ms gaps) must keep focus on search input,
    // keep ArrowDown working, and allow Esc to close back to the trigger.
    for (const gapMs of [0, 150]) {
      await accelPage.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      assert.equal(await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger'))), true)
      if (gapMs > 0) await new Promise((resolve) => setTimeout(resolve, gapMs))
      await accelPage.keyboard.press('Enter')
      await dialog.waitFor({ state: 'visible' })
      // Wait beyond TDesign's 200ms transition to ensure focus does not drop to document.body.
      await new Promise((resolve) => setTimeout(resolve, 260))
      const afterReopen = await accelPage.evaluate(() => ({
        tag: document.activeElement?.tagName,
        isSearch: Boolean(document.activeElement?.classList?.contains('filter-popover__search-input')),
      }))
      assert.equal(afterReopen.isSearch, true, `gapMs=${gapMs}: search input must hold focus after quick reopen, got ${JSON.stringify(afterReopen)}`)
      await accelPage.keyboard.press('ArrowDown')
      const highlighted = await accelPage.evaluate(() => document.activeElement?.getAttribute('aria-activedescendant'))
      assert.ok(highlighted, `gapMs=${gapMs}: ArrowDown must highlight an option after quick reopen`)
    }
    await accelPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    assert.equal(await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger'))), true)
  } finally {
    await accelPage.close()
  }

  // F03 live regression: Tab through a long overflowing option list at 1280x800 must scroll every focused option into view,
  // and quick reopen after selecting a namespace + Esc (0ms / 150ms) must hold focus on the search input.
  const scrollPage = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
  const manyNamespaces = Array.from({ length: 18 }, (_, i) => `ns-${String(i + 1).padStart(2, '0')}`)
  await scrollPage.route('**/api/v1/workloads**', (route) => {
    const url = new URL(route.request().url())
    if (url.pathname.endsWith('/api/v1/workloads')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          items: manyNamespaces.slice(0, 10).map((ns, i) => ({
            owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: `app-${i}`, uid: `uid-${i}` },
            namespace: ns,
            status: 'success',
            pods: 1,
            readyPods: 1,
            pendingPods: 0,
            abnormalPods: 0,
            allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
            nodes: [{ uid: 'node-1', name: 'gpu-node-01' }],
          })),
          total: manyNamespaces.length,
          statusCounts: { all: manyNamespaces.length, success: manyNamespaces.length },
          namespaceCounts: Object.fromEntries(manyNamespaces.map((ns) => [ns, 1])),
        }),
      })
    }
    return route.continue()
  })
  try {
    await scrollPage.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const trigger = scrollPage.locator('.workload-filters .filter-popover-trigger')
    await trigger.focus()
    await scrollPage.keyboard.press('Enter')
    const dialog = scrollPage.locator('[role="dialog"].filter-popover')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => scrollPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))), 'Search input must receive focus')
    const optionCount = await dialog.locator('[role="option"]').count()
    assert.ok(optionCount >= 18, `Expected >= 18 namespace options to force overflow, got ${optionCount}`)
    const totalFocusables = await dialog.locator('button:not([disabled]), input:not([disabled])').count()
    let scrolledCount = 0
    for (let step = 0; step < totalFocusables + 2; step += 1) {
      await scrollPage.keyboard.press('Tab')
      const state = await scrollPage.evaluate(() => {
        const active = document.activeElement
        const list = document.querySelector('.filter-popover__options')
        if (!active || !list || active.getAttribute('role') !== 'option') return { isOption: false }
        const itemRect = active.getBoundingClientRect()
        const listRect = list.getBoundingClientRect()
        return {
          isOption: true,
          text: active.textContent?.trim(),
          scrollTop: list.scrollTop,
          visible: itemRect.top >= listRect.top - 1 && itemRect.bottom <= listRect.bottom + 1,
          itemTop: itemRect.top,
          itemBottom: itemRect.bottom,
          listTop: listRect.top,
          listBottom: listRect.bottom,
        }
      })
      if (state.isOption) {
        assert.equal(state.visible, true, `Tab step ${step} option must be scrolled into view: ${JSON.stringify(state)}`)
        if (state.scrollTop > 0) scrolledCount += 1
      }
    }
    assert.ok(scrolledCount > 0, 'Expected overflowing option list to scroll while Tabbing through 18 namespaces')

    // Close and reopen cleanly, then select ns-01 via keyboard, Esc, and immediately reopen on /workloads (0ms and 150ms gaps).
    await scrollPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    await scrollPage.keyboard.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => scrollPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))), 'Search input must focus on reopen')
    await scrollPage.keyboard.press('ArrowDown')
    await scrollPage.keyboard.press('ArrowDown')
    await scrollPage.keyboard.press('Enter')
    await waitUntil(() => new URL(scrollPage.url()).searchParams.get('namespace') === 'ns-01', 'Namespace filter ns-01 must apply')
    for (const gapMs of [0, 150]) {
      await scrollPage.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      if (gapMs > 0) await new Promise((resolve) => setTimeout(resolve, gapMs))
      await scrollPage.keyboard.press('Enter')
      await dialog.waitFor({ state: 'visible' })
      await new Promise((resolve) => setTimeout(resolve, 260))
      const afterReopen = await scrollPage.evaluate(() => ({
        tag: document.activeElement?.tagName,
        isSearch: Boolean(document.activeElement?.classList?.contains('filter-popover__search-input')),
      }))
      assert.equal(afterReopen.isSearch, true, `workloads gapMs=${gapMs}: search input must hold focus after quick reopen, got ${JSON.stringify(afterReopen)}`)
      await scrollPage.keyboard.press('ArrowDown')
      assert.ok(await scrollPage.evaluate(() => document.activeElement?.getAttribute('aria-activedescendant')))
    }
    await scrollPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
  } finally {
    await scrollPage.close()
  }
})

test('PR #400 regressions: refresh clears stale pod dimming, navigation closes scheduling drawer, and FilterPopover ignores IME Enter', async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } })

  let dropSelectedPod = false
  const makeDetailA = () => ({
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'svc-a', uid: 'dep-a' },
      namespace: 'prod',
      status: 'success',
      pods: dropSelectedPod ? 1 : 2,
      readyPods: dropSelectedPod ? 1 : 2,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'n1', name: 'node-1' }],
    },
    groups: [{
      key: 'rs-a',
      kind: 'revision',
      name: 'rs-a',
      newest: true,
      podUids: dropSelectedPod ? ['pod-keep'] : ['pod-keep', 'pod-drop'],
    }],
    pods: [
      {
        podUid: 'pod-keep', name: 'svc-a-keep', namespace: 'prod', nodeUid: 'n1', nodeName: 'node-1',
        ready: true, pending: false, status: 'success', representativeContainer: 'app',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'app', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-a0', allocatedMem: 8192 }] }],
      },
      ...(dropSelectedPod ? [] : [{
        podUid: 'pod-drop', name: 'svc-a-drop', namespace: 'prod', nodeUid: 'n1', nodeName: 'node-1',
        ready: true, pending: false, status: 'success', representativeContainer: 'app',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{ name: 'app', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false }],
      }]),
    ],
    cards: [
      {
        deviceId: 'GPU-a0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100',
        mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '8192',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: true, podUids: ['pod-keep'],
      },
    ],
  })
  const detailB = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'svc-b', uid: 'dep-b' },
      namespace: 'prod',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
    },
    groups: [{ key: 'rs-b', kind: 'revision', name: 'rs-b', newest: true, podUids: ['pod-b-pend'], pendingPods: 1 }],
    pods: [{
      podUid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod',
      ready: false, pending: true, status: 'pending', representativeContainer: 'trainer',
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      scheduling: { uid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', stage: 'unschedulable', schedulerName: 'hami-scheduler' },
      containers: [{ name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false }],
    }],
    cards: [],
  }

  await page.route(workloadGroupListPattern, (route) => route.fulfill({
    json: {
      items: [
        workloadGroupFixture({ uid: 'dep-a', name: 'svc-a', namespace: 'prod' }),
        workloadGroupFixture({ uid: 'dep-b', name: 'svc-b', namespace: 'prod', status: 'pending' }),
      ],
      total: 2,
      statusCounts: { all: 2, success: 1, pending: 1, waiting: 0, abnormal: 0, closed: 0 },
      namespaceCounts: { prod: 2, staging: 1 },
      nodeCounts: { 'node-1': 1 },
      deviceCounts: { 'GPU-a0': 1 },
      namespaceAllocations: [{ namespace: 'prod', workloads: 2, memoryMib: '8192', computeCores: 50, coresKnown: true }],
      clusterCapacity: { memoryMib: '81920', computeCores: 100 },
    },
  }))
  await page.route('**/api/v1/workloads/dep-a*', (route) => route.fulfill({ json: makeDetailA() }))
  await page.route('**/api/v1/workloads/dep-b*', (route) => route.fulfill({ json: detailB }))
  await page.route('**/api/v1/scheduling/pods/prod/svc-b-pend-0*', (route) => route.fulfill({
    json: {
      pod: {
        uid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', stage: 'unschedulable', schedulerName: 'hami-scheduler',
        condition: { status: 'False', reason: 'Unschedulable', message: 'Insufficient nvidia.com/gpu' },
      },
      eventStatus: 'empty',
      events: [],
      eventsIncomplete: false,
    },
  }))

  try {
    // 1. IME composition Enter inside FilterPopover must NOT select an option; regular Enter must.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    await page.locator('.workload-filters .filter-popover-trigger').click()
    const popover = page.locator('[role="dialog"].filter-popover')
    await popover.waitFor({ state: 'visible' })
    await popover.locator('.filter-rail-item', { hasText: 'Namespace' }).click()
    const searchInput = popover.locator('.filter-popover__search-input')
    await searchInput.fill('stag')
    await searchInput.evaluate((el) => {
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }))
      const legacyEvent = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
      Object.defineProperty(legacyEvent, 'keyCode', { value: 229 })
      el.dispatchEvent(legacyEvent)
    })
    assert.equal(new URL(page.url()).searchParams.get('namespace'), null, 'IME Enter must not select filter option')
    await searchInput.press('Enter')
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'staging', 'Regular Enter must select matching filter option')
    await page.keyboard.press('Escape')

    // 2. Refresh removing selected Pod must clear topology dimming (no stale selectedId dimming).
    await page.goto(`${target}${basePath}workloads/dep-a`, { waitUntil: 'networkidle' })
    await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).click()
    await page.locator('.workload-inspector').waitFor()
    assert.ok(await page.locator('.topology-canvas .is-dimmed').count() > 0)
    dropSelectedPod = true
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(async() => await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).count() === 0, 'Refresh did not remove deleted pod')
    assert.equal(await page.locator('.topology-canvas .is-dimmed').count(), 0, 'Topology must not stay dimmed after selected pod disappears')
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // 3. Navigating Back to workload A closes workload B's SchedulingDrawer on the reused WorkloadDetail instance.
    await page.evaluate(() => {
      const app = document.querySelector('#app')?.__vue_app__
      return app?.config?.globalProperties?.$router?.push('/workloads/dep-b')
    })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-b'))
    await page.locator('.topology-pod', { hasText: 'svc-b-pend-0' }).click()
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const drawer = page.getByRole('dialog')
    await drawer.waitFor({ state: 'visible' })
    await drawer.getByText('No events found. They may not have been recorded yet or may have expired.').waitFor()
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-a'))
    await drawer.waitFor({ state: 'hidden' })
    await page.locator('.topology-pod', { hasText: 'svc-a-keep' }).waitFor({ state: 'visible' })
  } finally {
    await page.close()
  }
})

test('PR-UX-A fixes unknown-mode occupancy, unconfigured split, compute precision, and shared-controller holders', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } })
  const containerQueries = []

  const devicesById = {
    'k100-0': {
      uuid: 'k100-0', nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', type: 'HCU-K100_AI', vendor: 'HCU',
      health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
      vgpuUsed: 1, vgpuTotal: 4, coreUsed: 25, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
      memoryUsed: 8192, memoryTotal: 65536, utilizationRatio: 0.25,
    },
    'c500-unknown': {
      uuid: 'c500-unknown', nodeName: 'metax-c500-000', nodeUid: 'node-metax', type: 'C500', vendor: 'Metax',
      health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
      vgpuUsed: 2, vgpuTotal: 4, coreUsed: 0, coreTotal: 100, coreUsedKnown: false, coreUnknownCount: 2,
      memoryUsed: 8192, memoryTotal: 65536,
    },
    'k100-partial-mem': {
      uuid: 'k100-partial-mem', nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', type: 'HCU-K100_AI', vendor: 'HCU',
      health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
      vgpuUsed: 1, vgpuTotal: 4, coreUsed: 25, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
      memoryUsed: 16384, memoryTotal: 65536,
    },
    'ascend-unconf': {
      uuid: 'ascend-unconf', nodeName: 'ascend-910-legacy-000', nodeUid: 'node-ascend-legacy', type: 'Ascend910', vendor: 'Ascend',
      health: false, mode: 'template', unconfigured: true, nodeAllocationComplete: true,
      vgpuUsed: 0, vgpuTotal: 8, coreUsed: 0, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
      memoryUsed: 0, memoryTotal: 32768,
    },
    'gpu-shared': {
      uuid: 'gpu-shared', nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA',
      health: true, mode: 'hami-core', unconfigured: false, nodeAllocationComplete: true,
      vgpuUsed: 3, vgpuTotal: 10, coreUsed: 75, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
      memoryUsed: 24576, memoryTotal: 81920,
    },
  }

  const containersByDevice = {
    'k100-0': [{
      name: 'worker-0', appName: 'hcu-share', podUid: 'pod-hcu-1', namespace: 'lab-team-a',
      nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', status: 'success', type: 'HCU',
      deviceIds: ['k100-0'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
      devices: [{ id: 'k100-0', type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '' }],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-share', uid: 'pod-hcu-1' },
    }],
    'c500-unknown': [],
    'k100-partial-mem': [{
      name: 'worker-0', appName: 'hcu-partial', podUid: 'pod-hcu-partial', namespace: 'lab-team-a',
      nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', status: 'success', type: 'HCU',
      deviceIds: ['k100-partial-mem'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
      devices: [{ id: 'k100-partial-mem', type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '' }],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-partial', uid: 'pod-hcu-partial' },
    }],
    'ascend-unconf': [],
    'gpu-shared': [
      {
        name: 'vllm', appName: 'llm-serve-7f8c-abc12', podUid: 'pod-llm-1', namespace: 'lab-team-a',
        nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
        deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
        devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
      },
      {
        name: 'vllm', appName: 'llm-serve-7f8c-def34', podUid: 'pod-llm-2', namespace: 'lab-team-a',
        nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
        deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
        devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
      },
      {
        name: 'main', appName: 'solo-app-0', podUid: 'pod-solo-1', namespace: 'lab-team-a',
        nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
        deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
        devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'solo-app', uid: 'dep-solo' },
      },
    ],
  }

  await page.route('**/api/v1/device?**', (route) => {
    const id = new URL(route.request().url()).searchParams.get('id')
    return route.fulfill({ json: devicesById[id] || {} })
  })
  await page.route(workloadListPattern, (route) => {
    const params = new URL(route.request().url()).searchParams
    const deviceId = params.get('device_id') || ''
    containerQueries.push({ deviceId, nodeUid: params.get('node_uid') || '' })
    return fulfillWorkloadFixture(route, { items: containersByDevice[deviceId] || [] })
  })

  const readMetrics = () => page.locator('.resource-card-footer-reading').evaluateAll((nodes) =>
    nodes.map((node) => node.textContent.trim().replace(/\s+/g, ' ')))

  try {
    // 1. P1-06 + P2-01: unknown-mode K100 loads & displays holders without a split diagram, and preserves 0.25 compute precision without -- (--).
    await page.goto(`${target}${basePath}accelerators/k100-0?nodeUid=node-hygon`, { waitUntil: 'networkidle' })
    const k100Split = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await k100Split.waitFor()
    assert.ok(containerQueries.some((q) => q.deviceId === 'k100-0' && q.nodeUid === 'node-hygon'), 'Unknown-mode device must still load holders')
    assert.equal(await k100Split.locator('.split-strip, .split-mig, .split-meters').count(), 0, 'Unknown split mode must not render a split diagram')
    assert.match(await k100Split.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
    assert.equal(await k100Split.locator('.split-row').count(), 1)
    assert.match(await k100Split.locator('.split-row__link').textContent(), /lab-team-a \/ hcu-share/)
    assert.deepEqual(await readMetrics(), ['0.25 (25%)', '0.25 (25%)', '8 GiB (12.5%)', '--'])

    // 2. P1-06 + P2-01: allocated > 0 with empty attribution reports unknown attribution honestly and preserves nothingCounted note without -- (--).
    await page.goto(`${target}${basePath}accelerators/c500-unknown?nodeUid=node-metax`, { waitUntil: 'networkidle' })
    const c500Split = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await c500Split.waitFor()
    assert.match(await c500Split.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
    const c500Empty = (await c500Split.locator('.device-split__empty').textContent()).trim()
    assert.equal(c500Empty, '2 allocations are reported on this device, but occupying workloads could not be identified.')
    assert.doesNotMatch(c500Empty, /No workload holds this device/)
    const c500Readings = await readMetrics()
    assert.deepEqual(c500Readings, ['--', '--', '8 GiB (12.5%)', '--'])
    assert.match(await page.locator('.resource-card-sr-only').textContent(), /2 allocations have an unknown compute share/)

    // 2b. Equal holder count with higher device memoryUsed still marks incomplete and reports 16 GiB (not 8 GiB).
    await page.goto(`${target}${basePath}accelerators/k100-partial-mem?nodeUid=node-hygon`, { waitUntil: 'networkidle' })
    const partialSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await partialSplit.waitFor()
    assert.match(await partialSplit.locator('.device-split__summary').textContent(), /16 GiB of 64 GiB allocated/)
    assert.match(await partialSplit.locator('.device-split__item.is-warning').textContent(), /Showing visible app containers only/)

    // 3. P1-08: unconfigured Ascend910 never fabricates 32 GiB unallocated and adds no fault banner.
    await page.goto(`${target}${basePath}accelerators/ascend-unconf?nodeUid=node-ascend-legacy`, { waitUntil: 'networkidle' })
    const unconfSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await unconfSplit.waitFor()
    assert.equal(await unconfSplit.locator('.split-strip, .split-strip__rest').count(), 0)
    const unconfText = await unconfSplit.textContent()
    assert.match(unconfText, /Device not configured; allocatable capacity unknown/)
    assert.doesNotMatch(unconfText, /32 GiB unallocated|0 GiB of 32 GiB/)
    assert.deepEqual(await readMetrics(), ['--', '--', '--', '--'])
    assert.doesNotMatch(await page.locator('main, body').first().textContent(), /Please check GPU hardware issue|Please check NPU hardware issue/)

    // Switch to Chinese and verify unconfigured + unknown-attribution copy.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.match(await unconfSplit.textContent(), /设备未配置，可分配容量未知/)
    assert.doesNotMatch(await unconfSplit.textContent(), /未分配 32 GiB|已分配 0 GiB \/ 32 GiB/)

    await page.goto(`${target}${basePath}accelerators/c500-unknown?nodeUid=node-metax`, { waitUntil: 'networkidle' })
    await c500Split.waitFor()
    assert.equal((await c500Split.locator('.device-split__empty').textContent()).trim(), '检测到 2 个分配记录，但暂无法确认具体占用工作负载。')

    // 4. PR #400 #14: shared-controller holders keep the workload group link and display pod / container secondary text with clean narrow wrapping.
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    await page.goto(`${target}${basePath}accelerators/gpu-shared?nodeUid=node-nvidia`, { waitUntil: 'networkidle' })
    const sharedSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await sharedSplit.waitFor()
    const rows = sharedSplit.locator('.split-row')
    assert.equal(await rows.count(), 3)
    const llmLinks = sharedSplit.locator(`.split-row__link[href^="${basePath}workloads/dep-llm"]`)
    assert.equal(await llmLinks.count(), 2, 'Shared controller rows must retain their workload group RouterLink')
    assert.deepEqual(
      (await sharedSplit.locator('.split-row__detail').allTextContents()).map((text) => text.trim()),
      ['llm-serve-7f8c-abc12 / vllm', 'llm-serve-7f8c-def34 / vllm'],
      'Only shared-controller holders should show concise pod / container disambiguator text without hover',
    )
    assert.equal(await rows.nth(2).locator('.split-row__detail').count(), 0)

    await page.setViewportSize({ width: 390, height: 900 })
    const narrowGeometry = await sharedSplit.evaluate((el) => {
      const box = el.getBoundingClientRect()
      const details = Array.from(el.querySelectorAll('.split-row__detail')).map((node) => {
        const rect = node.getBoundingClientRect()
        return { text: node.textContent.trim(), width: rect.width, height: rect.height, within: rect.right <= box.right + 1 }
      })
      return { overflow: el.scrollWidth > el.clientWidth + 1, details }
    })
    assert.equal(narrowGeometry.overflow, false, `Shared holder rows overflowed at 390px: ${JSON.stringify(narrowGeometry)}`)
    assert.ok(narrowGeometry.details.every((item) => item.width > 0 && item.height > 0 && item.within))
  } finally {
    await page.close()
  }
})

test('PR-UX-A fixes node unhealthy badges, Ascend vs neutral node wording, and unconfigured list tag clipping', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })

  const nodesByUid = {
    'node-h100': {
      uid: 'node-h100', name: 'nvidia-h100-001', ip: '192.0.2.50', isReady: true, isSchedulable: true,
      providers: ['NVIDIA'], type: ['NVIDIA-H100-SXM5-80GB'], cardCnt: 2,
      coreTotal: 200, memoryTotal: 163840, coreAllocationPercent: 0, memoryAllocationPercent: 0,
      inventoryCoverage: coverageFixture('device', 2),
    },
    'node-ascend': {
      uid: 'node-ascend', name: 'ascend-910b3-000', ip: '192.0.2.51', isReady: true, isSchedulable: true,
      providers: ['Ascend'], type: ['Ascend910B3'], cardCnt: 8,
      coreTotal: 800, memoryTotal: 524288, coreAllocationPercent: 9.375, memoryAllocationPercent: 9.375,
      inventoryCoverage: coverageFixture('device', 8),
    },
    'node-mixed': {
      uid: 'node-mixed', name: 'mixed-node-000', ip: '192.0.2.52', isReady: true, isSchedulable: true,
      providers: ['Ascend', 'NVIDIA'], type: ['Ascend910B3', 'NVIDIA-A100'], cardCnt: 4,
      coreTotal: 400, memoryTotal: 262144, coreAllocationPercent: 10, memoryAllocationPercent: 10,
      inventoryCoverage: coverageFixture('device', 4),
    },
    'node-incomplete': {
      uid: 'node-incomplete', name: 'ascend-910c-000', ip: '192.0.2.53', isReady: true, isSchedulable: true,
      providers: ['Ascend'], type: ['Ascend910C'],
      inventoryCoverage: { entity: 'device', observed: 0, complete: false },
    },
  }

  const h100Devices = [
    {
      uuid: 'GPU-bad-h100', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
      type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: false,
      vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
    },
    {
      uuid: 'GPU-missing-health', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
      type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: false,
      vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
    },
    {
      uuid: 'GPU-ok-h100', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
      type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: true,
      vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
    },
  ]

  const listDevices = [
    {
      uuid: 'ascend-910-unconf-0', nodeUid: 'node-ascend-legacy', nodeName: 'ascend-910-legacy-000',
      type: 'Ascend910', vendor: 'Ascend', mode: 'template', health: true, unconfigured: true,
      coreTotal: 100, coreUsed: 0, coreUsedKnown: true, memoryTotal: 32768, memoryUsed: 0, vgpuTotal: 8, vgpuUsed: 0,
    },
    {
      uuid: 'k100-prec-0', nodeUid: 'node-hygon', nodeName: 'hygon-k100-000',
      type: 'HCU-K100_AI', vendor: 'NVIDIA', mode: '', health: true, unconfigured: false,
      coreTotal: 100, coreUsed: 25, coreUsedKnown: true, memoryTotal: 65536, memoryUsed: 8192, vgpuTotal: 4, vgpuUsed: 1,
    },
  ]

  const inventoryNodes = [
    { name: 'nvidia-h100-001', uid: 'node-h100' },
    { name: 'ascend-910-legacy-000', uid: 'node-ascend-legacy' },
    { name: 'hygon-k100-000', uid: 'node-hygon' },
  ]
  const inventoryDevices = [
    { node: 'nvidia-h100-001', deviceId: 'GPU-bad-h100', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA', healthy: false },
    { node: 'nvidia-h100-001', deviceId: 'GPU-missing-health', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA' },
    { node: 'nvidia-h100-001', deviceId: 'GPU-ok-h100', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA', healthy: true },
    { node: 'ascend-910-legacy-000', deviceId: 'ascend-910-unconf-0', model: 'Ascend910', provider: 'Ascend', healthy: true },
    { node: 'hygon-k100-000', deviceId: 'k100-prec-0', model: 'HCU-K100_AI', provider: 'NVIDIA', healthy: true },
  ]

  await page.route('**/api/v1/nodes/*/containers?*', (route) => {
    const uid = new URL(route.request().url()).pathname.split('/').at(-2)
    return route.fulfill({ json: { code: 0, allocationNodeUid: uid, items: [], total: 0 } })
  })
  await page.route('**/api/v1/nodes/*', (route) => {
    const uid = new URL(route.request().url()).pathname.split('/').at(-1)
    return route.fulfill({ json: nodesByUid[uid] || {} })
  })
  await page.route('**/api/v1/devices?*', (route) => {
    const nodeUid = new URL(route.request().url()).searchParams.get('node_uid')
    const list = nodeUid === 'node-h100' ? h100Devices : []
    return route.fulfill({ json: { code: 0, list, total: list.length } })
  })
  await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { code: 0, list: listDevices, total: listDevices.length } }))
  await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({
    json: {
      nodes: inventoryNodes,
      devices: inventoryDevices,
      nodeCoverage: coverageFixture('node', inventoryNodes.length),
      deviceCoverage: coverageFixture('device', inventoryDevices.length),
    },
  }))

  const readNodeWording = async() => ({
    memoryTitle: (await page.locator('.node-system-resource-cards .resource-card-sub-title').nth(1).textContent()).trim(),
    trendTitles: (await page.locator('.line-box .home-block-header').allTextContents()).map((text) => text.trim()),
  })

  try {
    // 1. P1-07: confirmed unhealthy idle H100 displays Abnormal / 异常 alongside idle text, while omitted physical health stays unknown.
    for (const [locale, expectedBadge, sectionName, idleText] of [
      ['en', 'Abnormal', 'Device allocation', 'No allocations'],
      ['zh-CN', '异常', '设备分配', '暂无分配'],
    ]) {
      if (locale === 'zh-CN') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
      }
      await page.setViewportSize({ width: 1280, height: 800 })
      await page.goto(`${target}${basePath}nodes/node-h100`, { waitUntil: 'networkidle' })
      const section = page.getByRole('region', { name: sectionName, exact: true })
      const badCard = section.locator('article[data-device-id="GPU-bad-h100"]')
      const missingCard = section.locator('article[data-device-id="GPU-missing-health"]')
      const okCard = section.locator('article[data-device-id="GPU-ok-h100"]')
      await badCard.waitFor()
      assert.equal(await badCard.getAttribute('data-device-health'), 'unhealthy')
      assert.equal(await badCard.locator('.device-split.is-unhealthy').count(), 1)
      assert.equal((await badCard.locator('.device-split__health').textContent()).trim(), expectedBadge)
      assert.equal(await badCard.getByText(idleText, { exact: true }).count(), 1, 'Idle unhealthy card must reach complete state')
      assert.equal(await missingCard.getAttribute('data-device-health'), 'unknown')
      assert.equal(await missingCard.locator('.device-split.is-unhealthy').count(), 0)
      assert.equal(await missingCard.locator('.device-split__health').count(), 0, 'Omitted physical health must not show Abnormal even when registration health is false')
      assert.equal(await missingCard.getByText(idleText, { exact: true }).count(), 1)
      assert.equal(await okCard.getAttribute('data-device-health'), 'healthy')
      assert.equal(await okCard.locator('.device-split__health').count(), 0)
      assert.equal(await okCard.getByText(idleText, { exact: true }).count(), 1)
      for (const width of [1280, 390]) {
        await page.setViewportSize({ width, height: 800 })
        const overflow = await badCard.evaluate((el) => el.scrollWidth > el.clientWidth + 1)
        assert.equal(overflow, false, `Unhealthy card overflowed at ${width}px (${locale})`)
      }
    }

    // 2. P1-14 remaining: pure Ascend -> NPU, pure NVIDIA -> GPU, mixed/incomplete -> neutral Accelerator / 算力卡.
    await page.setViewportSize({ width: 1280, height: 800 })
    const wordingExpectations = [
      ['node-ascend', {
        zh: { memoryTitle: '可调度 NPU 显存', trendTitles: ['NPU 算力趋势', 'NPU 显存趋势'] },
        en: { memoryTitle: 'Schedulable NPU Memory', trendTitles: ['NPU Compute Trend', 'NPU Memory Trend'] },
      }],
      ['node-h100', {
        zh: { memoryTitle: '可调度 GPU 显存', trendTitles: ['GPU 算力趋势', 'GPU 显存趋势'] },
        en: { memoryTitle: 'Schedulable GPU Memory', trendTitles: ['GPU Compute Trend', 'GPU Memory Trend'] },
      }],
      ['node-mixed', {
        zh: { memoryTitle: '可调度算力卡显存', trendTitles: ['算力卡算力趋势', '算力卡显存趋势'] },
        en: { memoryTitle: 'Schedulable Accelerator Memory', trendTitles: ['Accelerator Compute Trend', 'Accelerator Memory Trend'] },
      }],
      ['node-incomplete', {
        zh: { memoryTitle: '可调度算力卡显存', trendTitles: ['算力卡算力趋势', '算力卡显存趋势'] },
        en: { memoryTitle: 'Schedulable Accelerator Memory', trendTitles: ['Accelerator Compute Trend', 'Accelerator Memory Trend'] },
      }],
    ]
    for (const [uid, expected] of wordingExpectations) {
      await page.goto(`${target}${basePath}nodes/${uid}`, { waitUntil: 'networkidle' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.deepEqual(await readNodeWording(), expected.zh, `ZH wording mismatch for ${uid}`)
    }
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    for (const [uid, expected] of wordingExpectations) {
      await page.goto(`${target}${basePath}nodes/${uid}`, { waitUntil: 'networkidle' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.deepEqual(await readNodeWording(), expected.en, `EN wording mismatch for ${uid}`)
    }

    // 3. P1-10: EN Not configured badge in accelerators list does not clip horizontally or vertically at width 150.
    for (const [width, height] of [[1440, 900], [1280, 800], [720, 800]]) {
      await page.setViewportSize({ width, height })
      await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
      const row = page.locator('.accelerator-table tbody tr', { has: page.getByRole('link', { name: 'ascend-910-unconf-0', exact: true }) })
      await row.waitFor()
      const badgeGeometry = await row.evaluate((tr) => {
        const tag = tr.querySelector('.unconfigured-tag')
        const cell = tag?.closest('td')
        if (!tag || !cell) return null
        const tagRect = tag.getBoundingClientRect()
        const cellRect = cell.getBoundingClientRect()
        return {
          text: tag.textContent.trim(),
          width: tagRect.width,
          height: tagRect.height,
          clippedRight: tagRect.right > cellRect.right + 1,
          clippedLeft: tagRect.left < cellRect.left - 1,
          clippedBottom: tagRect.bottom > cellRect.bottom + 1,
          cellOverflow: cell.scrollWidth > cell.clientWidth + 1,
        }
      })
      assert.ok(badgeGeometry, 'Missing unconfigured status badge')
      assert.equal(badgeGeometry.text, 'Not configured')
      assert.equal(badgeGeometry.clippedRight, false, `Not configured badge clipped right at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.clippedLeft, false, `Not configured badge clipped left at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.clippedBottom, false, `Not configured badge clipped bottom at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.cellOverflow, false, `Status cell overflowed at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.ok(badgeGeometry.width >= 60 && badgeGeometry.height >= 16)
    }

    // 4. P2-01 list parity: compute remaining preserves 2-decimal precision (0.75/1 instead of 0.8/1).
    const precRow = page.locator('.accelerator-table tbody tr', { has: page.getByRole('link', { name: 'k100-prec-0', exact: true }) })
    await precRow.waitFor()
    assert.equal((await precRow.locator('.card-remaining-statistics .count').first().textContent()).trim(), '0.75/1')
  } finally {
    await page.close()
  }
})

test('deep-link Back falls back to owning list while in-app Back preserves filter history', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const deepLinkCases = [
    {
      name: 'node detail',
      url: `${target}${basePath}nodes/node-1`,
      expectedPathname: `${basePath}nodes`,
      expectedSearch: '',
    },
    {
      name: 'accelerator detail',
      url: `${target}${basePath}accelerators/gpu-1`,
      expectedPathname: `${basePath}accelerators`,
      expectedSearch: '',
    },
    {
      name: 'workload group detail',
      url: `${target}${basePath}workloads/pod-1`,
      expectedPathname: `${basePath}workloads`,
      expectedSearch: '',
    },
    {
      name: 'container detail',
      url: `${target}${basePath}workloads/pod-1/containers/worker`,
      expectedPathname: `${basePath}workloads`,
      expectedSearch: '?view=containers',
    },
  ]

  for (const item of deepLinkCases) {
    const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
    try {
      await page.goto(item.url, { waitUntil: 'networkidle' })
      await page.locator('.layout-page-header__back').waitFor()
      await page.locator('.layout-page-header__back').click()
      await page.waitForURL((url) => url.pathname === item.expectedPathname && url.search === item.expectedSearch)
      assert.equal(new URL(page.url()).pathname, item.expectedPathname, `${item.name} deep-link Back pathname`)
      assert.equal(new URL(page.url()).search, item.expectedSearch, `${item.name} deep-link Back query`)
      assert.equal(await page.evaluate(() => window.history.state?.back ?? null), null, `${item.name} deep-link Back must replace history entry`)
    } finally {
      await page.close()
    }
  }

  // In-app navigation from a filtered list preserves active query filters on Back.
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
  const filteredGroup = workloadGroupFixture({
    uid: 'wl-filtered',
    name: 'npu-crash',
    namespace: 'lab-npu',
    status: 'abnormal',
    abnormalPods: 1,
    readyPods: 0,
    nodes: [{ uid: 'node-1', name: 'node-1' }],
  })
  await page.route('**/api/v1/workloads?*', (route) => route.fulfill({
    json: {
      items: [filteredGroup],
      total: 1,
      statusCounts: { all: 1, pending: 0, waiting: 0, success: 0, abnormal: 1, closed: 0 },
      namespaceCounts: { 'lab-npu': 1 },
      nodeCounts: { 'node-1': 1 },
      deviceCounts: { 'gpu-1': 1 },
    },
  }))
  await page.route('**/api/v1/workloads/wl-filtered*', (route) => route.fulfill({
    json: {
      summary: filteredGroup,
      pods: [{
        podUid: 'pod-npu',
        name: 'npu-crash-0',
        namespace: 'lab-npu',
        nodeName: 'node-1',
        nodeUid: 'node-1',
        ready: false,
        pending: false,
        status: 'error',
        createTime: '2026-09-12T00:00:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'worker', kind: 'regular', status: 'error', allocationState: 'allocated', detailSupported: true, allocatedMem: 8192, allocatedCores: 50, allocatedCoresKnown: true, devices: [{ id: 'gpu-1', allocatedMem: 8192, allocatedCores: 50 }] }],
      }],
      cards: [{ deviceId: 'gpu-1', nodeUid: 'node-1', nodeName: 'node-1', vendor: 'Ascend', model: 'Ascend910B2', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192', podUids: ['pod-npu'] }],
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-npu'], pendingPods: 0, abnormalPods: 1 }],
    },
  }))
  try {
    await page.goto(`${target}${basePath}workloads?status=abnormal&namespace=lab-npu`, { waitUntil: 'networkidle' })
    const link = page.locator('.workload-table a.workload-group-name', { hasText: 'npu-crash' })
    await link.waitFor()
    await link.click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads/wl-filtered`)
    await page.locator('.topology-canvas').waitFor()
    await page.locator('.layout-page-header__back').click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads`
      && url.searchParams.get('status') === 'abnormal'
      && url.searchParams.get('namespace') === 'lab-npu')
    await page.locator('.workload-table a.workload-group-name', { hasText: 'npu-crash' }).waitFor()
  } finally {
    await page.close()
  }
})

test('heterogeneous container detail renders accurate models, memory, occupancy, and keyboard accelerator links', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } })
  const hcuId = '38f99b2a-1832-5d4c-aac1-8d6198fbe279'
  const migId = 'GPU-781e12ad-6cd5-529a-b977-fb6f0617301f'
  const migNodeUid = 'fec7cf6b-dea1-4fd7-9fcb-0edbed919b54'
  const hcuNodeUid = '798aeaab-f396-42e5-91a6-417bfb94cf92'
  const migPlusHcu = {
    name: 'worker-0',
    appName: 'mig-plus-hcu',
    podUid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab',
    namespace: 'lab-l0',
    nodeName: 'nvidia-a100-mig-bad-000',
    nodeUid: migNodeUid,
    status: 'success',
    type: 'NVIDIA',
    vendor: '',
    allocatedDevices: 2,
    allocatedCores: 34,
    allocatedCoresKnown: true,
    allocatedMem: 14336,
    allocationShape: '',
    deviceIds: [hcuId, migId],
    images: ['registry.k8s.io/pause:3.10'],
    createTime: '2026-10-26T00:47:22+08:00',
    devices: [
      { id: hcuId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
      { id: migId, type: 'NVIDIA', allocatedCores: 14, allocatedCoresKnown: true, allocatedMem: 10240, allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1 },
    ],
    owner: { apiVersion: 'v1', kind: 'Pod', name: 'mig-plus-hcu', uid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab' },
  }
  const hcuShare = {
    name: 'worker-0',
    appName: 'hcu-share',
    podUid: '3843a101-0c7d-4d7f-a15a-5f52a59f9a66',
    namespace: 'lab-team-a',
    nodeName: 'hygon-k100-000',
    nodeUid: hcuNodeUid,
    status: 'success',
    type: 'HCU',
    vendor: 'HCU',
    allocatedDevices: 1,
    allocatedCores: 25,
    allocatedCoresKnown: true,
    allocatedMem: 8192,
    allocationShape: '',
    deviceIds: [hcuId],
    images: ['registry.k8s.io/pause:3.10'],
    createTime: '2026-09-17T23:45:31+08:00',
    devices: [
      { id: hcuId, type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '', template: '' },
    ],
    owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-share', uid: '3843a101-0c7d-4d7f-a15a-5f52a59f9a66' },
  }

  const dupId = 'GPU-dup-container'
  const wrongNodeId = 'HCU-other-node-200'
  const delayedNodeUid = 'uid-node-lag'
  const delayedNodeName = 'node-watch-lag'
  const delayedNodeContainer = {
    name: 'worker-0',
    appName: 'lagging-node-pod',
    podUid: 'pod-node-lag',
    namespace: 'lab-l0',
    nodeName: delayedNodeName,
    nodeUid: '',
    status: 'success',
    type: 'NVIDIA',
    vendor: '',
    allocatedDevices: 2,
    allocatedCores: 70,
    allocatedCoresKnown: true,
    allocatedMem: 12288,
    allocationShape: '',
    deviceIds: [dupId, wrongNodeId],
    images: ['registry.k8s.io/pause:3.10'],
    createTime: '2026-10-26T00:47:22+08:00',
    devices: [
      { id: dupId, type: 'NVIDIA', allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft', template: '' },
      { id: wrongNodeId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
    ],
    owner: { apiVersion: 'v1', kind: 'Pod', name: 'lagging-node-pod', uid: 'pod-node-lag' },
  }

  let releaseDevices
  const gateDevices = new Promise((resolve) => { releaseDevices = resolve })
  let releaseDeviceLookup
  const gateDeviceLookup = new Promise((resolve) => { releaseDeviceLookup = resolve })
  let releaseLagNodes
  const gateLagNodes = new Promise((resolve) => { releaseLagNodes = resolve })
  const dupContainerQueries = []
  await page.route('**/api/v1/nodes', async(route) => {
    await gateLagNodes
    return route.fulfill({
      json: {
        list: [{ uid: delayedNodeUid, name: delayedNodeName, ip: '10.0.0.9' }],
        total: 1,
      },
    })
  })
  await page.route('**/api/v1/containers/*/*', (route) => {
    const pathname = new URL(route.request().url()).pathname
    if (pathname.includes(migPlusHcu.podUid)) return route.fulfill({ json: migPlusHcu })
    if (pathname.includes(hcuShare.podUid)) return route.fulfill({ json: hcuShare })
    if (pathname.includes(delayedNodeContainer.podUid)) return route.fulfill({ json: delayedNodeContainer })
    return route.continue()
  })
  await page.route('**/api/v1/devices', async(route) => {
    await gateDevices
    return route.fulfill({
      json: {
        list: [
          { uuid: hcuId, nodeUid: hcuNodeUid, nodeName: 'hygon-k100-000', type: 'HCU-K100_AI', vendor: 'HCU', health: true },
          { uuid: migId, nodeUid: migNodeUid, nodeName: 'nvidia-a100-mig-bad-000', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true },
        ],
      },
    })
  })
  await page.route('**/api/v1/device?*', async(route) => {
    const params = new URL(route.request().url()).searchParams
    const id = params.get('id')
    const nodeUid = params.get('node_uid') || ''
    if (id === migId || (id === hcuId && nodeUid === migNodeUid)) {
      await gateDeviceLookup
    }
    if (id === migId) {
      return route.fulfill({
        json: {
          uuid: migId,
          nodeUid: migNodeUid,
          nodeName: 'nvidia-a100-mig-bad-000',
          type: 'NVIDIA-A100-SXM4-80GB',
          vendor: 'NVIDIA',
          mode: 'mig',
          health: false,
          vgpuUsed: 1,
          vgpuTotal: 7,
          coreUsed: 14,
          coreTotal: 100,
          coreUsedKnown: true,
          memoryUsed: 10240,
          memoryTotal: 81920,
          migProfiles: [{ name: '1g.10gb', memoryMb: 10240, sliceCount: 1, core: 14, placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
        },
      })
    }
    if (id === hcuId && nodeUid === hcuNodeUid) {
      return route.fulfill({
        json: {
          uuid: hcuId,
          nodeUid: hcuNodeUid,
          nodeName: 'hygon-k100-000',
          type: 'HCU-K100_AI',
          vendor: 'HCU',
          mode: '',
          health: false,
          vgpuUsed: 1,
          vgpuTotal: 4,
          coreUsed: 25,
          coreTotal: 100,
          coreUsedKnown: true,
          memoryUsed: 8192,
          memoryTotal: 65536,
        },
      })
    }
    if (id === hcuId && nodeUid === migNodeUid) {
      return route.fulfill({
        status: 404,
        json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'Accelerator device was not found' },
      })
    }
    if (id === wrongNodeId) {
      if (!nodeUid) {
        // Sole global match lives on another node; container detail must reject it by nodeName.
        return route.fulfill({
          json: {
            uuid: wrongNodeId,
            nodeUid: 'uid-other-node',
            nodeName: 'other-node',
            type: 'HCU-WRONG-NODE',
            vendor: 'HCU',
            mode: '',
            health: true,
            vgpuUsed: 1,
            vgpuTotal: 4,
            coreUsed: 20,
            coreTotal: 100,
            coreUsedKnown: true,
            memoryUsed: 4096,
            memoryTotal: 65536,
          },
        })
      }
      return route.fulfill({
        status: 404,
        json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'Accelerator device was not found' },
      })
    }
    if (id === dupId) {
      if (!nodeUid) {
        return route.fulfill({
          status: 409,
          json: { code: 409, reason: 'AMBIGUOUS_DEVICE_ID', message: 'Multiple devices share this ID' },
        })
      }
      if (nodeUid === delayedNodeUid) {
        return route.fulfill({
          json: {
            uuid: dupId,
            nodeUid: delayedNodeUid,
            nodeName: delayedNodeName,
            type: 'NVIDIA-H100-80GB',
            vendor: 'NVIDIA',
            mode: 'hami-core',
            health: true,
            vgpuUsed: 1,
            vgpuTotal: 4,
            coreUsed: 50,
            coreTotal: 100,
            coreUsedKnown: true,
            memoryUsed: 8192,
            memoryTotal: 81920,
          },
        })
      }
    }
    return route.continue()
  })
  await page.route('**/api/v1/containers?*', (route) => {
    const params = new URL(route.request().url()).searchParams
    const deviceId = params.get('device_id')
    const nodeUid = params.get('node_uid')
    const nodeName = params.get('node_name')
    if (deviceId === hcuId && nodeUid === migNodeUid) {
      // Return empty list to also verify 404 fallback merges the current container holder.
      return fulfillWorkloadFixture(route, { items: [], total: 0 })
    }
    if (deviceId === migId && nodeUid === migNodeUid) {
      return fulfillWorkloadFixture(route, {
        items: [{ ...migPlusHcu, vendor: 'NVIDIA', devices: [migPlusHcu.devices[1]], deviceIds: [migId] }],
        total: 1,
      })
    }
    if (deviceId === hcuId && nodeUid === hcuNodeUid) {
      return fulfillWorkloadFixture(route, { items: [hcuShare], total: 1 })
    }
    if (deviceId === dupId) {
      dupContainerQueries.push({ nodeUid: nodeUid || '', nodeName: nodeName || '' })
      return fulfillWorkloadFixture(route, {
        items: [{ ...delayedNodeContainer, nodeUid: delayedNodeUid }],
        total: 1,
      })
    }
    if (deviceId === wrongNodeId) {
      return fulfillWorkloadFixture(route, { items: [], total: 0 })
    }
    return route.continue()
  })

  try {
    await page.goto(`${target}${basePath}workloads/${migPlusHcu.podUid}/containers/${migPlusHcu.name}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

    // Before /api/v1/devices arrives, per-device types prevent flashing fake "NVIDIA x 2".
    const readModels = () => page.locator('.gpu-model-item').evaluateAll((items) => items.map((item) => (
      `${item.querySelector('.t-tag')?.textContent?.trim()} ${item.querySelector('.gpu-count')?.textContent?.trim()}`
    )))
    assert.deepEqual(await readModels(), ['HCU-K100_AI × 1', 'NVIDIA × 1'])

    // Heterogeneous multi-card memory shows accurate total instead of fabricated 7 GiB average.
    const memoryCard = page.locator('.workload-overview .row-card').nth(2)
    assert.equal((await memoryCard.locator('.row-card-title').textContent()).trim(), '14 GiB')
    assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), 'Total Card Memory')
    assert.doesNotMatch(await page.locator('.workload-overview').textContent(), /7 GiB/)

    // Release /api/v1/devices and confirm node-scoped model enrichment without clipping at 1280px.
    releaseDevices()
    await waitUntil(async() => (await readModels()).includes('NVIDIA-A100-SXM4-80GB × 1'), 'Expected NVIDIA device model to enrich after inventory loads')
    assert.deepEqual(await readModels(), ['HCU-K100_AI × 1', 'NVIDIA-A100-SXM4-80GB × 1'])
    const modelsClipped = await page.locator('.gpu-model-container').evaluate((el) => el.scrollWidth > el.clientWidth + 1)
    assert.equal(modelsClipped, false, 'Heterogeneous device model tags must wrap cleanly without clipping')

    // Verify 1280px desktop keeps all 5 resource overview cards on one single row.
    const desktopRowTops = await page.locator('.workload-overview .row-card').evaluateAll((cards) => (
      cards.map((card) => Math.round(card.getBoundingClientRect().top))
    ))
    assert.equal(new Set(desktopRowTops).size, 1, `1280px resource cards should stay on one row: ${JSON.stringify(desktopRowTops)}`)

    // P2-15 pending lookup: while node-scoped /api/v1/device is still in-flight, both DeviceSplit and Related GPU render plain text (zero bare/speculative links).
    assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] a.device-split__uuid').count(), 0, 'Pending DeviceSplit cards must not render bare UUID links')
    assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] span.device-split__uuid--plain').count(), 2)
    const trigger = page.locator('.gpu-eye-trigger')
    await trigger.focus()
    assert.equal(await trigger.getAttribute('aria-expanded'), 'false')
    assert.equal(await trigger.getAttribute('aria-haspopup'), null, 'Disclosure table button must not announce menu semantics')
    await page.keyboard.press('Enter')
    const popup = page.locator('.relative-gpu-tooltip-content')
    await popup.waitFor({ state: 'visible' })
    assert.equal(await trigger.getAttribute('aria-expanded'), 'true')
    assert.equal(await trigger.getAttribute('aria-controls'), 'related-gpu-popover-content')
    const popupTitle = (await popup.locator('.popup-title').textContent()).trim()
    assert.equal(popupTitle, 'Related GPU')
    assert.doesNotMatch(popupTitle, /：/)
    assert.equal(await popup.locator('a.node-link-container').count(), 0, 'Pending node-scoped lookups must not render speculative links')
    assert.equal(await popup.locator('span.node-link-container--plain').count(), 2)

    // Release /api/v1/device lookups: registered MIG card upgrades reactively to a real RouterLink while confirmed-404 HCU stays plain text.
    releaseDeviceLookup()
    const migLink = popup.locator('a.node-link-container').first()
    await migLink.waitFor({ state: 'visible' })
    assert.equal(await popup.locator('a.node-link-container').count(), 1, 'Only node-confirmed accelerators should render links')
    assert.equal(await popup.locator('span.node-link-container--plain', { hasText: hcuId }).count(), 1, 'Confirmed-missing 404 device must stay plain text in Related GPU popup')
    const migHref = await migLink.getAttribute('href')
    assert.equal(migHref, `${basePath}accelerators/${migId}?nodeUid=${migNodeUid}`)
    const popupRows = await popup.locator('tbody tr').allTextContents()
    assert.ok(popupRows.some((row) => row.includes('HCU-K100_AI') && row.includes(hcuId)))
    assert.ok(popupRows.some((row) => row.includes('NVIDIA-A100-SXM4-80GB') && row.includes(migId)))
    await page.keyboard.press('Tab')
    assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab from Related GPU trigger must focus the registered accelerator link')
    await page.keyboard.press('Escape')
    await popup.waitFor({ state: 'detached' })
    assert.equal(await trigger.getAttribute('aria-expanded'), 'false')
    assert.equal(await trigger.evaluate((el) => el === document.activeElement), true, 'Escape must restore focus to Related GPU trigger')
    // Closed popup must leave no focusable accelerator links in the DOM.
    assert.equal(await page.locator('.related-gpu-popover a.node-link-container').count(), 0)

    // Rapid Esc -> 0ms -> Space and Esc -> 100ms -> Enter reopen must keep the popup mounted and keyboard-navigable (no destroy-on-close race).
    await page.keyboard.press('Space')
    await popup.waitFor({ state: 'visible' })
    await delay(250)
    assert.equal(await popup.isVisible(), true, 'Immediate 0ms Space reopen must remain visible after leave transition window')
    await page.keyboard.press('Tab')
    assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab after 0ms Space reopen must reach the registered accelerator link')
    await page.keyboard.press('Escape')
    await popup.waitFor({ state: 'detached' })
    assert.equal(await trigger.evaluate((el) => el === document.activeElement), true)
    await delay(100)
    await page.keyboard.press('Enter')
    await popup.waitFor({ state: 'visible' })
    await delay(250)
    assert.equal(await popup.isVisible(), true, '100ms Enter reopen must remain visible after leave transition window')
    await page.keyboard.press('Tab')
    assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab after 100ms Enter reopen must reach the registered accelerator link')
    await page.keyboard.press('Escape')
    await popup.waitFor({ state: 'detached' })
    assert.equal(await trigger.evaluate((el) => el === document.activeElement), true)

    // Split & Occupancy keeps BOTH cards (including empty allocationShape HCU) without fake charts or false Abnormal badges.
    const splits = page.locator('.workload-split .device-split[aria-busy="false"]')
    await waitUntil(async() => (await splits.count()) === 2, 'Both HCU and MIG cards must render in Split & Occupancy')
    const hcuSplit = splits.filter({ hasText: hcuId })
    const migSplit = splits.filter({ hasText: migId })
    assert.equal(await hcuSplit.count(), 1)
    assert.equal(await migSplit.count(), 1)
    assert.match(await hcuSplit.textContent(), /HCU-K100_AI/)
    assert.match(await hcuSplit.textContent(), /4 GiB/)
    assert.match(await hcuSplit.textContent(), /Compute 20%/)
    assert.equal(await hcuSplit.locator('.split-row.is-current').count(), 1, '404 fallback must retain the current container as holder')
    assert.equal(await hcuSplit.locator('a.device-split__uuid').count(), 0, 'Confirmed-missing 404 device must not render a dead accelerator link')
    assert.equal((await hcuSplit.locator('span.device-split__uuid--plain').textContent()).trim(), hcuId)
    assert.equal(await hcuSplit.locator('.split-mig, .split-meters, .split-strip').count(), 0, 'Empty-mode HCU card must not fabricate a split chart')
    assert.equal(await hcuSplit.locator('.device-split__health').count(), 0)
    assert.equal(await migSplit.locator('a.device-split__uuid').count(), 1)
    assert.equal(await migSplit.locator('.split-mig').count(), 1)
    assert.match(await migSplit.textContent(), /10 GiB/)
    assert.equal(await migSplit.locator('.device-split__health').count(), 0, 'Unverified registration health must not trigger false Abnormal badge')

    // P1-12 narrow layout: 720px expanded sidebar (EN & ZH) and 390px collapsed wrap both Basic Info and Resource Overview cards cleanly without clipping or overlap.
    const assertOverviewCardsReadable = async(label) => {
      const check = await page.evaluate(() => {
        const hasOverlap = (elements) => {
          const rects = elements.map((el) => el.getBoundingClientRect())
          for (let i = 0; i < rects.length; i += 1) {
            for (let j = i + 1; j < rects.length; j += 1) {
              const a = rects[i]
              const b = rects[j]
              if (a.left < b.right - 1 && a.right > b.left + 1 && a.top < b.bottom - 1 && a.bottom > b.top + 1) {
                return true
              }
            }
          }
          return false
        }
        const basicCards = Array.from(document.querySelectorAll('.basic-info-cards .basic-info-card'))
        const modelCard = basicCards[2]
        const modelCardRect = modelCard.getBoundingClientRect()
        const modelChildClipped = Array.from(modelCard.querySelectorAll('.gpu-model-item, .gpu-model-item .t-tag, .gpu-model-item .gpu-count'))
          .some((el) => el.getBoundingClientRect().right > modelCardRect.right + 1)
        const resourceCards = Array.from(document.querySelectorAll('.workload-overview .row-card'))
        const memCard = resourceCards[2]
        const memRect = memCard.getBoundingClientRect()
        const infoRect = memCard.querySelector('.row-card-content-info').getBoundingClientRect()
        const titleRect = memCard.querySelector('.row-card-title').getBoundingClientRect()
        return {
          basicOverlaps: hasOverlap(basicCards),
          modelChildClipped,
          modelCardOverflow: modelCard.scrollWidth > modelCard.clientWidth + 1,
          overlaps: hasOverlap(resourceCards),
          infoWidth: infoRect.width,
          titleClippedRight: titleRect.right > memRect.right + 1,
          cardOverflow: memCard.scrollWidth > memCard.clientWidth + 1,
        }
      })
      assert.equal(check.basicOverlaps, false, `${label}: basic info cards overlapped: ${JSON.stringify(check)}`)
      assert.equal(check.modelChildClipped, false, `${label}: GPU model tag/count overflowed outside card: ${JSON.stringify(check)}`)
      assert.equal(check.modelCardOverflow, false, `${label}: GPU model card overflowed: ${JSON.stringify(check)}`)
      assert.equal(check.overlaps, false, `${label}: resource cards overlapped: ${JSON.stringify(check)}`)
      assert.ok(check.infoWidth >= 60, `${label}: value container crushed: ${JSON.stringify(check)}`)
      assert.equal(check.titleClippedRight, false, `${label}: 14 GiB clipped outside card: ${JSON.stringify(check)}`)
      assert.equal(check.cardOverflow, false, `${label}: memory card overflowed: ${JSON.stringify(check)}`)
    }

    const waitForSidebar = () => page.locator('.page-aside').evaluate(async(element) => {
      await Promise.all(element.getAnimations().map((animation) => animation.finished))
      await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
    })
    await page.setViewportSize({ width: 720, height: 800 })
    await waitForSidebar()
    await assertOverviewCardsReadable('EN 720px expanded')
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await page.setViewportSize({ width: 390, height: 800 })
    await waitForSidebar()
    await assertOverviewCardsReadable('EN 390px collapsed')
    await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
    await page.setViewportSize({ width: 720, height: 800 })
    await waitForSidebar()
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), '总显存')
    await assertOverviewCardsReadable('ZH 720px expanded')
    await page.setViewportSize({ width: 1280, height: 800 })
    await waitForSidebar()

    // Navigate via Space -> Tab -> Enter to a real ready accelerator detail page.
    await trigger.focus()
    await page.keyboard.press('Space')
    await popup.waitFor({ state: 'visible' })
    await page.keyboard.press('Tab')
    await page.keyboard.press('Enter')
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators/${migId}` && url.searchParams.get('nodeUid') === migNodeUid)
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

    // Registered empty-mode single-card container (hcu-share) preserves Single-card Memory and shows occupancy without a fake chart or false Abnormal badge.
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    await page.goto(`${target}${basePath}workloads/${hcuShare.podUid}/containers/${hcuShare.name}`, { waitUntil: 'networkidle' })
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal((await memoryCard.locator('.row-card-title').textContent()).trim(), '8 GiB')
    assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), 'Single-card Memory')
    const singleHcuSplit = page.locator('.workload-split .device-split[aria-busy="false"]')
    await singleHcuSplit.waitFor()
    assert.match(await singleHcuSplit.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
    assert.equal(await singleHcuSplit.locator('.split-mig, .split-meters, .split-strip').count(), 0)
    assert.equal(await singleHcuSplit.locator('.device-split__health').count(), 0)
    assert.equal(await singleHcuSplit.locator('.split-row.is-current').count(), 1)

    // When container detail omits nodeUid, listContainers falls back to nodeName, wrong-node 200 responses are rejected as missing, and 409 recovers once listNodes populates nodeUid.
    await page.goto(`${target}${basePath}workloads/${delayedNodeContainer.podUid}/containers/${delayedNodeContainer.name}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    await waitUntil(() => dupContainerQueries.some((q) => !q.nodeUid && q.nodeName === delayedNodeName), 'Expected initial split holder query to scope by nodeName when nodeUid is empty')
    const wrongNodeSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: wrongNodeId })
    await wrongNodeSplit.waitFor()
    assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0, 'Wrong-node 200 device must not link to another node')
    assert.equal((await wrongNodeSplit.locator('span.device-split__uuid--plain').textContent()).trim(), wrongNodeId)
    assert.doesNotMatch(await wrongNodeSplit.textContent(), /64 GiB|HCU-WRONG-NODE/, 'Wrong-node 200 response must not adopt another node capacity or model')
    assert.match(await wrongNodeSplit.textContent(), /Device memory unknown/)
    assert.equal(await wrongNodeSplit.locator('.split-row.is-current').count(), 1)
    releaseLagNodes()
    const resolvedDupSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: dupId })
    await waitUntil(async() => (await resolvedDupSplit.locator('.split-row.is-current').count()) === 1, 'Expected split card to recover once listNodes resolves nodeUid')
    assert.ok(dupContainerQueries.some((q) => q.nodeUid === delayedNodeUid && !q.nodeName), 'Expected retry holder query to scope by resolved nodeUid')
    assert.equal(await resolvedDupSplit.locator(`a.device-split__uuid[href="${basePath}accelerators/${dupId}?nodeUid=${delayedNodeUid}"]`).count(), 1)
    assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0)
  } finally {
    releaseDevices?.()
    releaseDeviceLookup?.()
    releaseLagNodes?.()
    await page.close()
  }
})

const waitForCanvasSettled = (canvas, message = 'Canvas animation did not settle') =>
  waitUntil(async() => canvas.evaluate(async(el) => {
    if (!el.width || !el.height) return false
    const frame = el.toDataURL()
    await new Promise((resolve) => setTimeout(resolve, 140))
    return frame === el.toDataURL()
  }), message)

const findDonutSlicePoint = (canvas, rgb) => canvas.evaluate((el, [tr, tg, tb]) => {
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

const measureDonutOuterRadii = (canvas, colorMap = {}) => canvas.evaluate((el, colors) => {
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

test('overview model distribution donut scales across 1, 3, and 8 models with drill-down, partial coverage, and responsive layouts', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } })

  const buildInventory = (specs, complete = true) => {
    const node = { name: 'cluster-node-01', uid: 'node-01', ready: true, schedulable: true }
    const devices = specs.flatMap(([model, provider, count], specIdx) =>
      Array.from({ length: count }, (_, idx) => ({
        node: node.name,
        deviceId: `dev-${specIdx}-${idx}`,
        model,
        provider,
        healthy: true,
        utilizationRatio: 0.4,
        memoryUsageRatio: 0.5,
      }))
    )
    return {
      nodes: [node],
      devices,
      nodeCoverage: coverageFixture('node', 1),
      deviceCoverage: {
        entity: 'device',
        observed: devices.length,
        ...(complete ? { total: devices.length } : {}),
        complete,
      },
    }
  }

  let currentInventory = buildInventory([['NVIDIA-A100-SXM4-80GB', 'NVIDIA', 8]])
  await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: currentInventory }))

  const waitForSidebar = () => page.locator('.page-aside').evaluate(async(element) => {
    await Promise.all(element.getAnimations().map((animation) => animation.finished))
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
  })

  const waitForDonutSettled = async() => {
    const canvas = page.locator('.model-dist__canvas canvas').first()
    await canvas.waitFor()
    await waitUntil(async() => canvas.evaluate(async(el) => {
      if (!el.width || !el.height) return false
      const frame = el.toDataURL()
      await new Promise((resolve) => setTimeout(resolve, 120))
      return frame === el.toDataURL()
    }), 'Overview model donut animation did not settle')
    return canvas
  }

  const measureModelCard = () => page.evaluate(() => {
    const card = document.querySelector('.model-summary')
    const resourceCard = document.querySelector('.resource-summary')
    const body = document.querySelector('.model-summary > .home-block-content')
    const dist = document.querySelector('.model-distribution')
    const chart = document.querySelector('.model-dist__chart')
    const list = document.querySelector('.model-dist__list')
    const cardRect = card.getBoundingClientRect()
    const resourceRect = resourceCard.getBoundingClientRect()
    const bodyRect = body.getBoundingClientRect()
    const chartRect = chart.getBoundingClientRect()
    const listRect = list.getBoundingClientRect()
    return {
      cardHeight: Math.round(cardRect.height),
      resourceHeight: Math.round(resourceRect.height),
      distWidth: Math.round(dist.getBoundingClientRect().width),
      distOverflowX: dist.scrollWidth > dist.clientWidth + 1,
      chartWidth: Math.round(chartRect.width),
      chartHeight: Math.round(chartRect.height),
      chartClippedInBody: chartRect.top < bodyRect.top - 1 || chartRect.bottom > bodyRect.bottom + 1 ||
        chartRect.left < bodyRect.left - 1 || chartRect.right > bodyRect.right + 1,
      chartBottom: Math.round(chartRect.bottom),
      listTop: Math.round(listRect.top),
      listScrollable: list.scrollHeight > list.clientHeight + 1,
      listOverflowX: list.scrollWidth > list.clientWidth + 1,
      docOverflowX: document.documentElement.scrollWidth > window.innerWidth + 1,
    }
  })

  const resolveCssColors = (specs) => {
    const expected = donutSliceColors(specs)
    return page.evaluate((entries) => {
      const probe = document.createElement('span')
      document.body.appendChild(probe)
      try {
        return Object.fromEntries(entries.map(([name, color]) => {
          probe.style.backgroundColor = color
          return [name, getComputedStyle(probe).backgroundColor]
        }))
      } finally {
        probe.remove()
      }
    }, [...expected.entries()])
  }

  try {
    // 1. Single-model cluster: clean ring, centered total & singular model label, exact link & title.
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await waitForDonutSettled()
    assert.equal((await page.locator('.model-dist__center-main').textContent()).trim(), '8')
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '1 model')
    assert.equal(await page.locator('.model-dist__row').count(), 1)
    const singleLink = page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA-A100-SXM4-80GB', exact: true })
    assert.equal(await singleLink.getAttribute('title'), 'NVIDIA-A100-SXM4-80GB')
    const singleMetrics = await measureModelCard()
    assert.equal(singleMetrics.chartClippedInBody, false, JSON.stringify(singleMetrics))
    assert.equal(singleMetrics.distOverflowX, false, JSON.stringify(singleMetrics))
    assert.equal(singleMetrics.listScrollable, false, JSON.stringify(singleMetrics))

    // 2. Three-model cluster: bidirectional hover highlight, row click drill-down, and slice click drill-down.
    currentInventory = buildInventory([
      ['NVIDIA-H100-SXM5-80GB', 'NVIDIA', 8],
      ['Ascend910B3', 'Ascend', 4],
      ['MXC500', 'Metax', 2],
    ])
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await waitForDonutSettled()
    assert.equal((await page.locator('.model-dist__center-main').textContent()).trim(), '14')
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '3 models')
    assert.equal(await page.locator('.model-dist__row').count(), 3)
    const threeMetrics = await measureModelCard()
    assert.equal(threeMetrics.listScrollable, false, '3 models should fit cleanly without a scrollbar')

    // Hover first row -> highlights row 0 and gently dims rows 1..2; mouse away clears state.
    await page.locator('.model-dist__row').first().hover()
    assert.ok((await page.locator('.model-dist__row').first().getAttribute('class')).includes('is-hovered'))
    assert.ok((await page.locator('.model-dist__row').nth(1).getAttribute('class')).includes('is-dimmed'))
    await page.mouse.move(4, 4)
    await waitUntil(async() => !(await page.locator('.model-dist__row').first().getAttribute('class')).includes('is-hovered'), 'Row hover highlight did not clear')

    // Click row value area (outside <a>) on second model -> navigates to /accelerators?type=Ascend910B3.
    await page.locator('.model-dist__row').nth(1).locator('.model-dist__value').click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')

    // Navigate back and click painted slice pixel for first model matching vendor-colors.mjs,
    // then verify /accelerators legend uses the exact same vendor colors.
    await page.mouse.move(4, 4)
    await page.goBack({ waitUntil: 'networkidle' })
    const backCanvas = await waitForDonutSettled()
    const overviewThreeColors = await page.locator('.model-dist__row').evaluateAll((rows) =>
      Object.fromEntries(rows.map((row) => [
        row.querySelector('.model-name').textContent.trim(),
        getComputedStyle(row.querySelector('.model-dist__swatch')).backgroundColor,
      ]))
    )
    const expectedThreeColors = await resolveCssColors([
      { name: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA' },
      { name: 'Ascend910B3', vendor: 'Ascend' },
      { name: 'MXC500', vendor: 'Metax' },
    ])
    assert.deepEqual(overviewThreeColors, expectedThreeColors)

    const targetRgb = overviewThreeColors['NVIDIA-H100-SXM5-80GB'].match(/\d+/g).map(Number)
    const ascendRgbOverview = overviewThreeColors['Ascend910B3'].match(/\d+/g).map(Number)
    const overviewBaseline = await measureDonutOuterRadii(backCanvas, {
      nvidia: targetRgb,
      ascend: ascendRgbOverview,
    })
    const nvidiaSlicePt = await findDonutSlicePoint(backCanvas, targetRgb)
    const ascendSlicePtOverview = await findDonutSlicePoint(backCanvas, ascendRgbOverview)
    assert.ok(nvidiaSlicePt, 'Expected painted first slice matching NVIDIA vendor color on overview donut canvas')
    assert.ok(ascendSlicePtOverview, 'Expected painted Ascend slice on overview donut canvas')

    // Hover slice A -> slice B -> leave to blank: neither slice stays protruding past baseline radius.
    await page.mouse.move(nvidiaSlicePt.x, nvidiaSlicePt.y, { steps: 1 })
    await waitForCanvasSettled(backCanvas, 'Overview NVIDIA hover animation did not settle')
    const overviewHoverA = await measureDonutOuterRadii(backCanvas, { nvidia: targetRgb, ascend: ascendRgbOverview })
    assert.ok(overviewHoverA.maxByKey.nvidia >= overviewBaseline.maxByKey.nvidia + 2.5, `Overview NVIDIA slice must expand on hover: ${JSON.stringify({ overviewBaseline, overviewHoverA })}`)
    await page.mouse.move(ascendSlicePtOverview.x, ascendSlicePtOverview.y, { steps: 1 })
    await waitForCanvasSettled(backCanvas, 'Overview Ascend hover animation did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(backCanvas, 'Overview leave-to-blank animation did not settle')
    const overviewAfterLeave = await measureDonutOuterRadii(backCanvas, { nvidia: targetRgb, ascend: ascendRgbOverview })
    assert.ok(overviewAfterLeave.maxOverall <= overviewBaseline.maxOverall + 1, `Overview slices must return to baseline outer radius after leave: ${JSON.stringify({ overviewBaseline, overviewAfterLeave })}`)

    await page.mouse.click(nvidiaSlicePt.x, nvidiaSlicePt.y)
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'NVIDIA-H100-SXM5-80GB')
    await page.locator('.nodeCard-legend li').nth(2).waitFor()
    const acceleratorLegendColors = await page.locator('.nodeCard-legend li').evaluateAll((items) =>
      Object.fromEntries(items.map((item) => [
        item.querySelector('.legend-name').textContent.trim(),
        getComputedStyle(item.querySelector('.color-box')).backgroundColor,
      ]))
    )
    assert.deepEqual(overviewThreeColors, acceleratorLegendColors, 'Overview and Accelerators model donuts must share identical vendor colors')

    // 3. Eight-model cluster (7 named + 1 unknown) with partial coverage: 1-to-1 rows, vendor colors, scrollable without height stretch, unknown non-navigable, no visible partial footer.
    currentInventory = buildInventory([
      ['NVIDIA-H100-SXM5-80GB', 'NVIDIA', 8],
      ['NVIDIA-A100-SXM4-80GB', 'NVIDIA', 6],
      ['NVIDIA-L40S', 'NVIDIA', 4],
      ['Ascend910B3', 'Ascend', 4],
      ['Ascend310P3', 'Ascend', 3],
      ['MXC500', 'Metax', 3],
      ['DCU-K100_AI', 'HCU', 2],
      ['', 'NVIDIA', 2],
    ], false)
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await waitForDonutSettled()
    assert.equal((await page.locator('.model-dist__center-main').textContent()).trim(), '32')
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '7 models')
    assert.equal(await page.locator('.model-dist__row').count(), 8, 'All 8 models must render 1-to-1 without collapsing into Other')
    const overviewA11y = await page.locator('.model-distribution').ariaSnapshot()
    assert.match(overviewA11y, /32/)
    assert.match(overviewA11y, /7 models/)

    // Partial coverage does not render confusing partial-inventory text or aria-describedby cues in ModelDistribution.
    assert.equal(await page.locator('.model-dist__foot').count(), 0)
    assert.equal(await page.locator('.model-distribution .overview-sr-only').count(), 0)
    assert.equal(await page.locator('.model-distribution').getAttribute('aria-describedby'), null)
    assert.equal(await page.locator('.model-dist__list').getAttribute('aria-describedby'), null)
    assert.equal(await page.locator('.model-dist__share').first().getAttribute('title'), null)

    // Every row swatch matches vendor-colors.mjs (including Hygon HCU/DCU mapping and neutral unknown slate).
    const overviewEightColors = await page.locator('.model-dist__row').evaluateAll((rows) =>
      Object.fromEntries(rows.map((row) => [
        row.querySelector('.model-name').textContent.trim(),
        getComputedStyle(row.querySelector('.model-dist__swatch')).backgroundColor,
      ]))
    )
    const expectedEightColors = await resolveCssColors([
      { name: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA' },
      { name: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA' },
      { name: 'NVIDIA-L40S', vendor: 'NVIDIA' },
      { name: 'Ascend910B3', vendor: 'Ascend' },
      { name: 'Ascend310P3', vendor: 'Ascend' },
      { name: 'MXC500', vendor: 'Metax' },
      { name: 'DCU-K100_AI', vendor: 'Hygon' },
      { name: 'Unknown model', vendor: undefined },
    ])
    assert.deepEqual(overviewEightColors, expectedEightColors)

    // Unknown row is plain non-link and non-navigable.
    const unknownRow = page.locator('.model-dist__row', { hasText: 'Unknown model' })
    await unknownRow.waitFor()
    assert.equal(await unknownRow.locator('a').count(), 0, 'Unknown model must not render a link')
    await unknownRow.scrollIntoViewIfNeeded()
    await unknownRow.click()
    await delay(100)
    assert.equal(new URL(page.url()).pathname, deepRoute, 'Clicking unknown model must not navigate away')

    // Responsive verification across EN & ZH at 1440, 1280 expanded, 720 expanded, and 390 collapsed.
    for (const lang of ['en', 'zh']) {
      if (lang === 'zh') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
        assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '7 种型号')
        assert.equal(await page.locator('.model-dist__row', { hasText: '未知型号' }).count(), 1)
      }

      for (const [label, width, height, collapseSidebar, expectDesktopMatch, expectStacked] of [
        [`${lang} 1440 expanded`, 1440, 900, false, true, false],
        [`${lang} 1280 expanded`, 1280, 900, false, true, false],
        [`${lang} 720 expanded`, 720, 800, false, false, false],
        [`${lang} 390 collapsed`, 390, 800, true, false, true],
      ]) {
        const isCollapsed = await page.locator('.sidebar.is-collapsed').count() > 0
        if (collapseSidebar && !isCollapsed) {
          await page.getByRole('button', { name: lang === 'zh' ? '收起侧栏' : 'Collapse sidebar', exact: true }).click()
        } else if (!collapseSidebar && isCollapsed) {
          await page.getByRole('button', { name: lang === 'zh' ? '展开侧栏' : 'Expand sidebar', exact: true }).click()
        }
        await page.setViewportSize({ width, height })
        await waitForSidebar()
        const m = await measureModelCard()
        assert.equal(m.distOverflowX, false, `${label}: model distribution overflowed horizontally: ${JSON.stringify(m)}`)
        assert.equal(m.listOverflowX, false, `${label}: model list overflowed horizontally: ${JSON.stringify(m)}`)
        assert.equal(m.docOverflowX, false, `${label}: document overflowed horizontally: ${JSON.stringify(m)}`)
        assert.equal(m.listScrollable, true, `${label}: 8-model list should scroll cleanly: ${JSON.stringify(m)}`)
        if (expectDesktopMatch) {
          assert.ok(Math.abs(m.cardHeight - m.resourceHeight) <= 2, `${label}: 8 models must not stretch Overview top row: ${JSON.stringify(m)}`)
          assert.equal(m.chartClippedInBody, false, `${label}: donut clipped inside model card: ${JSON.stringify(m)}`)
          assert.equal(m.chartWidth, 164, `${label}: wide card should use 164px donut: ${JSON.stringify(m)}`)
        } else if (expectStacked) {
          assert.ok(m.listTop >= m.chartBottom - 1, `${label}: narrow card (<360px) must stack list below donut: ${JSON.stringify(m)}`)
        } else {
          assert.equal(m.chartWidth, 136, `${label}: medium card (720px) should use 136px donut: ${JSON.stringify(m)}`)
        }
      }
      // Restore expanded sidebar before switching language.
      if (await page.locator('.sidebar.is-collapsed').count() > 0) {
        await page.getByRole('button', { name: lang === 'zh' ? '展开侧栏' : 'Expand sidebar', exact: true }).click()
        await waitForSidebar()
      }
    }

    // 4. Single-model cluster at 390x900 expanded sidebar keeps model name readable (> 50px, never crushed to 0px).
    currentInventory = buildInventory([['Ascend310P', 'Ascend', 8]])
    await page.setViewportSize({ width: 390, height: 900 })
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    await waitForSidebar()
    const narrowSingle = await page.evaluate(() => {
      const name = document.querySelector('.model-dist__name')
      const metrics = document.querySelector('.model-dist__metrics')
      const nameRect = name.getBoundingClientRect()
      const metricsRect = metrics.getBoundingClientRect()
      return {
        nameWidth: Math.round(nameRect.width),
        metricsBelowName: metricsRect.top >= nameRect.bottom - 1,
        docOverflowX: document.documentElement.scrollWidth > window.innerWidth + 1,
      }
    })
    assert.ok(narrowSingle.nameWidth > 50, `390x900 expanded crushed model name: ${JSON.stringify(narrowSingle)}`)
    assert.equal(narrowSingle.metricsBelowName, true, `390x900 expanded should stack count/share beneath model name: ${JSON.stringify(narrowSingle)}`)
    assert.equal(narrowSingle.docOverflowX, false, JSON.stringify(narrowSingle))

    // 5. All-unknown inventory shows localized unknown label instead of "1 model".
    currentInventory = buildInventory([['', 'NVIDIA', 4]])
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'networkidle' })
    assert.equal((await page.locator('.model-dist__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '未知型号')
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), 'Unknown model')
  } finally {
    await page.close()
  }
})

test('WorkloadTop donut keeps namespace labels legible and wraps footnotes across narrow desktop viewports', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } })

  let payloadMode = 'partial'
  await page.route(workloadGroupListPattern, (route) => {
    const isLargeFallback = payloadMode === 'fallback-large'
    const namespaceAllocations = isLargeFallback
      ? [
          { namespace: 'lab-npu', workloads: 21, memoryMib: '1536000', computeCores: 2133, coresKnown: false, memoryKnown: true },
          { namespace: 'lab-team-a', workloads: 6, memoryMib: '408000', computeCores: 1250, coresKnown: false, memoryKnown: true },
          { namespace: 'lab-team-b', workloads: 6, memoryMib: '408005', computeCores: 1250, coresKnown: false, memoryKnown: true },
        ]
      : [
          { namespace: 'lab-gpu-training', workloads: 12, memoryMib: '65536', computeCores: 120, coresKnown: true, memoryKnown: true },
          { namespace: 'ml-inference', workloads: 8, memoryMib: '32768', computeCores: 60, coresKnown: payloadMode !== 'partial', memoryKnown: payloadMode !== 'partial' },
          { namespace: 'default', workloads: 3, memoryMib: '16384', computeCores: 20, coresKnown: true, memoryKnown: true },
        ]
    return route.fulfill({
      json: {
        items: [
          workloadGroupFixture({ uid: 'dep-train', name: 'llama-train', namespace: namespaceAllocations[0].namespace, status: 'success', memoryMib: '65536', computeCores: 120 }),
          workloadGroupFixture({ uid: 'dep-inf', name: 'vllm-serve', namespace: namespaceAllocations[1].namespace, status: 'success', memoryMib: '32768', computeCores: 60 }),
          workloadGroupFixture({ uid: 'dep-def', name: 'notebook-dev', namespace: namespaceAllocations[2].namespace, status: 'success', memoryMib: '16384', computeCores: 20 }),
        ],
        total: 3,
        statusCounts: { all: 3, pending: 0, waiting: 0, success: 3, abnormal: 0, closed: 0 },
        namespaceCounts: Object.fromEntries(namespaceAllocations.map((entry) => [entry.namespace, entry.workloads])),
        nodeCounts: { 'node-1': 3 },
        deviceCounts: { 'gpu-1': 3 },
        namespaceAllocations,
        clusterCapacity: payloadMode.startsWith('fallback') ? null : { memoryMib: '262144', computeCores: 400 },
      },
    })
  })

  const waitForSidebar = () => page.locator('.page-aside').evaluate(async(element) => {
    await Promise.all(element.getAnimations().map((animation) => animation.finished))
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
  })

  const measureNsDist = () => page.evaluate(() => {
    const card = document.querySelector('.workload-ns-card')
    const cardRect = card.getBoundingClientRect()
    const dist = card.querySelector('.ns-dist')
    const chart = card.querySelector('.ns-dist__chart')
    const list = card.querySelector('.ns-dist__list')
    const footLabel = card.querySelector('.ns-dist__foot-label')
    const centerMain = card.querySelector('.ns-dist__center-main')
    const centerSub = card.querySelector('.ns-dist__center-sub')
    const rows = Array.from(card.querySelectorAll('.ns-dist__row')).map((row) => {
      const identity = row.querySelector('.ns-dist__identity')
      const ns = row.querySelector('.ns-dist__ns')
      const count = row.querySelector('.ns-dist__count')
      const identityRect = identity.getBoundingClientRect()
      const nsRect = ns.getBoundingClientRect()
      const countRect = count.getBoundingClientRect()
      return {
        text: ns.textContent.trim(),
        identityWidth: Math.round(identityRect.width || nsRect.width),
        nsWidth: Math.round(nsRect.width),
        nsClipped: ns.scrollWidth > ns.clientWidth + 1,
        countStackedBelow: countRect.top >= nsRect.bottom - 1,
      }
    })
    const chartRect = chart.getBoundingClientRect()
    const listRect = list.getBoundingClientRect()
    const footRect = footLabel?.getBoundingClientRect() ?? null
    const innerHole = chartRect.width * 0.66
    const centerX = chartRect.left + chartRect.width / 2
    const innerLeft = centerX - innerHole / 2
    const innerRight = centerX + innerHole / 2
    const mainRect = centerMain.getBoundingClientRect()
    const subRect = centerSub.getBoundingClientRect()
    return {
      distWidth: Math.round(dist.getBoundingClientRect().width),
      chartWidth: Math.round(chartRect.width),
      chartBottom: Math.round(chartRect.bottom),
      listTop: Math.round(listRect.top),
      innerHole: Math.round(innerHole),
      centerMainText: centerMain.textContent.trim(),
      centerSubText: centerSub.textContent.trim(),
      centerMainFitsHole: mainRect.left >= innerLeft + 1 && mainRect.right <= innerRight - 1 && centerMain.scrollWidth <= centerMain.clientWidth + 1,
      centerSubFitsHole: subRect.left >= innerLeft + 1 && subRect.right <= innerRight - 1 && centerSub.scrollWidth <= centerSub.clientWidth + 1,
      rows,
      footWhiteSpace: footLabel ? getComputedStyle(footLabel).whiteSpace : '',
      footClipped: footLabel ? (footLabel.scrollWidth > footLabel.clientWidth + 1 || footRect.right > cardRect.right + 1) : false,
      docOverflowX: document.documentElement.scrollWidth > window.innerWidth + 1,
    }
  })

  try {
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    await page.locator('.workload-ns-card .ns-dist__unknown').waitFor()

    // Accessibility tree exposes Workloads donut center total.
    const workloadA11y = await page.locator('.workload-ns-card').ariaSnapshot()
    assert.match(workloadA11y, /≥43\.8%/)

    for (const [label, lang, width] of [
      ['EN 1280 expanded', 'en', 1280],
      ['EN 1440 expanded', 'en', 1440],
      ['ZH 1280 expanded', 'zh', 1280],
    ]) {
      const currentLang = await page.locator('html').getAttribute('lang')
      if (lang === 'zh' && currentLang !== 'zh-CN') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
      } else if (lang === 'en' && currentLang !== 'en') {
        await page.getByRole('button', { name: 'English', exact: true }).click()
        await page.locator('html[lang="en"]').waitFor()
      }
      await page.setViewportSize({ width, height: 900 })
      await waitForSidebar()

      const m = await measureNsDist()
      assert.equal(m.docOverflowX, false, `${label}: horizontal document overflow: ${JSON.stringify(m)}`)
      assert.ok(m.chartWidth >= 136 && m.chartWidth <= 144, `${label}: expected compact 136–144px donut in <560px container: ${JSON.stringify(m)}`)
      assert.equal(m.centerMainFitsHole, true, `${label}: center primary overlapped ring: ${JSON.stringify(m)}`)
      assert.equal(m.footWhiteSpace, 'normal', `${label}: footnote must allow wrapping: ${JSON.stringify(m)}`)
      assert.equal(m.footClipped, false, `${label}: footnote clipped: ${JSON.stringify(m)}`)
      for (const row of m.rows) {
        assert.ok(row.identityWidth >= 90, `${label}: namespace column for "${row.text}" crushed below 90px: ${JSON.stringify(m)}`)
        assert.equal(row.nsClipped, false, `${label}: namespace "${row.text}" unexpectedly truncated: ${JSON.stringify(m)}`)
        assert.equal(row.countStackedBelow, true, `${label}: workload count should stack cleanly below "${row.text}": ${JSON.stringify(m)}`)
      }
    }

    // DONUT-04: verify (a) seeded 1-step jump, (b) leave-to-blank radius reset,
    // (c) A -> B -> blank radius reset, and (d) active filter A + hover B -> blank restores only A.
    await page.setViewportSize({ width: 1280, height: 900 })
    await waitForSidebar()
    const nsCanvas = page.locator('.workload-ns-card .ns-dist__canvas canvas').first()
    await waitForCanvasSettled(nsCanvas, 'Workloads donut animation did not settle')
    const firstNsRow = page.locator('.workload-ns-card .ns-dist__row').first()
    const secondNsRow = page.locator('.workload-ns-card .ns-dist__row').nth(1)
    const nsColors = {
      first: [91, 143, 249],
      second: [66, 192, 144],
    }
    const nsBaseline = await measureDonutOuterRadii(nsCanvas, nsColors)
    const blueSlicePoint = await findDonutSlicePoint(nsCanvas, nsColors.first)
    const greenSlicePoint = await findDonutSlicePoint(nsCanvas, nsColors.second)
    assert.ok(blueSlicePoint, 'Expected painted blue slice (#5b8ff9) on Workloads donut')
    assert.ok(greenSlicePoint, 'Expected painted green slice (#42c090) on Workloads donut')

    // (a) Seeded 1-step return: slice A -> blank -> legend A -> 1-step jump back to slice A.
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await firstNsRow.getAttribute('class')).includes('is-hovered'), 'Direct slice hover did not highlight first namespace')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await firstNsRow.getAttribute('class')).includes('is-hovered'), 'Leaving slice did not clear highlight')
    await firstNsRow.hover()
    assert.ok((await firstNsRow.getAttribute('class')).includes('is-hovered'))
    assert.ok((await secondNsRow.getAttribute('class')).includes('is-dimmed'))
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads 1-step return animation did not settle')
    assert.ok((await firstNsRow.getAttribute('class')).includes('is-hovered'), 'Single-step jump from legend back onto same slice must preserve legend highlight')
    assert.ok((await secondNsRow.getAttribute('class')).includes('is-dimmed'), 'Single-step jump from legend back onto same slice must preserve sibling dimming')
    const nsAfterJump = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterJump.maxByKey.first >= nsBaseline.maxByKey.first + 2.5, `Workloads slice A must stay expanded on 1-step return: ${JSON.stringify({ nsBaseline, nsAfterJump })}`)

    // (b) Leave slice A to blank (no active filter): canvas outer radius returns to baseline.
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await firstNsRow.getAttribute('class')).includes('is-hovered'), 'Leaving slice A to blank did not clear hover state')
    await waitForCanvasSettled(nsCanvas, 'Workloads leave-to-blank animation did not settle')
    const nsAfterLeaveA = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterLeaveA.maxOverall <= nsBaseline.maxOverall + 1, `Workloads slice A stayed enlarged after leaving to blank: ${JSON.stringify({ nsBaseline, nsAfterLeaveA })}`)

    // (c) Hover slice A -> slice B -> leave to blank (no active filter): neither A nor B remains enlarged.
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await firstNsRow.getAttribute('class')).includes('is-hovered'), 'Hovering slice A did not highlight row A')
    await page.mouse.move(greenSlicePoint.x, greenSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await secondNsRow.getAttribute('class')).includes('is-hovered'), 'Hovering slice B did not highlight row B')
    await waitForCanvasSettled(nsCanvas, 'Workloads A->B transition did not settle')
    const nsHoverB = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsHoverB.maxByKey.second >= nsBaseline.maxByKey.second + 2.5, `Workloads slice B must expand on hover: ${JSON.stringify({ nsBaseline, nsHoverB })}`)
    assert.ok(nsHoverB.maxByKey.first <= nsBaseline.maxByKey.first + 1, `Workloads slice A must shrink when moving to slice B: ${JSON.stringify({ nsBaseline, nsHoverB })}`)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads B->blank transition did not settle')
    const nsAfterABLeave = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterABLeave.maxOverall <= nsBaseline.maxOverall + 1, `Workloads slices A/B stayed enlarged after A->B->blank: ${JSON.stringify({ nsBaseline, nsAfterABLeave })}`)

    // (d) Filter A active -> hover slice B -> leave to blank: B resets to baseline, ONLY filter A stays highlighted.
    await firstNsRow.click()
    await waitUntil(async() => (await firstNsRow.getAttribute('aria-pressed')) === 'true', 'Clicking first namespace row did not activate filter A')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads active filter A did not settle')
    await page.mouse.move(greenSlicePoint.x, greenSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await secondNsRow.getAttribute('class')).includes('is-hovered'), 'Hovering slice B while filter A active did not highlight B')
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A + hover B did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await secondNsRow.getAttribute('class')).includes('is-hovered'), 'Leaving slice B while filter A active did not clear hover B')
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A restore after B->blank did not settle')
    const nsFilterARestored = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsFilterARestored.maxByKey.second <= nsBaseline.maxByKey.second + 1, `Workloads slice B must reset to baseline when leaving with filter A active: ${JSON.stringify({ nsBaseline, nsFilterARestored })}`)
    assert.ok(nsFilterARestored.maxByKey.first >= nsBaseline.maxByKey.first + 2.5, `Workloads filter A slice must remain highlighted after B->blank: ${JSON.stringify({ nsBaseline, nsFilterARestored })}`)
    await firstNsRow.click()
    await waitUntil(async() => (await firstNsRow.getAttribute('aria-pressed')) === 'false', 'Clicking first namespace row again did not clear filter A')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A clear did not settle')
    const nsFilterCleared = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsFilterCleared.maxOverall <= nsBaseline.maxOverall + 1, `Workloads donut must return to baseline after clearing filter A: ${JSON.stringify({ nsBaseline, nsFilterCleared })}`)

    // DONUT-03 & DONUT-05: large unconfirmed totals (2296.88 GiB / ≥46.33 card eq.) fit strictly inside inner ring hole
    // across 1440 / 1280 / 720 / 390 (EN & ZH), and 390px compute keeps lab-team-a & lab-team-b distinguishable.
    payloadMode = 'fallback-large'
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    await page.locator('.workload-ns-card .ns-dist__foot-label', { hasText: 'Cluster capacity unconfirmed' }).waitFor()

    for (const lang of ['en', 'zh']) {
      if (lang === 'zh') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
      }
      for (const [label, width, height, collapseSidebar] of [
        [`${lang} 1440`, 1440, 900, false],
        [`${lang} 1280`, 1280, 900, false],
        [`${lang} 720`, 720, 800, false],
        [`${lang} 390`, 390, 844, true],
      ]) {
        const isCollapsed = await page.locator('.sidebar.is-collapsed').count() > 0
        if (collapseSidebar && !isCollapsed) {
          await page.getByRole('button', { name: lang === 'zh' ? '收起侧栏' : 'Collapse sidebar', exact: true }).click()
        } else if (!collapseSidebar && isCollapsed) {
          await page.getByRole('button', { name: lang === 'zh' ? '展开侧栏' : 'Expand sidebar', exact: true }).click()
        }
        await page.setViewportSize({ width, height })
        await waitForSidebar()

        // Memory mode (2296.88 + GiB)
        await page.locator('.workload-ns-card').getByRole('button', { name: lang === 'zh' ? '显存' : 'Memory', exact: true }).click()
        const memMetrics = await measureNsDist()
        assert.equal(memMetrics.centerMainText, '2296.88', `${label} mem: ${JSON.stringify(memMetrics)}`)
        assert.equal(memMetrics.centerSubText, 'GiB', `${label} mem: ${JSON.stringify(memMetrics)}`)
        assert.equal(memMetrics.centerMainFitsHole, true, `${label} mem primary overlapped ring: ${JSON.stringify(memMetrics)}`)
        assert.equal(memMetrics.centerSubFitsHole, true, `${label} mem unit overlapped ring: ${JSON.stringify(memMetrics)}`)
        assert.equal(memMetrics.footClipped, false, `${label} mem footnote clipped: ${JSON.stringify(memMetrics)}`)
        assert.equal(memMetrics.docOverflowX, false, `${label} mem overflowed: ${JSON.stringify(memMetrics)}`)

        // Compute mode (≥46.33 + card eq. / 卡等效)
        await page.locator('.workload-ns-card').getByRole('button', { name: lang === 'zh' ? '算力' : 'Compute', exact: true }).click()
        const compMetrics = await measureNsDist()
        assert.equal(compMetrics.centerMainText, '≥46.33', `${label} compute: ${JSON.stringify(compMetrics)}`)
        assert.equal(compMetrics.centerSubText, lang === 'zh' ? '卡等效' : 'card eq.', `${label} compute: ${JSON.stringify(compMetrics)}`)
        assert.equal(compMetrics.centerMainFitsHole, true, `${label} compute primary overlapped ring: ${JSON.stringify(compMetrics)}`)
        assert.equal(compMetrics.centerSubFitsHole, true, `${label} compute unit overlapped ring: ${JSON.stringify(compMetrics)}`)
        assert.equal(compMetrics.footClipped, false, `${label} compute footnote clipped: ${JSON.stringify(compMetrics)}`)
        assert.equal(compMetrics.docOverflowX, false, `${label} compute overflowed: ${JSON.stringify(compMetrics)}`)

        if (width === 390) {
          assert.ok(compMetrics.listTop >= compMetrics.chartBottom - 1, `${label}: 390px should stack donut above list: ${JSON.stringify(compMetrics)}`)
          const teamA = compMetrics.rows.find((row) => row.text === 'lab-team-a')
          const teamB = compMetrics.rows.find((row) => row.text === 'lab-team-b')
          assert.equal(teamA?.nsClipped, false, `${label}: lab-team-a clipped on 390px compute: ${JSON.stringify(compMetrics)}`)
          assert.equal(teamB?.nsClipped, false, `${label}: lab-team-b clipped on 390px compute: ${JSON.stringify(compMetrics)}`)
        }
      }
      if (await page.locator('.sidebar.is-collapsed').count() > 0) {
        await page.getByRole('button', { name: lang === 'zh' ? '展开侧栏' : 'Expand sidebar', exact: true }).click()
        await waitForSidebar()
      }
    }
  } finally {
    await page.close()
  }
})

test('previewBar unifies Nodes and Accelerators donuts with center totals, hover highlight, and clickable model filters', { timeout: 60_000 }, async() => {
  const target = await startWebEntry({ frameAncestors: undefined })
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } })

  let nodesPayload = [
    { name: 'nv-01', uid: 'nv-01', providers: ['NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 75, computeUtilizationPercent: 40, memoryAllocationPercent: 60, memoryUsagePercent: 30 },
    { name: 'nv-02', uid: 'nv-02', providers: ['NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 50, computeUtilizationPercent: 30, memoryAllocationPercent: 40, memoryUsagePercent: 20 },
    { name: 'asc-01', uid: 'asc-01', providers: ['Ascend'], isReady: true, isSchedulable: true, coreAllocationPercent: 40, computeUtilizationPercent: 20, memoryAllocationPercent: 35, memoryUsagePercent: 15 },
    { name: 'mx-01', uid: 'mx-01', providers: ['Metax'], isReady: true, isSchedulable: true, coreAllocationPercent: 25, computeUtilizationPercent: 10, memoryAllocationPercent: 20, memoryUsagePercent: 10 },
  ]

  let currentDevices = [
    { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-a100-1', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 50, coreTotal: 100, memoryUsed: 40, memoryTotal: 80 },
    { nodeName: 'nv-02', nodeUid: 'nv-02', uuid: 'gpu-a100-2', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 30, coreTotal: 100, memoryUsed: 20, memoryTotal: 80 },
    { nodeName: 'asc-01', nodeUid: 'asc-01', uuid: 'npu-910b-1', type: 'Ascend910B3', vendor: 'Ascend', health: true, coreUsed: 40, coreTotal: 100, memoryUsed: 30, memoryTotal: 64 },
    { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-1', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
  ]

  await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', nodesPayload) }))
  await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: physicalFixture(currentDevices) }))
  await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: currentDevices } }))

  try {
    // 1. /nodes vendor donut: center total & vendor count (EN + ZH), a11y exposure, hover highlight, non-clickable rows, aligned card height.
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '3 vendors')
    const nodesA11y = await page.locator('.nodeCard').ariaSnapshot()
    assert.match(nodesA11y, /4/)
    assert.match(nodesA11y, /3 vendors/)
    const nodeRows = page.locator('.nodeCard-legend li')
    assert.equal(await nodeRows.count(), 3)
    assert.equal(await nodeRows.first().getAttribute('role'), null, 'Nodes vendor rows must stay non-filterable')

    await nodeRows.first().hover()
    assert.ok((await nodeRows.first().getAttribute('class')).includes('is-hovered'))
    assert.ok((await nodeRows.nth(1).getAttribute('class')).includes('is-dimmed'))
    await page.mouse.move(4, 4)

    const nodeHeights = await page.locator('.preview > li').evaluateAll((items) =>
      items.map((el) => Math.round(el.getBoundingClientRect().height))
    )
    assert.ok(Math.abs(nodeHeights[0] - nodeHeights[1]) <= 2, `Node donut card must match Top5 height: ${JSON.stringify(nodeHeights)}`)

    // DONUT-02: a single hybrid Hygon+NVIDIA node reports center total 1 + 2 vendors (never double-counted as 2).
    nodesPayload = [
      { name: 'hybrid-01', uid: 'hy-01', providers: ['Hygon', 'NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 60, computeUtilizationPercent: 30, memoryAllocationPercent: 50, memoryUsagePercent: 25 },
    ]
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '1')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 vendors')
    assert.equal(await page.locator('.nodeCard-legend li').count(), 2)

    // Switch to ZH and confirm localized vendor count.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 家厂商')
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()

    // Empty /nodes distribution renders clean empty state without floating 0.
    nodesPayload = []
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard-empty').waitFor()
    assert.equal(await page.locator('.nodeCard .pie__center').count(), 0, 'Empty chart must not show floating 0')
    assert.match((await page.locator('.nodeCard-empty').textContent()).trim(), /No Data/)

    // 2. /accelerators model donut: center total & known model count (excluding Unknown), a11y exposure, hover highlight,
    // clickable & keyboard-accessible legend toggle, unknown non-clickable, and non-obstructing truncated model tooltip (DONUT-01).
    await page.setViewportSize({ width: 1280, height: 800 })
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 models')
    const accelsA11y = await page.locator('.nodeCard').ariaSnapshot()
    assert.match(accelsA11y, /4/)
    assert.match(accelsA11y, /2 models/)
    const accelRows = page.locator('.nodeCard-legend li')
    assert.equal(await accelRows.count(), 3)

    const a100Row = accelRows.filter({ hasText: 'NVIDIA-A100-SXM4-80GB' })
    const ascendRow = accelRows.filter({ hasText: 'Ascend910B3' })
    const unknownRow = accelRows.filter({ hasText: 'Unknown model' })
    assert.equal(await a100Row.getAttribute('role'), 'button')
    assert.equal(await a100Row.getAttribute('aria-pressed'), 'false')
    assert.equal(await unknownRow.getAttribute('role'), null, 'Unknown model row on /accelerators must not be clickable')

    // DONUT-01: hover truncated model name to open its tooltip above the legend, then move directly up onto Ascend910B3 slice and click it.
    const a100Ellipsis = a100Row.locator('.ellipsis-text')
    const pieCanvas = page.locator('.nodeCard .pie canvas').first()
    await waitForCanvasSettled(pieCanvas, 'Accelerators donut animation did not settle')
    const a100Rgb = await a100Row.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const ascendRgb = await ascendRow.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const accelColors = { a100: a100Rgb, ascend: ascendRgb }
    const accelBaseline = await measureDonutOuterRadii(pieCanvas, accelColors)
    const a100SlicePt = await findDonutSlicePoint(pieCanvas, a100Rgb)
    const ascendSlicePt = await findDonutSlicePoint(pieCanvas, ascendRgb)
    assert.ok(a100SlicePt, 'Expected painted NVIDIA-A100-SXM4-80GB slice on accelerators donut')
    assert.ok(ascendSlicePt, 'Expected painted Ascend910B3 slice on accelerators donut')

    // Trigger tooltip via keyboard focus (stays open while pointer moves) and verify pointer-events: none lets click reach the slice underneath.
    await a100Ellipsis.focus()
    const modelTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip').filter({ hasText: 'NVIDIA-A100-SXM4-80GB' }).last()
    await modelTooltip.waitFor({ state: 'visible' })
    const popupPointerEvents = await page.locator('.ellipsis-tooltip-popup').last().evaluate((el) => getComputedStyle(el).pointerEvents)
    assert.equal(popupPointerEvents, 'none', 'Ellipsis tooltip popup must not intercept pointer events over donut')
    await page.mouse.click(ascendSlicePt.x, ascendSlicePt.y)
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')

    // Clear filter by clicking Ascend row, then verify DONUT-04 cases (a)-(d) on /accelerators.
    await ascendRow.click()
    await waitUntil(async() => (await ascendRow.getAttribute('aria-pressed')) === 'false', 'Clicking active Ascend row did not clear filter')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators clear-filter animation did not settle')

    // (a) Seeded 1-step jump: slice -> blank -> same legend row -> 1-step jump back to same slice.
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Direct Ascend slice hover did not highlight legend row')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'), 'Leaving Ascend slice did not clear highlight')
    await ascendRow.hover()
    assert.ok((await ascendRow.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators 1-step jump animation did not settle')
    assert.ok((await ascendRow.getAttribute('class')).includes('is-hovered'), 'Accelerators 1-step jump from legend back to same slice must preserve highlight')
    assert.ok((await a100Row.getAttribute('class')).includes('is-dimmed'), 'Accelerators 1-step jump from legend back to same slice must preserve sibling dimming')
    const accelAfterJump = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterJump.maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5, `Accelerators Ascend slice must stay expanded on 1-step return: ${JSON.stringify({ accelBaseline, accelAfterJump })}`)

    // (b) Leave to blank (no filter): canvas outer radius returns to baseline.
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators leave-to-blank animation did not settle')
    const accelAfterLeave = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterLeave.maxOverall <= accelBaseline.maxOverall + 1, `Accelerators slice stayed enlarged after leave to blank: ${JSON.stringify({ accelBaseline, accelAfterLeave })}`)

    // (c) Hover slice A (A100) -> slice B (Ascend) -> leave to blank: neither A nor B remains enlarged.
    await page.mouse.move(a100SlicePt.x, a100SlicePt.y, { steps: 1 })
    await waitUntil(async() => (await a100Row.getAttribute('class')).includes('is-hovered'), 'Hovering A100 slice did not highlight A100 row')
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Hovering Ascend slice did not highlight Ascend row')
    await waitForCanvasSettled(pieCanvas, 'Accelerators A->B transition did not settle')
    const accelHoverB = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelHoverB.maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5, `Accelerators Ascend slice must expand on hover: ${JSON.stringify({ accelBaseline, accelHoverB })}`)
    assert.ok(accelHoverB.maxByKey.a100 <= accelBaseline.maxByKey.a100 + 1, `Accelerators A100 slice must shrink when moving to Ascend slice: ${JSON.stringify({ accelBaseline, accelHoverB })}`)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators B->blank transition did not settle')
    const accelAfterABLeave = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterABLeave.maxOverall <= accelBaseline.maxOverall + 1, `Accelerators slices stayed enlarged after A->B->blank: ${JSON.stringify({ accelBaseline, accelAfterABLeave })}`)

    // (d) Filter A100 active -> hover Ascend slice -> leave to blank: Ascend resets to baseline, ONLY A100 stays highlighted.
    await a100Row.click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'NVIDIA-A100-SXM4-80GB')
    assert.equal(await a100Row.getAttribute('aria-pressed'), 'true')
    assert.ok((await a100Row.getAttribute('class')).includes('is-current'))
    assert.ok((await ascendRow.getAttribute('class')).includes('is-dimmed'))
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 2)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 did not settle')
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Hovering Ascend slice while A100 filter active did not highlight Ascend')
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 + hover Ascend did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'), 'Leaving Ascend slice while A100 filter active did not clear hover')
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 restore after Ascend->blank did not settle')
    const accelFilterRestored = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelFilterRestored.maxByKey.ascend <= accelBaseline.maxByKey.ascend + 1, `Accelerators Ascend slice must reset to baseline after leaving with A100 filter active: ${JSON.stringify({ accelBaseline, accelFilterRestored })}`)
    assert.ok(accelFilterRestored.maxByKey.a100 >= accelBaseline.maxByKey.a100 + 2.5, `Accelerators A100 filter slice must remain highlighted after Ascend->blank: ${JSON.stringify({ accelBaseline, accelFilterRestored })}`)

    await a100Row.focus()
    await page.keyboard.press('Enter')
    await waitUntil(async() => (await a100Row.getAttribute('aria-pressed')) === 'false', 'Enter on active legend row did not clear model filter')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 4)

    await ascendRow.focus()
    await page.keyboard.press('Space')
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 1)
    await unknownRow.click()
    await delay(80)
    assert.equal(new URL(page.url()).searchParams.get('type'), 'Ascend910B3', 'Clicking Unknown model row must not break active filter')

    // All-unknown inventory on /accelerators shows "Unknown model" instead of "1 model".
    currentDevices = [
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-1', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-2', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
    ]
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '2')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), 'Unknown model')
  } finally {
    await page.close()
  }
})
