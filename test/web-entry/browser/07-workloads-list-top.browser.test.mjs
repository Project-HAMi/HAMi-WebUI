import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  makeContainer,
  makeContainerRecord,
  makePhysicalInventory,
  makePod,
  makeWorkloadDetail,
  makeWorkloadListResponse,
} from './support/fixtures.mjs'
import {
  assertNoHorizontalOverflow,
  assertRefreshAnimation,
  basePath,
  captureTrendScreenshot,
  createGate,
  findDonutSlicePoint,
  fulfillWorkloadFixture,
  isWorkloadSummaryQuery,
  measureDonutOuterRadii,
  readWorkloadQuery,
  settleTimerWindow,
  waitForCanvasSettled,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

function pendingWorkloadFixture(pod) {
  const request = pod.requests[0]
  return {
    name: request.container, appName: pod.name, podUid: pod.uid, namespace: pod.namespace,
    nodeName: '', status: 'pending', pending: true, containerKind: request.containerKind,
    createTime: pod.createdAt, scheduling: pod, request,
  }
}

test('workload rankings stay anchored, lazy-load Compute Top5, keep same-status no-op, and expose +1 node keyboard access', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    await page.clock.install()
    const groups = [
      workloadGroupFixture({
        uid: 'wl-research', name: 'llm-training-long-name', namespace: 'research', memoryMib: '65536', computeCores: 100,
        nodes: [{ uid: 'uid-a', name: 'node-a' }, { uid: 'uid-b', name: 'node-b' }],
      }),
      workloadGroupFixture({ uid: 'wl-production', name: 'vllm-gateway', namespace: 'production', memoryMib: '32768', computeCores: 60 }),
      workloadGroupFixture({ uid: 'wl-worker', name: 'embed-worker', namespace: 'default', memoryMib: '16384', computeCores: 40 }),
    ]
    const containers = [
      { name: 'main', appName: 'llm-training-0', podUid: 'pod-research', namespace: 'research' },
      { name: 'main', appName: 'vllm-gateway-0', podUid: 'pod-production', namespace: 'production' },
      { name: 'worker', appName: 'embed-worker-0', podUid: 'pod-worker', namespace: 'default' },
    ].map((item) => ({ ...item, nodeName: 'node-1', status: 'success', deviceIds: ['gpu-1'], createTime: '2026-09-12T00:00:00Z' }))
    let filteredRequests = 0
    let groupListRequests = 0
    let computeTopRequests = 0
    const sortedSummaryRequests = []
    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      const sort = url.searchParams.get('sort')
      if (sort) {
        sortedSummaryRequests.push({ sort, pageSize: url.searchParams.get('page_size'), keyword: url.searchParams.get('keyword') || '' })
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
      groupListRequests += 1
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

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    const topItems = page.locator('.workload-top .tab-top-item')
    await topItems.first().waitFor()
    await page.locator('.workload-table tbody tr').first().waitFor()
    await settleTimerWindow(page)
    assert.equal(computeTopRequests, 0, 'Compute Top5 must lazy-load only when switched')
    assert.equal(await topItems.count(), 3)

    // Same-selection activation on status segments must remain a no-op.
    const selectedSegment = page.locator('.workload-status-filter [aria-pressed="true"]')
    const beforeNoop = groupListRequests
    await selectedSegment.click()
    await selectedSegment.press('Enter')
    await selectedSegment.press('Space')
    await settleTimerWindow(page)
    assert.equal(groupListRequests, beforeNoop, 'Activating the current workload status must remain a no-op')

    // Multi-node +1 expands via Enter/Space, Tab enters link, Escape closes & restores focus.
    const moreBtn = page.locator('.workload-node-more').first()
    await moreBtn.focus()
    await page.keyboard.press('Enter')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'true')
    await page.locator('.workload-nodes-popup__list .workload-nodes-popup__item--link').first().waitFor({ state: 'visible' })
    await page.keyboard.press('Tab')
    assert.equal(await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('workload-nodes-popup__item--link'))), true)
    await page.keyboard.press('Escape')
    assert.equal(await moreBtn.getAttribute('aria-expanded'), 'false')
    assert.equal(await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('workload-node-more'))), true)

    const search = page.getByRole('textbox', { name: 'Name or namespace', exact: true })
    await search.fill('embed')
    await search.press('Enter')
    await waitUntil(() => filteredRequests > 0, 'Workload name filter did not issue a request')
    await waitUntil(async() => await page.locator('.workload-table tbody tr').count() === 1)
    await settleTimerWindow(page)
    assert.equal(computeTopRequests, 0, 'Compute Top5 must remain unloaded before selecting Compute')
    assert.equal(await topItems.count(), 3, 'Top5 cards stay independent of table search')

    // Triggering lazy Compute Top5 while table search is active must omit keyword and use page_size=5.
    await page.locator('.workload-top__item .tab-top-switch').getByRole('button', { name: 'Compute', exact: true }).click()
    await waitUntil(() => computeTopRequests > 0, 'Compute Top5 did not lazy-load on switch')
    await settleTimerWindow(page)
    assert.equal(computeTopRequests, 1, 'Compute Top5 must fetch exactly once when selected')
    assert.ok(sortedSummaryRequests.every((req) => req.keyword === '' && req.pageSize === '5'), JSON.stringify(sortedSummaryRequests))

    const secondRankLink = topItems.nth(1).locator('a.workload-top__link')
    await secondRankLink.waitFor()
    assert.match((await secondRankLink.getAttribute('href')) || '', /\/workloads\/wl-production$/)

    // Toggling Container view keeps Top5 cards anchored.
    const toggle = page.getByRole('switch', { name: 'Container view', exact: true })
    await toggle.click()
    await waitUntil(() => new URL(page.url()).searchParams.get('view') === 'containers')
    assert.equal(await topItems.count(), 3)
    await page.locator('.workload-table').getByRole('link', { name: 'embed-worker-0 / worker', exact: true }).waitFor()
    await assertNoHorizontalOverflow(page)
    await secondRankLink.focus()
    await page.keyboard.press('Enter')
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/wl-production'))
  })
})

test('workload list exposes deterministic loading, empty, error and refresh states', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', reducedMotion: 'no-preference' }, async(page) => {
    const responses = []
    let receivedRequests = 0

    const enqueue = (handler) => responses.push(handler)
    const fulfill = (route, items, status = 200) => fulfillWorkloadFixture(route, status === 200
      ? { code: 0, items, total: Array.isArray(items) ? items.length : 0 }
      : { code: status, message: 'temporary list failure' }, status)
    const workload = (name) => makeContainerRecord({
      name, appName: '', podUid: `pod-${name}`, allocatedCores: 100, allocatedMem: 1024, createTime: '2026-08-31T00:00:00Z',
    })

    await page.route(workloadListPattern, async(route) => {
      const handler = responses.shift()
      assert.ok(handler, 'Workload list issued an unexpected request')
      receivedRequests += 1
      await handler(route)
    })

    const initialGate = createGate()
    enqueue(async(route) => {
      await initialGate.promise
      await fulfill(route, { invalid: true })
    })

    try {
      await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="stateful-table-skeleton"]').waitFor()
      assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'true')

      await waitUntil(() => receivedRequests === 1, 'Initial table request did not start')
      initialGate.release()
      await page.locator('[data-testid="stateful-table-error"]').waitFor()

      enqueue((route) => fulfill(route, [], 503))
      await page.locator('[data-testid="stateful-table-retry"]').click()
      await page.getByText('Failed to load this resource. Please try again.').waitFor()

      enqueue((route) => fulfill(route, []))
      await page.locator('[data-testid="stateful-table-retry"]').click()
      await page.locator('[data-testid="stateful-table-empty"]').waitFor()

      const refreshButton = page.locator('.table-toolbar-right').getByRole('button', { name: 'Refresh', exact: true })
      const refreshIcon = await refreshButton.locator('.refresh-button__icon').elementHandle()
      enqueue((route) => fulfill(route, [workload('stable-worker')]))
      await refreshButton.click()
      await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'stable-worker' }).waitFor()

      const tableOffsetFromToolbar = () => page.locator('.workload-table').evaluate((table) => (
        table.getBoundingClientRect().top - document.querySelector('.table-toolbar').getBoundingClientRect().bottom
      ))
      const readyTableOffset = await tableOffsetFromToolbar()
      const assertTablePosition = async() => {
        const offset = await tableOffsetFromToolbar()
        assert.ok(Math.abs(offset - readyTableOffset) < 0.5, `Refreshing moved the table: ${readyTableOffset}px to ${offset}px`)
      }

      const failedRefreshGate = createGate()
      enqueue(async(route) => {
        await failedRefreshGate.promise
        await fulfill(route, [], 503)
      })
      await refreshButton.click()
      await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'attached' })
      assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'true')
      await assertRefreshAnimation(page, refreshButton, refreshIcon)
      await assertTablePosition()

      failedRefreshGate.release()
      await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
      await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'stable-worker' }).waitFor()

      enqueue((route) => fulfill(route, [workload('fixed-worker')]))
      await page.locator('[data-testid="stateful-table-refresh-error"] .t-button').click()
      await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'fixed-worker' }).waitFor()
      await assertTablePosition()

      const slowRefreshGate = createGate()
      const settledRequests = new Set()
      let staleRefreshRequest = null
      page.on('requestfinished', (request) => settledRequests.add(request))
      page.on('requestfailed', (request) => settledRequests.add(request))
      enqueue(async(route) => {
        staleRefreshRequest = route.request()
        await slowRefreshGate.promise
        await fulfill(route, [workload('stale-worker')])
      })
      const requestsBeforeRace = receivedRequests
      await refreshButton.click()
      await waitUntil(() => receivedRequests === requestsBeforeRace + 1)

      enqueue((route) => fulfill(route, [workload('newest-worker')]))
      await refreshButton.click()
      await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'newest-worker' }).waitFor()

      slowRefreshGate.release()
      await waitUntil(() => staleRefreshRequest && settledRequests.has(staleRefreshRequest), 'Stale refresh request did not settle')
      assert.equal(await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'newest-worker' }).count(), 1)
      assert.equal(await page.locator('.workload-table .ellipsis-text').filter({ hasText: 'stale-worker' }).count(), 0)
      assert.equal(responses.length, 0)
    } finally {
      initialGate.release()
    }
  })
})

