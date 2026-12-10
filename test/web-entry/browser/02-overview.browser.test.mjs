import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import { makePhysicalInventory } from './support/fixtures.mjs'
import {
  basePath,
  captureTrendScreenshot,
  createGate,
  deepRoute,
  findDonutSlicePoint,
  selectTrendRange,
  settleTimerWindow,
  trackTrendRequests,
  waitForCanvasSettled,
  waitForChartGeometry,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('overview links GPU sections to the default accelerator list and model rows to a filtered list', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    for (const [section, label] of [
      ['.home-gpu-metrics', 'View all GPU resources'],
      ['.model-summary', 'View all GPUs across models'],
    ]) {
      const all = page.locator(section + ' .home-block-header').getByRole('link', { name: label, exact: true })
      await all.waitFor()
      assert.equal(await all.innerText(), 'All')
      assert.equal(await all.getAttribute('href'), basePath + 'accelerators')
    }
    for (const [resource, suffix, label] of [
      ['nodes', 'nodes', 'View all nodes'],
      ['gpus', 'accelerators', 'View all GPUs'],
      ['workloads', 'workloads', 'View all workloads'],
    ]) {
      await page.locator(`[role="tab"][id$="-${resource}"]`).click()
      const all = page.getByRole('tabpanel').getByRole('link', { name: label, exact: true })
      await all.waitFor()
      assert.equal(await all.innerText(), 'All')
      assert.equal(await all.getAttribute('href'), basePath + suffix)
    }
    // Verify real navigation on one All link and one model row link.
    await page.getByRole('tabpanel').getByRole('link', { name: 'View all workloads', exact: true }).click()
    await page.waitForURL((url) => url.pathname + url.search === basePath + 'workloads')
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true }).click()
    await page.waitForURL((url) => url.pathname === basePath + 'accelerators' &&
      !url.searchParams.has('scope') && url.searchParams.get('type') === 'NVIDIA')
  })
})

test('overview details fetch verified device links on demand and keep missing readings separate', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    let lists = 0
    const node = { name: 'training-prod-h100-sxm5-80gb-us-central1-a-worker-00000001', uid: 'worker-uid', ready: true, schedulable: true, physicalDevices: 8 }
    const devices = Array.from({ length: 8 }, (_, i) => ({
      node: node.name, provider: 'NVIDIA', deviceId: `gpu-${i}`, model: 'A100', healthy: i > 0,
      utilizationRatio: 0, memoryUsageRatio: i === 0 ? null : 0.5,
    }))
    const inventoryRoute = '**/api/v1/overview/inventory'
    await page.route(inventoryRoute, () => {})
    await page.route(inventoryRoute, (route) => route.fulfill({ json: makePhysicalInventory([node], devices) }), { times: 1 })
    await page.route((url) => url.pathname.endsWith('/api/v1/devices'), (route) => {
      lists++
      return route.fulfill({ json: { list: devices.map((d) => ({
        nodeName: node.name, nodeUid: node.uid, uuid: d.deviceId, vendor: d.provider,
      })) } })
    })
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    const distribution = page.locator('.gpu-distribution')
    const compute = distribution.locator('.metric-cell').first()
    const memory = distribution.locator('.metric-cell').nth(1)
    await compute.locator('.dot-chart button').first().waitFor()
    await memory.getByText(/1 GPU without data/).waitFor()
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
    assert.equal(lists, 1, 'Reopening details for the same inventory snapshot must reuse cached device links')
    assert.match(await issues.innerText(), /1.*GPU/i)
    await page.keyboard.press('Escape')
    await issues.waitFor({ state: 'hidden' })
    await trigger.click()
    await issues.getByRole('link', { name: node.name, exact: true }).waitFor()
    assert.ok(await issues.evaluate((el) => el === document.activeElement), 'Reopening during dismissal must restore the dialog and focus')
    await issues.getByRole('link', { name: node.name, exact: true }).hover()
    const hint = page.getByRole('tooltip').filter({ hasText: node.name })
    await hint.waitFor()
    await waitUntil(() => hint.evaluate((el) => {
      const box = el.getBoundingClientRect()
      return box.left >= 0 && box.right <= innerWidth &&
        box.top >= 0 && box.bottom <= innerHeight &&
        el.contains(document.elementFromPoint(box.right - 6, box.bottom - 6))
    }), 'The full name must be visible above the dialog and fit the narrow viewport')
  })
})

