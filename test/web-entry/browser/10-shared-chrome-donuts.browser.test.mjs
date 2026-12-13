import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import { makeNode, makeWorkloadListResponse } from './support/fixtures.mjs'
import {
  assertNoHorizontalOverflow,
  basePath,
  captureTrendScreenshot,
  createGate,
  findDonutSlicePoint,
  listFixture,
  longImageReference,
  measureDonutOuterRadii,
  physicalFixture,
  routePhysicalFixture,
  trackTrendRequests,
  waitForCanvasSettled,
  waitForChartGeometry,
  waitForChartPaint,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('dense identity views keep long-image tooltips, narrow +1 focus/Escape, and responsive node icons readable', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    const assertIconGeometry = async(selector, outerSize) => {
      const boxes = await page.locator(selector).evaluateAll((elements) =>
        elements.map((element) => {
          const outer = element.getBoundingClientRect()
          return [outer.width, outer.height]
        }),
      )
      assert.ok(boxes.length > 0, `No icons matched ${selector}`)
      for (const box of boxes) assert.deepEqual(box, outerSize)
    }

    // Long image reference clips with ellipsis and exposes capped tooltip without page overflow.
    await page.goto(`${target}${basePath}workloads/pod-long-image/containers/long-image-worker`, { waitUntil: 'domcontentloaded' })
    const imageReference = page.locator('.summary-item-image .ellipsis-text')
    await imageReference.waitFor()
    assert.equal((await imageReference.textContent()).trim(), longImageReference)
    assert.equal(await imageReference.evaluate((el) => el.scrollWidth > el.clientWidth && getComputedStyle(el).textOverflow === 'ellipsis'), true)
    await imageReference.hover()
    const imageTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip').filter({ hasText: longImageReference }).last()
    await imageTooltip.waitFor({ state: 'visible' })
    assert.ok((await imageTooltip.boundingBox()).width <= 320)
    await assertNoHorizontalOverflow(page)

    // Multi-image +1 focus/Escape tooltip fits inside 300px viewport.
    await page.goto(`${target}${basePath}workloads/pod-multi-image/containers/multi-image-worker`, { waitUntil: 'domcontentloaded' })
    const multiImageReference = page.locator('.summary-item-image .image-reference')
    await multiImageReference.waitFor()
    assert.equal((await multiImageReference.textContent()).trim(), 'example.invalid/worker:latest +1')
    await page.setViewportSize({ width: 300, height: 900 })
    await multiImageReference.focus()
    const multiImageTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'example.invalid/sidecar:latest' }).last()
    await multiImageTooltip.waitFor({ state: 'visible' })
    assert.ok((await multiImageTooltip.boundingBox()).width <= 268)
    await multiImageReference.press('Escape')
    await multiImageTooltip.waitFor({ state: 'hidden' })

    // Node detail resource card icons follow container width: 32px at 1280px, 40px at 1600px.
    await page.setViewportSize({ width: 1280, height: 900 })
    await page.goto(`${target}${basePath}nodes/node-readability?nodeName=node-readability`, { waitUntil: 'domcontentloaded' })
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    const resourcePanelWidth = () => page.locator('.node-workload-panel').evaluate((el) => el.clientWidth)
    const compactWidth = await resourcePanelWidth()
    await assertIconGeometry('.resource-card-icon', [32, 32])
    await page.setViewportSize({ width: 1600, height: 900 })
    await waitUntil(async() => (await resourcePanelWidth()) > compactWidth + 100)
    await assertIconGeometry('.resource-card-icon', [40, 40])
    await assertNoHorizontalOverflow(page)
  })
})