test('workload status tabs filter containers, preserve URL across Back, dismiss help via Escape, and strip closed bookmark', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const workloads = [
      makeContainerRecord({ name: 'worker-success', appName: 'pod-success', podUid: 'uid-success', status: 'success', allocatedCores: 100, allocatedMem: 1024 }),
      makeContainerRecord({
        name: 'worker-error', appName: 'pod-error', podUid: 'uid-error', status: 'error', allocatedCores: 100, allocatedMem: 1024,
        statusDetail: { containerState: 'Waiting', reason: 'ImagePullBackOff', message: 'registry returned <unauthorized>', ready: false, restartCount: 0 },
      }),
    ]
    const requestedStatuses = []
    await page.route(workloadListPattern, (route) => {
      const query = readWorkloadQuery(route)
      const status = query.filters.status
      if (!query.isInventoryRead) requestedStatuses.push(status)
      const items = status === 'abnormal'
        ? workloads.filter((item) => item.status === 'error')
        : status ? workloads.filter((item) => item.status === status) : workloads
      return fulfillWorkloadFixture(route, {
        code: 0,
        items,
        statusCounts: { all: 2, waiting: 0, success: 1, abnormal: 1 },
      })
    })
    await page.route('**/api/v1/containers/*/*', (route) => fulfillWorkloadFixture(route, workloads[0]))

    // Bookmark ?view=containers&status=closed strips status=closed while preserving q.
    await page.goto(`${target}${basePath}workloads?view=containers&status=closed&q=pod`, { waitUntil: 'domcontentloaded' })
    await waitUntil(() => !new URL(page.url()).searchParams.has('status'), 'Container view bookmark must strip status=closed')
    assert.equal(new URL(page.url()).searchParams.get('q'), 'pod')

    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-table [data-workload-status="error"]').waitFor()

    // Status help tooltip opens via keyboard focus, escapes HTML safely, and closes on Escape.
    const help = page.locator('.workload-table [data-workload-status="error"] .metric-help').first()
    await help.focus()
    const errorTooltip = page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'Image pull failed; retrying.' }).last()
    await errorTooltip.waitFor({ state: 'visible' })
    assert.equal(await errorTooltip.locator('unauthorized').count(), 0)
    await help.press('Escape')
    await errorTooltip.waitFor({ state: 'hidden' })

    // Status tab filter updates URL and survives detail navigation + goBack; same-selection click stays no-op.
    const statusTabs = page.getByRole('group', { name: 'Status', exact: true })
    const countBeforeSelect = requestedStatuses.length
    await statusTabs.getByRole('button', { name: /^Running/ }).click()
    await waitUntil(() => new URL(page.url()).searchParams.get('status') === 'success')
    await waitUntil(() => requestedStatuses.slice(countBeforeSelect).includes('success'), 'Running filter must request success rows')
    const countAfterSelect = requestedStatuses.length
    await statusTabs.getByRole('button', { name: /^Running/ }).click()
    await delay(60)
    assert.equal(requestedStatuses.length, countAfterSelect, 'Same-selection status click in Container view must be a no-op')

    await page.locator('.workload-table').getByRole('link', { name: 'pod-success / worker-success', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/uid-success/containers/worker-success'))
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await waitUntil(async() => await statusTabs.getByRole('button', { name: /^Running/ }).getAttribute('aria-pressed') === 'true', 'Returning from detail reset the status tab')
    await waitUntil(async() => await page.locator('.workload-table .workload-status').count() === 1)
  })
})

test('one workload table combines pending requests and allocations with shared filters, pagination, and scheduling drawer', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    const makePendingPod = (index) => ({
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
    const pods = Array.from({ length: 12 }, (_, index) => makePendingPod(index))
    const nativeAssignedPod = {
      name: 'native-assigned', namespace: 'research', uid: 'native-assigned-uid',
      schedulerName: 'default-scheduler', nodeName: 'node-1', stage: 'bound', allocatedContainers: [],
      reasonCodes: [], requests: [{ container: 'main', containerKind: 'regular', resources: [{ name: 'nvidia.com/gpu', kind: 'count', value: '1' }] }],
    }
    const nativeAssignedRow = {
      ...pendingWorkloadFixture(nativeAssignedPod), pending: false, nodeName: 'node-1', status: 'error',
      statusDetail: { containerState: 'Waiting', reason: 'CreateContainerError', ready: false, restartCount: 0, podPhase: 'Pending' },
    }
    const listQueries = []
    let detailRequests = 0
    let detailMode = 'forbidden'
    const firstDetail = createGate()
    let retryDetail = null
    const reply = (route, payload, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(payload) })
    const allocatedRow = { name: 'main', appName: 'already-bound', podUid: 'bound-uid', namespace: 'research', nodeName: 'node-1', status: 'error', deviceIds: ['gpu-1'], allocatedCores: 1, allocatedMem: 64 }
    await page.route(workloadListPattern, (route) => {
      const query = readWorkloadQuery(route)
      if (!query.isInventoryRead) listQueries.push(query)
      const rows = [allocatedRow, nativeAssignedRow, ...pods.map(pendingWorkloadFixture)]
      if (detailMode === 'bound') rows[2] = { ...allocatedRow, appName: pods[0].name, podUid: pods[0].uid, status: 'waiting' }
      const filters = query.filters || {}
      const filtered = rows.filter((row) => (!filters.keyword || row.appName.includes(filters.keyword) || row.name.includes(filters.keyword))
        && (!filters.status || row.status === filters.status))
      return fulfillWorkloadFixture(route, { items: filtered })
    })
    await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
      detailRequests += 1
      const parsed = new URL(route.request().url())
      const uid = parsed.searchParams.get('uid')
      if (uid === nativeAssignedPod.uid) {
        return reply(route, { pod: nativeAssignedPod, events: [], eventStatus: 'empty' })
      }
      assert.equal(uid, pods[0].uid)
      if (detailRequests === 1) await firstDetail.promise
      if (retryDetail) {
        const gate = retryDetail
        retryDetail = null
        await gate.promise
      }
      if (detailMode === 'proxy404') return route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' })
      if (detailMode === 'notConfigured') return reply(route, { reason: 'GPU_POD_NOT_FOUND', message: 'Pod does not request a configured GPU resource' }, 404)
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
      const rowHeights = await table.locator('tbody tr').evaluateAll((rows) => rows.map((row) => row.getBoundingClientRect().height))
      assert.ok(Math.max(...rowHeights) - Math.min(...rowHeights) < 1, `Mixed lifecycle rows have different heights: ${rowHeights}`)
      assert.equal(detailRequests, 0, 'Listing must not query Events')

      // Assigned without HAMi allocation opens diagnosis drawer (not workload detail link).
      const nativeEntry = table.getByRole('button', { name: 'native-assigned / main', exact: true })
      await nativeEntry.click()
      const dialog = page.getByRole('dialog', { name: 'Scheduling information', exact: true })
      await dialog.getByText('Assigned to a node, but no HAMi GPU allocation record was found for this container.', { exact: true }).waitFor()
      assert.equal(await dialog.getByRole('link', { name: /View workload details/ }).count(), 0)
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      detailRequests = 0

      // Pagination and filter reset.
      await page.getByRole('listitem').filter({ hasText: /^2$/ }).click()
      await table.getByRole('button', { name: 'pending-08 / main', exact: true }).waitFor()
      const statusTabs = page.getByRole('group', { name: 'Status', exact: true })
      await statusTabs.getByRole('button', { name: 'Pending', exact: true }).click()
      await waitUntil(() => listQueries.at(-1)?.filters?.status === 'pending' && listQueries.at(-1)?.page === 1)
      await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor({ state: 'hidden' })
      assert.equal(detailRequests, 0, 'Filtering must not read Events')
      await statusTabs.getByRole('button', { name: 'All', exact: true }).click()
      await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor()

      // Container view keeps namespace options selectable without misleading workload-group counts,
      // while switching to Group view still surfaces accurate workload-group counts.
      await page.locator('.workload-filters .filter-popover-trigger').click()
      const filterPopover = page.locator('[role="dialog"].filter-popover')
      await filterPopover.waitFor({ state: 'visible' })
      const nsOption = filterPopover.locator('[role="option"]').filter({ hasText: 'default' }).first()
      await nsOption.waitFor()
      assert.equal(await nsOption.locator('.select-option-label__count').count(), 0, 'Container view must not show workload-group counts in namespace options')
      await page.keyboard.press('Escape')
      await filterPopover.waitFor({ state: 'hidden' })

      const containerToggle = page.getByRole('switch', { name: 'Container view' })
      await containerToggle.click()
      await page.locator('.workload-filters .filter-popover-trigger').click()
      await filterPopover.waitFor({ state: 'visible' })
      const groupNsOption = filterPopover.locator('[role="option"]').filter({ hasText: 'default' }).first()
      await groupNsOption.waitFor()
      assert.equal(await groupNsOption.locator('.select-option-label__count').count(), 1, 'Group view must still show workload-group counts in namespace options')
      await page.keyboard.press('Escape')
      await filterPopover.waitFor({ state: 'hidden' })
      await containerToggle.click()
      await table.getByRole('link', { name: 'already-bound / main', exact: true }).waitFor()

      // Pending diagnosis drawer: 403 notice, Esc tooltip before drawer, bound replacement, plain-text evidence, proxy 404, config mismatch, 409 & 404 transitions.
      await pendingEntry.click()
      await dialog.waitFor()
      await waitUntil(() => detailRequests === 1)
      firstDetail.release()
      await dialog.getByText('Event access is not permitted. The Pod scheduling condition is still available.', { exact: true }).waitFor()
      const recordsSummary = dialog.locator('summary').filter({ hasText: 'Scheduling records' })
      await recordsSummary.click()
      await dialog.getByRole('button', { name: 'Condition transition time', exact: true }).focus()
      await page.locator('.t-tooltip .t-popup__content').filter({ hasText: 'changed status' }).last().waitFor({ state: 'visible' })
      await page.keyboard.press('Escape')
      await delay(100)
      assert.equal(await dialog.isVisible(), true, 'Esc on a help tooltip must not close the drawer')
      await recordsSummary.click()

      detailMode = 'bound'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.locator('.scheduling-summary[data-scheduling-stage="bound"]').waitFor()
      await dialog.getByRole('link', { name: 'View workload details for main', exact: true }).waitFor()
      await table.getByRole('link', { name: 'pending-00 / main', exact: true }).waitFor()
      assert.equal(await pendingEntry.count(), 0, 'Bound refresh must replace the pending diagnosis button in the table')
      await dialog.locator('summary').filter({ hasText: 'Scheduling records' }).click()
      await dialog.getByText('Historical CardInsufficientMemory <b>literal evidence</b>', { exact: true }).waitFor()
      assert.equal(await dialog.locator('pre b').count(), 0, 'Original messages must remain plain text')

      detailMode = 'proxy404'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'Refresh failed. Showing the previously retrieved information.' }).waitFor()
      assert.equal(await dialog.getByRole('alert').filter({ hasText: 'This Pod no longer exists' }).count(), 0)

      detailMode = 'notConfigured'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'This Pod still exists' }).waitFor()

      // A generic load failure after an identity/config error must replace the old verdict
      // without re-exposing the previously invalidated diagnosis.
      detailMode = 'proxy404'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'Scheduling information could not be loaded. Try again.' }).waitFor()
      assert.equal(await dialog.getByRole('alert').filter({ hasText: 'This Pod still exists' }).count(), 0)
      assert.equal(await dialog.locator('.scheduling-summary').count(), 0)

      // Retrying from an invalidated state must stay in loading state (never flash stale diagnosis)
      // and recover cleanly if the server later returns a valid diagnosis.
      const pendingRetry = createGate()
      retryDetail = pendingRetry
      detailMode = 'bound'
      try {
        await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
        await waitUntil(() => detailRequests === 6)
        await dialog.locator('.sd-status-line[role="status"]').filter({ hasText: /Loading scheduling/i }).waitFor({ state: 'visible' })
        assert.equal(await dialog.locator('.scheduling-summary').count(), 0, 'Retry loading must not flash invalidated diagnosis')
        assert.equal(await dialog.locator('[data-testid="sd-stage"]').count(), 0)
        assert.equal(await dialog.locator('[data-testid="sd-copy-summary"]').count(), 0)
      } finally {
        pendingRetry.release()
      }
      await dialog.locator('.scheduling-summary[data-scheduling-stage="bound"]').waitFor()

      detailMode = 'recreated'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'A new Pod has been created with the same name' }).waitFor()

      detailMode = 'gone'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'This Pod no longer exists' }).waitFor()
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      assert.equal(await dialog.isVisible(), false)
      assert.equal(detailRequests, 8)
    } finally {
      firstDetail.release()
      retryDetail?.release()
    }
  })
})