test('overview retains keyboard focus when a refresh removes a reading or an incident', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const nodes = ['worker-a', 'worker-b'].map((name) => ({ name, uid: name + '-uid', ready: true, schedulable: true }))
    const devices = nodes.map((node, i) => ({
      node: node.name, provider: 'NVIDIA', deviceId: 'gpu-' + i, model: 'A100',
      healthy: false, utilizationRatio: i === 0 ? 0.25 : 0.75, memoryUsageRatio: 0.42,
    }))
    const inventoryPath = '**/api/v1/overview/inventory'
    await page.route(inventoryPath, (route) => route.fulfill({ json: makePhysicalInventory(nodes, devices) }))
    async function refresh() {
      await Promise.all([
        page.waitForResponse(inventoryPath),
        page.evaluate(() => document.dispatchEvent(new Event('visibilitychange'))),
      ])
    }
    const focused = (locator) => locator.evaluate((el) => el === document.activeElement)
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    const compute = page.locator('.metric-cell').first()
    const reading = (percent) => compute.getByRole('button', { name: new RegExp(percent + '%') })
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
    const nodeLink = (name) => dialog.getByRole('link', { name, exact: true })
    await nodeLink('worker-a').focus()
    devices[0].healthy = true
    await refresh()
    await nodeLink('worker-a').waitFor({ state: 'detached' })
    assert.ok(await focused(nodeLink('worker-b')), 'Continue at the remaining incident')
    await page.keyboard.press('Escape')
    assert.ok(await focused(trigger))
  })
})

test('overview issue status opens details only for unhealthy devices or unready nodes', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const header = page.locator('.home-page-title')
    const trigger = header.getByRole('button')
    const healthy = header.locator('.issues-healthy')
    const dialog = page.getByRole('dialog')
    const inventoryPath = '**/api/v1/overview/inventory'
    const initialResponse = createGate()
    const node = { name: 'worker', uid: 'worker-uid', ready: true, schedulable: true }
    const gpu = { node: node.name, provider: 'NVIDIA', deviceId: 'gpu-1', model: 'A100', healthy: true }
    const snapshot = (nodes, devices, nodeComplete = true, deviceComplete = true) =>
      makePhysicalInventory(nodes, devices, { nodeComplete, deviceComplete })
    let reply = null
    let legacyReads = 0
    let pendingLookup
    await page.route(inventoryPath, async(route) => {
      await initialResponse.promise
      await route.fulfill(reply ? { json: reply } : { status: 503, json: {} })
    })
    await page.route('**/api/v1/devices', async(route) => {
      legacyReads++
      if (pendingLookup) await pendingLookup.promise
      await route.fulfill({ json: { code: 0, list: [{ uuid: gpu.deviceId, vendor: gpu.provider, nodeName: node.name, nodeUid: node.uid }] } })
    })
    async function nextSnapshot(next) {
      reply = next
      await Promise.all([page.waitForResponse(inventoryPath), page.clock.fastForward(30_000)])
    }
    const isFocused = (locator) => locator.evaluate((el) => el === document.activeElement)

    try {
      await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
      await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
      await header.getByText('Loading status', { exact: true }).waitFor()
      initialResponse.release()
      await header.getByText('Status unavailable', { exact: true }).waitFor()
      assert.equal(await trigger.count(), 0)

      // Incomplete inventory without faults stays healthy without fetching /api/v1/devices.
      await nextSnapshot(snapshot([node], [gpu], false, true))
      await healthy.waitFor()
      await healthy.focus()
      await healthy.click()
      assert.equal(await dialog.count(), 0)
      assert.equal(legacyReads, 0, 'Checking healthy status must not fetch device details')

      // Transition to real incident transfers focus to trigger, keeps sticky header on scroll, and loads device links lazily.
      await nextSnapshot(snapshot([{ ...node, ready: false, schedulable: false }], [
        { ...gpu, healthy: false }, { ...gpu, deviceId: 'gpu-2', healthy: false },
      ], true, false))
      await trigger.getByText('1 node with issues', { exact: true }).waitFor()
      assert.equal(legacyReads, 0)
      assert.ok(await isFocused(trigger), 'Transfer focus from the healthy indicator to the incident trigger')
      const main = page.locator('.content-body')
      const headerY = (await header.boundingBox()).y
      await main.evaluate((el) => { el.scrollTop = 240 })
      assert.equal((await header.boundingBox()).y, headerY)

      await trigger.click()
      await dialog.waitFor()
      assert.match(await dialog.innerText(), /2 unhealthy GPUs/)
      await waitUntil(() => legacyReads > 0, 'Opening issue details should resolve device links')
      await dialog.locator('.issue-disclosure').click()
      const deviceLink = dialog.getByRole('link', { name: gpu.deviceId, exact: true })
      await deviceLink.waitFor()
      pendingLookup = createGate()
      const refreshing = page.waitForRequest('**/api/v1/devices')
      const lookupDone = page.waitForResponse('**/api/v1/devices')
      await page.clock.fastForward(30_000)
      await refreshing
      assert.ok(await deviceLink.isVisible(), 'A pending lookup must preserve the link for the same device')
      pendingLookup.release()
      await lookupDone

      // Recovery closes obsolete dialog and returns focus; paused scheduling alone stays healthy.
      await nextSnapshot(snapshot([{ ...node, schedulable: false }], [gpu]))
      await dialog.waitFor({ state: 'hidden' })
      assert.ok(await isFocused(healthy), 'Return focus from the recovered incident to the healthy indicator')
      assert.equal(await page.getByRole('link', { name: 'Temporarily Unschedulable: 1', exact: true }).count(), 1,
        'Paused scheduling remains in the node summary, without becoming an incident')
    } finally {
      pendingLookup?.release()
      initialResponse.release()
    }
  })
})

