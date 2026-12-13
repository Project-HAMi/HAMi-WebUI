import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import {
  assertNoHorizontalOverflow,
  basePath,
  localSearchRows,
  mockLocalSearchLists,
  physicalFixture,
  readWorkloadQuery,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('workload search distinguishes empty, unmatched, failed, and filter-clear recovery across locales', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  const row = workloadGroupFixture({ uid: 'dep-worker', name: 'training-worker', namespace: 'default' })
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    const queries = []
    let inventoryEmpty = true
    await page.route(workloadGroupListPattern, async(route) => {
      const query = readWorkloadQuery(route)
      if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
      if (!query.isInventoryRead) queries.push(query)
      const value = query?.filters?.keyword
      if (value === 'fail') return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
      const matches = !value || row.owner.name.includes(value) || row.namespace.includes(value)
      const rows = !inventoryEmpty && matches ? [row] : []
      return route.fulfill({ json: { items: rows, total: rows.length } })
    })

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    const empty = page.getByTestId('stateful-table-empty')
    const search = page.getByPlaceholder('Name or namespace', { exact: true })
    await empty.getByText('No Data', { exact: true }).waitFor()

    // Unmatched search -> failed search preserves unmatched state + inline refresh error.
    await search.fill('unmatched')
    await waitUntil(() => queries.at(-1)?.filters?.keyword === 'unmatched')
    await empty.getByText('No matching results', { exact: true }).waitFor()

    // Verify no-match recovery button fits at 1280 collapsed sidebar in both EN and ZH.
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await waitForSidebar(page)
    for (const [lang, clearLabel] of [['en', 'Clear filters'], ['zh-CN', '清除筛选']]) {
      if (lang === 'zh-CN') {
        await page.getByRole('button', { name: 'Switch to 中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
      }
      const action = page.getByRole('button', { name: clearLabel, exact: true })
      await action.waitFor()
      await assertNoHorizontalOverflow(page, `workloads no-match ${lang} 1280`)
      const bounds = await action.boundingBox()
      assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= 1280, 'Recovery button is clipped')
    }
    await page.getByRole('button', { name: '切换到 English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()

    await search.fill('fail')
    await search.press('Enter')
    await page.getByTestId('stateful-table-refresh-error').waitFor()
    await empty.getByText('No matching results', { exact: true }).waitFor()
    assert.equal(await page.getByTestId('stateful-table-error').count(), 0)

    inventoryEmpty = false
    await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
    await page.locator('.workload-table tbody tr').first().waitFor()
    assert.equal(await search.inputValue(), '')
    assert.equal(new URL(page.url()).searchParams.has('q'), false)

    // Failure after loaded rows preserves rows; reloading failed URL renders full error state.
    await search.fill('fail')
    await search.press('Enter')
    await page.getByTestId('stateful-table-refresh-error').waitFor()
    assert.equal(await page.locator('.workload-table tbody tr').count(), 1)
    await page.reload({ waitUntil: 'domcontentloaded' })
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await empty.count(), 0)

    // Input clear preserves other route filters while Clear filters drops all route filters permanently.
    inventoryEmpty = true
    await page.goto(`${target}${basePath}workloads?status=pending&nodeName=node-1&deviceId=gpu-1&page=2`, { waitUntil: 'domcontentloaded' })
    await empty.getByText('No matching results', { exact: true }).waitFor()
    await search.fill('unmatched')
    await search.press('Enter')
    await waitUntil(() => queries.at(-1)?.filters?.keyword === 'unmatched')
    await search.hover()
    await search.locator('..').locator('.t-input__suffix-clear').click()
    await waitUntil(() => !queries.at(-1)?.filters?.keyword)
    assert.deepEqual(queries.at(-1).filters, { status: 'pending', nodeName: 'node-1', deviceId: 'gpu-1' })
    assert.equal(queries.at(-1).page, 1)
    await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
    await empty.getByText('No Data', { exact: true }).waitFor()
    await waitUntil(() => new URL(page.url()).search === '')
    await page.reload({ waitUntil: 'domcontentloaded' })
    await empty.getByText('No Data', { exact: true }).waitFor()
  })
})