test('closing a scheduling diagnosis prevents its delayed response from replacing another Pod', { timeout: 30_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const pods = ['first', 'second'].map((name, index) => ({
      name, namespace: 'research', uid: `switch-${index}`, stage: 'waiting',
      schedulerName: 'hami-scheduler', reasonCodes: [index ? 'NodeAffinity' : 'CardInsufficientMemory'],
      reasonSource: index ? 'kubernetes' : 'hami', requests: [{ container: 'main', containerKind: index ? 'sidecar' : 'init', resources: [{ name: 'nvidia.com/gpu', value: '1', kind: 'count' }] }],
    }))
    const delayed = createGate()
    const requested = []
    const settledRequests = new Set()
    let firstPodRequest = null
    page.on('requestfinished', (request) => settledRequests.add(request))
    page.on('requestfailed', (request) => settledRequests.add(request))
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: pods.map(pendingWorkloadFixture) }))
    await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
      const uid = new URL(route.request().url()).searchParams.get('uid')
      requested.push(uid)
      if (uid === pods[0].uid) {
        firstPodRequest = route.request()
        await delayed.promise
      }
      await route.fulfill({ contentType: 'application/json', body: JSON.stringify({
        pod: pods.find((pod) => pod.uid === uid), events: [], eventStatus: 'empty',
      }) })
    })
    try {
      await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
      const first = page.getByRole('button', { name: 'first / main', exact: true })
      await first.waitFor()
      await first.click()
      const dialog = page.getByRole('dialog', { name: 'Scheduling information', exact: true })
      await waitUntil(() => requested.length === 1)
      const close = dialog.getByRole('button', { name: 'Close scheduling information', exact: true })
      await close.focus()
      await page.keyboard.press('Enter')
      await dialog.waitFor({ state: 'hidden' })
      await waitUntil(() => first.evaluate((element) => element === document.activeElement), 'Closing did not restore Pod entry focus')
      await page.getByRole('button', { name: 'second / main', exact: true }).click()
      await dialog.getByRole('heading', { name: 'second', exact: true }).waitFor()
      await dialog.getByText('No events found. They may not have been recorded yet or may have expired.', { exact: true }).waitFor()
      delayed.release()
      await waitUntil(() => firstPodRequest && settledRequests.has(firstPodRequest), 'Cancelled first Pod scheduling request did not settle')
      assert.match(await dialog.locator('.scheduling-summary').innerText(), /Node selection or affinity/)
      assert.doesNotMatch(await dialog.locator('.scheduling-summary').innerText(), /Insufficient allocatable GPU memory/)
      assert.equal(await page.locator('.t-notification').count(), 0)
      assert.deepEqual(requested, ['switch-0', 'switch-1'])
    } finally {
      delayed.release()
    }
  })
})

test('scheduling loading preserves its snapshot and refresh record position', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 1000 } }, async(page) => {
    const pod = { name: 'loading-snapshot', namespace: 'research', uid: 'loading-snapshot-uid', stage: 'waiting',
      schedulerName: 'hami-scheduler', reasonCodes: ['CardInsufficientMemory'], reasonSource: 'hami',
      requests: [{ container: 'main', containerKind: 'regular', resources: [{ name: 'nvidia.com/gpu', value: '1', kind: 'count' }] }] }
    let gate = createGate()
    let requested = 0
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: [pendingWorkloadFixture(pod)] }))
    await page.route('**/api/v1/scheduling/pods/*/*?*', async(route) => {
      requested += 1
      await gate.promise
      await route.fulfill({ json: { pod, events: [], eventStatus: 'empty' } })
    })
    try {
      await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'domcontentloaded' })
      await page.getByRole('button', { name: 'loading-snapshot / main', exact: true }).click()
      const dialog = page.getByRole('dialog')
      const records = dialog.locator('.scheduling-records')
      await waitUntil(() => requested === 1)
      await dialog.locator('.sd-status-line').waitFor()
      assert.ok((await dialog.innerText()).includes('hami-scheduler'))
      gate.release()
      const refresh = dialog.locator('.sd-header button[aria-busy]')
      await waitUntil(async() => (await refresh.getAttribute('aria-busy')) === 'false')
      const stable = await records.boundingBox()
      const summary = await dialog.locator('.scheduling-summary').innerText()
      gate = createGate()
      await refresh.click()
      await waitUntil(() => requested === 2)
      const during = await records.boundingBox()
      assert.equal(await dialog.locator('.scheduling-summary').innerText(), summary)
      assert.ok(Math.abs(stable.y - during.y) < 1, 'Refreshing must not move the existing evidence records')
      await captureTrendScreenshot(page, 'refresh-drawer-en-US-1280')
      gate.release()
    } finally {
      gate.release()
    }
  })
})

test('workload keywords search after a pause, at once on Enter or clear, and not during IME composition', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await page.clock.install()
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
    // Legacy ?name= still applies and rewrites to ?q=.
    await page.goto(`${target}${basePath}workloads?name=TEAM-A`, { waitUntil: 'domcontentloaded' })
    const search = page.getByPlaceholder('Name or namespace', { exact: true })
    const tableRows = page.locator('.workload-table tbody tr')
    await waitUntil(async() => await search.inputValue() === 'TEAM-A' && await tableRows.count() === 1)
    await waitUntil(() => new URL(page.url()).searchParams.get('q') === 'TEAM-A' && !new URL(page.url()).searchParams.has('name'))

    // Ordinary debounced typing searches once after pause without pressing Enter.
    let count = queries.length
    await search.fill('infer')
    await page.clock.runFor(450)
    await waitUntil(async() => keywords().at(-1) === 'infer' && await tableRows.count() === 1)
    assert.equal(queries.length, count + 1, 'Ordinary typing must search once after debounce')

    count = queries.length
    await search.fill('worker')
    await search.press('Enter')
    await waitUntil(() => keywords().at(-1) === 'worker')
    await page.clock.runFor(450)
    assert.equal(queries.length, count + 1, 'Enter must search once without a second delayed request')

    // Pending debounce must be cancelled when IME composition starts; compositionend submits once.
    count = queries.length
    await search.fill('team-')
    await page.clock.runFor(100)
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true })))
    await search.fill('team-训')
    await search.dispatchEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true })
    await page.clock.runFor(450)
    assert.equal(queries.length, count, 'Queued search and IME Enter must not fire during composition')
    await search.evaluate((input) => input.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '训' })))
    await page.clock.runFor(450)
    await waitUntil(() => keywords().at(-1) === 'team-训')
    assert.equal(queries.length, count + 1)

    await search.hover()
    await search.locator('..').locator('.t-input__suffix-clear').click()
    await waitUntil(() => keywords().at(-1) === '' && !new URL(page.url()).searchParams.has('q'))
  })
})

test('scheduling drawer shows Ascend template details while keeping unmatched memory visible', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    await page.route('**/api/v1/workloads/dep-ascend*', (route) => route.fulfill({
      json: makeWorkloadDetail({
        uid: 'dep-ascend', name: 'custom-npu', namespace: 'training', status: 'pending',
        pods: [makePod({
          podUid: 'pod-ascend', name: 'custom-npu-0', namespace: 'training', status: 'pending',
          scheduling: { uid: 'pod-ascend', name: 'custom-npu-0', namespace: 'training', stage: 'unschedulable', schedulerName: 'hami-scheduler' },
          containers: [makeContainer({ name: 'workload', status: 'pending', allocationState: 'requested_unobserved' })],
        })],
      }),
    }))
    const count = { name: 'example.com/npu', kind: 'count', vendor: 'Ascend', value: '1' }
    const memory = { name: 'example.com/npu-memory', kind: 'memory', vendor: 'Ascend', unit: 'MiB' }
    await page.route('**/api/v1/scheduling/pods/training/custom-npu-0*', (route) => route.fulfill({
      json: {
        pod: {
          uid: 'pod-ascend', name: 'custom-npu-0', namespace: 'training', stage: 'waiting', schedulerName: 'hami-scheduler',
          requests: [
            { container: 'workload', containerKind: 'regular', resources: [
              count, { ...memory, value: '8192', ascendTemplate: { name: 'small', aiCorePercent: 25 } },
            ] },
            { container: 'setup', containerKind: 'init', resources: [count, { ...memory, value: '4096' }] },
          ],
        },
        eventStatus: 'empty', events: [],
      },
    }))

    await page.goto(`${target}${basePath}workloads/dep-ascend`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-pod', { hasText: 'custom-npu-0' }).click()
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const details = page.getByRole('dialog').getByTestId('sd-constraints')
    if (await details.getAttribute('open') === null) await details.locator('summary').click()
    await details.getByText(/8 GiB.*Template small.*25% AI Core/).waitFor()
    await details.getByText('4 GiB', { exact: true }).waitFor()
  })
})