test('overview workload count aligns to /api/v1/workloads summary and matches the workload list total', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    await page.clock.install()
    const workloadQueries = []
    let containerRequests = 0
    let legacyContainerRequests = 0
    let reply = 'counted'
    const row = workloadGroupFixture({ uid: 'dep-1', name: 'worker' })
    await page.route(workloadListPattern, (route) => {
      containerRequests += 1
      return route.continue()
    })
    await page.route('**/api/vgpu/v1/containers**', (route) => {
      legacyContainerRequests += 1
      return route.fulfill({ json: { code: 0, items: [], total: 0 } })
    })
    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      if (!url.searchParams.get('sort')) {
        workloadQueries.push(Object.fromEntries(url.searchParams))
      }
      if (reply === 'failed') return route.fulfill({ status: 500, json: { code: 500, message: 'injected failure' } })
      return route.fulfill({
        json: { code: 0, items: [row], total: 68, statusCounts: { all: 68, pending: 6, success: 60, abnormal: 2 } },
      })
    })
    const workloadTab = page.locator('[role="tab"][id$="-workloads"]')
    const cardCount = async() => {
      const count = workloadTab.locator('.resource-tab__count')
      await count.waitFor()
      return (await count.innerText()).trim()
    }
    const waitOverviewWorkloadSummary = () => page.waitForResponse((response) => {
      const parsed = new URL(response.url())
      return workloadGroupListPattern.test(parsed.pathname) && !parsed.searchParams.get('sort')
    })

    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.goto(`${target}${basePath}overview`, { waitUntil: 'domcontentloaded' }),
    ])
    assert.equal(await cardCount(), '68')
    await settleTimerWindow(page)
    assert.deepEqual(workloadQueries, [{ page: '1', page_size: '1' }])
    assert.equal(containerRequests, 0, 'The overview must not read /api/v1/containers')
    assert.equal(legacyContainerRequests, 0, 'The overview must not read the legacy container endpoint')

    await workloadTab.click()
    const panel = page.getByRole('tabpanel')
    assert.deepEqual(await panel.locator('.resource-status__count').allTextContents(), ['60', '2', '6'])
    await panel.getByRole('link', { name: 'View all workloads', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads'))
    const listTotal = page.locator('.table-plus-pagination-total')
    await listTotal.waitFor()
    await waitUntil(async() => /\b68\b/.test(await listTotal.textContent()), 'The workload list behind the card counts the same total')

    reply = 'failed'
    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.goBack({ waitUntil: 'domcontentloaded' }),
    ])
    await page.waitForURL((url) => url.pathname.endsWith('/overview'))
    assert.equal(await cardCount(), '—', 'A failed total must not read as a number')
  })
})