test('local accelerator search filters without requests and survives reload and Back', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const counts = await mockLocalSearchLists(page)
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    const rows = page.locator('.accelerator-table tbody tr')
    await waitUntil(async() => await rows.count() === 3)
    const loaded = counts.gpus
    const search = page.getByPlaceholder('Search device ID, model or node', { exact: true })
    const empty = page.getByTestId('stateful-table-empty')

    await search.fill('f95362fb')
    await waitUntil(async() => await rows.count() === 1)
    assert.equal(counts.gpus, loaded, 'Typing must filter locally without network requests')

    await page.reload({ waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await search.inputValue() === 'f95362fb' && await rows.count() === 1)
    await rows.first().getByRole('cell').first().getByRole('link').click()
    await waitUntil(() => new URL(page.url()).pathname.endsWith('/accelerators/GPU-f95362fb-79f5-57bb-9972-86156cd5f525'))
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await search.inputValue() === 'f95362fb' && await rows.count() === 1)

    // Route filter + keyword combine; clearing input keeps route filter, Clear filters drops all.
    await page.goto(`${target}${basePath}accelerators?type=NVIDIA-A100-SXM4-80GB&q=gpu`, { waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await rows.count() === 1)
    await search.hover()
    await search.locator('..').locator('.t-input__suffix-clear').click()
    await waitUntil(() => !new URL(page.url()).searchParams.has('q'))
    assert.equal(new URL(page.url()).searchParams.get('type'), 'NVIDIA-A100-SXM4-80GB')
    await search.fill('zzz')
    await empty.getByRole('button', { name: 'Clear filters', exact: true }).click()
    await waitUntil(async() => await rows.count() === 3 && new URL(page.url()).search === '')
  })
})