test('pending scheduling drawer stays open on 200 and view toggle failure clears stale rows', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    let detailFetches = 0
    let failContainers = false

    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: makeWorkloadListResponse(
        [workloadGroupFixture({ uid: 'dep-pend', name: 'pending-train', namespace: 'training', status: 'pending', memoryMib: '0', computeCores: 0, nodes: [] })],
      ),
    }))
    await page.route(workloadListPattern, (route) => (
      failContainers ? route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } }) : route.continue()
    ))
    await page.route('**/api/v1/workloads/dep-pend*', (route) => {
      detailFetches += 1
      return route.fulfill({
        json: makeWorkloadDetail({
          uid: 'dep-pend', name: 'pending-train', namespace: 'training', status: 'pending', createTime: '',
          pods: [makePod({
            podUid: 'pod-pend', name: 'pending-train-0', namespace: 'training', status: 'pending', createTime: '',
            scheduling: { uid: 'pod-pend', name: 'pending-train-0', namespace: 'training', stage: 'unschedulable', schedulerName: 'hami-scheduler' },
            containers: [makeContainer({ name: 'trainer', status: 'pending', allocationState: 'requested_unobserved' })],
          })],
        }),
      })
    })
    await page.route('**/api/v1/scheduling/pods/training/pending-train-0*', (route) => route.fulfill({
      json: {
        pod: {
          uid: 'pod-pend', name: 'pending-train-0', namespace: 'training', stage: 'waiting', schedulerName: 'hami-scheduler',
          reasonCodes: ['GPULinkNotFit'], reasonSource: 'hami',
          constraints: [{ name: 'amd.com/link-bind', value: 'true', kind: 'linkBind' }],
          condition: { status: 'False', reason: 'Unschedulable', message: '0/1 nodes are available: 1 1/4 GPULinkNotFit.' },
        },
        eventStatus: 'empty', events: [], eventsIncomplete: false,
      },
    }))

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-table tbody tr').first().waitFor()

    // Toggling to Container view when /api/v1/containers fails must clear stale group rows.
    failContainers = true
    await page.getByRole('switch', { name: 'Container view', exact: true }).click()
    await page.locator('.stateful-table__feedback').waitFor()
    assert.equal(await page.locator('.workload-table tbody tr').count(), 0, 'Failed view toggle must not keep previous view rows')

    // Opening SchedulingDrawer from WorkloadDetail must stay open after HTTP 200 and not refetch detail.
    await page.goto(`${target}${basePath}workloads/dep-pend`, { waitUntil: 'domcontentloaded' })
    const pendingPod = page.locator('.topology-pod', { hasText: 'pending-train-0' })
    await pendingPod.waitFor()
    assert.equal(detailFetches, 1)
    await pendingPod.click()
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const drawer = page.getByRole('dialog')
    await drawer.waitFor()
    await drawer.getByText('No events found. They may not have been recorded yet or may have expired.').waitFor()
    assert.equal(await drawer.isVisible(), true)
    assert.equal(await drawer.locator('.sd-reasons li').count(), 1, 'Sole GPULinkNotFit must render a reason item with icon')
    assert.match((await drawer.locator('.sd-reasons li').first().textContent()).trim(), /GPU interconnect link constraints are not met/)
    await drawer.getByText('GPU link binding').waitFor()
    assert.equal(detailFetches, 1, 'Still-pending scheduling fetch must not trigger redundant workload detail refetch')
  })
})

test('selecting a namespace in WorkloadTop from Container view preserves filters and surfaces refresh alerts on failure', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    let failContainers = false
    let failSummary = false
    const containerQueries = []

    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      if (failSummary && isWorkloadSummaryQuery(url)) {
        return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
      }
      return route.fulfill({
        json: makeWorkloadListResponse(
          [workloadGroupFixture({ uid: 'dep-ok', name: 'train-job', namespace: 'training', status: 'success', memoryMib: '16384', computeCores: 40 })],
          {
            deviceCounts: { 'gpu-1': 1 },
            namespaceAllocations: [
              { namespace: 'training', workloads: 1, memoryMib: '16384', computeCores: 40, coresKnown: true },
            ],
            clusterCapacity: { memoryMib: '81920', computeCores: 100 },
          },
        ),
      })
    })
    await page.route(workloadListPattern, (route) => {
      const url = new URL(route.request().url())
      if (url.searchParams.get('page_size') !== '100') {
        containerQueries.push(Object.fromEntries(url.searchParams))
        if (failContainers) return route.fulfill({ status: 503, json: { code: 503, message: 'unavailable' } })
      }
      return fulfillWorkloadFixture(route, {
        items: [makeContainerRecord({
          name: 'trainer', appName: 'train-job-0', podUid: 'pod-train-0', namespace: 'training', status: 'pending',
          allocatedCores: 40, allocatedMem: 16384, type: 'A100-80GB', vendor: 'NVIDIA',
          devices: [{ id: 'gpu-1', allocatedMem: 16384, allocatedCores: 40 }],
        })],
        statusCounts: { all: 1, pending: 1, waiting: 0, success: 0, abnormal: 0 },
        nodeCounts: { 'node-1': 1 },
        deviceCounts: { 'gpu-1': 1 },
      })
    })

    await page.goto(`${target}${basePath}workloads?view=containers&status=pending&nodeName=node-1&deviceId=gpu-1&q=train`, { waitUntil: 'domcontentloaded' })
    const toggle = page.getByRole('switch', { name: 'Container view', exact: true })
    await page.locator('.workload-table').getByRole('link', { name: 'train-job-0 / trainer', exact: true }).waitFor()
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
    assert.equal((await page.locator('.active-filter-chip', { hasText: 'gpu-1' }).locator('.active-filter-chip__label').textContent()).trim(), 'Accelerator')

    // Clicking a namespace row preserves active status/nodeName/deviceId/keyword filters and stays in Container view.
    await page.locator('.workload-ns-card .ns-dist__row', { hasText: 'training' }).click()
    await page.locator('.active-filter-chip', { hasText: 'training' }).waitFor()
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
    await waitUntil(() => containerQueries.some((query) => query.namespace === 'training'))
    const afterClickQuery = containerQueries.findLast((query) => query.namespace === 'training')
    assert.equal(afterClickQuery.status, 'pending')
    assert.equal(afterClickQuery.node_name, 'node-1')
    assert.equal(afterClickQuery.device_id, 'gpu-1')
    assert.equal(afterClickQuery.keyword, 'train')

    // Refresh failure in WorkloadTop shows [role="alert"] in both cards while preserving rows, and container failure shows refresh-error.
    failSummary = true
    failContainers = true
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    const nsCard = page.locator('.workload-ns-card')
    const top5Card = page.locator('.tab-top-list')
    await nsCard.locator('[role="alert"]').waitFor()
    await top5Card.locator('[role="alert"]').waitFor()
    await page.locator('[data-testid="stateful-table-refresh-error"]').waitFor()
    assert.equal(await nsCard.locator('.ns-dist__row').count(), 1)
    assert.equal(await top5Card.locator('.tab-top-item').count(), 1)
    assert.equal(await toggle.getAttribute('aria-checked'), 'true')
  })
})

