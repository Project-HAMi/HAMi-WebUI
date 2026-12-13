import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import {
  assertRefreshAnimation,
  basePath,
  captureTrendScreenshot,
  createGate,
  deepRoute,
  selectTrendRange,
  trackTrendRequests,
  trendRangeButton,
  waitForChartPaint,
  waitUntil,
} from './support/helpers.mjs'
import { assertSingleTrendBatch } from './support/trends-helpers.mjs'

const suite = createBrowserSuite()

async function assertChartRuntime(target) {
  await suite.withPage({ reducedMotion: 'no-preference', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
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
    await waitUntil(() => held.length > 0, 'The slow refresh request was not held')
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
    await waitUntil(() => held.length > 0, 'The failing refresh request was not held')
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

// Accumulating text across frames would let obsolete labels hide a regression
// after changing the range or resizing the chart.
async function installTimeAxisFixture(page, valueForIndex = (index) => index === 20 ? null : 20 + index % 35) {
  const sampleCount = 61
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

async function readChartTexts(page) {
  return page.locator('.metric-chart canvas').first().evaluate((canvas) => {
    const scale = canvas.getBoundingClientRect().width / canvas.width
    return (canvas.drawnTexts ?? [])
      .map((label) => ({ ...label, x: label.x * scale, right: label.right * scale, y: label.y * scale, bottom: label.bottom * scale }))
  })
}

const isTimeAxisLabel = ({ text }) => /^(?:\d{2}:\d{2}|(?:\d{4}-)?\d{2}-\d{2}|UTC[+-]|\d{4}$)/.test(text)

async function readTimeAxisTexts(page) {
  return (await readChartTexts(page)).filter(isTimeAxisLabel).map(({ text }) => text)
}

async function assertTimeAxisLayout(page, context) {
  const chart = page.locator('.metric-chart').first()
  const canvas = chart.locator('canvas').first()
  // Resizing the viewport precedes ECharts' redraw. Two reads of the same old
  // labels do not establish that the new canvas fits its container.
  let previousFrame = JSON.stringify((await readChartTexts(page)).filter(isTimeAxisLabel))
  await waitForChartPaint(chart)
  const { labels, texts } = await waitUntil(async() => {
    const texts = await readChartTexts(page)
    const labels = texts.filter(isTimeAxisLabel)
    const frame = JSON.stringify(labels)
    const settled = labels.length > 0 && frame === previousFrame
    previousFrame = frame
    return settled ? { labels, texts } : false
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
  const legends = texts.filter(({ text }) => /[A-Za-z\u4e00-\u9fff]/.test(text) && !text.startsWith('UTC'))
  for (const label of labels) {
    for (const legend of legends) {
      const overlaps = label.x < legend.right && label.right > legend.x && label.y < legend.bottom && label.bottom > legend.y
      assert.equal(overlaps, false, `${context}: ${label.text} overlaps legend ${legend.text}`)
    }
  }
  return labels.map(({ text }) => text)
}

test('ECharts runtime renders, updates and handles interaction in Chromium', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await assertChartRuntime(target)
})

test('explicit trend refresh advances relative ranges once per page and overview blocks repeat activation while busy', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  const pages = [
    ['overview', 'cluster'],
    ['nodes/node-1?nodeName=node-1', 'node'],
    ['accelerators/gpu-1', 'device'],
    ['workloads/pod-1/containers/worker', 'container'],
  ]
  for (const [route, scope] of pages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'no-preference', viewport: { width: 1440, height: 900 }, timezoneId: 'Asia/Shanghai' }, async(page) => {
        await page.clock.install()
        await page.clock.setFixedTime(new Date('2026-10-07T12:00:00.987Z'))
        const requests = trackTrendRequests(page)
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
        await assertSingleTrendBatch(page, requests, 1, 'Mount must issue one scoped batch')
        assert.equal(requests[0].scope, scope)
        assert.deepEqual(requests[0].range, { start: '2026-10-07T11:00:00Z', end: '2026-10-07T12:00:00Z' })

        const refresh = page.getByRole('button', { name: 'Refresh trends', exact: true })
        await page.clock.setFixedTime(new Date('2026-10-07T12:01:01.999Z'))
        if (scope === 'cluster') {
          const gate = createGate()
          const icon = await refresh.locator('.refresh-button__icon').elementHandle()
          await page.route('**/api/v1/telemetry/trends?*', async(route) => {
            await gate.promise
            await route.continue()
          })
          try {
            await refresh.click()
            await waitUntil(() => requests.length === 2, 'The refresh request did not start')
            assert.equal(await refresh.isDisabled(), true)
            assert.equal(await refresh.getAttribute('aria-busy'), 'true')
            await assertRefreshAnimation(page, refresh, icon)
            const bounds = await refresh.boundingBox()
            await page.mouse.click(bounds.x + bounds.width / 2, bounds.y + bounds.height / 2)
            await page.keyboard.press('Enter')
            await page.keyboard.press('Space')
          } finally {
            gate.release()
          }
        } else {
          await refresh.click()
        }
        await assertSingleTrendBatch(page, requests, 2, 'Refresh must issue one batch without queuing busy inputs')
        assert.equal(requests[1].scope, scope)
        assert.deepEqual(requests[1].range, { start: '2026-10-07T11:01:01Z', end: '2026-10-07T12:01:01Z' })

        if (scope === 'cluster') {
          await page.clock.setFixedTime(new Date('2026-10-07T12:02:02Z'))
          await refresh.focus()
          await page.keyboard.down('Enter')
          await assertSingleTrendBatch(page, requests, 3, 'Enter must refresh once')
          await refresh.focus()
          await page.keyboard.down('Enter')
          await page.keyboard.up('Enter')
          await assertSingleTrendBatch(page, requests, 3, 'Holding Enter must not repeat a completed refresh')
          assert.equal(requests.at(-1).range.end, '2026-10-07T12:02:02Z')
          await page.clock.setFixedTime(new Date('2026-10-07T12:03:02Z'))
          await refresh.press('Space')
          await assertSingleTrendBatch(page, requests, 4, 'Space must refresh once')
          assert.equal(requests.at(-1).range.end, '2026-10-07T12:03:02Z')

          await page.clock.setFixedTime(new Date('2026-10-07T12:04:02Z'))
          await selectTrendRange(page, '1h')
          await assertSingleTrendBatch(page, requests, 5, 'Reselecting the active preset must refresh once')
          assert.equal(requests.at(-1).range.end, '2026-10-07T12:04:02Z')
        }
      })
    })
  }
})

