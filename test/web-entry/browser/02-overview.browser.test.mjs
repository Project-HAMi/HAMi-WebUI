import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { donutSliceColors } from '../../../packages/web/src/metrics/vendor-colors.mjs'

import { createBrowserSuite } from './support/harness.mjs'
import { makePhysicalInventory } from './support/fixtures.mjs'
import {
  basePath,
  captureTrendScreenshot,
  createGate,
  deepRoute,
  findDonutSlicePoint,
  measureDonutOuterRadii,
  selectTrendRange,
  settleTimerWindow,
  trackMonitorRequests,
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
      const header = page.locator(section + ' .home-block-header')
      const all = header.getByRole('link', { name: label, exact: true })
      await all.waitFor()
      assert.equal(await all.innerText(), 'All')
      assert.equal(await all.getAttribute('href'), basePath + 'accelerators')
      await all.click()
      await page.waitForURL(url => url.pathname + url.search === basePath + 'accelerators')
      await page.goBack({ waitUntil: 'domcontentloaded' })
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
      await all.click()
      await page.waitForURL(url => url.pathname + url.search === basePath + suffix)
      await page.goBack({ waitUntil: 'domcontentloaded' })
    }
    const model = page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true })
    await model.click()
    await page.waitForURL(url => url.pathname === basePath + 'accelerators' &&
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
      utilizationRatio: 0, memoryUsageRatio: i === 0 ? null : 0.5
    }))
    await page.route('**/api/v1/overview/inventory', route => route.fulfill({ json: makePhysicalInventory([node], devices) }))
    await page.route('**/api/v1/devices', route => {
      lists++
      return route.fulfill({ json: { list: devices.map(d => ({
        nodeName: node.name, nodeUid: node.uid, uuid: d.deviceId, vendor: d.provider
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
  })
})

test('overview retains keyboard focus when a refresh removes a reading or an incident', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const nodes = ['worker-a', 'worker-b'].map(name => ({ name, uid: name + '-uid', ready: true, schedulable: true }))
    const devices = nodes.map((node, i) => ({
      node: node.name, provider: 'NVIDIA', deviceId: 'gpu-' + i, model: 'A100',
      healthy: false, utilizationRatio: i === 0 ? 0.25 : 0.75, memoryUsageRatio: 0.42,
    }))
    const inventoryPath = '**/api/v1/overview/inventory'
    await page.route(inventoryPath, route => route.fulfill({ json: makePhysicalInventory(nodes, devices) }))
    async function refresh() {
      await Promise.all([
        page.waitForResponse(inventoryPath),
        page.evaluate(() => document.dispatchEvent(new Event('visibilitychange'))),
      ])
    }
    const focused = locator => locator.evaluate(el => el === document.activeElement)
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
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
    await page.route('**/api/v1/devices', async route => {
      legacyReads++
      if (pendingLookup) await pendingLookup.promise
      await route.fulfill({ json: { code: 0, list: [{ uuid: gpu.deviceId, vendor: gpu.provider, nodeName: node.name, nodeUid: node.uid }] } })
    })
    async function nextSnapshot(next) {
      reply = next
      await Promise.all([page.waitForResponse(inventoryPath), page.clock.fastForward(30_000)])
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
      await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
      assert.equal(await dialog.count(), 0)
      assert.equal(legacyReads, priorReads, 'Checking healthy status must not fetch device details')
    }

    try {
      await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
      await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
      await checkStatic('Loading status')
      initialResponse.release()
      await checkStatic('Status unavailable')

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
      await trigger.getByText('1 node with issues', { exact: true }).waitFor()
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
      pendingLookup = createGate()
      const refreshing = page.waitForRequest('**/api/v1/devices')
      const lookupDone = page.waitForResponse('**/api/v1/devices')
      await page.clock.fastForward(30_000)
      await refreshing
      assert.ok(await deviceLink.isVisible(), 'A pending lookup must preserve the link for the same device')
      pendingLookup.release()
      await lookupDone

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
      await healthy.waitFor({ state: 'detached' })
      assert.ok(await header.evaluate(el => el.contains(document.activeElement)), 'Retain focus at the title when the trigger disappears')

      reply = snapshot([node], [gpu])
      await page.context().addCookies([{ name: 'language', value: 'zh', url: target }])
      await page.reload({ waitUntil: 'domcontentloaded' })
      await checkHealthy('未发现节点与设备异常')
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
    let reply = 'empty'
    const row = workloadGroupFixture({ uid: 'dep-1', name: 'worker' })
    const respond = (route) => {
      if (reply === 'failed') return route.fulfill({ status: 500, json: { code: 500, message: 'injected failure' } })
      if (reply === 'empty') return route.fulfill({ json: { code: 0, items: [], total: 0, statusCounts: {} } })
      if (reply === 'no total') return route.fulfill({ json: { code: 0, items: [row] } })
      if (reply === 'bare') {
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
      }
      // One row on the page, while the list counts 68 across all pages.
      return route.fulfill({
        json: { code: 0, items: [row], total: 68, statusCounts: { all: 68, pending: 6, success: 60, abnormal: 2 } },
      })
    }
    await page.route(workloadListPattern, (route) => {
      containerRequests += 1
      return route.continue()
    })
    await page.route('**/api/vgpu/v1/containers**', (route) => {
      legacyContainerRequests += 1
      const items = Array.from({ length: 62 }, (_, index) => ({ name: `worker-${index}`, podUid: `pod-${index}`, namespace: 'default' }))
      return route.fulfill({ json: { code: 0, items, total: items.length } })
    })
    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      if (!url.searchParams.get('sort')) {
        workloadQueries.push(Object.fromEntries(url.searchParams))
      }
      return respond(route)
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
    assert.equal(await cardCount(), '0', 'An empty list is a real zero')

    reply = 'no total'
    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.reload({ waitUntil: 'domcontentloaded' }),
    ])
    assert.equal(await cardCount(), '—', 'A reply without a total must not read as a number')

    reply = 'bare'
    containerRequests = 0
    legacyContainerRequests = 0
    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.reload({ waitUntil: 'domcontentloaded' }),
    ])
    await page.locator('.home-inventory').waitFor()
    assert.equal(await cardCount(), '3', 'Overview Workloads tab must render bare /api/v1/workloads total')
    await settleTimerWindow(page)
    assert.equal(containerRequests, 0, 'Overview must not query /api/v1/containers for workload count')
    assert.equal(legacyContainerRequests, 0, 'Overview must not query /api/vgpu/v1/containers for workload count')

    reply = 'counted'
    workloadQueries.length = 0
    containerRequests = 0
    legacyContainerRequests = 0
    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.reload({ waitUntil: 'domcontentloaded' }),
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
    assert.match(await listTotal.textContent(), /\b68\b/, 'The list behind the card counts the same total')

    reply = 'failed'
    await Promise.all([
      waitOverviewWorkloadSummary(),
      page.goBack({ waitUntil: 'domcontentloaded' }),
    ])
    await page.waitForURL((url) => url.pathname.endsWith('/overview'))
    assert.equal(await cardCount(), '—', 'A failed total must not read as a number')
  })
})