test('WorkloadTop donut keeps namespace labels legible, passes canvas outer-radius sequence, and fits 390px', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    let payloadMode = 'partial'
    await page.route(workloadGroupListPattern, (route) => {
      const isLargeFallback = payloadMode === 'fallback-large'
      const isOvercommit = payloadMode === 'overcommit'
      const namespaceAllocations = isLargeFallback
        ? [
            { namespace: 'lab-npu', workloads: 21, memoryMib: '1536000', computeCores: 2133, coresKnown: false, memoryKnown: true },
            { namespace: 'lab-team-a', workloads: 6, memoryMib: '408000', computeCores: 1250, coresKnown: false, memoryKnown: true },
            { namespace: 'lab-team-b', workloads: 6, memoryMib: '408005', computeCores: 1250, coresKnown: false, memoryKnown: true },
          ]
        : isOvercommit
          ? [
              { namespace: 'lab-gpu-training', workloads: 12, memoryMib: '98304', computeCores: 140, coresKnown: true, memoryKnown: true },
              { namespace: 'ml-inference', workloads: 8, memoryMib: '65536', computeCores: 80, coresKnown: false, memoryKnown: false },
              { namespace: 'default', workloads: 1, memoryMib: '0', computeCores: 0, coresKnown: true, memoryKnown: true },
            ]
          : [
              { namespace: 'lab-gpu-training', workloads: 12, memoryMib: '65536', computeCores: 120, coresKnown: true, memoryKnown: true },
              { namespace: 'ml-inference', workloads: 8, memoryMib: '32768', computeCores: 60, coresKnown: false, memoryKnown: false },
              { namespace: 'default', workloads: 3, memoryMib: '16384', computeCores: 20, coresKnown: true, memoryKnown: true },
            ]
      return route.fulfill({
        json: makeWorkloadListResponse([
          workloadGroupFixture({ uid: 'dep-train', name: 'llama-train', namespace: namespaceAllocations[0].namespace, status: 'success', memoryMib: '65536', computeCores: 120 }),
          workloadGroupFixture({ uid: 'dep-inf', name: 'vllm-serve', namespace: namespaceAllocations[1].namespace, status: 'success', memoryMib: '32768', computeCores: 60 }),
          workloadGroupFixture({ uid: 'dep-def', name: 'notebook-dev', namespace: namespaceAllocations[2].namespace, status: 'success', memoryMib: '16384', computeCores: 20 }),
        ], {
          namespaceCounts: Object.fromEntries(namespaceAllocations.map((entry) => [entry.namespace, entry.workloads])),
          deviceCounts: { 'gpu-1': 3 },
          namespaceAllocations,
          clusterCapacity: isLargeFallback ? null : (isOvercommit ? { memoryMib: '131072', computeCores: 200 } : { memoryMib: '262144', computeCores: 400 }),
        }),
      })
    })

    const measureNsDist = () => page.evaluate(() => {
      const card = document.querySelector('.workload-ns-card')
      const cardRect = card.getBoundingClientRect()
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
        chartWidth: Math.round(chartRect.width),
        chartBottom: Math.round(chartRect.bottom),
        listTop: Math.round(listRect.top),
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

    // 1. Desktop EN (1280 expanded): center hole fit, wrapping footnote, legible namespace rows, accessible tooltips without >= symbols.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-ns-card .ns-dist__unknown').waitFor()
    const nsSnapshot = await page.locator('.workload-ns-card').ariaSnapshot()
    assert.match(nsSnapshot, /43\.8%/)
    assert.doesNotMatch(nsSnapshot, /[≥≤]/)
    const desktopMetrics = await measureNsDist()
    assert.equal(desktopMetrics.docOverflowX, false, JSON.stringify(desktopMetrics))
    assert.ok(desktopMetrics.chartWidth >= 136 && desktopMetrics.chartWidth <= 144, JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.centerMainFitsHole, true, JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.footWhiteSpace, 'normal', JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.footClipped, false, JSON.stringify(desktopMetrics))
    for (const row of desktopMetrics.rows) {
      assert.ok(row.identityWidth >= 90 && !row.nsClipped && row.countStackedBelow, JSON.stringify(row))
    }

    const countVisibleTooltips = () => page.evaluate(() => {
      const isShown = (el) => {
        const style = getComputedStyle(el)
        if (style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity) === 0) return false
        const rect = el.getBoundingClientRect()
        return rect.width > 0 && rect.height > 0
      }
      const td = Array.from(document.querySelectorAll('.t-popup__content')).filter(isShown).length
      const chart = Array.from(document.querySelectorAll('.vgpu-donut-tooltip')).filter(isShown).length
      return { td, chart, total: td + chart }
    })

    // Center trigger accepts keyboard focus + pointer hover, preserves full numerator/denominator, and dismisses on Esc even when focus sits elsewhere.
    const centerTrigger = page.locator('.workload-ns-card .ns-dist__center-trigger .inline-tooltip__target')
    await centerTrigger.focus()
    const centerPopup = page.locator('.t-popup__content:visible', { hasText: /112\s*\/\s*256 GiB/i }).first()
    await centerPopup.waitFor()
    assert.match(await centerPopup.textContent(), /confirmed allocations only/i)
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)

    // Hover-only center tooltip (focus kept on Memory tab) dismisses on Escape, and row focus + center hover switches cleanly to the center tooltip.
    await page.locator('.workload-ns-card').getByRole('button', { name: 'Memory', exact: true }).focus()
    await centerTrigger.hover()
    await centerPopup.waitFor()
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
    await page.mouse.move(4, 4)

    const partialRowBtn = page.locator('.workload-ns-card .ns-dist__row', { has: page.locator('.ns-dist__value--partial') }).first()
    await partialRowBtn.focus()
    await page.locator('.t-popup__content:visible', { hasText: /confirmed allocations only/i }).first().waitFor()
    await centerTrigger.hover()
    await centerPopup.waitFor()
    await waitUntil(async() => (await countVisibleTooltips()).total === 1, 'Previous row tooltip did not close after hovering center trigger')
    assert.deepEqual(await countVisibleTooltips(), { td: 1, chart: 0, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
    await page.mouse.move(4, 4)

    // 2. DONUT-04 full canvas outer-radius sequence: (a) 1-step jump, (b) leave-to-blank, (c) A->B->blank, (d) active filter A + hover B -> blank.
    const nsCanvas = page.locator('.workload-ns-card .ns-dist__canvas canvas').first()
    await waitForCanvasSettled(nsCanvas, 'Workloads donut animation did not settle')
    const firstNsRow = page.locator('.workload-ns-card .ns-dist__row').first()
    const secondNsRow = page.locator('.workload-ns-card .ns-dist__row').nth(1)
    const nsColors = { first: [91, 143, 249], second: [66, 192, 144] }
    const nsBaseline = await measureDonutOuterRadii(nsCanvas, nsColors)
    const blueSlicePoint = await findDonutSlicePoint(nsCanvas, nsColors.first)
    const greenSlicePoint = await findDonutSlicePoint(nsCanvas, nsColors.second)
    assert.ok(blueSlicePoint && greenSlicePoint, 'Expected painted blue and green slices on Workloads donut')

    // (a) Seeded 1-step return: slice A -> blank -> legend A -> 1-step jump back to slice A.
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await firstNsRow.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await firstNsRow.getAttribute('class')).includes('is-hovered'))
    await firstNsRow.hover()
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads 1-step return animation did not settle')
    assert.ok((await firstNsRow.getAttribute('class')).includes('is-hovered'))
    assert.ok((await secondNsRow.getAttribute('class')).includes('is-dimmed'))
    const nsAfterJump = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterJump.maxByKey.first >= nsBaseline.maxByKey.first + 2.5, JSON.stringify({ nsBaseline, nsAfterJump }))

    // (b) Leave slice A to blank -> returns to baseline.
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await firstNsRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(nsCanvas, 'Workloads leave-to-blank animation did not settle')
    const nsAfterLeaveA = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterLeaveA.maxOverall <= nsBaseline.maxOverall + 1, JSON.stringify({ nsBaseline, nsAfterLeaveA }))

    // (c) Hover slice A -> slice B -> leave to blank.
    await page.mouse.move(blueSlicePoint.x, blueSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await firstNsRow.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(greenSlicePoint.x, greenSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await secondNsRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(nsCanvas, 'Workloads A->B transition did not settle')
    const nsHoverB = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsHoverB.maxByKey.second >= nsBaseline.maxByKey.second + 2.5 && nsHoverB.maxByKey.first <= nsBaseline.maxByKey.first + 1, JSON.stringify({ nsBaseline, nsHoverB }))
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads B->blank transition did not settle')
    const nsAfterABLeave = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsAfterABLeave.maxOverall <= nsBaseline.maxOverall + 1, JSON.stringify({ nsBaseline, nsAfterABLeave }))

    // (d) Filter A active -> hover slice B -> leave to blank: ONLY filter A remains highlighted.
    await firstNsRow.click()
    await waitUntil(async() => (await firstNsRow.getAttribute('aria-pressed')) === 'true')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads active filter A did not settle')
    await page.mouse.move(greenSlicePoint.x, greenSlicePoint.y, { steps: 1 })
    await waitUntil(async() => (await secondNsRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A + hover B did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await secondNsRow.getAttribute('class')).includes('is-hovered'))
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A restore did not settle')
    const nsFilterARestored = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsFilterARestored.maxByKey.second <= nsBaseline.maxByKey.second + 1, JSON.stringify({ nsBaseline, nsFilterARestored }))
    assert.ok(nsFilterARestored.maxByKey.first >= nsBaseline.maxByKey.first + 2.5, JSON.stringify({ nsBaseline, nsFilterARestored }))
    await firstNsRow.click()
    await waitUntil(async() => (await firstNsRow.getAttribute('aria-pressed')) === 'false')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(nsCanvas, 'Workloads filter A clear did not settle')
    const nsFilterCleared = await measureDonutOuterRadii(nsCanvas, nsColors)
    assert.ok(nsFilterCleared.maxOverall <= nsBaseline.maxOverall + 1, JSON.stringify({ nsBaseline, nsFilterCleared }))

    // Clicking or focusing a partial row and then hovering a donut slice must replace the row tooltip with the chart tooltip and dismiss on Escape.
    await partialRowBtn.focus()
    await page.locator('.t-popup__content:visible', { hasText: /confirmed allocations only/i }).first().waitFor()
    await page.mouse.move(greenSlicePoint.x, greenSlicePoint.y, { steps: 1 })
    const desktopChartTip = page.locator('.vgpu-donut-tooltip:visible', { hasText: 'ml-inference' }).first()
    await desktopChartTip.waitFor()
    await waitUntil(async() => (await countVisibleTooltips()).td === 0)
    assert.deepEqual(await countVisibleTooltips(), { td: 0, chart: 1, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)

    // Same-point click after Escape (zero mousemove) toggles filter, re-syncs tooltip policy so Escape clears it,
    // and a second same-point click + Tab to center replaces the chart tooltip with only the center tooltip.
    await page.mouse.down()
    await page.mouse.up()
    await waitUntil(async() => (await secondNsRow.getAttribute('aria-pressed')) === 'true')
    await desktopChartTip.waitFor()
    assert.deepEqual(await countVisibleTooltips(), { td: 0, chart: 1, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)

    await page.mouse.down()
    await page.mouse.up()
    await waitUntil(async() => (await secondNsRow.getAttribute('aria-pressed')) === 'false')
    await desktopChartTip.waitFor()
    assert.deepEqual(await countVisibleTooltips(), { td: 0, chart: 1, total: 1 })
    await centerTrigger.focus()
    await centerPopup.waitFor()
    await waitUntil(async() => (await countVisibleTooltips()).total === 1)
    assert.deepEqual(await countVisibleTooltips(), { td: 1, chart: 0, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)

    // Same-point mousewheel after Escape also re-registers the chart tooltip so Escape dismisses it cleanly.
    await page.mouse.wheel(0, 10)
    await desktopChartTip.waitFor()
    assert.deepEqual(await countVisibleTooltips(), { td: 0, chart: 1, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
    await page.mouse.move(4, 4, { steps: 1 })

    // 3. Overcommitted namespace allocation highlights donut center in warning red (.is-over).
    payloadMode = 'overcommit'
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    const overCenter = page.locator('.workload-ns-card .ns-dist__center-main.is-over')
    await overCenter.waitFor()
    assert.equal((await overCenter.textContent()).trim(), '125%')
    assert.equal(await overCenter.evaluate((el) => getComputedStyle(el).color), 'rgb(213, 73, 65)')
    assert.match((await page.locator('.workload-ns-card .ns-dist__foot-label').textContent()).trim(), /Overcommitted by 32 GiB/)

    // 4. DONUT-03 & DONUT-05 at 390px collapsed: large unconfirmed totals fit inner hole and lab-team-a/b stay legible.
    payloadMode = 'fallback-large'
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-ns-card .ns-dist__foot-label', { hasText: 'Cluster capacity unconfirmed' }).waitFor()
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await page.setViewportSize({ width: 390, height: 844 })
    await waitForSidebar(page)

    const memMetrics = await measureNsDist()
    assert.equal(memMetrics.centerMainText, '2296.88')
    assert.equal(memMetrics.centerMainFitsHole && memMetrics.centerSubFitsHole && !memMetrics.footClipped && !memMetrics.docOverflowX, true, JSON.stringify(memMetrics))

    await page.locator('.workload-ns-card').getByRole('button', { name: 'Compute', exact: true }).click()
    await page.locator('.workload-ns-card .ns-dist__foot-label', { hasText: 'Share of known allocations' }).waitFor()
    const compMetrics = await measureNsDist()
    assert.equal(compMetrics.centerMainText, '46.33')
    assert.equal(compMetrics.centerSubText, 'card eq.')
    assert.equal(compMetrics.centerMainFitsHole && compMetrics.centerSubFitsHole && !compMetrics.footClipped && !compMetrics.docOverflowX, true, JSON.stringify(compMetrics))
    assert.ok(compMetrics.listTop >= compMetrics.chartBottom - 1, '390px must stack donut above list')
    assert.equal(compMetrics.rows.find((row) => row.text === 'lab-team-a')?.nsClipped, false, JSON.stringify(compMetrics))
    assert.equal(compMetrics.rows.find((row) => row.text === 'lab-team-b')?.nsClipped, false, JSON.stringify(compMetrics))

    // Two partial rows: focusing row 0 then hovering row 1 must keep at most one visible tooltip and dismiss cleanly on Escape.
    const partialRows = page.locator('.workload-ns-card .ns-dist__row', { has: page.locator('.ns-dist__value--partial') })
    await partialRows.nth(0).focus()
    await page.locator('.t-popup__content:visible', { hasText: /confirmed allocations only/i }).first().waitFor()
    const row0TipBox = await page.locator('.t-popup__content:visible').first().boundingBox()
    await partialRows.nth(1).locator('.ns-dist__value--partial').hover()
    await waitUntil(async() => {
      const counts = await countVisibleTooltips()
      if (counts.total !== 1 || counts.td !== 1) return false
      const box = await page.locator('.t-popup__content:visible').first().boundingBox()
      return Boolean(box && row0TipBox && Math.abs(box.y - row0TipBox.y) > 8)
    }, 'Hovering second partial row did not move the single active tooltip')
    assert.deepEqual(await countVisibleTooltips(), { td: 1, chart: 0, total: 1 })
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
    await page.mouse.move(4, 4, { steps: 1 })

    // Focusing lab-npu row then hovering its donut slice at 390px must dismiss the row tooltip, keep the chart tooltip inside the viewport, and close on Escape.
    const narrowCanvas = page.locator('.workload-ns-card .ns-dist__canvas canvas').first()
    await waitForCanvasSettled(narrowCanvas, '390px Workloads donut did not settle')
    const narrowSlicePoint = await findDonutSlicePoint(narrowCanvas, nsColors.first)
    assert.ok(narrowSlicePoint, 'Expected painted slice on 390px Workloads donut')
    await page.locator('.workload-ns-card').getByRole('button', { name: 'Compute', exact: true }).focus()
    await partialRows.nth(0).focus()
    await page.locator('.t-popup__content:visible', { hasText: /confirmed allocations only/i }).first().waitFor()
    await page.mouse.move(narrowSlicePoint.x, narrowSlicePoint.y, { steps: 1 })
    const narrowChartTip = page.locator('.vgpu-donut-tooltip:visible', { hasText: 'lab-npu' }).first()
    await narrowChartTip.waitFor()
    await waitUntil(async() => (await countVisibleTooltips()).td === 0)
    assert.deepEqual(await countVisibleTooltips(), { td: 0, chart: 1, total: 1 })
    const narrowBounds = await page.evaluate(() => {
      const tip = document.querySelector('.vgpu-donut-tooltip')
      const rect = tip ? tip.getBoundingClientRect() : null
      return {
        scrollWidth: document.documentElement.scrollWidth,
        innerWidth: window.innerWidth,
        left: rect ? Math.round(rect.left) : -1,
        right: rect ? Math.round(rect.right) : 9999,
      }
    })
    assert.ok(narrowBounds.scrollWidth <= narrowBounds.innerWidth + 1, JSON.stringify(narrowBounds))
    assert.ok(narrowBounds.left >= 0 && narrowBounds.right <= narrowBounds.innerWidth + 1, JSON.stringify(narrowBounds))
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
    await page.mouse.move(4, 4, { steps: 1 })

    // Pure slice hover (focus kept on Compute tab) also closes on Escape.
    await page.locator('.workload-ns-card').getByRole('button', { name: 'Compute', exact: true }).focus()
    await page.mouse.move(narrowSlicePoint.x, narrowSlicePoint.y, { steps: 1 })
    await narrowChartTip.waitFor()
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await countVisibleTooltips()).total === 0)
  })
})