test('compact Top5 switches work via keyboard without refetching and stay anchored across Abnormal table filtering', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    const rowValues = [[7, 31, 18], [42, 9, 26], [14, 6, 21], [1, 33, 12]]
    const physicalCards = [0, 1, 2].map((i) => ({
      uuid: `device_uuid-${i}`, nodeName: 'worker', nodeUid: 'uid', vendor: 'NVIDIA', type: 'A100', health: i !== 1,
      coreUsed: rowValues[0][i], coreTotal: 100, utilizationRatio: rowValues[1][i] / 100,
      memoryUsed: rowValues[2][i], memoryTotal: 100, memoryUsageRatio: rowValues[3][i] / 100,
    }))
    await routePhysicalFixture(page, physicalCards)
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: physicalCards } }))

    let apiCalls = 0
    page.on('request', (request) => {
      if (request.url().includes('/api/v1/')) apiCalls += 1
    })

    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    const cards = page.locator('.home-block').filter({ has: page.locator('.tab-top-switch') })
    await cards.first().locator('.tab-top-item').first().waitFor()
    assert.equal(await cards.count(), 2)

    // Filtering table to Abnormal (1 row) keeps all 3 physical cards anchored in Top5.
    await page.getByRole('button', { name: 'Abnormal 1', exact: true }).click()
    await waitUntil(async() => await page.locator('.accelerator-table tbody tr').count() === 1)

    const beforeSwitch = apiCalls
    for (const [cardIndex, seriesPair] of [[rowValues[0], rowValues[1]], [rowValues[2], rowValues[3]]].entries()) {
      const card = cards.nth(cardIndex)
      const buttons = card.locator('.tab-top-switch button')
      for (const [index, values] of seriesPair.entries()) {
        await buttons.nth(index).press(index % 2 ? 'Space' : 'Enter')
        assert.equal(await buttons.nth(index).getAttribute('aria-pressed'), 'true')
        const expected = values.slice().sort((a, b) => b - a)
        const rows = card.locator('.tab-top-item')
        await waitUntil(async() => await rows.count() === 3)
        assert.deepEqual(await rows.locator('.tab-top-value').evaluateAll((els) => els.map((el) => Number(el.textContent.match(/[\d.]+/)[0]))), expected)
      }
    }
    assert.equal(apiCalls, beforeSwitch, 'Switching Top5 tabs must not issue API requests')

    const headers = await cards.locator('.home-block-header').evaluateAll((elements) => elements.map((header) => {
      const title = header.querySelector('.title')
      const group = header.querySelector('.tab-top-switch')
      const titleBox = title.getBoundingClientRect()
      const groupBox = group.getBoundingClientRect()
      const box = header.getBoundingClientRect()
      return {
        titleFits: title.scrollWidth <= title.clientWidth + 1,
        groupFits: groupBox.left >= box.left && groupBox.right <= box.right + 1,
        separated: groupBox.top >= titleBox.bottom || titleBox.top >= groupBox.bottom || groupBox.left >= titleBox.right,
      }
    }))
    for (const header of headers) {
      assert.ok(header.titleFits && header.groupFits && header.separated, JSON.stringify(header))
    }
  })
})