test('overview loading regions keep page containers while data arrives', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 1000 } }, async(page) => {
    const gate = createGate()
    await page.route(/\/api\/v1\/(?:overview\/inventory|workloads)(?:\?|$)/, async(route) => {
      const response = await route.fetch()
      await gate.promise
      await route.fulfill({ response })
    })
    const measure = () => page.evaluate(() => {
      const height = (selector) => document.querySelector(selector)?.getBoundingClientRect().height
      return {
        resources: height('.resource-tabs'),
        chart: [...document.querySelectorAll('.metric-chart__body')].map((element) => element.getBoundingClientRect().height),
      }
    })
    const widths = [1280, 600]
    try {
      await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.card-type-skeleton').waitFor()
      const modelCard = await page.locator('.model-summary').elementHandle()
      assert.equal(await page.locator('[role="tab"][aria-busy="true"]').count(), 3)
      await page.getByRole('tabpanel').locator('.resource-statuses--loading').waitFor()
      const pending = []
      for (const width of widths) {
        await page.setViewportSize({ width, height: 1000 })
        await waitForChartGeometry(page)
        pending.push({ width, ...await measure() })
        if (width === 1280) await captureTrendScreenshot(page, 'skeleton-overview-en-US-1280')
      }
      gate.release()
      await page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true }).waitFor()
      assert.ok(await modelCard.evaluate((card) => card.isConnected), 'The model card container must survive its loading state')
      await page.locator('.gpu-distribution .distribution-group').first().waitFor()
      const ready = []
      for (const width of widths) {
        await page.setViewportSize({ width, height: 1000 })
        await waitForChartGeometry(page)
        ready.push({ width, ...await measure() })
        if (width === 1280) await captureTrendScreenshot(page, 'ready-overview-en-US-1280')
      }
      assert.ok(ready.every((state) => state.chart.length > 0 && state.chart.every((height) => height === 250)))
      for (const [index, state] of ready.entries()) {
        assert.deepEqual(state.chart, pending[index].chart, 'Charts must reserve their height while loading')
        assert.equal(state.resources, pending[index].resources, 'Resource tabs must reserve their height while loading')
      }
    } finally {
      gate.release()
    }
  })
})