test('scheduling diagnostics exposes mixed-group pending trigger, fragmentation ratio, collapsed noise, and bind-failed auto-expanded records', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  const fragScheduling = {
    name: 'mixed-train-pend-0',
    namespace: 'ml',
    uid: 'pod-mixed-pend',
    createdAt: '2026-12-07T09:00:00Z',
    schedulerName: 'hami-scheduler',
    stage: 'waiting',
    reasonCodes: ['CardInsufficientMemory', 'AllocatedCardsInsufficientRequest', 'NodeUnregistered'],
    reasonSource: 'hami',
    totalNodes: 50,
    reasonBreakdown: [
      { code: 'NodeUnregistered', source: 'hami', nodeCount: 48, background: true },
      { code: 'AllocatedCardsInsufficientRequest', source: 'hami', nodeCount: 2, cardNumerator: 1, cardDenominator: 8, clauseGroup: 1, background: false },
      { code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 7, cardDenominator: 8, clauseGroup: 1, background: false },
    ],
    requests: [{
      container: 'trainer',
      containerKind: 'regular',
      resources: [
        { name: 'nvidia.com/gpu', value: '2', kind: 'count', vendor: 'NVIDIA' },
        { name: 'nvidia.com/gpumem', value: '24576', unit: 'MiB', kind: 'memory', vendor: 'NVIDIA' },
      ],
    }],
  }
  const bindFailScheduling = {
    name: 'bind-stuck-0',
    namespace: 'ml',
    uid: 'pod-bind-stuck',
    createdAt: '2026-12-07T09:10:00Z',
    schedulerName: 'hami-scheduler',
    stage: 'waiting',
    diagnosticStage: 'preallocated',
    failureCode: '',
    preallocated: true,
    preallocatedNode: 'gpu-02',
    bindPhase: 'allocating',
    reasonCodes: ['UnknownSchedulingReason'],
    reasonSource: 'unknown',
    requests: [{
      container: 'worker',
      containerKind: 'regular',
      resources: [{ name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' }],
    }],
  }

  for (const { locale, pendingTab, pendingBadge, fragMatched, bgPattern, bindStage, nextStepText } of [
    { locale: 'en-US', pendingTab: 'Pending 2', pendingBadge: '3 Pods pending', fragMatched: /matched only 1 of 8 cards.*other 7/i, bgPattern: /48 other non-candidate/i, bindStage: 'Binding failed', nextStepText: /View node capacity/ },
    { locale: 'zh-CN', pendingTab: '待调度 2', pendingBadge: '3 个 Pod 待调度', fragMatched: /每台仅 1 张卡满足条件（其余 7 张/, bgPattern: /另有 48 台未纳入候选/, bindStage: '绑定失败', nextStepText: /查看节点容量/ },
  ]) {
    await suite.withPage({ locale, viewport: { width: 1440, height: 1000 } }, async(page) => {
      const requestedUIDs = []
      let bindFetchCount = 0
      await page.route(workloadGroupListPattern, (route) => route.fulfill({
        json: {
          ...makeWorkloadListResponse([
            {
              ...workloadGroupFixture({ uid: 'dep-mixed', name: 'mixed-train', namespace: 'ml', status: 'degraded', memoryMib: '8192', computeCores: 20 }),
              pods: 4, readyPods: 0, pendingPods: 3, abnormalPods: 1,
              representativePodUid: 'pod-mixed-crash',
              representativeContainer: 'trainer',
              statusDetail: { containerState: 'Waiting', reason: 'CrashLoopBackOff', restartCount: 4 },
              scheduling: fragScheduling,
            },
            {
              ...workloadGroupFixture({ uid: 'pod-bind-stuck', name: 'bind-stuck-0', namespace: 'ml', kind: 'Pod', status: 'pending', memoryMib: '0', computeCores: 0 }),
              pods: 1, readyPods: 0, pendingPods: 1, abnormalPods: 0,
              allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
              scheduling: bindFailScheduling,
            },
          ], {
            statusCounts: { all: 2, abnormal: 1, pending: 1, waiting: 0, success: 0, closed: 0 },
          }),
          pendingMatchingGroups: 2,
        },
      }))

      await page.route('**/api/v1/scheduling/pods/*/*?*', (route) => {
        const url = new URL(route.request().url())
        const uid = url.searchParams.get('uid')
        requestedUIDs.push(uid)
        if (uid === 'pod-mixed-pend') {
          return route.fulfill({
            json: {
              pod: {
                ...fragScheduling,
                lastFeedbackAt: '2026-12-07T09:20:00Z',
                condition: { status: 'False', reason: 'Unschedulable', message: '0/50 nodes are available: 48 node unregistered, 2 1/8 AllocatedCardsInsufficientRequest, 7/8 CardInsufficientMemory.', transitionAt: '2026-12-07T09:01:00Z' },
              },
              events: [{ uid: 'ev-1', reason: 'FailedScheduling', type: 'Warning', source: 'hami-scheduler', message: '0/50 nodes are available: ...', lastObservedAt: '2026-12-07T09:20:00Z', count: 5 }],
              eventStatus: 'available',
              eventsFetchedAt: '2026-12-07T09:21:00Z',
            },
          })
        }
        bindFetchCount += 1
        if (bindFetchCount === 1) {
          return route.fulfill({
            json: {
              pod: {
                ...bindFailScheduling,
                diagnosticStage: 'preallocated',
                failureCode: '',
                lastFeedbackAt: '2026-12-07T09:11:00Z',
              },
              events: [],
              eventStatus: 'empty',
              eventsFetchedAt: '2026-12-07T09:11:05Z',
              targetNodeUid: 'node-uid-gpu-02',
            },
          })
        }
        return route.fulfill({
          json: {
            pod: {
              ...bindFailScheduling,
              diagnosticStage: 'bind_failed',
              failureCode: 'bind_failed',
              lastFeedbackAt: '2026-12-07T09:22:00Z',
              bindFailureAt: '2026-12-07T09:22:00Z',
              bindFailureMessage: 'node gpu-02 lock conflict',
              condition: { status: 'False', reason: 'Unschedulable', message: 'binding rejected: node gpu-02 lock conflict', transitionAt: '2026-12-07T09:11:00Z' },
            },
            events: [{ uid: 'ev-2', reason: 'BindingFailed', type: 'Warning', source: 'hami-scheduler', message: 'node gpu-02 lock conflict', lastObservedAt: '2026-12-07T09:22:00Z', count: 2 }],
            eventStatus: 'available',
            eventsFetchedAt: '2026-12-07T09:23:00Z',
            targetNodeUid: 'node-uid-gpu-02',
            nodeLock: {
              nodeName: 'gpu-02',
              nodeUid: 'node-uid-gpu-02',
              rawValue: '2026-12-07T09:21:00Z,ml,holder-pod-1',
              lockedAt: '2026-12-07T09:21:00Z',
              holderNamespace: 'ml',
              holderPodName: 'holder-pod-1',
              holderStatus: 'present',
              isSelfPod: false,
            },
          },
        })
      })

      await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
      await page.locator('.workload-status-filter').getByRole('button', { name: pendingTab, exact: true }).waitFor()
      // Single-Pod pending group shows the unified requested-resource pill, matching Container view.
      const bindRow = page.locator('tbody tr').filter({ hasText: 'bind-stuck-0' })
      await bindRow.locator('.task-gpu-cell--requested').waitFor()
      const mixedRow = page.locator('tbody tr').filter({ hasText: 'mixed-train' })
      assert.equal(await mixedRow.locator('.task-gpu-cell--requested').count(), 0)
      assert.match(await mixedRow.locator('.task-gpu-cell').getAttribute('title'), /3 pending Pods not included|另有 3 个待调度 Pod 未计入/)
      const mixedTrigger = page.locator('[data-testid="workload-group-pending-trigger"]', { hasText: pendingBadge })
      await mixedTrigger.waitFor()
      // Multi-pending group must NOT project one representative Pod's reason onto the whole group row.
      assert.doesNotMatch((await mixedTrigger.innerText()).trim(), /1\/8|memory|显存/i)
      assert.equal(requestedUIDs.length, 0, 'List view must not fetch scheduling detail/events before click')

      await mixedTrigger.click()
      const dialog = page.getByRole('dialog')
      await dialog.locator('[data-testid="sd-reasons"]').waitFor()
      assert.deepEqual(requestedUIDs, ['pod-mixed-pend'], 'Clicking mixed-group pending trigger must open exact pending Pod UID')
      const scopeLine = dialog.locator('[data-testid="sd-group-scope"]')
      await scopeLine.waitFor()
      assert.match(await scopeLine.locator('a').getAttribute('href'), /\/workloads\/dep-mixed/)
      assert.match(await dialog.locator('[data-testid="sd-reasons"]').innerText(), fragMatched)
      assert.match(await dialog.locator('[data-testid="sd-evidence-line"]').innerText(), /24 GiB/)
      assert.match(await dialog.locator('[data-testid="sd-next-step"]').innerText(), nextStepText)
      assert.equal(await dialog.locator('[data-testid="sd-hint"]').count(), 0, 'Self-evident capacity fragmentation omits redundant hint prose')
      await dialog.locator('[data-testid="sd-copy-summary"]').waitFor()
      const bg = dialog.locator('[data-testid="sd-background-noise"]')
      assert.match(await bg.locator('summary').innerText(), bgPattern)
      assert.equal(await bg.evaluate((el) => el.open), false, 'Background noise must stay collapsed by default')
      assert.equal(await dialog.locator('[data-testid="sd-constraints"]').evaluate((el) => el.open), false, 'Constraints stay collapsed by default on capacity failure')
      assert.equal(await dialog.locator('[data-testid="sd-records"]').evaluate((el) => el.open), false, 'Known reason keeps raw records collapsed')
      assert.ok((await dialog.locator('[data-testid="sd-last-feedback"] time').getAttribute('datetime')) === '2026-12-07T09:20:00Z')

      await dialog.locator('.scheduling-close').click()
      await page.locator('[data-testid="workload-group-pending-trigger"]', { hasText: /gpu-02/ }).click()
      // Normal preallocated state without failure evidence must show waiting hint, never "bind failed".
      await dialog.locator('[data-testid="sd-hint"]').waitFor()
      const prebindHint = (await dialog.locator('[data-testid="sd-hint"]').innerText()).trim()
      assert.doesNotMatch(prebindHint, /bind failed|绑定失败/i)
      assert.match(prebindHint, /awaiting bind|等待绑定/i)
      assert.equal(await dialog.locator('[data-testid="sd-records"]').evaluate((el) => el.open), false)

      await dialog.getByRole('button', { name: locale === 'zh-CN' ? '刷新调度信息' : 'Refresh scheduling information' }).click()
      await dialog.locator('[data-testid="sd-bind-failure"]').waitFor()
      assert.equal((await dialog.locator('[data-testid="sd-stage"]').innerText()).trim(), bindStage)
      assert.equal(await dialog.locator('[data-testid="sd-hint"]').count(), 1, 'Non-obvious bind failure retains a single concise hint')
      assert.match(await dialog.locator('[data-testid="sd-hint"]').innerText(), /bind failed|绑定失败/i)
      assert.match(await dialog.locator('[data-testid="sd-bind-failure"]').innerText(), /node gpu-02 lock conflict/)
      const lockFold = dialog.locator('[data-testid="sd-node-lock"]')
      await lockFold.waitFor()
      assert.equal(await lockFold.evaluate((el) => el.open), false, 'Live node lock annotation starts collapsed separately from bind failure event')
      await lockFold.locator('summary').click()
      assert.match(await lockFold.innerText(), /ml\/holder-pod-1/)
      assert.equal(await dialog.locator('[data-testid="sd-records"]').evaluate((el) => el.open), true, 'BindingFailed must auto-expand raw records')
    })
  }
})

test('scheduling drawer covers native NVIDIA, Pod transition to bound, allocation failure, forbidden events, and 390px bilingual layout', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  for (const { locale, nativeStage, boundText, allocStage, forbiddenMsg } of [
    { locale: 'en-US', nativeStage: 'Kubernetes pre-filter', boundText: /Assigned to a node/, allocStage: 'Bound, device allocation failed', forbiddenMsg: /Event access is not permitted/ },
    { locale: 'zh-CN', nativeStage: 'K8s 前置拦截', boundText: /已绑定节点/, allocStage: '已绑定，设备分配失败', forbiddenMsg: /没有读取事件的权限/ },
  ]) {
    await suite.withPage({ locale, viewport: { width: 390, height: 844 } }, async(page) => {
      let nativeRefreshCount = 0
      const nativeScheduling = {
        name: 'native-gpu-0', namespace: 'ml', uid: 'pod-native-0',
        createdAt: '2026-12-07T09:00:00Z', schedulerName: 'default-scheduler', stage: 'waiting',
        reasonCodes: ['ExtendedResourceUnavailable'], reasonSource: 'kubernetes',
        reasonBreakdown: [{ code: 'ExtendedResourceUnavailable', source: 'kubernetes', nodeCount: 2, resourceName: 'nvidia.com/gpu' }],
        requests: [{
          container: 'train',
          containerKind: 'regular',
          resources: [
            { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
            { name: 'accelerators.example.com/shared-accelerator-80gb-low-latency-inference', value: '1', kind: 'raw' },
          ],
        }],
      }
      const allocFailScheduling = {
        name: 'alloc-fail-0', namespace: 'ml', uid: 'pod-alloc-fail',
        createdAt: '2026-12-07T09:05:00Z', schedulerName: 'hami-scheduler', stage: 'allocation_failed',
        diagnosticStage: 'allocation_failed', failureCode: 'allocation_no_binding_pod',
        nodeName: 'gpu-03', bindPhase: 'failed', reasonCodes: ['UnexpectedAdmissionError'], reasonSource: 'hami',
        bindFailureAt: '2026-12-07T09:06:00Z', bindFailureMessage: 'no binding pod found on node gpu-03',
        requests: [{ container: 'serve', containerKind: 'regular', resources: [
          { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
          { name: 'nvidia.com/gpumem-percentage', value: '50', unit: '%', kind: 'memory_percentage', vendor: 'NVIDIA' },
        ] }],
      }

      await page.route(workloadGroupListPattern, (route) => route.fulfill({
        json: {
          ...makeWorkloadListResponse([
            {
              ...workloadGroupFixture({ uid: 'pod-native-0', name: 'native-gpu-0', namespace: 'ml', kind: 'Pod', status: 'pending', memoryMib: '0', computeCores: 0 }),
              pods: 1, readyPods: 0, pendingPods: 1, abnormalPods: 0,
              allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
              scheduling: nativeScheduling,
            },
            {
              ...workloadGroupFixture({ uid: 'pod-alloc-fail', name: 'alloc-fail-0', namespace: 'ml', kind: 'Pod', status: 'error', memoryMib: '0', computeCores: 0 }),
              pods: 1, readyPods: 0, pendingPods: 0, abnormalPods: 1,
              allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
              scheduling: allocFailScheduling,
            },
          ], { statusCounts: { all: 2, pending: 1, abnormal: 1, waiting: 0, success: 0, closed: 0 } }),
          pendingMatchingGroups: 1,
        },
      }))

      await page.route('**/api/v1/scheduling/pods/*/*?*', (route) => {
        const uid = new URL(route.request().url()).searchParams.get('uid')
        if (uid === 'pod-native-0') {
          nativeRefreshCount += 1
          if (nativeRefreshCount === 1) {
            return route.fulfill({
              json: {
                pod: {
                  ...nativeScheduling,
                  condition: { status: 'False', reason: 'Unschedulable', message: '0/2 nodes are available: 2 Insufficient nvidia.com/gpu.', transitionAt: '2026-12-07T09:00:30Z' },
                },
                events: [],
                eventStatus: 'forbidden',
                eventsFetchedAt: '2026-12-07T09:10:00Z',
              },
            })
          }
          return route.fulfill({
            json: {
              pod: {
                ...nativeScheduling,
                stage: 'bound', diagnosticStage: 'bound', failureCode: '', nodeName: 'native-a100', bindPhase: 'success', allocatedContainers: ['train'],
                condition: { status: 'True', reason: '', message: '', transitionAt: '2026-12-07T09:11:00Z' },
              },
              events: [{ uid: 'ev-bound', reason: 'Scheduled', type: 'Normal', source: 'default-scheduler', message: 'Successfully assigned ml/native-gpu-0 to native-a100', lastObservedAt: '2026-12-07T09:11:00Z', count: 1 }],
              eventStatus: 'available',
              eventsFetchedAt: '2026-12-07T09:11:05Z',
              targetNodeUid: 'node-uid-native-a100',
            },
          })
        }
        return route.fulfill({
          json: {
            pod: {
              ...allocFailScheduling,
              lastFeedbackAt: '2026-12-07T09:06:00Z',
              condition: { status: 'True', reason: '', message: '', transitionAt: '2026-12-07T09:05:30Z' },
            },
            events: [{ uid: 'ev-alloc-fail', reason: 'UnexpectedAdmissionError', type: 'Warning', source: 'kubelet', message: 'no binding pod found on node gpu-03', lastObservedAt: '2026-12-07T09:06:00Z', count: 1 }],
            eventStatus: 'available',
            eventsFetchedAt: '2026-12-07T09:07:00Z',
            targetNodeUid: 'node-uid-gpu-03',
          },
        })
      })

      await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
      // Requested resource pills with long raw keys must stay single-line (never wrap segment 0).
      const requestedPillHeight = await page.locator('.task-gpu-cell--requested').first().evaluate((el) => Math.round(el.getBoundingClientRect().height))
      assert.ok(requestedPillHeight <= 36, `Expected single-line requested pill (<=36px), got ${requestedPillHeight}px`)
      // 1. Native NVIDIA shortage with 403 events must NOT escalate to platform fault.
      await page.locator('[data-testid="workload-group-pending-trigger"]').first().click()
      const dialog = page.getByRole('dialog')
      await dialog.locator('[data-testid="sd-stage"]').waitFor()
      assert.equal((await dialog.locator('[data-testid="sd-stage"]').innerText()).trim(), nativeStage)
      assert.doesNotMatch(await dialog.innerText(), /平台故障|Platform fault/i)
      await dialog.getByText(forbiddenMsg).waitFor()
      // Narrow 390px drawer (including expanded long custom resource keys) must not overflow horizontally.
      await dialog.locator('[data-testid="sd-constraints"] summary').click()
      const overflowPx = await dialog.locator('.scheduling-content').evaluate((el) => el.scrollWidth - el.clientWidth)
      assert.ok(overflowPx <= 2, `Expected no horizontal overflow at 390px, got ${overflowPx}px`)

      // 2. Same Pod transitions from pending -> bound on refresh, clearing old capacity warnings.
      await dialog.getByRole('button', { name: locale === 'zh-CN' ? '刷新调度信息' : 'Refresh scheduling information' }).click()
      await dialog.locator('[data-testid="sd-headline"]').filter({ hasText: boundText }).waitFor()
      assert.equal(await dialog.locator('[data-testid="sd-reasons"]').count(), 0)

      // 3. Device allocation failure on gpu-03 links to verified node and auto-expands records.
      await dialog.locator('.scheduling-close').click()
      await page.locator('[data-testid="workload-group-pending-trigger"]').nth(1).click()
      await dialog.locator('[data-testid="sd-bind-failure"]').waitFor()
      assert.equal((await dialog.locator('[data-testid="sd-stage"]').innerText()).trim(), allocStage)
      assert.equal(await dialog.locator('[data-testid="sd-records"]').evaluate((el) => el.open), true)
      assert.match(await dialog.locator('[data-testid="sd-next-link"]').getAttribute('href'), /\/nodes\/node-uid-gpu-03/)
    })
  }
})

test('partial GPU model constraint action navigates to accelerators keyword search and displays all matching A100 variants', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  for (const { locale, actionLabel, copyFailedText } of [
    { locale: 'en-US', actionLabel: 'Search NVIDIA-A100', copyFailedText: 'Copy failed' },
    { locale: 'zh-CN', actionLabel: '搜索 NVIDIA-A100', copyFailedText: '复制失败' },
  ]) {
    await suite.withPage({ locale, viewport: { width: 1280, height: 900 } }, async(page) => {
      const pctScheduling = {
        name: 'vllm-pct-0', namespace: 'inference', uid: 'pod-pct-model',
        createdAt: '2026-12-07T09:05:00Z', schedulerName: 'hami-scheduler', stage: 'waiting',
        reasonCodes: ['CardInsufficientMemory'], reasonSource: 'hami',
        reasonBreakdown: [{ code: 'CardInsufficientMemory', source: 'hami', nodeCount: 2, cardNumerator: 8, cardDenominator: 8, clauseGroup: 1 }],
        constraints: [{ name: 'nvidia.com/use-gputype', value: 'NVIDIA-A100', kind: 'useGpuType' }],
        requests: [{
          container: 'serve', containerKind: 'regular',
          resources: [
            { name: 'nvidia.com/gpu', value: '1', kind: 'count', vendor: 'NVIDIA' },
            { name: 'nvidia.com/gpumem-percentage', value: '50', unit: '%', kind: 'memory_percentage', vendor: 'NVIDIA' },
          ],
        }],
      }
      const node = { name: 'gpu-01', uid: 'node-uid-1', ready: true, schedulable: true, physicalDevices: 3 }
      const devices = [
        { node: 'gpu-01', provider: 'NVIDIA', deviceId: 'GPU-a100-80g', model: 'NVIDIA-A100-SXM4-80GB', healthy: true },
        { node: 'gpu-01', provider: 'NVIDIA', deviceId: 'GPU-a100-40g', model: 'NVIDIA-A100-PCIE-40GB', healthy: true },
        { node: 'gpu-01', provider: 'NVIDIA', deviceId: 'GPU-h100-80g', model: 'NVIDIA-H100-80GB', healthy: true },
      ]

      await page.route(workloadGroupListPattern, (route) => route.fulfill({
        json: {
          ...makeWorkloadListResponse([
            {
              ...workloadGroupFixture({ uid: 'pod-pct-model', name: 'vllm-pct-0', namespace: 'inference', kind: 'Pod', status: 'pending', memoryMib: '0', computeCores: 0 }),
              pods: 1, readyPods: 0, pendingPods: 1, abnormalPods: 0,
              allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
              scheduling: pctScheduling,
            },
          ], { statusCounts: { all: 1, pending: 1, abnormal: 0, waiting: 0, success: 0, closed: 0 } }),
          pendingMatchingGroups: 1,
        },
      }))
      await page.route('**/api/v1/scheduling/pods/*/*?*', (route) => route.fulfill({
        json: {
          pod: { ...pctScheduling, lastFeedbackAt: '2026-12-07T09:10:00Z' },
          events: [], eventStatus: 'available', eventsFetchedAt: '2026-12-07T09:11:00Z',
        },
      }))
      await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({
        json: makePhysicalInventory([node], devices),
      }))
      await page.route((url) => url.pathname.endsWith('/api/v1/devices'), (route) => route.fulfill({
        json: {
          list: devices.map((d) => ({
            nodeName: node.name, nodeUid: node.uid, uuid: d.deviceId, type: d.model, vendor: d.provider, health: true,
          })),
        },
      }))

      await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="workload-group-pending-trigger"]').first().click()
      const dialog = page.getByRole('dialog')
      const link = dialog.locator('[data-testid="sd-next-link"]')
      await link.waitFor()
      // Verify clipboard copy failure feedback stays visible outside the collapsed records fold.
      assert.equal(await dialog.locator('[data-testid="sd-records"]').evaluate((el) => el.open), false)
      await page.evaluate(() => {
        Object.defineProperty(navigator, 'clipboard', {
          configurable: true,
          value: { writeText: () => Promise.reject(new DOMException('Denied', 'NotAllowedError')) },
        })
      })
      await dialog.locator('[data-testid="sd-copy-summary"]').click()
      const copyNotice = dialog.locator('[role="status"]', { hasText: copyFailedText })
      await copyNotice.waitFor({ state: 'visible' })
      assert.equal((await copyNotice.boundingBox()).height > 0, true)
      assert.equal((await link.innerText()).trim(), actionLabel)
      await link.click()
      await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('q') === 'NVIDIA-A100' && !url.searchParams.has('type'))
      await page.locator('tbody tr', { hasText: 'GPU-a100-80g' }).waitFor()
      await page.locator('tbody tr', { hasText: 'GPU-a100-40g' }).waitFor()
      assert.equal(await page.locator('tbody tr', { hasText: 'GPU-h100-80g' }).count(), 0, 'Unrelated H100 card must be filtered out')
    })
  }
})

