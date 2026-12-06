import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  assertRefreshAnimation,
  basePath,
  captureTrendScreenshot,
  findDonutSlicePoint,
  fulfillWorkloadFixture,
  isWorkloadSummaryQuery,
  measureDonutOuterRadii,
  readWorkloadQuery,
  waitForCanvasSettled,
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

test('workload rankings stay anchored independently of list filters and container expansion', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
}, { timeout: 60_000 })

test('workload list exposes deterministic loading, empty, error and refresh states', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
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
    }
  })
}, { timeout: 60_000 })

test('workload status segments keep same-selection no-op behavior when shared controls emit activation', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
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
  })
})

test('workload status labels stay concise while accessible help explains container evidence', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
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
  })
}, { timeout: 60_000 })

test('one workload table combines pending requests and allocations with shared filters and pagination', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
    }
  })
}, { timeout: 60_000 })

test('a GPU container assigned without HAMi allocation opens diagnosis with its real startup status', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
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
  })
}, { timeout: 30_000 })

test('closing a scheduling diagnosis prevents its delayed response from replacing another Pod', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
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
    }
  })
}, { timeout: 30_000 })

test('scheduling loading preserves its snapshot and refresh record position', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const locale of ['en-US', 'zh-CN']) {
    await t.test(locale, async() => {
      await suite.withPage({ locale, viewport: { width: 1280, height: 1000 } }, async(page) => {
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
        }
      })
    })
  }
})

test('workload keywords search after a pause, at once on Enter or clear, and not during IME composition', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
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
  })
})

test('pending scheduling drawer stays open on 200, partial compute hides free bar, and view toggle failure clears stale rows', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
})

test('selecting a namespace in WorkloadTop from Container view preserves active filters, stays in Container view, and surfaces refresh error on failure', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
})

test('WorkloadTop handles unconfirmed memory, missing capacity with partial metrics, and refresh failure alerts while preserving data', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
})

test('PR 2 covers overview workload help copy, multi-node +1 keyboard access, and container view bookmark cleanup', async() => {
  const target = await suite.getTarget()

  for (const locale of ['en-US', 'zh-CN']) {
    await suite.withPage({ locale, viewport: { width: 1440, height: 1000 } }, async(page) => {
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
    })
  }

  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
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
  })
})

test('WorkloadTop donut keeps namespace labels legible and wraps footnotes across narrow desktop viewports', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {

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
  })
})