test('FilterPopover caps >100 options, scopes facets, resets search on reopen, and surfaces option counts', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const errors = []
    page.on('pageerror', (error) => errors.push(error.message))
    const nodes = ['node-a', 'node-b', 'node-c'].map((name, index) => ({
      name, uid: `uid-${name}`, ip: `10.0.${index}.1`, type: ['NVIDIA-A100-SXM4-80GB'], isSchedulable: true, isReady: true,
    }))
    const gpus = Array.from({ length: 150 }, (_, index) => ({
      uuid: `GPU-${String(index).padStart(3, '0')}`, nodeName: nodes[Math.floor(index / 50)].name, type: 'NVIDIA-A100-SXM4-80GB', health: true,
    }))
    let counts = { nodeCounts: { 'node-a': 3, 'node-b': 1 }, deviceCounts: { 'GPU-000': 2 } }
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: { list: nodes } }))
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: gpus } }))
    let failNextGroupList = false
    await page.route(workloadGroupListPattern, (route) => {
      const query = readWorkloadQuery(route)
      if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
      if (failNextGroupList) {
        failNextGroupList = false
        return route.fulfill({ status: 503, json: { message: 'unavailable' } })
      }
      return route.fulfill({ json: { items: [], total: 0, ...counts } })
    })

    const filterButton = page.locator('.workload-filters .filter-popover-trigger')
    const popover = page.locator('.filter-popover')
    const searchInput = popover.locator('.filter-popover__search-input')
    const options = popover.locator('.filter-option')
    const hint = popover.locator('.filter-popover__more')
    const countOf = async(name) => {
      const option = options.filter({ has: page.locator('.select-option-label__main', { hasText: name }) })
      return {
        text: (await option.locator('.select-option-label__count').textContent())?.trim(),
        title: await option.locator('.select-option-label__count').getAttribute('title'),
      }
    }

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await waitUntil(async() => await options.count() === 4)
    assert.deepEqual(await countOf('node-a'), { text: '3', title: '3 workloads' })
    assert.deepEqual(await countOf('node-b'), { text: '1', title: '1 workload' })
    assert.deepEqual(await countOf('node-c'), { text: '0', title: '0 workloads' })

    // Node IP fragment search -> apply node-a -> scopes Accelerator facet to its 50 devices + All with node-scoped counts.
    await searchInput.fill('10.0.0')
    await waitUntil(async() => await options.count() === 1)
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('nodeName') === 'node-a')
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 51)
    assert.deepEqual(await countOf('GPU-000'), { text: '2', title: '2 workloads' })
    assert.deepEqual(await countOf('GPU-001'), { text: '0', title: '0 workloads' })

    // Clear node -> Accelerator facet caps at All + 100 with "50 more" hint and omits cross-node counts -> typing finds item beyond 100.
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await options.filter({ hasText: 'All Nodes' }).click()
    await waitUntil(() => !new URL(page.url()).searchParams.has('nodeName'))
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 101)
    assert.equal(await options.locator('.select-option-label__count').count(), 0)
    assert.equal((await hint.textContent()).trim(), '50 more not shown. Keep typing to narrow the list.')
    // Selecting a node whose request fails with 503 must not paste stale cross-node deviceCounts onto that node's cards.
    failNextGroupList = true
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await searchInput.fill('10.0.1')
    await waitUntil(async() => await options.count() === 1)
    await options.first().click()
    await waitUntil(() => new URL(page.url()).searchParams.get('nodeName') === 'node-b')
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 51)
    assert.equal(await options.locator('.select-option-label__count').count(), 0)
    await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
    await options.filter({ hasText: 'All Nodes' }).click()
    await waitUntil(() => !new URL(page.url()).searchParams.has('nodeName'))
    await popover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await waitUntil(async() => await options.count() === 101)
    await searchInput.fill('GPU-120')
    await waitUntil(async() => await options.count() === 1 && await hint.count() === 0)
    await options.first().click()
    await waitUntil(() => (
      new URL(page.url()).searchParams.get('deviceId') === 'GPU-120'
      && new URL(page.url()).searchParams.get('nodeName') === 'node-c'
    ))

    // Closing with no matches keeps node-scoped deviceId; reopening clears search and restores node-scoped options.
    await searchInput.fill('no-such-device')
    await popover.locator('.filter-popover__empty').waitFor()
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })
    assert.equal(new URL(page.url()).searchParams.get('deviceId'), 'GPU-120')
    assert.equal(new URL(page.url()).searchParams.get('nodeName'), 'node-c')

    await filterButton.click()
    await popover.waitFor()
    assert.equal(await searchInput.inputValue(), '')
    await waitUntil(async() => await options.count() === 51)
    await page.keyboard.press('Escape')
    await popover.waitFor({ state: 'hidden' })

    // Server counts update on status change and omit badges when absent.
    counts = {}
    await page.getByRole('group', { name: 'Status', exact: true }).getByRole('button', { name: /Abnormal/ }).click()
    await waitUntil(async() => {
      await filterButton.click()
      await popover.locator('.filter-rail-item', { hasText: 'Node' }).click()
      const badgeCount = await options.locator('.select-option-label__count').count()
      await page.keyboard.press('Escape')
      return badgeCount === 0
    }, 'Absent server counts must not render option count badges')
    assert.deepEqual(errors, [])
  })
})