test('workloads list distinguishes unconfirmed allocations, node-scoped duplicate device IDs, and keeps detail links aligned on 503', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'zh', viewport: { width: 1280, height: 900 } }, async(page) => {
    const requestedQueries = []
    let failNodeB = false
    const nodesFixture = {
      list: [
        { name: 'node-a', uid: 'node-a-uid', ip: '10.0.0.1' },
        { name: 'node-b', uid: 'node-b-uid', ip: '10.0.0.2' },
      ],
    }
    const devicesFixture = {
      list: [
        { uuid: 'NPU-0', nodeName: 'node-a', nodeUid: 'node-a-uid', type: 'Ascend910B', vendor: 'Ascend', health: true },
        { uuid: 'NPU-0', nodeName: 'node-b', nodeUid: 'node-b-uid', type: 'Ascend910B', vendor: 'Ascend', health: true },
      ],
    }
    const makeRow = ({ nodeName, nodeUid, memMib, hasAllocation = true, hasUnconfirmed = false, name = 'train', uid = 'train-uid' }) => ({
      ...workloadGroupFixture({ uid, name, namespace: 'ml', kind: 'Deployment', status: 'success', memoryMib: String(memMib), computeCores: 0 }),
      pods: 1,
      readyPods: 1,
      pendingPods: 0,
      abnormalPods: 0,
      nodes: [{ uid: nodeUid, name: nodeName }],
      allocated: { hasAllocation, hasUnconfirmed, cardCount: hasAllocation ? 1 : 0, vgpuCount: hasAllocation ? 1 : 0, coresKnown: true, computeCores: 0, memoryMib: String(memMib) },
      scopedAllocated: hasAllocation ? { hasAllocation: true, hasUnconfirmed, cardCount: 1, vgpuCount: 1, coresKnown: true, computeCores: 0, memoryMib: String(memMib) } : null,
    })

    await page.route((url) => url.pathname.endsWith('/api/v1/nodes'), (route) => route.fulfill({ json: nodesFixture }))
    await page.route((url) => url.pathname.endsWith('/api/v1/devices'), (route) => route.fulfill({ json: devicesFixture }))
    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      const nodeName = url.searchParams.get('node_name') || ''
      const deviceId = url.searchParams.get('device_id') || ''
      requestedQueries.push({ nodeName, deviceId })
      if (failNodeB && nodeName === 'node-b') {
        return route.fulfill({ status: 503, json: { code: 503, reason: 'UNAVAILABLE', message: 'temporarily unavailable' } })
      }
      if (nodeName === 'node-a' && deviceId === 'NPU-0') {
        return route.fulfill({
          json: makeWorkloadListResponse([makeRow({ nodeName: 'node-a', nodeUid: 'node-a-uid', memMib: 1024 })], {
            nodeCounts: { 'node-a': 1, 'node-b': 1 },
            deviceCounts: { 'NPU-0': 1 },
          }),
        })
      }
      if (nodeName === 'node-b' && deviceId === 'NPU-0') {
        return route.fulfill({
          json: makeWorkloadListResponse([makeRow({ nodeName: 'node-b', nodeUid: 'node-b-uid', memMib: 2048 })], {
            nodeCounts: { 'node-a': 1, 'node-b': 1 },
            deviceCounts: { 'NPU-0': 1 },
          }),
        })
      }
      return route.fulfill({
        json: makeWorkloadListResponse([
          makeRow({ nodeName: 'node-a', nodeUid: 'node-a-uid', memMib: 3072, name: 'train', uid: 'train-uid' }),
          makeRow({ nodeName: 'node-a', nodeUid: 'node-a-uid', memMib: 0, hasAllocation: false, hasUnconfirmed: true, name: 'unconfirmed-only', uid: 'unc-uid' }),
        ], {
          nodeCounts: { 'node-a': 2, 'node-b': 1 },
          deviceCounts: { 'NPU-0': 1 },
        }),
      })
    })

    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    const unconfRow = page.locator('tbody tr', { hasText: 'unconfirmed-only' })
    await unconfRow.waitFor()
    assert.match(await unconfRow.innerText(), /分配未确认/)
    assert.doesNotMatch(await unconfRow.innerText(), /暂未分配算力卡/)

    // Select node-a's NPU-0 from the card facet without selecting node-b's NPU-0.
    const filterButton = page.locator('.workload-filters .filter-popover-trigger')
    const popover = page.locator('.filter-popover')
    await filterButton.click()
    await popover.waitFor()
    await popover.locator('.filter-rail-item', { hasText: '算力卡' }).click()
    const nodeAOpt = popover.locator('.filter-option', { hasText: 'node-a' })
    await nodeAOpt.waitFor()
    // Duplicate UUID across nodes must not copy cross-node count onto per-node options.
    assert.equal(await nodeAOpt.locator('.select-option-label__count').count(), 0)
    await nodeAOpt.click()

    await waitUntil(async() => {
      const href = await page.locator('tbody tr', { hasText: 'train' }).locator('a.workload-group-name').getAttribute('href')
      return Boolean(href && href.includes('deviceId=NPU-0') && href.includes('nodeUid=node-a-uid'))
    }, 'Clicking node-a NPU-0 did not apply node-a scoped query and detail link')
    assert.match(await page.locator('tbody tr', { hasText: 'train' }).innerText(), /1 GiB/)
    assert.equal(requestedQueries.some((q) => q.nodeName === 'node-a' && q.deviceId === 'NPU-0'), true)

    // Switch node to node-b while backend returns 503: displayed rows and detail link must remain pinned to node-a.
    failNodeB = true
    await popover.locator('.filter-rail-item', { hasText: '节点' }).click()
    await popover.locator('.filter-option', { hasText: 'node-b' }).click()
    await page.locator('[role="alert"]', { hasText: /刷新失败/ }).waitFor()
    const staleHref = await page.locator('tbody tr', { hasText: 'train' }).locator('a.workload-group-name').getAttribute('href')
    assert.equal(staleHref.includes('nodeUid=node-a-uid'), true, `Detail link drifted to node-b after 503: ${staleHref}`)
    assert.equal(staleHref.includes('nodeUid=node-b-uid'), false)
  })
})
