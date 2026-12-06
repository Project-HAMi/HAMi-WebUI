import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import {
  assertRefreshAnimation,
  basePath,
  captureTrendScreenshot,
  deepRoute,
  selectTrendRange,
  trackTrendRequests,
  trendPages,
  trendRangeButton,
  waitForChartPaint,
  waitUntil,
} from './support/helpers.mjs'
import { assertSingleTrendBatch, waitForTrendBatch } from './support/trends-helpers.mjs'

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

test('ECharts runtime renders, updates and handles interaction in Chromium', async() => {
  const target = await suite.getTarget()
  await assertChartRuntime(target)
}, { timeout: 60_000 })

test('trend pages request each series once on mount and once when refreshing a preset', async(t) => {
  const target = await suite.getTarget()
  for (const [route, expectedCount] of trendPages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US' }, async(page) => {
        await page.clock.install({ time: Date.now() })
        const requests = trackTrendRequests(page)
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
        await assertSingleTrendBatch(page, requests, expectedCount, 'Mount must preserve the parent range')
        const initialEnd = requests[0].range.end
        await page.clock.setSystemTime(Date.now() + 61_000)
        await selectTrendRange(page, '1h')
        await assertSingleTrendBatch(page, requests, expectedCount * 2, 'Reselecting a preset must publish once')
        assert.notEqual(requests.at(-1).range.end, initialEnd)

        await selectTrendRange(page, '3h')
        await assertSingleTrendBatch(page, requests, expectedCount * 3, 'Changing presets must publish once')

        const selected = trendRangeButton(page, '3h')
        for (const [index, key] of ['Enter', 'Space'].entries()) {
          await page.clock.setSystemTime(Date.now() + 120_000 + index * 61_000)
          await selected.press(key)
          await assertSingleTrendBatch(page, requests, expectedCount * (4 + index), `${key} must refresh once`)
        }
      })
    })
  }
}, { timeout: 60_000 })

test('all trend pages send the same UTC seconds across browser time zones', { timeout: 120_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const timezoneId of ['UTC', 'Asia/Shanghai', 'America/New_York']) {
    for (const [route, seriesCount] of trendPages) {
      await t.test(`${timezoneId}: ${route}`, async() => {
        await suite.withPage({ locale: 'en-US', timezoneId }, async(page) => {
          await page.clock.setFixedTime(new Date('2026-10-07T12:00:00.987Z'))
          const requests = trackTrendRequests(page)
          await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
          await assertSingleTrendBatch(page, requests, seriesCount, 'Mount must issue one batch in each browser time zone')
          for (const request of requests) {
            const expected = request.scope
              ? { start: '2026-10-07T11:00:00Z', end: '2026-10-07T12:00:00Z' }
              : { start: '2026-10-07T11:00:00Z', end: '2026-10-07T12:00:00Z', step: '1m' }
            assert.deepEqual(request.range, expected)
          }
          await page.clock.setFixedTime(new Date('2026-10-07T12:01:01.999Z'))
          await page.getByRole('button', { name: 'Refresh trends', exact: true }).click()
          await assertSingleTrendBatch(page, requests, seriesCount * 2, 'Refresh must issue one batch in each browser time zone')
          for (const request of requests.slice(seriesCount)) {
            const expected = request.scope
              ? { start: '2026-10-07T11:01:01Z', end: '2026-10-07T12:01:01Z' }
              : { start: '2026-10-07T11:01:01Z', end: '2026-10-07T12:01:01Z', step: '1m' }
            assert.deepEqual(request.range, expected)
          }
        })
      })
    }
  }
})

test('explicit trend refresh advances relative ranges once and blocks repeat requests on every trend page', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const [route, seriesCount] of trendPages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'no-preference', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' }, async(page) => {
        await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
        const requests = trackTrendRequests(page)
        const held = []
        let hold = true
        try {
          await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
          await assertSingleTrendBatch(page, requests, seriesCount, 'Mount must issue one batch before testing refresh')
          const refresh = page.getByRole('button', { name: 'Refresh trends', exact: true })
          const refreshIcon = await refresh.locator('.refresh-button__icon').elementHandle()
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
          await assertSingleTrendBatch(page, requests, seriesCount * 2, 'Busy inputs must not queue another refresh')
          for (const [index, key] of ['Enter', 'Space'].entries()) {
            await page.clock.setSystemTime(new Date(`2026-10-07T12:0${index + 2}:02Z`))
            if (key === 'Enter') {
              await refresh.focus()
              await page.keyboard.down(key)
              await assertSingleTrendBatch(page, requests, seriesCount * (3 + index), 'The first Enter refresh must finish before testing key repeat')
              await refresh.focus()
              await page.keyboard.down(key)
              await page.keyboard.up(key)
            } else {
              await refresh.press(key)
            }
            await assertSingleTrendBatch(page, requests, seriesCount * (3 + index), `${key} must refresh exactly once, including a held key after the response`)
            assert.equal(requests.at(-1).range.end, `2026-10-07T12:0${index + 2}:02Z`)
            assert.equal(await trendRangeButton(page, '1h').getAttribute('aria-pressed'), 'true')
          }
        } finally {
          hold = false
          held.splice(0).forEach((release) => release())
        }
      })
    })
  }
})