test('detail loading shells follow page layout, 1280px skeleton parity, and ready canvas paint stability', { timeout: 90_000 }, async(t) => {
  const target = await suite.getTarget()
  const fixtures = [
    {
      name: 'node', route: 'nodes/node-1?nodeName=node-1', api: /\/api\/v1\/nodes\/[^/?]+$/, charts: 2, legendCounts: [2, 2],
      groups: { '.node-overview-panel': 2, '.node-system-resource-cards > li': 2 },
    },
    {
      name: 'card', route: 'accelerators/gpu-1', api: /\/api\/v1\/device\?/, charts: 4, legendCounts: [2, 2, 0, 0],
      groups: { '.fact-identities > .fact': 2, '.device-facts__grid > .fact': 2, '.fact--sensors > .fact__sensor': 2, '.resource-overview-cards > li': 2 },
    },
  ]
  const viewports = [{ width: 1440 }, { width: 1280 }, { width: 375, collapsed: true }]

  for (const fixture of fixtures) {
    await t.test(`${fixture.name} en-US`, async() => {
      await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
        const gate = createGate()
        const errors = []
        page.on('pageerror', (error) => errors.push(error.message))
        await page.route(fixture.api, async(route) => {
          const response = await route.fetch()
          await gate.promise
          if (fixture.name === 'card') {
            await route.fulfill({ response, json: { ...await response.json(), mode: 'hami-core' } })
          } else {
            await route.fulfill({ response })
          }
        })
        const configure = async({ width, collapsed = false }) => {
          await page.setViewportSize({ width, height: 1000 })
          const toggle = page.getByRole('button', { name: collapsed ? 'Collapse sidebar' : 'Expand sidebar', exact: true })
          if (await toggle.count()) await toggle.click()
          await waitForSidebar(page)
          await waitForChartGeometry(page)
        }
        const geometry = () => page.evaluate(({ groupSelectors, expectedCharts, legendCounts }) => {
          const root = document.querySelector('.detail-page-state')
          const groups = {}
          for (const [selector, count] of Object.entries(groupSelectors)) {
            const items = [...root.querySelectorAll(selector)]
            if (items.length !== count) throw new Error(`${selector}: expected ${count}, got ${items.length}`)
            const firstTop = items[0].getBoundingClientRect().top
            groups[selector] = items.map((item) => {
              const { x, top, width } = item.getBoundingClientRect()
              return { x, y: top - firstTop, width }
            })
          }
          const chartEls = [...root.querySelectorAll('.metric-chart__body')]
          const isSkeleton = Boolean(root.querySelector('[data-testid="detail-page-skeleton"]'))
          const chartSizes = chartEls.map((item) => {
            const { x, width, height } = item.getBoundingClientRect()
            return { x, width, height }
          })
          const skeletonRows = isSkeleton
            ? chartEls.map((item, idx) => ({
                count: item.querySelectorAll('.t-skeleton__row').length,
                expected: 1 + (legendCounts[idx] ? (item.getBoundingClientRect().width < 360 ? legendCounts[idx] : 1) : 0),
              }))
            : []
          return { chartCount: chartEls.length, expectedCharts, chartSizes, skeletonRows, groups }
        }, { groupSelectors: fixture.groups, expectedCharts: fixture.charts, legendCounts: fixture.legendCounts })

        try {
          await page.goto(`${target}${basePath}${fixture.route}`, { waitUntil: 'domcontentloaded' })
          await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
          assert.equal(await page.locator('[data-testid="detail-page-skeleton"] [inert]').count(), 1)
          const pending = []
          for (const viewport of viewports) {
            await configure(viewport)
            const snap = await geometry()
            assert.equal(snap.chartCount, fixture.charts)
            assert.ok(snap.chartSizes.every(({ height }) => height === 250))
            assert.deepEqual(snap.skeletonRows.map((r) => r.count), snap.skeletonRows.map((r) => r.expected))
            pending.push(snap)
            if (viewport.width === 1440) await captureTrendScreenshot(page, `skeleton-${fixture.name}-en-US-1440`)
          }
          gate.release()
          await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
          for (const [index, viewport] of viewports.entries()) {
            await configure(viewport)
            if (viewport.width === 1440) {
              await waitUntil(
                async() => await page.locator('.detail-page-state[data-detail-state="ready"] .metric-chart__body canvas').count() === fixture.charts,
                `${fixture.name}: ready charts did not mount all canvases`,
              )
              await waitForChartPaint(page.locator('.detail-page-state[data-detail-state="ready"]'))
            }
            if (fixture.name === 'card') {
              const mode = page.locator('.fact__mode > span').filter({ hasText: 'HAMi-core' })
              const lines = await mode.evaluate((el) => el.getBoundingClientRect().height / parseFloat(getComputedStyle(el).lineHeight))
              assert.equal(lines, 1, `Split mode wraps at ${viewport.width}px`)
            }
            const resolved = await geometry()
            assert.ok(resolved.chartSizes.every(({ height }) => height === 250))
            for (const [selector, boxes] of Object.entries(resolved.groups)) {
              for (const [card, box] of boxes.entries()) {
                assert.equal(box.y === 0, pending[index].groups[selector][card].y === 0, `${fixture.name} ${viewport.width}: ${selector} ${card} changed row`)
                if (selector === '.fact-identities > .fact' && boxes[0].y === boxes[1].y) {
                  const was = pending[index].groups[selector][card]
                  const edge = (rect) => (card === 0 ? rect.x : rect.x + rect.width)
                  assert.ok(Math.abs(edge(box) - edge(was)) <= 1)
                  continue
                }
                for (const field of ['x', 'width']) {
                  assert.ok(Math.abs(box[field] - pending[index].groups[selector][card][field]) <= 1, `${fixture.name} ${viewport.width}: ${selector} ${card} ${field} drifted`)
                }
              }
            }
            for (const [chart, box] of resolved.chartSizes.entries()) {
              assert.ok(Math.abs(box.width - pending[index].chartSizes[chart].width) <= 1)
            }
          }
          assert.deepEqual(errors, [])
        } finally {
          gate.release()
        }
      })
    })
  }
})