test('overview trend lines reveal a hover marker and keep isolated zero reports visible', { timeout: 30_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-09T04:00:00Z') })
    await installTimeAxisFixture(page, (index) => [30, 32].includes(index) ? null : index === 31 ? 0 : 40)
    await installTrendSymbolRecorder(page)
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    const chart = page.locator('.metric-chart').first()
    const canvas = chart.locator('canvas').first()
    await canvas.waitFor()
    await chart.scrollIntoViewIfNeeded()
    await page.mouse.move(0, 0)
    const box = await canvas.boundingBox()
    const plotLeft = box.width * 0.07
    const plotWidth = box.width * 0.93 - 10
    const isolatedX = plotLeft + plotWidth * 31 / 60
    const hoverX = plotLeft + plotWidth * 10 / 60
    await waitUntil(async() => {
      const symbols = await readTrendSymbols(chart)
      return symbols.length > 0 && symbols.every(({ x }) => Math.abs(x - isolatedX) < 2)
    }, 'Normal rendering hides the isolated report or adds markers to a continuous line')
    await captureTrendScreenshot(page, 'p8-symbols-overview-normal')

    await page.mouse.move(box.x + hoverX, box.y + 80)
    await chart.getByText('2026-10-09 11:10:00 UTC+08:00', { exact: true }).waitFor()
    await waitUntil(async() => (await readTrendSymbols(chart)).some(({ x }) => Math.abs(x - hoverX) < 2), 'Axis hover did not reveal the corresponding marker')
    await captureTrendScreenshot(page, 'p8-symbols-overview-hover')

    await page.mouse.move(0, 0)
    await waitUntil(async() => {
      const symbols = await readTrendSymbols(chart)
      return symbols.length > 0 && symbols.every(({ x }) => Math.abs(x - isolatedX) < 2)
    }, 'Leaving the chart did not remove hover markers')
  })
})