test('overview gauges share the initial trend time and advance together on a visible or manual refresh', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'UTC' }, async(page) => {
    const trendRequests = trackTrendRequests(page)
    const inventoryReads = []
    page.on('request', (request) => {
      const path = new URL(request.url()).pathname
      if (/\/v1\/(?:overview\/inventory|nodes|gpus|summary|device-models|containers|workloads)$/.test(path)) {
        inventoryReads.push(path.replace(basePath, '/'))
      }
    })
    const snapshotInventoryReads = ['/api/v1/overview/inventory', '/api/v1/workloads'].sort()
    const assertInventoryRounds = (count) => assert.deepEqual(
      inventoryReads.slice().sort(), Array.from({ length: count }, () => snapshotInventoryReads).flat().sort(),
      'Each live snapshot must read compact inventory once and the workload group total once',
    )
    const waitForTrendsResponse = () => page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/api/v1/telemetry/trends'))
    const waitForInventoryResponses = () => Promise.all([
      page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/api/v1/overview/inventory')),
      page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/api/v1/workloads')),
    ])

    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    await Promise.all([
      waitForInventoryResponses(),
      waitForTrendsResponse(),
      page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' }),
    ])
    await page.locator('.home-bottom-trend-row .echarts canvas').first().waitFor()
    await waitUntil(async() => await page.locator('[role="tab"][aria-busy="true"]').count() === 0, 'Initial resource snapshots did not settle before polling clock advance')
    assertInventoryRounds(1)
    await waitUntil(() => trendRequests.length === 1, 'Missing initial overview telemetry trends')
    const firstEnd = trendRequests[0].range.end
    assert.equal(trendRequests[0].scope, 'cluster')
    assert.ok(Number.isFinite(Date.parse(firstEnd)))
    await Promise.all([
      waitForInventoryResponses(),
      page.clock.fastForward(30_000),
    ])
    await waitUntil(() => inventoryReads.length === 4, 'Missing 30s live inventory refresh')
    assertInventoryRounds(2)
    await Promise.all([
      waitForInventoryResponses(),
      waitForTrendsResponse(),
      page.getByRole('button', { name: 'Refresh trends', exact: true }).click(),
    ])
    await waitUntil(() => trendRequests.length === 2, 'Missing manual overview trends refresh')
    await waitUntil(() => inventoryReads.length === 6, 'Missing manual inventory refresh')
    const manualEnd = trendRequests[1].range.end
    assert.ok(Date.parse(manualEnd) > Date.parse(firstEnd))
    assertInventoryRounds(3)

    await selectTrendRange(page, 'custom')
    const start = page.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = page.getByRole('textbox', { name: 'End Time', exact: true })
    await start.click()
    await start.fill('2026-10-03 10:12:34')
    await end.click()
    await end.fill('2026-10-06 11:23:45')
    await Promise.all([
      waitForTrendsResponse(),
      end.press('Enter'),
    ])
    await Promise.all([
      waitForTrendsResponse(),
      page.getByRole('button', { name: 'Refresh trends', exact: true }).click(),
    ])
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
    assert.equal(trendRequests.at(-1).range.end, '2026-10-06T11:23:45Z')
    assertInventoryRounds(3)
  })
})