test('detail pages expose truthful asynchronous resource states', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()

  await t.test('delayed card detail shows busy skeleton with zero trends before resolve', async() => {
    const requestKey = 'gpu:gpu-delayed'
    const gate = suite.backend.createResponseGate(requestKey)
    await suite.withPage(async(page) => {
      const trendRequests = trackTrendRequests(page)
      try {
        await page.goto(`${target}${basePath}accelerators/gpu-delayed`, { waitUntil: 'domcontentloaded' })
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
        await waitUntil(() => suite.backend.getRequestCount(requestKey) > 0)
        assert.equal(await page.locator('.detail-page-state').getAttribute('aria-busy'), 'true')
        assert.equal(trendRequests.length, 0, 'Trends started before the card identity resolved')

        gate.release()
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor({ state: 'detached' })
        assert.equal(await page.locator('.detail-page-state').getAttribute('aria-busy'), 'false')
        await page.locator('.layout-title').filter({ hasText: 'gpu-delayed' }).waitFor()
        await waitUntil(() => trendRequests.length > 0, 'Trends did not start after card detail resolved')
      } finally {
        gate.release()
        suite.backend.deleteResponseGate(requestKey)
      }
    })
  })

  await t.test('zero-value card reply is missing and emits zero trends', async() => {
    await suite.withPage(async(page) => {
      const trendRequests = trackTrendRequests(page)
      await page.goto(`${target}${basePath}accelerators/gpu-missing`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="detail-page-missing"]').waitFor()
      assert.equal(await page.locator('[data-testid="detail-page-error"]').count(), 0)
      await delay(100)
      assert.equal(trendRequests.length, 0, 'Missing detail issued trend requests')
    })
  })

  await t.test('failed node detail can be retried', async() => {
    const requestKey = 'node:node-retry'
    const initialAttempts = suite.backend.getRequestCount(requestKey)
    await suite.withPage(async(page) => {
      await page.goto(`${target}${basePath}nodes/node-retry?nodeName=node-retry`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="detail-page-error"]').waitFor()
      assert.equal(suite.backend.getRequestCount(requestKey) - initialAttempts, 1)
      await page.locator('[data-testid="detail-page-retry"]').click()
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      await page.locator('.layout-title').filter({ hasText: 'node-retry' }).waitFor()
      assert.equal(suite.backend.getRequestCount(requestKey) - initialAttempts, 2)
    })
  })

  await t.test('route changes clear previous card metrics while next card loads', async() => {
    const requestKey = 'gpu:gpu-metric-new'
    const gate = suite.backend.createResponseGate(requestKey)
    await suite.withPage(async(page) => {
      try {
        await page.goto(`${target}${basePath}accelerators/gpu-metric-old`, { waitUntil: 'domcontentloaded' })
        await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
        await page.waitForFunction(() => [...document.querySelectorAll('.resource-card-footer-percent')].some((el) => el.textContent?.trim() !== '--'))

        await page.evaluate(async() => {
          const app = document.querySelector('#app')?.__vue_app__
          await app?.config.globalProperties.$router.push('/accelerators/gpu-metric-new')
        })
        await page.locator('.layout-title').filter({ hasText: 'gpu-metric-new' }).waitFor()
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
        await waitUntil(() => suite.backend.getRequestCount(requestKey) > 0)
        assert.equal(await page.locator('.resource-card-footer-percent').count(), 0)

        gate.release()
        await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
        await page.waitForFunction(() => [...document.querySelectorAll('.resource-card-footer-percent')].some((el) => el.textContent?.trim() !== '--'))
      } finally {
        gate.release()
        suite.backend.deleteResponseGate(requestKey)
      }
    })
  })
})