test('overview time axes and preset controls stay readable from a wide hourly chart to a narrow cross-year chart', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2027-01-01T04:00:37Z') })
    await installTimeAxisFixture(page)
    const requests = trackTrendRequests(page)
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    const chart = page.locator('.metric-chart').first()
    const filter = page.locator('.trend-time-filter')
    const presets = filter.locator('.trend-time-filter-presets')
    const select = filter.locator('.trend-time-filter-select')
    await chart.locator('canvas').first().waitFor()
    await presets.waitFor()
    assert.equal(await select.isVisible(), false)
    assert.equal(await trendRangeButton(page, '1h').getAttribute('aria-pressed'), 'true')
    const buttonsFit = await presets.getByRole('button').evaluateAll((buttons) => buttons.length === 7 && buttons.every((button) => (
      button.scrollWidth <= button.clientWidth + 1 && button.getBoundingClientRect().right <= innerWidth
    )))
    assert.equal(buttonsFit, true, 'Wide preset labels must fit without scrolling')
    await waitUntil(async() => (await readTimeAxisTexts(page)).some((text) => /^11:\d{2}$/.test(text)), 'Hourly chart did not paint time ticks')
    await assertTimeAxisLayout(page, 'overview hourly wide')
    await assertSingleTrendBatch(page, requests, 1, 'Loading the hourly layout must use one batch')

    await selectTrendRange(page, '720h')
    await assertSingleTrendBatch(page, requests, 2, 'Changing the preset must publish once')
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.getByRole('button', { name: '收起侧栏', exact: true }).click()
    await page.setViewportSize({ width: 320, height: 900 })
    await select.waitFor()
    assert.equal(await presets.isVisible(), false)
    assert.equal(await filter.getByRole('button', { name: '刷新趋势', exact: true }).isVisible(), true)
    const fits = await filter.evaluate((element) => element.scrollWidth <= element.clientWidth + 1 && element.getBoundingClientRect().right <= innerWidth + 1)
    assert.equal(fits, true, 'The compact preset selector and refresh button must fit the viewport')
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => (await readTimeAxisTexts(page)).some((text) => /^(?:2026-)?12-\d{2}$/.test(text)), 'Monthly chart did not paint December dates')
    const labels = await assertTimeAxisLayout(page, 'overview monthly Chinese 320px')
    assert.ok(labels.length <= 14, 'Compact time axis shows too many labels')
    const body = await chart.locator('.metric-chart__body').boundingBox()
    assert.equal(body.height, 250)
    assert.ok(body.x + body.width <= 321, 'Compact chart overflows the viewport')
    await assertSingleTrendBatch(page, requests, 2, 'Language, sidebar and viewport changes must not refetch')
    await captureTrendScreenshot(page, 'p8-overview-zh-CN-720h-320')
  })
})

test('short-window labels show seconds and repeated-hour tooltips show the point offset', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', timezoneId: 'America/New_York', viewport: { width: 1280, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-11-01T07:00:37Z') })
    await installTimeAxisFixture(page)
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    const chart = page.locator('.metric-chart').first()
    await chart.locator('canvas').first().waitFor()
    await selectTrendRange(page, '3h')
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => {
      const texts = await readTimeAxisTexts(page)
      return texts.includes('UTC-04:00') && texts.includes('UTC-05:00')
    }, 'Repeated-hour labels lost their UTC offsets')
    await assertTimeAxisLayout(page, 'DST repeated hour')
    await captureTrendScreenshot(page, 'p8-dst-repeated-hour')
    const box = await chart.locator('canvas').boundingBox()
    await page.mouse.move(box.x + box.width * 0.5, box.y + box.height / 2)
    await chart.getByText(/2026-11-01 01:\d{2}:\d{2} UTC-04:00/).waitFor()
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
    await chart.scrollIntoViewIfNeeded()
    await waitUntil(async() => (await readTimeAxisTexts(page)).some((text) => /^12:00:\d{2}$/.test(text)), 'Sub-minute axis did not show seconds')
    await assertTimeAxisLayout(page, 'Sub-minute range')
    await captureTrendScreenshot(page, 'p8-short-window-seconds')
  })
})

test('trend zoom survives responsive resizing without refetching or restoring the full range', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-09T04:00:37Z') })
    await installTimeAxisFixture(page)
    const requests = trackTrendRequests(page)
    const visibleMinutes = async() => (await readTimeAxisTexts(page))
      .filter((text) => /^\d{2}:\d{2}(?::\d{2})?$/.test(text))
      .map((text) => { const [hour, minute, second = 0] = text.split(':').map(Number); return hour * 60 + minute + second / 60 })
    const span = (values) => Math.max(...values) - Math.min(...values)
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    const chart = page.locator('.metric-chart').first()
    await chart.locator('canvas').first().waitFor()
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
    await assertSingleTrendBatch(page, requests, count, 'Client-side zoom and resizing refetched the range')
  })
})

test('chart loading reserves the painted plot and legend rows on narrow hourly and cross-day charts', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const { name, now, width } of [
    { name: 'hour-wide', now: '2026-10-07T12:00:00Z', width: 1440 },
    { name: 'cross-day-narrow', now: '2026-10-07T00:30:00Z', width: 375 },
  ]) {
    await t.test(name, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'no-preference', timezoneId: 'UTC', viewport: { width, height: 1000 } }, async(page) => {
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
          const skeletonAnimations = () => chart.locator('.t-skeleton__col').evaluateAll((items) => items.map((item) => ({
            self: getComputedStyle(item).animationName,
            gradient: getComputedStyle(item, '::after').animationName,
          })))
          const normal = await skeletonAnimations()
          assert.ok(normal.length > 0 && normal.every(({ gradient }) => gradient !== 'none'), 'Normal motion must animate each skeleton gradient')
          await page.emulateMedia({ reducedMotion: 'reduce' })
          const animations = await skeletonAnimations()
          assert.equal(animations.length, normal.length, 'Reduced motion must retain every skeleton placeholder')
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
        }
      })
    })
  }
})

