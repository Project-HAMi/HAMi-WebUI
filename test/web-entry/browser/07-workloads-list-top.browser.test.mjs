import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  makeContainer,
  makeContainerRecord,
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

      // Pending diagnosis drawer: 403 notice, Esc tooltip before drawer, bound replacement, plain-text evidence, 409 & 404 transitions.
      await pendingEntry.click()
      await dialog.waitFor()
      await waitUntil(() => detailRequests === 1)
      firstDetail.release()
      await dialog.getByText('Event access is not permitted. The Pod scheduling condition is still available.', { exact: true }).waitFor()
      const recordsSummary = dialog.locator('summary').filter({ hasText: 'Original scheduling records' })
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
      await dialog.locator('summary').filter({ hasText: 'Original scheduling records' }).click()
      await dialog.getByText('Historical CardInsufficientMemory <b>literal evidence</b>', { exact: true }).waitFor()
      assert.equal(await dialog.locator('pre b').count(), 0, 'Original messages must remain plain text')

      detailMode = 'recreated'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'A new Pod has been created with the same name' }).waitFor()

      detailMode = 'gone'
      await dialog.getByRole('button', { name: 'Refresh scheduling information', exact: true }).click()
      await dialog.getByRole('alert').filter({ hasText: 'This Pod no longer exists' }).waitFor()
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      assert.equal(detailRequests, 4)
    } finally {
      firstDetail.release()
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
      assert.ok((await dialog.locator('.scheduling-summary').innerText()).includes('hami-scheduler'))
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
          constraints: [{ name: 'amd.com/link-bind', value: 'true' }],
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

    // 1. Desktop EN (1280 expanded): center hole fit, wrapping footnote, legible namespace rows.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-ns-card .ns-dist__unknown').waitFor()
    assert.match(await page.locator('.workload-ns-card').ariaSnapshot(), /≥43\.8%/)
    const desktopMetrics = await measureNsDist()
    assert.equal(desktopMetrics.docOverflowX, false, JSON.stringify(desktopMetrics))
    assert.ok(desktopMetrics.chartWidth >= 136 && desktopMetrics.chartWidth <= 144, JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.centerMainFitsHole, true, JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.footWhiteSpace, 'normal', JSON.stringify(desktopMetrics))
    assert.equal(desktopMetrics.footClipped, false, JSON.stringify(desktopMetrics))
    for (const row of desktopMetrics.rows) {
      assert.ok(row.identityWidth >= 90 && !row.nsClipped && row.countStackedBelow, JSON.stringify(row))
    }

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

    // 3. F06: Overcommitted namespace allocation highlights donut center in warning red (.is-over).
    payloadMode = 'overcommit'
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    const overCenter = page.locator('.workload-ns-card .ns-dist__center-main.is-over')
    await overCenter.waitFor()
    assert.equal((await overCenter.textContent()).trim(), '≥125%')
    assert.equal(await overCenter.evaluate((el) => getComputedStyle(el).color), 'rgb(213, 73, 65)')
    assert.match((await page.locator('.workload-ns-card .ns-dist__foot-label').textContent()).trim(), /Overcommitted by ≥32 GiB/)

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
    const compMetrics = await measureNsDist()
    assert.equal(compMetrics.centerMainText, '≥46.33')
    assert.equal(compMetrics.centerSubText, 'card eq.')
    assert.equal(compMetrics.centerMainFitsHole && compMetrics.centerSubFitsHole && !compMetrics.footClipped && !compMetrics.docOverflowX, true, JSON.stringify(compMetrics))
    assert.ok(compMetrics.listTop >= compMetrics.chartBottom - 1, '390px must stack donut above list')
    assert.equal(compMetrics.rows.find((row) => row.text === 'lab-team-a')?.nsClipped, false, JSON.stringify(compMetrics))
    assert.equal(compMetrics.rows.find((row) => row.text === 'lab-team-b')?.nsClipped, false, JSON.stringify(compMetrics))
  })
})