test('list loading tables reuse fixed column geometry at 1440/600 and retain rows during refresh', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    const initialGate = createGate()
    let gate = initialGate
    let fetched = 0
    await page.route(/\/api\/v1\/devices$/, async(route) => {
      const heldGate = gate
      const response = await route.fetch()
      fetched += 1
      await heldGate.promise
      await route.fulfill({ response })
    })
    const geometry = (selector) => page.locator(selector).evaluate((root) => {
      const table = root.querySelector('table')
      const content = root.querySelector('.t-table__content')
      const shell = root.closest('.stateful-table')
      const toolbar = shell.parentElement.querySelector('.table-toolbar')
      const cols = [...table.querySelectorAll('colgroup col')]
      const headers = [...table.querySelectorAll('thead th')]
      return {
        labels: headers.map((h) => h.textContent.trim()),
        layout: getComputedStyle(table).tableLayout,
        widths: cols.map((col) => col.style.width),
        headerWidths: headers.map((h) => h.getBoundingClientRect().width),
        rowHeight: table.querySelector('tbody tr').getBoundingClientRect().height,
        topOffset: table.getBoundingClientRect().top - toolbar.getBoundingClientRect().bottom,
        shellWidth: shell.getBoundingClientRect().width,
        contentWidth: content.getBoundingClientRect().width,
        overflowX: getComputedStyle(content).overflowX,
      }
    })
    const expectedWidths = ['240px', '112px', '178px', '178px', '138px', '158px']
    const viewports = [1440, 600]
    try {
      await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
      const skeleton = page.locator('[data-testid="stateful-table-skeleton"]')
      await skeleton.waitFor()
      assert.equal(await skeleton.locator('.stateful-table__skeleton-table').getAttribute('inert'), '')
      const lastToolbarButton = page.locator('.table-toolbar button').last()
      await lastToolbarButton.focus()
      await page.keyboard.press('Tab')
      assert.equal(await skeleton.evaluate((el) => el.contains(document.activeElement)), false, 'Keyboard navigation must skip inert placeholder table')
      await waitUntil(() => fetched > 0)

      const pending = []
      for (const width of viewports) {
        await page.setViewportSize({ width, height: 1000 })
        await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
        const measured = await geometry('.stateful-table__skeleton-table')
        assert.equal(measured.layout, 'fixed')
        assert.deepEqual(measured.widths, expectedWidths)
        assert.equal(measured.overflowX, 'auto')
        assert.ok(measured.contentWidth <= measured.shellWidth + 1)
        pending.push(measured)
      }

      initialGate.release()
      await page.locator('.accelerator-table tbody tr').first().waitFor()
      await skeleton.waitFor({ state: 'hidden' })
      for (const [index, width] of viewports.entries()) {
        await page.setViewportSize({ width, height: 1000 })
        await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
        const resolved = await geometry('.accelerator-table')
        assert.deepEqual(resolved.labels, pending[index].labels)
        assert.ok(Math.abs(resolved.topOffset - pending[index].topOffset) < 1)
        assert.ok(Math.abs(resolved.rowHeight - pending[index].rowHeight) < 1)
        for (const [col, colWidth] of resolved.headerWidths.entries()) {
          assert.ok(Math.abs(colWidth - pending[index].headerWidths[col]) < 1)
        }
      }

      // Refresh retains existing rows without flashing skeleton or moving topOffset.
      await page.setViewportSize({ width: 1440, height: 1000 })
      const table = page.locator('.accelerator-table')
      const existingRow = await table.locator('tbody tr').first().elementHandle()
      const settled = await geometry('.accelerator-table')
      gate = createGate()
      const beforeRefresh = fetched
      await page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true }).click()
      await waitUntil(() => fetched > beforeRefresh)
      await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'attached' })
      assert.equal(await skeleton.count(), 0)
      assert.equal(await existingRow.evaluate((row) => row.isConnected), true)
      assert.ok(Math.abs((await geometry('.accelerator-table')).topOffset - settled.topOffset) < 1)
      gate.release()
      await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'detached' })
    } finally {
      initialGate.release()
      gate.release()
    }
  })
})