test('trend range switch never mixes windows and repeated same-window partial refreshes keep advancing in Chromium', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'UTC', viewport: { width: 1440, height: 1000 } }, async(page) => {
    await page.clock.install()
    await page.clock.setFixedTime(new Date('2026-10-07T12:00:00Z'))
    const keys = [
      'compute_allocation_percent',
      'compute_utilization_percent',
      'memory_allocation_percent',
      'memory_utilization_percent',
    ]
    const errors = []
    page.on('pageerror', (error) => errors.push(error.message))
    const requests = []
    let nextValues = [10, 11, 12, 13]
    const endpoint = /\/api\/v1\/telemetry\/trends/

    await page.route(endpoint, async(route) => {
      const params = new URL(route.request().url()).searchParams
      const start = params.get('start')
      const end = params.get('end')
      requests.push([start, end])
      if (nextValues === 503) {
        return route.fulfill({ status: 503, json: { message: 'upstream unavailable' } })
      }
      const mid = new Date((Date.parse(start) + Date.parse(end)) / 2).toISOString()
      const series = keys.map((metric, i) => (
        nextValues[i] == null
          ? { metric, state: { state: 'unknown', reason: 'query_failed' }, points: [] }
          : { metric, state: { state: 'known' }, points: [start, mid, end].map((at) => ({ at, value: nextValues[i] })) }
      ))
      await route.fulfill({
        json: {
          scope: 'cluster',
          stepSeconds: requests.length === 1 ? 60 : 180,
          start,
          end,
          series,
        },
      })
    })

    const charts = page.locator('.home-bottom-trend-row .metric-chart')
    const warningSelector = '.metric-chart__refresh--error'
    const readChart = async(chart) => {
      const stale = Boolean(await chart.locator(warningSelector).count())
      if (!await chart.locator('canvas').count()) {
        return { stale, nums: [] }
      }
      await waitForChartPaint(chart)
      await chart.locator('canvas').hover()
      const tip = chart.locator('div[style*="9999999"]')
      await tip.first().waitFor({ state: 'visible', timeout: 2500 })
      const text = await tip.first().innerText()
      await page.mouse.move(0, 0)
      return { stale, nums: Array.from(text.matchAll(/(\d+(?:\.\d+)?)\s*%/g), (m) => Number(m[1])) }
    }

    const step = async(label, response, expectedNums, expectedWarnings = [false, false]) => {
      const before = requests.length
      nextValues = response
      const pending = page.waitForResponse(endpoint, { timeout: 5000 })
      if (!before) {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
      } else {
        await selectTrendRange(page, '3h')
      }
      const reply = await pending
      await reply.finished()
      assert.equal(reply.status(), response === 503 ? 503 : 200, label)
      await waitUntil(async() => await page.locator('.home-bottom-trend-row .metric-chart[aria-busy="false"]').count() === 2, label)
      assert.equal(requests.length, before + 1, label)
      assert.deepEqual(
        requests.at(-1),
        [before ? '2026-10-07T09:00:00Z' : '2026-10-07T11:00:00Z', '2026-10-07T12:00:00Z'],
        label,
      )
      const shown = [await readChart(charts.first()), await readChart(charts.last())]
      assert.deepEqual(shown.map((c) => c.nums), expectedNums, label)
      assert.deepEqual(shown.map((c) => c.stale), expectedWarnings, label)
    }

    // 1. Baseline 1h, then 503 and all-series failures keep 1h charts with refresh-error badges.
    await step('baseline 1h', [10, 11, 12, 13], [[10, 11], [12, 13]])
    await step('3h HTTP 503 keeps 1h', 503, [[10, 11], [12, 13]], [true, true])
    await step('3h all-series fail keeps 1h', [null, null, null, null], [[10, 11], [12, 13]], [true, true])

    // 2. Cross-window partial success advances compute to 3h (70) and clears failed memory instead of mixing 1h memory.
    await step('3h cross-window partial', [70, null, null, null], [[70], []])

    // 3. Consecutive same-window partial refreshes advance (70 -> 80 -> 91), whole-group failure keeps 91 with warning, then full recovery.
    await step('3h same-window partial advances 70 -> 80', [80, null, 72, 73], [[80], [72, 73]])
    await step('3h same-window flipped partial advances to 91', [null, 91, 74, 75], [[91], [74, 75]])
    await step('3h whole compute group fail retains 91 with warning', [null, null, 0, 76], [[91], [0, 76]], [true, false])
    await step('3h full recovery', [95, 92, 76, 77], [[95, 92], [76, 77]])
    assert.deepEqual(errors, [])
  })
})
