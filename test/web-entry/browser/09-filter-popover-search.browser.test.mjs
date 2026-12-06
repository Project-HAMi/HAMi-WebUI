import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import {
  assertNoHorizontalOverflow,
  basePath,
  captureTrendScreenshot,
  listFixture,
  localSearchRows,
  mockLocalSearchLists,
  physicalFixture,
  readWorkloadQuery,
  routePhysicalFixture,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

const listSearchCases = [
  { route: 'nodes', endpoint: 'nodes', local: true, row: { name: 'node-1', uid: 'node-1', ip: '192.0.2.10', type: ['NVIDIA'], isSchedulable: true }, selector: '.node-table' },
  { route: 'accelerators', endpoint: 'devices', local: true, row: { uuid: 'gpu-1', nodeName: 'node-1', type: 'NVIDIA', health: true }, selector: '.accelerator-table' },
  { route: 'workloads', endpoint: 'workloads', field: 'keyword', placeholder: 'Name or namespace', value: 'worker', partial: 'work', row: workloadGroupFixture({ uid: 'dep-worker', name: 'training-worker', namespace: 'default' }), selector: '.workload-table' },
]
// Node and accelerator lists load once and filter locally; only workloads search on the server.
const serverSearchCases = listSearchCases.filter((config) => !config.local)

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

test('list searches distinguish empty, unmatched and failed results and recover through clear actions', { timeout: 90_000 }, async() => {
  const target = await suite.getTarget()
  for (const config of serverSearchCases) {
    await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
    })
  }
})

test('list no-match recovery fits common screen widths in both languages', { timeout: 90_000 }, async() => {
  const target = await suite.getTarget()
  for (const locale of ['en-US', 'zh-CN']) {
    await suite.withPage({ locale, viewport: { width: 1366, height: 900 } }, async(page) => {
      await routePhysicalFixture(page, [])
      await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', []) }))
      await page.route('**/api/v1/devices', (route) => route.fulfill({ json: listFixture('gpus', []) }))
      await page.route(workloadGroupListPattern, (route) => route.fulfill({ json: { items: [], total: 0 } }))
      const clearLabel = locale === 'en-US' ? 'Clear filters' : '清除筛选'
      for (const config of listSearchCases) {
        await page.setViewportSize({ width: 1366, height: 900 })
        await page.goto(`${target}${basePath}${config.route}`, { waitUntil: 'domcontentloaded' })
        await page.getByTestId('stateful-table-empty').waitFor()
        const search = page.locator('.table-toolbar input:not([readonly])').last()
        await search.fill('no-match')
        await search.press('Enter')
        const action = page.getByRole('button', { name: clearLabel, exact: true })
        await action.waitFor()
        for (const width of [1280, 1366, 1440, 1920]) {
          await page.setViewportSize({ width, height: 900 })
          for (const collapsed of [false, true]) {
            if (collapsed) {
              await page.getByRole('button', { name: locale === 'en-US' ? 'Collapse sidebar' : '收起侧栏', exact: true }).click()
              await waitForSidebar(page)
            }
            await action.scrollIntoViewIfNeeded()
            await assertNoHorizontalOverflow(page, `${config.route} ${locale} ${width}`)
            const bounds = await action.boundingBox()
            assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= width, 'Recovery button is clipped')
            if (!collapsed && (width === 1366 || width === 1920)) await captureTrendScreenshot(page, `p5-${config.route}-${locale}-${width}`)
            if (collapsed) {
              await page.getByRole('button', { name: locale === 'en-US' ? 'Expand sidebar' : '展开侧栏', exact: true }).click()
              await waitForSidebar(page)
            }
          }
        }
      }
    })
  }
})

test('clearing list filters removes route filters while the input clear preserves other filters', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  for (const config of [
    { ...listSearchCases[2], query: 'status=pending&nodeName=node-1&deviceId=gpu-1&page=2' },
  ]) {
    await suite.withPage({ locale: 'en-US' }, async(page) => {
      const queries = []
      await page.route(workloadGroupListPattern, (route) => {
        const query = readWorkloadQuery(route)
        if (!query.isSummaryRead && !query.isInventoryRead) queries.push(query)
        return route.fulfill({ json: config.local ? listFixture(config.endpoint, []) : { items: [], total: 0 } })
      })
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
    })
  }
})

test('node and accelerator keywords match fragments of several fields while typing and survive reload and Back', { timeout: 90_000 }, async() => {
  const target = await suite.getTarget()
  for (const config of localSearchPages) {
    await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
      const counts = await mockLocalSearchLists(page)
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
    })
  }
})

test('long node filter options show the first matches and keep scoping accurate after changes', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
  })
})

test('long workload device filters keep node scoping and search accurate inside FilterPopover', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
  })
})

test('dropdown searches start from every option after the popup closes', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await mockLocalSearchLists(page)
    await page.route(workloadGroupListPattern, (route) => route.fulfill({ json: { items: [], total: 0 } }))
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
  })
})

test('workload filter popover shows how many workloads each node and device would list', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
  })
})

test('node and accelerator filter popovers show how many rows each option would list', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
  })
})

test('node and accelerator filter counts wait for a loaded list and fit their labels', { timeout: 90_000 }, async() => {
  const target = await suite.getTarget()
  const zeros = (counts) => Object.fromEntries(Object.keys(counts).map((key) => [key, 0]))
  for (const config of [
    { route: 'nodes', endpoint: 'nodes', loaded: { All: 3, Schedulable: 2, 'Temporarily Unschedulable': 1 } },
    { route: 'accelerators', endpoint: 'gpus', loaded: { All: 3, Normal: 3, Abnormal: 0 } },
  ]) {
    await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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

      if (config.route === 'nodes') return
      await filterButton.click()
      await popover.waitFor()
      await waitUntil(async() => await options.count() > 1, `${config.route}: options must show`)
      assert.deepEqual((await shownLabels()).filter(({ cut }) => cut), [], 'Filter counts must fit beside the model')
      await page.keyboard.press('Escape')
      await popover.waitFor({ state: 'hidden' })
    })
  }
})

test('model and node filters narrow their options while typing', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await mockLocalSearchLists(page)
    const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
    const popover = page.locator('.filter-popover')
    const searchInput = popover.locator('.filter-popover__search-input')
    const filterOptions = popover.locator('.filter-option')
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
  })
})