test('accelerator filter counts wait for loaded data, preserve counts on refresh failure, and fit labels', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await mockLocalSearchLists(page)
    let answer = 'hold'
    const held = []
    await page.route('**/api/v1/overview/inventory', (route) => {
      if (answer === 'hold') held.push(route)
      else if (answer === 'fail') route.fulfill({ status: 500, json: { message: 'unavailable' } })
      else route.fulfill({ json: physicalFixture(answer === 'empty' ? [] : localSearchRows.gpus) })
    })
    const countsShown = () => page.locator('.inventory-list-filters .segmented-control__option').evaluateAll((options) =>
      Object.fromEntries(options.filter((el) => el.querySelector('.segmented-control__count'))
        .map((el) => [el.querySelector('.segmented-control__label').textContent, Number(el.querySelector('.segmented-control__count').textContent)])))
    const release = (list) => Promise.all(held.splice(0).map((route) => route.fulfill(list ? { json: physicalFixture(list) } : { status: 500, json: { message: 'unavailable' } })))

    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    await waitUntil(() => held.length > 0)
    assert.deepEqual(await countsShown(), {}, 'Loading list has no counts yet')

    answer = 'fail'
    await release()
    await page.locator('[data-testid="stateful-table-retry"]').waitFor()
    assert.deepEqual(await countsShown(), {}, 'Failed initial load has no counts')

    answer = 'empty'
    await page.locator('[data-testid="stateful-table-retry"]').click()
    await waitUntil(async() => (await countsShown()).All === 0)
    assert.deepEqual(await countsShown(), { All: 0, Normal: 0, Abnormal: 0 })

    const loaded = { All: 3, Normal: 3, Abnormal: 0 }
    answer = 'rows'
    await page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(async() => JSON.stringify(await countsShown()) === JSON.stringify(loaded))

    answer = 'fail'
    await page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true }).click()
    await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
    assert.deepEqual(await countsShown(), loaded, 'Failed refresh must preserve existing counts')

    const filterButton = page.locator('.table-toolbar .filter-popover-trigger')
    const popover = page.locator('.filter-popover')
    await filterButton.click()
    await popover.waitFor()
    await waitUntil(async() => await popover.locator('.filter-option').count() > 1)
    const modelBadges = await popover.locator('.select-option-label').evaluateAll((labels) => Object.fromEntries(
      labels.filter((label) => label.querySelector('.select-option-label__count'))
        .map((label) => [
          label.querySelector('.select-option-label__main').textContent.trim(),
          label.querySelector('.select-option-label__count').textContent.trim(),
        ]),
    ))
    assert.deepEqual(modelBadges, {
      'NVIDIA-A100-SXM4-80GB': '1',
      'NVIDIA-H100-SXM5-80GB': '1',
      Ascend910B4: '1',
    }, 'Model facet options must render their computed device counts')
    const clipped = await popover.locator('.select-option-label').evaluateAll((labels) => labels.filter((label) => {
      const main = label.querySelector('.select-option-label__main')
      const range = document.createRange()
      range.selectNodeContents(main)
      return range.getBoundingClientRect().width > main.getBoundingClientRect().width + 0.01
    }).length)
    assert.equal(clipped, 0, 'Filter counts must fit beside model labels')
  })
})

test('legacy bare deviceId URL keeps cross-node detail link when another node uid is unknown', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  const row = workloadGroupFixture({
    uid: 'dep-shared-npu',
    name: 'shared-npu-train',
    namespace: 'ai',
    nodes: [
      { name: 'node-a', uid: 'uid-a' },
      { name: 'node-b', uid: '' },
    ],
  })
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await page.route('**/api/v1/nodes', (route) => route.fulfill({
      json: {
        items: [
          { uid: 'uid-a', name: 'node-a', ip: '10.0.0.1', isExternal: false, deviceCount: 1 },
          { uid: 'uid-b-new', name: 'node-b', ip: '10.0.0.2', isExternal: false, deviceCount: 1 },
        ],
      },
    }))
    await page.route('**/api/v1/cards', (route) => route.fulfill({
      json: {
        items: [
          { uuid: 'NPU-0', nodeName: 'node-a', nodeUid: 'uid-a', type: 'Ascend910B', provider: 'Ascend' },
          { uuid: 'NPU-0', nodeName: 'node-b', nodeUid: 'uid-b-new', type: 'Ascend910B', provider: 'Ascend' },
        ],
      },
    }))
    await page.route(workloadGroupListPattern, (route) => {
      const query = readWorkloadQuery(route)
      if (query.isSummaryRead) return route.fulfill({ json: { items: [], total: 0 } })
      return route.fulfill({ json: { items: [row], total: 1 } })
    })

    const detailLink = page.locator('.workload-table tbody tr a[href*="/workloads/dep-shared-npu"]').first()
    await page.goto(`${target}${basePath}workloads?deviceId=NPU-0`, { waitUntil: 'domcontentloaded' })
    await detailLink.waitFor()
    const bareUrl = new URL(await detailLink.getAttribute('href'), target)
    assert.equal(bareUrl.searchParams.get('deviceId'), 'NPU-0')
    assert.equal(bareUrl.searchParams.get('nodeUid'), null, 'Bare deviceId URL must not auto-select node-a uid')

    await page.goto(`${target}${basePath}workloads?deviceId=NPU-0&nodeName=node-a`, { waitUntil: 'domcontentloaded' })
    await detailLink.waitFor()
    await waitUntil(async() => new URL(await detailLink.getAttribute('href'), target).searchParams.get('nodeUid') === 'uid-a')
  })
})