test('previewBar unifies Nodes and Accelerators donuts with pixel hover/filter sequence and 400px container grid', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } }, async(page) => {
    let nodesPayload = [
      makeNode({ name: 'nv-01', uid: 'nv-01', providers: ['NVIDIA', 'Hygon'], coreAllocationPercent: 75 }),
      makeNode({ name: 'nv-02', uid: 'nv-02', providers: ['NVIDIA'], coreAllocationPercent: 50 }),
      makeNode({ name: 'asc-01', uid: 'asc-01', providers: ['Ascend'], coreAllocationPercent: 40 }),
      makeNode({ name: 'mx-01', uid: 'mx-01', providers: ['Metax'], coreAllocationPercent: 25 }),
    ]
    const currentDevices = [
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-a100-1', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 50, coreTotal: 100, memoryUsed: 40, memoryTotal: 80 },
      { nodeName: 'nv-02', nodeUid: 'nv-02', uuid: 'gpu-a100-2', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 30, coreTotal: 100, memoryUsed: 20, memoryTotal: 80 },
      { nodeName: 'asc-01', nodeUid: 'asc-01', uuid: 'npu-910b-1', type: 'Ascend910B3', vendor: 'Ascend', health: true, coreUsed: 40, coreTotal: 100, memoryUsed: 30, memoryTotal: 64 },
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-1', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
    ]

    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', nodesPayload) }))
    await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: physicalFixture(currentDevices) }))
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: currentDevices } }))

    // 1. /nodes vendor donut: hybrid dual-vendor node keeps unique node center total (4, not slice sum 5), non-clickable rows, aligned card height, and empty state without floating 0.
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    await page.locator('.preview .tab-top-item').first().waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '4 vendors')
    assert.equal(await page.locator('.nodeCard-legend li').count(), 4)
    assert.equal(await page.locator('.nodeCard-legend li').first().getAttribute('role'), null)
    const nodeHeights = await page.locator('.preview > li').evaluateAll((items) => items.map((el) => Math.round(el.getBoundingClientRect().height)))
    assert.ok(Math.abs(nodeHeights[0] - nodeHeights[1]) <= 2)

    nodesPayload = []
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    await page.locator('.nodeCard-empty').waitFor()
    assert.equal(await page.locator('.nodeCard .pie__center').count(), 0)

    // 2. /accelerators model donut: PR #406 >= 400px two-column grid container query, DONUT-01 tooltip click-through, DONUT-04 pixel sequence, keyboard toggle.
    await page.setViewportSize({ width: 1280, height: 800 })
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    await page.locator('.nodeCard .pie__center-main', { hasText: '4' }).waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 models')

    // PR #406: verify preview-donut @container query switches between stacked (<400px) and 2-column grid (>=400px when wrapped at 820px).
    const readContainerLayout = () => page.evaluate(() => {
      const content = document.querySelector('.nodeCard > .home-block-content')
      const body = document.querySelector('.nodeCard .nodeCard-body')
      return {
        containerWidth: Math.round(content.getBoundingClientRect().width),
        display: getComputedStyle(body).display,
      }
    })
    const narrowContainer = await readContainerLayout()
    assert.ok(narrowContainer.containerWidth < 400 && narrowContainer.display === 'flex', `Expected stacked flex below 400px container: ${JSON.stringify(narrowContainer)}`)
    await page.setViewportSize({ width: 820, height: 900 })
    await waitUntil(async() => (await readContainerLayout()).containerWidth >= 400, 'Expected preview-donut container to widen >= 400px when wrapped at 820px')
    const wideContainer = await readContainerLayout()
    assert.equal(wideContainer.display, 'grid', `Expected 2-column grid at >= 400px container: ${JSON.stringify(wideContainer)}`)
    await page.setViewportSize({ width: 1280, height: 800 })
    await waitUntil(async() => (await readContainerLayout()).display === 'flex')

    const accelRows = page.locator('.nodeCard-legend li')
    const a100Row = accelRows.filter({ hasText: 'NVIDIA-A100-SXM4-80GB' })
    const ascendRow = accelRows.filter({ hasText: 'Ascend910B3' })
    const unknownRow = accelRows.filter({ hasText: 'Unknown model' })
    assert.equal(await a100Row.getAttribute('role'), 'button')
    assert.equal(await unknownRow.getAttribute('role'), null)

    const pieCanvas = page.locator('.nodeCard .pie canvas').first()
    await waitForCanvasSettled(pieCanvas, 'Accelerators donut animation did not settle')
    const a100Rgb = await a100Row.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const ascendRgb = await ascendRow.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const accelColors = { a100: a100Rgb, ascend: ascendRgb }
    const accelBaseline = await measureDonutOuterRadii(pieCanvas, accelColors)
    const a100SlicePt = await findDonutSlicePoint(pieCanvas, a100Rgb)
    const ascendSlicePt = await findDonutSlicePoint(pieCanvas, ascendRgb)
    assert.ok(a100SlicePt && ascendSlicePt)

    // DONUT-01: focused tooltip popup has pointer-events: none so clicking underlying slice filters immediately.
    await a100Row.locator('.ellipsis-text').focus()
    await page.locator('[role="tooltip"].vgpu-long-text-tooltip').filter({ hasText: 'NVIDIA-A100-SXM4-80GB' }).last().waitFor({ state: 'visible' })
    assert.equal(await page.locator('.ellipsis-tooltip-popup').last().evaluate((el) => getComputedStyle(el).pointerEvents), 'none')
    await page.mouse.click(ascendSlicePt.x, ascendSlicePt.y)
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')
    await ascendRow.click()
    await waitUntil(async() => (await ascendRow.getAttribute('aria-pressed')) === 'false')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators clear-filter animation did not settle')

    // DONUT-04 (a) seeded 1-step jump + (b) leave-to-blank.
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'))
    await ascendRow.hover()
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators 1-step jump animation did not settle')
    assert.ok((await ascendRow.getAttribute('class')).includes('is-hovered') && (await a100Row.getAttribute('class')).includes('is-dimmed'))
    assert.ok((await measureDonutOuterRadii(pieCanvas, accelColors)).maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators leave-to-blank animation did not settle')
    assert.ok((await measureDonutOuterRadii(pieCanvas, accelColors)).maxOverall <= accelBaseline.maxOverall + 1)

    // DONUT-04 (c) A -> B -> blank.
    await page.mouse.move(a100SlicePt.x, a100SlicePt.y, { steps: 1 })
    await waitUntil(async() => (await a100Row.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(pieCanvas, 'Accelerators A->B transition did not settle')
    const hoverB = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(hoverB.maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5 && hoverB.maxByKey.a100 <= accelBaseline.maxByKey.a100 + 1)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators B->blank transition did not settle')
    assert.ok((await measureDonutOuterRadii(pieCanvas, accelColors)).maxOverall <= accelBaseline.maxOverall + 1)

    // DONUT-04 (d) Filter A100 active -> hover Ascend -> leave to blank: ONLY A100 stays highlighted.
    await a100Row.click()
    await page.waitForURL((url) => url.searchParams.get('type') === 'NVIDIA-A100-SXM4-80GB')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 2)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 did not settle')
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 + hover Ascend did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 restore did not settle')
    const filterRestored = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(filterRestored.maxByKey.ascend <= accelBaseline.maxByKey.ascend + 1 && filterRestored.maxByKey.a100 >= accelBaseline.maxByKey.a100 + 2.5)

    // Keyboard Enter/Space toggle and unknown non-clickability.
    await a100Row.focus()
    await page.keyboard.press('Enter')
    await waitUntil(async() => (await a100Row.getAttribute('aria-pressed')) === 'false')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 4)
    await ascendRow.focus()
    await page.keyboard.press('Space')
    await page.waitForURL((url) => url.searchParams.get('type') === 'Ascend910B3')
    await unknownRow.click()
    await delay(60)
    assert.equal(new URL(page.url()).searchParams.get('type'), 'Ascend910B3')
  })
})