test('responsive trend controls fit all trend pages without fetching on resize, language or sidebar changes', { timeout: 120_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const [route, expectedCount] of trendPages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', viewport: { width: 1280, height: 900 } }, async(page) => {
        await page.clock.install()
        const requests = trackTrendRequests(page)
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
        await waitForTrendBatch(page, requests, expectedCount, 'Initial trend control must finish loading')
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
        await assertSingleTrendBatch(page, requests, expectedCount, 'The complete layout matrix must retain the applied range')
      })
    })
  }
})

test('trend lines reveal hover markers without hiding isolated zero reports on every trend page', { timeout: 120_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const [route] of trendPages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } }, async(page) => {
        await page.clock.install({ time: new Date('2026-10-09T04:00:00Z') })
        await installTimeAxisFixture(page, (index) => [30, 32].includes(index) ? null : index === 31 ? 0 : 40)
        await installTrendSymbolRecorder(page)
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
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
      })
    })
  }
})

test('sparse month reports remain visible at rest and become plain lines after zooming', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', timezoneId: 'Asia/Shanghai', viewport: { width: 1440, height: 900 } }, async(page) => {
    await page.clock.setFixedTime(new Date('2026-10-09T14:00:00Z'))
    await installTimeAxisFixture(page, (index) => index === 650 ? 0 : (index >= 660 && index <= 672) || index >= 719 ? 40 : null, 721)
    await installTrendSymbolRecorder(page)
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    const chart = page.locator('.metric-chart').first()
    const canvas = chart.locator('canvas').first()
    await canvas.waitFor()
    await selectTrendRange(page, '720h')
    await waitUntil(async() => (await readTimeAxisTexts(page)).some((text) => /^09-/.test(text)), 'Month range did not paint September ticks')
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
      const symbols = await waitUntil(async() => {
        const painted = await readTrendSymbols(chart)
        return painted.every(({ radius }) => radius <= 2.1) && painted
      }, 'Hover emphasis did not clear after leaving the zoomed chart')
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
  })
})

test('trend dates stay readable across all trend pages, languages and ordinary widths', { timeout: 240_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const [route, seriesCount] of trendPages) {
    await t.test(route, async() => {
      await suite.withPage({ locale: 'en-US', reducedMotion: 'reduce', timezoneId: 'Asia/Shanghai', viewport: { width: 1280, height: 900 } }, async(page) => {
        const errors = []
        page.on('pageerror', (error) => errors.push(error.message))
        // Off-grid request boundaries must not turn into off-grid tick labels.
        await page.clock.install({ time: new Date('2027-01-01T04:00:37Z') })
        await installTimeAxisFixture(page)
        const requests = trackTrendRequests(page)
        let expectedRequests = seriesCount
        await page.goto(`${target}${basePath}${route}`, { waitUntil: 'domcontentloaded' })
        const chart = page.locator('.metric-chart').first()
        await chart.locator('canvas').first().waitFor()
        await chart.scrollIntoViewIfNeeded()
        const setSidebarCollapsed = async(collapsed, language) => {
          const name = language === 'en' ? (collapsed ? 'Collapse sidebar' : 'Expand sidebar') : (collapsed ? '收起侧栏' : '展开侧栏')
          const control = page.getByRole('button', { name, exact: true })
          if (!await control.count()) return
          await control.click()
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
            expectedRequests += seriesCount
            await waitForTrendBatch(page, requests, expectedRequests, 'Range selection must publish one batch')
            await chart.scrollIntoViewIfNeeded()
            await waitUntil(async() => {
              const labels = await readTimeAxisTexts(page)
              if (range === '1h') return labels.some((text) => /^11:\d{2}$/.test(text))
              // A week and a month both paint December dates. An early-December
              // tick distinguishes the new monthly frame from the previous week.
              const days = labels.filter((text) => /^(?:2026-)?12-\d{2}$/.test(text)).map((text) => Number(text.slice(-2)))
              return days.length > 0 && !labels.some((text) => /^\d{2}:\d{2}/.test(text))
                && (range === '720h' ? Math.min(...days) < 25 : Math.min(...days) >= 25)
            }, `${route}/${range}: labels did not match the visible time granularity`)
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
            assert.equal(requests.length, expectedRequests, 'Resizing must not refetch or reset the selected range')
          }
        }
        await page.setViewportSize({ width: 1280, height: 900 })
        await chart.scrollIntoViewIfNeeded()
        await setSidebarCollapsed(true, 'zh-CN')
        await assertTimeAxisLayout(page, `${route}/collapsed sidebar`)
        const box = await chart.locator('canvas').boundingBox()
        await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2)
        await chart.getByText(/2026-12-\d{2} \d{2}:\d{2}:\d{2} UTC\+08:00/).waitFor()
        await assertSingleTrendBatch(page, requests, expectedRequests, 'Sidebar and language changes must not refetch')
        assert.deepEqual(errors, [])
      })
    })
  }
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
    { name: 'hour-narrow', now: '2026-10-07T12:00:00Z', width: 375 },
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