test('overview model distribution donut supports row and slice drill-down, non-link unknown, and responsive layouts', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } }, async(page) => {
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
        })),
      )
      return makePhysicalInventory([node], devices, { deviceComplete: complete })
    }

    let currentInventory = buildInventory([
      ['NVIDIA-H100-SXM5-80GB', 'NVIDIA', 8],
      ['Ascend910B3', 'Ascend', 4],
      ['MXC500', 'Metax', 2],
    ])
    await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: currentInventory }))

    const waitForDonutSettled = async() => {
      const canvas = page.locator('.model-dist__canvas canvas').first()
      await canvas.waitFor()
      await waitForCanvasSettled(canvas, 'Overview model donut animation did not settle')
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
        distOverflowX: dist.scrollWidth > dist.clientWidth + 1,
        chartWidth: Math.round(chartRect.width),
        chartClippedInBody: chartRect.top < bodyRect.top - 1 || chartRect.bottom > bodyRect.bottom + 1 ||
          chartRect.left < bodyRect.left - 1 || chartRect.right > bodyRect.right + 1,
        chartBottom: Math.round(chartRect.bottom),
        listTop: Math.round(listRect.top),
        listScrollable: list.scrollHeight > list.clientHeight + 1,
        listOverflowX: list.scrollWidth > list.clientWidth + 1,
        docOverflowX: document.documentElement.scrollWidth > window.innerWidth + 1,
      }
    })

    // 1. Three-model cluster: row hover dimming, row value drill-down, and painted slice drill-down with matching colors.
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '14' }).waitFor()
    await waitForDonutSettled()
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '3 models')
    await page.locator('.model-dist__row').first().hover()
    assert.ok((await page.locator('.model-dist__row').first().getAttribute('class')).includes('is-hovered'))
    assert.ok((await page.locator('.model-dist__row').nth(1).getAttribute('class')).includes('is-dimmed'))
    await page.mouse.move(4, 4)
    await waitUntil(async() => !(await page.locator('.model-dist__row').first().getAttribute('class')).includes('is-hovered'))

    await page.locator('.model-dist__row').nth(1).locator('.model-dist__value').click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')

    await page.mouse.move(4, 4)
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '14' }).waitFor()
    const backCanvas = await waitForDonutSettled()
    const overviewThreeColors = await page.locator('.model-dist__row').evaluateAll((rows) =>
      Object.fromEntries(rows.map((row) => [
        row.querySelector('.model-name').textContent.trim(),
        getComputedStyle(row.querySelector('.model-dist__swatch')).backgroundColor,
      ])),
    )
    const targetRgb = overviewThreeColors['NVIDIA-H100-SXM5-80GB'].match(/\d+/g).map(Number)
    const nvidiaSlicePt = await findDonutSlicePoint(backCanvas, targetRgb)
    assert.ok(nvidiaSlicePt, 'Expected painted first slice matching NVIDIA vendor color on overview donut canvas')
    await page.mouse.click(nvidiaSlicePt.x, nvidiaSlicePt.y)
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'NVIDIA-H100-SXM5-80GB')
    await page.locator('.nodeCard-legend li').nth(2).waitFor()
    const acceleratorLegendColors = await page.locator('.nodeCard-legend li').evaluateAll((items) =>
      Object.fromEntries(items.map((item) => [
        item.querySelector('.legend-name').textContent.trim(),
        getComputedStyle(item.querySelector('.color-box')).backgroundColor,
      ])),
    )
    assert.deepEqual(overviewThreeColors, acceleratorLegendColors, 'Overview and Accelerators model donuts must share identical vendor colors')

    // 2. Eight-model cluster (7 named + 1 unknown): scrollable list, non-link unknown, and responsive breakpoints (1440/720/390).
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
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '32' }).waitFor()
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '7 models')
    assert.equal(await page.locator('.model-dist__row').count(), 8)
    assert.doesNotMatch(await page.locator('.model-distribution').textContent(), /partial|incomplete/i)

    const unknownRow = page.locator('.model-dist__row', { hasText: 'Unknown model' })
    assert.equal(await unknownRow.locator('a').count(), 0, 'Unknown model must not render a link')
    await unknownRow.scrollIntoViewIfNeeded()
    await unknownRow.click()
    await delay(80)
    assert.equal(new URL(page.url()).pathname, deepRoute, 'Clicking unknown model must not navigate away')

    for (const [label, width, height, collapseSidebar, expectDesktopMatch, expectStacked] of [
      ['1440 expanded', 1440, 900, false, true, false],
      ['720 expanded', 720, 800, false, false, false],
      ['390 collapsed', 390, 800, true, false, true],
    ]) {
      if (collapseSidebar) {
        await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
      }
      await page.setViewportSize({ width, height })
      await waitForSidebar(page)
      const m = await measureModelCard()
      assert.equal(m.distOverflowX, false, `${label}: ${JSON.stringify(m)}`)
      assert.equal(m.listOverflowX, false, `${label}: ${JSON.stringify(m)}`)
      assert.equal(m.docOverflowX, false, `${label}: ${JSON.stringify(m)}`)
      assert.equal(m.listScrollable, true, `${label}: ${JSON.stringify(m)}`)
      if (expectDesktopMatch) {
        assert.ok(Math.abs(m.cardHeight - m.resourceHeight) <= 2, `${label}: ${JSON.stringify(m)}`)
        assert.equal(m.chartClippedInBody, false, `${label}: ${JSON.stringify(m)}`)
        assert.equal(m.chartWidth, 164, `${label}: ${JSON.stringify(m)}`)
      } else if (expectStacked) {
        assert.ok(m.listTop >= m.chartBottom - 1, `${label}: ${JSON.stringify(m)}`)
      } else {
        assert.equal(m.chartWidth, 136, `${label}: ${JSON.stringify(m)}`)
      }
    }

    // 3. Single-model cluster at 390x900 expanded sidebar keeps model name readable (> 50px).
    await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
    await waitForSidebar(page)
    currentInventory = buildInventory([['Ascend310P', 'Ascend', 8]])
    await page.setViewportSize({ width: 390, height: 900 })
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__name', { hasText: 'Ascend310P' }).waitFor()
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
    assert.equal(narrowSingle.metricsBelowName, true, JSON.stringify(narrowSingle))
    assert.equal(narrowSingle.docOverflowX, false, JSON.stringify(narrowSingle))
  })
})