test('unified help tooltips dismiss on Escape for hover-only, preserve focus without reviving, cross-dismiss with ECharts, and close before an enclosing drawer', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    const visibleHelpPopups = () => page.locator('.t-tooltip .t-popup__content:visible').count()

    await page.goto(`${target}${basePath}`, { waitUntil: 'domcontentloaded' })
    const gaugeHelp = page.locator('.gauge-card__help').first()
    const plainHelp = page.locator('.metric-help:not(.gauge-card__help):not(.resource-trend__help)').first()
    const trendHelp = page.locator('.resource-trend__help').first()
    const trendCanvas = page.locator('.resource-trend .metric-chart__canvas').first()
    await gaugeHelp.waitFor()
    await plainHelp.waitFor()
    await trendHelp.waitFor()
    await waitForChartPaint(trendCanvas)

    // 1. All three ? triggers dismiss cleanly on Escape when opened via hover only (no keyboard focus).
    for (const [label, trigger] of [
      ['gauge-card__help', gaugeHelp],
      ['metric-help', plainHelp],
      ['resource-trend__help', trendHelp],
    ]) {
      await trigger.hover()
      await waitUntil(async() => (await visibleHelpPopups()) === 1, `${label} tooltip did not open on hover`)
      assert.equal(await trigger.evaluate((el) => el === document.activeElement), false, `${label} should remain unfocused on hover`)
      await page.keyboard.press('Escape')
      await waitUntil(async() => (await visibleHelpPopups()) === 0, `${label} hover-only tooltip did not close on Escape`, 1_000)
      await page.mouse.move(4, 4)
      await delay(50)
      assert.equal(await visibleHelpPopups(), 0, `${label} tooltip revived after mouse leave`)
    }

    // 2. Focus + Escape dismisses without forcing blur, and subsequent hover+leave never revives dismissed focus.
    await gaugeHelp.focus()
    await waitUntil(async() => (await visibleHelpPopups()) === 1, 'Focused gauge help tooltip did not open')
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await visibleHelpPopups()) === 0, 'Focused gauge help tooltip did not close on Escape', 1_000)
    assert.equal(await gaugeHelp.evaluate((el) => el === document.activeElement), true, 'Escape must keep focus on the trigger button')
    await gaugeHelp.hover()
    await waitUntil(async() => (await visibleHelpPopups()) === 1, 'Re-hovering focused gauge help should reopen tooltip')
    await page.mouse.move(4, 4)
    await waitUntil(async() => (await visibleHelpPopups()) === 0, 'Mouse leave must close tooltip without reviving dismissed focus')

    // 3. Showing an ECharts trend tooltip dismisses an open ? tooltip, and Escape closes the ECharts tooltip.
    await trendHelp.hover()
    await waitUntil(async() => (await visibleHelpPopups()) === 1, 'Trend help tooltip did not open before chart hover')
    const canvasBox = await trendCanvas.boundingBox()
    assert.ok(canvasBox && canvasBox.width > 40 && canvasBox.height > 40)
    await page.mouse.move(canvasBox.x + canvasBox.width * 0.55, canvasBox.y + canvasBox.height * 0.45, { steps: 3 })
    await waitUntil(async() => (await visibleHelpPopups()) === 0, 'ECharts showtip did not dismiss open ? tooltip')
    const hasVisibleChartTip = () => page.locator('.resource-trend .metric-chart__canvas').first().evaluate((host) => {
      const candidates = host.querySelectorAll('div')
      return [...candidates].some((el) => {
        const style = getComputedStyle(el)
        return style.position === 'absolute'
          && style.visibility !== 'hidden'
          && style.display !== 'none'
          && Number(style.opacity) > 0.5
          && (el.textContent || '').includes('%')
      })
    })
    await waitUntil(hasVisibleChartTip, 'Trend chart tooltip did not become visible on hover')
    await page.keyboard.press('Escape')
    await waitUntil(async() => !(await hasVisibleChartTip()), 'Escape did not dismiss active ECharts trend tooltip')
    await page.mouse.move(4, 4)

    // 4. Inside SchedulingDrawer, first Escape closes an open MetricHelp tooltip while keeping the drawer open; second Escape closes the drawer.
    const pendingScheduling = {
      uid: 'pod-esc-drawer',
      name: 'esc-test-0',
      namespace: 'inference',
      stage: 'unschedulable',
      schedulerName: 'hami-scheduler',
      reasonCodes: ['CardInsufficientMemory'],
      lastFeedbackAt: '2026-12-07T09:10:00Z',
    }
    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: {
        ...makeWorkloadListResponse([
          {
            ...workloadGroupFixture({ uid: 'pod-esc-drawer', name: 'esc-test-0', namespace: 'inference', kind: 'Pod', status: 'pending', memoryMib: '0', computeCores: 0 }),
            pods: 1,
            readyPods: 0,
            pendingPods: 1,
            abnormalPods: 0,
            allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
            scheduling: pendingScheduling,
          },
        ], { statusCounts: { all: 1, pending: 1, abnormal: 0, waiting: 0, success: 0, closed: 0 } }),
        pendingMatchingGroups: 1,
      },
    }))
    await page.route('**/api/v1/scheduling/pods/*/*?*', (route) => route.fulfill({
      json: {
        pod: pendingScheduling,
        events: [{ reason: 'FailedScheduling', message: 'Insufficient GPU memory', count: 1, lastTimestamp: '2026-12-07T09:10:00Z' }],
        eventStatus: 'available',
        eventsFetchedAt: '2026-12-07T09:11:00Z',
      },
    }))
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('[data-testid="workload-group-pending-trigger"]').first().click()
    const dialog = page.getByRole('dialog')
    await dialog.waitFor({ state: 'visible' })
    const recordsDetails = dialog.locator('[data-testid="sd-records"]')
    await recordsDetails.locator('summary').click()
    const drawerHelp = dialog.locator('.metric-help').first()
    await drawerHelp.waitFor({ state: 'visible' })
    await drawerHelp.hover()
    await waitUntil(async() => (await visibleHelpPopups()) === 1, 'MetricHelp tooltip inside SchedulingDrawer did not open on hover')
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await visibleHelpPopups()) === 0, 'First Escape did not close MetricHelp tooltip inside SchedulingDrawer', 1_000)
    assert.equal(await dialog.isVisible(), true, 'First Escape must not close the enclosing SchedulingDrawer while dismissing a tooltip')
    await page.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
  })
})