test('overview loading regions keep page containers while data arrives', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const locale of ['en-US', 'zh-CN']) {
    await t.test(locale, async() => {
      await suite.withPage({ locale, viewport: { width: 1280, height: 1000 } }, async(page) => {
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
        try {
          await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
          await page.locator('.card-type-skeleton').waitFor()
          const modelCard = await page.locator('.model-summary').elementHandle()
          assert.equal(await page.locator('[role="tab"][aria-busy="true"]').count(), 3)
          await page.getByRole('tabpanel').locator('.resource-statuses--loading').waitFor()
          const pending = []
          for (const width of [1280, 1366, 1440, 1920, 600]) {
            await page.setViewportSize({ width, height: 1000 })
            await waitForChartGeometry(page)
            pending.push({ width, ...await measure() })
            if (width === 1280) await captureTrendScreenshot(page, `skeleton-overview-${locale}-1280`)
          }
          gate.release()
          await page.locator('.model-distribution').getByRole('link', { name: 'NVIDIA', exact: true }).waitFor()
          assert.ok(await modelCard.evaluate(card => card.isConnected), 'The model card container must survive its loading state')
          await page.locator('.gpu-distribution .distribution-group').first().waitFor()
          const ready = []
          for (const width of [1280, 1366, 1440, 1920, 600]) {
            await page.setViewportSize({ width, height: 1000 })
            await waitForChartGeometry(page)
            ready.push({ width, ...await measure() })
            if (width === 1280) await captureTrendScreenshot(page, `ready-overview-${locale}-1280`)
          }
          t.diagnostic(JSON.stringify({ locale, pending, ready }))
          assert.ok(ready.every((state) => state.chart.every((height) => height === 250)))
          for (const [index, state] of ready.entries()) {
            assert.equal(state.resources, pending[index].resources, 'Resource tabs must reserve their height while loading')
          }
        } finally {
          gate.release()
        }
      })
    })
  }
})

test('overview gauges share the initial trend time and advance together on a visible or manual refresh', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'UTC' }, async(page) => {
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
    assert.deepEqual(legacyMonitorRequests, [], 'Overview must not emit legacy monitor queries')
  })
})

test('overview model distribution donut scales across 1, 3, and 8 models with drill-down, partial coverage, and responsive layouts', { timeout: 60_000 }, async() => {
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
        }))
      )
      return makePhysicalInventory([node], devices, { deviceComplete: complete })
    }

    let currentInventory = buildInventory([['NVIDIA-A100-SXM4-80GB', 'NVIDIA', 8]])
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

    // 1. Single-model cluster: clean ring, centered total & singular model label, exact link & title.
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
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
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '14' }).waitFor()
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
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '14' }).waitFor()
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
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '32' }).waitFor()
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
        await waitForSidebar(page)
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
        await waitForSidebar(page)
      }
    }

    // 4. Single-model cluster at 390x900 expanded sidebar keeps model name readable (> 50px, never crushed to 0px).
    currentInventory = buildInventory([['Ascend310P', 'Ascend', 8]])
    await page.setViewportSize({ width: 390, height: 900 })
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__name', { hasText: 'Ascend310P' }).waitFor()
    await waitForSidebar(page)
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
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.model-dist__center-main', { hasText: '4' }).waitFor()
    assert.equal((await page.locator('.model-dist__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), '未知型号')
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    assert.equal((await page.locator('.model-dist__center-sub').textContent()).trim(), 'Unknown model')
  })
})
