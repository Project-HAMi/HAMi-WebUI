import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  basePath,
  captureTrendScreenshot,
  detailPodName,
  findDonutSlicePoint,
  fulfillWorkloadFixture,
  listFixture,
  longImageReference,
  measureDonutOuterRadii,
  physicalFixture,
  routePhysicalFixture,
  trackMonitorRequests,
  trackTrendRequests,
  waitForCanvasSettled,
  waitForChartPaint,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

async function assertMissingDetail(target, route) {
  await suite.withPage(async(page) => {
    const monitorRequests = trackMonitorRequests(page)
    const trendRequests = trackTrendRequests(page)
    await page.goto(`${target}${route}`, { waitUntil: 'domcontentloaded' })
    await page.locator('[data-testid="detail-page-missing"]').waitFor()
    assert.equal(
      await page.locator('[data-testid="detail-page-error"]').count(),
      0
    )
    await delay(100)
    assert.equal(
      monitorRequests.length + trendRequests.length,
      0,
      `Missing detail issued monitor requests: ${route}`
    )
  })
}

test('workload and detail views keep dense identity content readable', async() => {
  const target = await suite.getTarget()
  await suite.withPage({
    locale: 'en-US',
    viewport: { width: 1280, height: 900 }
  }, async(page) => {
    const podName =
      'distributed-training-pod-with-a-name-long-enough-to-require-ellipsis'
    const workloads = [
      {
        name: 'worker-left',
        appName: podName,
        podUid: 'pod-readable',
        namespace: 'research-space',
        nodeName: 'node-1',
        status: 'success',
        deviceIds: ['gpu-1'],
        allocatedCores: 30,
        allocatedMem: 2048,
        createTime: '2026-08-31T00:00:00Z'
      },
      {
        name: 'worker-right',
        appName: podName,
        podUid: 'pod-readable',
        namespace: 'research-space',
        nodeName: 'node-1',
        status: 'success',
        deviceIds: ['gpu-1'],
        allocatedCores: 30,
        allocatedMem: 2048,
        createTime: '2026-08-31T00:00:00Z'
      },
      {
        name: 'torch-two-gpu',
        appName: 'torch-two-gpu',
        podUid: 'pod-same-name',
        namespace: 'research-space',
        nodeName: 'node-1',
        status: 'success',
        deviceIds: ['gpu-1'],
        allocatedCores: 50,
        allocatedMem: 4096,
        createTime: '2026-08-31T00:00:00Z'
      }
    ]

    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { code: 0, items: workloads, total: workloads.length }))

    const assertIconGeometry = async(selector, outerSize = [40, 40]) => {
      const boxes = await page.locator(selector).evaluateAll((elements) =>
        elements.map((element) => {
          const icon = element.querySelector('svg')
          const outer = element.getBoundingClientRect()
          const inner = icon?.getBoundingClientRect()
          return {
            outer: [outer.width, outer.height],
            inner: [inner?.width ?? 0, inner?.height ?? 0]
          }
        })
      )
      assert.ok(boxes.length > 0, `No icons matched ${selector}`)
      for (const box of boxes) {
        assert.deepEqual(box.outer, outerSize)
        assert.deepEqual(box.inner, [20, 20])
      }
    }

    const assertNoHorizontalOverflow = async() => {
      const dimensions = await page.evaluate(() => ({
        document: document.documentElement.scrollWidth,
        viewport: window.innerWidth
      }))
      assert.ok(
        dimensions.document <= dimensions.viewport,
        `Page overflows horizontally: ${JSON.stringify(dimensions)}`
      )
    }

    await page.goto(
      `${target}${basePath}workloads?view=containers`,
      { waitUntil: 'domcontentloaded' }
    )
    const identities = page.locator('.workload-table .workload-identity')
    await identities.first().waitFor()
    assert.equal(await identities.count(), 3)
    assert.equal(
      (await identities.first().locator('.workload-pod-name').textContent()).trim(),
      'distribu…lipsis'
    )
    assert.equal(
      (await identities.first().locator('.workload-container-name').textContent()).trim(),
      'worker-left'
    )
    assert.equal(
      (await identities.nth(1).locator('.workload-container-name').textContent()).trim(),
      'worker-right'
    )
    const sameNameLink = identities.getByRole('link', { name: 'torch-two-gpu', exact: true })
    assert.equal(await sameNameLink.count(), 1)
    assert.equal(await sameNameLink.locator('.workload-pod-name').count(), 0)
    assert.equal(
      (await sameNameLink.locator('.workload-container-name').textContent()).trim(),
      'torch-two-gpu'
    )
    assert.equal(
      (await identities.first().locator('.workload-namespace-label').textContent()).trim(),
      'Namespace:'
    )
    assert.equal(
      (await identities.first().locator('.task-namespace-text').textContent()).trim(),
      'research-space'
    )
    const workloadLink = identities.first().getByRole('link')
    assert.equal(await workloadLink.count(), 1)
    assert.equal(await identities.first().locator('a').count(), 1)
    assert.equal(await workloadLink.getAttribute('aria-label'), `${podName} / worker-left`)
    await identities.first().locator('.workload-container-name .ellipsis-text').hover()
    assert.equal(
      await page.locator('[role="tooltip"].vgpu-long-text-tooltip:visible').count(),
      0
    )
    await sameNameLink.locator('.workload-container-name .ellipsis-text').hover()
    assert.equal(
      await page.locator('[role="tooltip"].vgpu-long-text-tooltip:visible').count(),
      0
    )
    await workloadLink.hover()
    const workloadLinkDecoration = await workloadLink.evaluate((element) => {
      const textRect = (target) => {
        const range = document.createRange()
        range.selectNodeContents(target)
        return range.getBoundingClientRect()
      }
      const label = element.querySelector('.workload-identity-label').getBoundingClientRect()
      const pod = element.querySelector('.workload-pod-name').getBoundingClientRect()
      const podText = element.querySelector('.workload-pod-name .ellipsis-text')
      const separator = element.querySelector('.workload-identity-separator')
      const container = element.querySelector('.workload-container-name').getBoundingClientRect()
      const decoration = getComputedStyle(element.querySelector('.workload-identity-label'), '::after')
      const podTextRect = textRect(podText)
      const separatorTextRect = textRect(separator)
      const containerTextRect = textRect(element.querySelector('.workload-container-name .ellipsis-text'))
      return {
        decorationBottom: decoration.bottom,
        decorationHeight: decoration.height,
        decorationColor: decoration.backgroundColor,
        linkColor: getComputedStyle(element).color,
        labelLeft: label.left,
        labelRight: label.right,
        podLeft: pod.left,
        containerRight: container.right,
        podHasSecondaryOverflow: podText.scrollWidth > podText.clientWidth,
        podTextBottom: podTextRect.bottom,
        separatorTextBottom: separatorTextRect.bottom,
        containerTextBottom: containerTextRect.bottom,
      }
    })
    assert.equal(workloadLinkDecoration.decorationBottom, '0px')
    assert.equal(workloadLinkDecoration.decorationHeight, '1px')
    assert.equal(workloadLinkDecoration.decorationColor, workloadLinkDecoration.linkColor)
    assert.ok(Math.abs(workloadLinkDecoration.labelLeft - workloadLinkDecoration.podLeft) <= 0.5)
    assert.ok(Math.abs(workloadLinkDecoration.labelRight - workloadLinkDecoration.containerRight) <= 0.5)
    assert.equal(workloadLinkDecoration.podHasSecondaryOverflow, false)
    assert.ok(Math.abs(workloadLinkDecoration.podTextBottom - workloadLinkDecoration.separatorTextBottom) <= 0.5)
    assert.ok(Math.abs(workloadLinkDecoration.separatorTextBottom - workloadLinkDecoration.containerTextBottom) <= 0.5)
    const namespaceAlignment = await identities.first().locator('.workload-namespace-line')
      .evaluate((element) => {
        const textRect = (target) => {
          const range = document.createRange()
          range.selectNodeContents(target)
          return range.getBoundingClientRect()
        }
        const label = textRect(element.querySelector('.workload-namespace-label'))
        const value = textRect(element.querySelector('.task-namespace-text .ellipsis-text'))
        return {
          topDelta: Math.abs(label.top - value.top),
          bottomDelta: Math.abs(label.bottom - value.bottom),
        }
      })
    assert.ok(namespaceAlignment.topDelta <= 0.5)
    assert.ok(namespaceAlignment.bottomDelta <= 0.5)
    const sameNameLayout = await sameNameLink.evaluate((element) => {
      const label = element.querySelector('.workload-identity-label').getBoundingClientRect()
      const container = element.querySelector('.workload-container-name').getBoundingClientRect()
      return {
        leftDelta: Math.abs(label.left - container.left),
        rightDelta: Math.abs(label.right - container.right),
      }
    })
    assert.ok(sameNameLayout.leftDelta <= 0.5)
    assert.ok(sameNameLayout.rightDelta <= 0.5)
    const firstRowLayout = await identities.first().locator('xpath=ancestor::tr')
      .evaluate((element) => ({ rowHeight: element.getBoundingClientRect().height }))
    assert.ok(
      firstRowLayout.rowHeight <= 76,
      `Workload row is too tall: ${JSON.stringify(firstRowLayout)}`
    )
    const primaryLayout = await identities.first().locator('.workload-identity-primary')
      .evaluate((element) => {
        const pod = element.querySelector('.workload-pod-name').getBoundingClientRect()
        const separator = element.querySelector('.workload-identity-separator').getBoundingClientRect()
        const container = element.querySelector('.workload-container-name').getBoundingClientRect()
        return {
          podToSeparator: separator.x - (pod.x + pod.width),
          separatorToContainer: container.x - (separator.x + separator.width),
        }
      })
    assert.ok(primaryLayout.podToSeparator >= 0 && primaryLayout.podToSeparator <= 7)
    assert.ok(primaryLayout.separatorToContainer >= 0 && primaryLayout.separatorToContainer <= 7)
    const containerLayout = await identities.first().locator('.workload-container-name .ellipsis-text')
      .evaluate((element) => ({
        clientWidth: element.clientWidth,
        scrollWidth: element.scrollWidth,
        flexShrink: getComputedStyle(element.closest('.workload-container-name')).flexShrink,
      }))
    assert.equal(containerLayout.clientWidth, containerLayout.scrollWidth)
    assert.equal(containerLayout.flexShrink, '0')
    await page.getByRole('columnheader', { name: 'Accelerator Configuration' }).waitFor()
    await assertIconGeometry('.task-name-icon-card')

    const podText = identities.first().locator('.ellipsis-text').first()
    await podText.hover()
    const podTooltip = page.locator('[role="tooltip"]').filter({ hasText: podName }).last()
    await podTooltip.waitFor({ state: 'visible' })
    assert.equal((await podTooltip.textContent()).trim(), podName)

    await page.goto(
      `${target}${basePath}workloads/pod-long-image/containers/long-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const detailIdentityRows = page.locator('.basic-info-summary .summary-item').filter({
      has: page.locator('.summary-identity-value')
    })
    await detailIdentityRows.first().waitFor()
    assert.equal(await detailIdentityRows.count(), 2)
    assert.equal(
      (await detailIdentityRows.nth(0).locator('.summary-identity-value').textContent()).trim(),
      detailPodName
    )
    assert.equal(
      (await detailIdentityRows.nth(1).locator('.summary-identity-value').textContent()).trim(),
      'long-image-worker'
    )
    assert.equal(await detailIdentityRows.locator('.ellipsis-text').count(), 0)
    const detailIdentityAlignment = await detailIdentityRows.evaluateAll((rows) =>
      rows.map((row) => {
        const label = row.querySelector('.summary-item-label').getBoundingClientRect()
        const value = row.querySelector('.summary-identity-value').getBoundingClientRect()
        return {
          centerDelta: Math.abs((label.top + label.bottom) / 2 - (value.top + value.bottom) / 2),
          overflowWrap: getComputedStyle(row.querySelector('.summary-identity-value')).overflowWrap,
        }
      })
    )
    for (const layout of detailIdentityAlignment) {
      assert.ok(layout.centerDelta <= 0.5, JSON.stringify(layout))
      assert.equal(layout.overflowWrap, 'anywhere')
    }
    const imageReference = page.locator('.summary-item-image .ellipsis-text')
    await imageReference.waitFor()
    assert.equal((await imageReference.textContent()).trim(), longImageReference)
    const imageLayout = await imageReference.evaluate((element) => {
      const style = getComputedStyle(element)
      return {
        clientWidth: element.clientWidth,
        overflow: style.overflow,
        scrollWidth: element.scrollWidth,
        textOverflow: style.textOverflow,
        whiteSpace: style.whiteSpace
      }
    })
    assert.equal(imageLayout.overflow, 'hidden')
    assert.equal(imageLayout.textOverflow, 'ellipsis')
    assert.equal(imageLayout.whiteSpace, 'nowrap')
    assert.ok(imageLayout.scrollWidth > imageLayout.clientWidth)
    await imageReference.hover()
    const imageTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip')
      .filter({ hasText: longImageReference })
      .last()
    await imageTooltip.waitFor({ state: 'visible' })
    assert.equal((await imageTooltip.textContent()).trim(), longImageReference)
    const imageTooltipBox = await imageTooltip.boundingBox()
    assert.ok(imageTooltipBox.width <= 320)
    assert.equal(
      await imageTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
      '320px'
    )
    await assertNoHorizontalOverflow()

    await page.goto(
      `${target}${basePath}workloads/pod-short-image/containers/short-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const shortImageReference = page.locator('.summary-item-image .ellipsis-text')
    await shortImageReference.waitFor()
    assert.equal(
      (await shortImageReference.textContent()).trim(),
      'example.invalid/worker:latest'
    )
    const shortImageLayout = await shortImageReference.evaluate((element) => ({
      clientWidth: element.clientWidth,
      cursor: getComputedStyle(element).cursor,
      scrollWidth: element.scrollWidth,
    }))
    assert.equal(shortImageLayout.clientWidth, shortImageLayout.scrollWidth)
    assert.notEqual(shortImageLayout.cursor, 'help')
    await shortImageReference.hover()
    await page.waitForTimeout(400)
    assert.equal(
      await page.locator('[role="tooltip"]:visible')
        .filter({ hasText: 'example.invalid/worker:latest' })
        .count(),
      0
    )

    await page.goto(
      `${target}${basePath}workloads/pod-multi-image/containers/multi-image-worker`,
      { waitUntil: 'domcontentloaded' }
    )
    const multiImageReference = page.locator('.summary-item-image .image-reference')
    await multiImageReference.waitFor()
    assert.equal(
      (await multiImageReference.textContent()).trim(),
      'example.invalid/worker:latest +1'
    )
    await page.mouse.move(0, 0)
    await multiImageReference.focus()
    const multiImageTooltip = page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'example.invalid/sidecar:latest' })
      .last()
    await multiImageTooltip.waitFor({ state: 'visible' })
    assert.equal(
      (await multiImageTooltip.textContent()).trim(),
      'example.invalid/worker:latest\nexample.invalid/sidecar:latest'
    )

    await multiImageReference.hover()
    await page.mouse.move(0, 0)
    assert.equal(await multiImageTooltip.isVisible(), true)
    await multiImageReference.press('Tab')
    await multiImageTooltip.waitFor({ state: 'hidden' })

    await multiImageReference.hover()
    await multiImageTooltip.waitFor({ state: 'visible' })
    await multiImageReference.focus()
    await multiImageReference.press('Tab')
    assert.equal(await multiImageTooltip.isVisible(), true)
    await page.mouse.move(0, 0)
    await multiImageTooltip.waitFor({ state: 'hidden' })

    await page.setViewportSize({ width: 300, height: 900 })
    await multiImageReference.focus()
    await multiImageTooltip.waitFor({ state: 'visible' })
    const narrowImageTooltipBox = await multiImageTooltip.boundingBox()
    assert.ok(narrowImageTooltipBox.width <= 268, JSON.stringify(narrowImageTooltipBox))
    await multiImageReference.press('Escape')
    await multiImageTooltip.waitFor({ state: 'hidden' })
    await page.setViewportSize({ width: 1280, height: 900 })

    await page.goto(
      `${target}${basePath}nodes`,
      { waitUntil: 'domcontentloaded' }
    )
    const nodeTable = page.locator('.node-table')
    await nodeTable.getByRole('columnheader', { name: 'Status' }).waitFor()
    assert.equal(await nodeTable.getByRole('columnheader', { name: 'Readiness' }).count(), 0)
    assert.equal(await nodeTable.getByRole('columnheader', { name: 'Scheduling' }).count(), 0)
    const readyRow = nodeTable.getByRole('row').filter({ hasText: 'node-1' })
    const notReadyRow = nodeTable.getByRole('row').filter({ hasText: '192.0.2.11' })
    assert.equal((await readyRow.textContent()).includes('Schedulable'), true)
    assert.equal(
      await readyRow.getByRole('button', { name: 'View node scheduling status details' }).count(),
      0
    )
    const listStatusHelp = notReadyRow.getByRole('button', {
      name: 'View node scheduling status details',
    })
    assert.equal(
      await listStatusHelp.count(),
      1,
      `Expected help only for the abnormal row: ${(await notReadyRow.textContent()).trim()}`
    )
    await listStatusHelp.hover()
    const listStatusTooltip = page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is not in the Ready state' })
      .last()
    await listStatusTooltip.waitFor({ state: 'visible' })
    const listStatusTooltipBox = await listStatusTooltip.boundingBox()
    assert.ok(listStatusTooltipBox.width <= 320)
    assert.equal(
      await listStatusTooltip.evaluate((element) => getComputedStyle(element).maxWidth),
      '320px'
    )

    await page.goto(
      `${target}${basePath}nodes/node-1?nodeName=node-1`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Schedulable'
    )
    const schedulableHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    assert.equal(await schedulableHelp.count(), 0)

    await page.goto(
      `${target}${basePath}nodes/node-readability?nodeName=node-readability`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Temporarily Unschedulable'
    )
    const notReadyHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    await notReadyHelp.hover()
    await page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is not in the Ready state' })
      .last()
      .waitFor({ state: 'visible' })
    const nodeSummaryLabels = (await page.locator('.summary-item-label').allTextContents())
      .map((value) => value.trim())
    assert.equal(nodeSummaryLabels.includes('Scheduling'), false)
    assert.equal(nodeSummaryLabels.includes('Readiness'), false)
    assert.deepEqual(
      (await page.locator('.resource-card-footer-label').allTextContents())
        .map((value) => value.trim()),
      ['Alloc Rate', 'Utilization', 'Alloc Rate', 'Usage Rate']
    )
    // The resource cards follow their panel's width: compact beside the sidebar at 1280 px, full size with more room.
    const resourcePanelWidth = () => page.locator('.node-workload-panel').evaluate((element) => element.clientWidth)
    const compactPanelWidth = await resourcePanelWidth()
    await assertIconGeometry('.resource-card-icon', [32, 32])
    await page.setViewportSize({ width: 1600, height: 900 })
    await waitUntil(
      async() => (await resourcePanelWidth()) > compactPanelWidth + 100,
      'The node resource panel did not widen with the viewport'
    )
    await assertIconGeometry('.resource-card-icon', [40, 40])
    await page.setViewportSize({ width: 1280, height: 900 })
    await waitUntil(
      async() => (await resourcePanelWidth()) === compactPanelWidth,
      'The node resource panel did not return to its 1280 px width'
    )
    const rateTiles = page.locator('.resource-overview-card').first()
      .locator('.resource-card-rate-wrap')
    const rateTileBoxes = await rateTiles.evaluateAll((elements) =>
      elements.map((element) => {
        const box = element.getBoundingClientRect()
        const title = element.querySelector('.resource-card-footer-title')
          .getBoundingClientRect()
        const value = element.querySelector('.resource-card-footer-value')
          .getBoundingClientRect()
        return {
          x: box.x,
          y: box.y,
          width: box.width,
          height: box.height,
          titleCenterY: title.y + title.height / 2,
          valueCenterY: value.y + value.height / 2,
        }
      })
    )
    assert.equal(rateTileBoxes.length, 2)
    assert.ok(Math.abs(rateTileBoxes[0].x - rateTileBoxes[1].x) < 1)
    assert.ok(rateTileBoxes[0].y + rateTileBoxes[0].height <= rateTileBoxes[1].y)
    for (const tile of rateTileBoxes) {
      assert.ok(Math.abs(tile.titleCenterY - tile.valueCenterY) < 2)
    }
    await assertNoHorizontalOverflow()

    await page.goto(
      `${target}${basePath}nodes/node-cordoned?nodeName=node-cordoned`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.equal(
      (await page.locator('.layout-header-title-run-state-label').textContent()).trim(),
      'Temporarily Unschedulable'
    )
    const cordonedHelp = page.getByRole('button', {
      name: 'View node scheduling status details',
    })
    await cordonedHelp.hover()
    await page.locator('.t-tooltip .t-popup__content')
      .filter({ hasText: 'The node is cordoned' })
      .last()
      .waitFor({ state: 'visible' })

    await page.goto(
      `${target}${basePath}accelerators/gpu-1`,
      { waitUntil: 'domcontentloaded' }
    )
    await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    assert.deepEqual(
      (await page.locator('.resource-card-footer-label').allTextContents())
        .map((value) => value.trim()),
      [
        'Allocated',
        'Used',
        'Allocated',
        'Used'
      ]
    )
    await assertIconGeometry('.resource-card-icon')
    await assertNoHorizontalOverflow()
  })
}, { timeout: 60_000 })

test('compact Top5 switches retain sorted data, keyboard operation and readable bilingual headers', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    const rowValues = [[7, 31, 18], [42, 9, 26], [14, 6, 21], [1, 33, 12]]
    const buildSeries = (prefix, values) => values.map((value, i) => ({ label: `${prefix}-${i}`, value }))
    const nodeTabs = rowValues.map((values) => buildSeries('node', values))
    const nodeRankingRows = [0, 1, 2].map((i) => ({
      uid: `node-${i}`,
      name: `node-${i}`,
      providers: ['NVIDIA'],
      isReady: true,
      isSchedulable: true,
      coreAllocationPercent: rowValues[0][i],
      computeUtilizationPercent: rowValues[1][i],
      memoryAllocationPercent: rowValues[2][i],
      memoryUsagePercent: rowValues[3][i],
    }))
    await page.route('**/api/v1/nodes', route => route.fulfill({ json: listFixture('nodes', nodeRankingRows) }))
    const deviceTabs = rowValues.map((values) => buildSeries('device_uuid', values))
    const physicalCards = [0, 1, 2].map(i => ({
      uuid: `device_uuid-${i}`,
      nodeName: 'worker',
      nodeUid: 'uid',
      vendor: 'NVIDIA',
      type: 'A100',
      health: i !== 1,
      coreUsed: rowValues[0][i],
      coreTotal: 100,
      utilizationRatio: rowValues[1][i] / 100,
      memoryUsed: rowValues[2][i],
      memoryTotal: 100,
      memoryUsageRatio: rowValues[3][i] / 100,
    }))
    await routePhysicalFixture(page, physicalCards)
    const module = { ...physicalCards[0], uuid: 'module-only', vendor: 'Ascend', type: 'Ascend910C', coreUsed: 100, memoryUsed: 100 }
    await page.route('**/api/v1/devices', route => route.fulfill({ json: { list: [...physicalCards, module] } }))
    const workloadRankRequests = []
    await page.route(workloadGroupListPattern, (route) => {
      const url = new URL(route.request().url())
      const sort = url.searchParams.get('sort')
      const pageSize = url.searchParams.get('page_size')
      if (sort) workloadRankRequests.push({ sort, pageSize })
      const list = sort === 'compute'
        ? rowValues[0].map((value, i) => workloadGroupFixture({ uid: `wl-${i}`, name: `workload-${i}`, computeCores: value * 100, memoryMib: '1024' }))
        : rowValues[1].map((value, i) => workloadGroupFixture({ uid: `wl-${i}`, name: `workload-${i}`, computeCores: 100, memoryMib: String(value * 1024) }))
      return route.fulfill({ json: { items: list, total: list.length, namespaceAllocations: [{ namespace: 'default', workloads: list.length, memoryMib: '81920', computeCores: 150, coresKnown: true }] } })
    })
    const workloadTabs = [
      [buildSeries('workload', rowValues[1]), buildSeries('workload', rowValues[0])],
    ]
    const requests = trackMonitorRequests(page)
    for (const [path, tabGroups] of [
      ['nodes', [nodeTabs.slice(0, 2), nodeTabs.slice(2)]],
      ['accelerators', [deviceTabs.slice(0, 2), deviceTabs.slice(2)]],
      ['workloads', workloadTabs]
    ]) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'networkidle' })
      const cards = page.locator('.home-block').filter({ has: page.locator('.tab-top-switch') })
      assert.equal(await cards.count(), tabGroups.length)
      if (path === 'accelerators') {
        // One abnormal card in the table, but all three physical cards still compete in each ranking.
        await page.getByRole('button', { name: /^(Abnormal|异常) 1$/ }).click()
        await waitUntil(async() => await page.locator('.accelerator-table tbody tr').count() === 1, 'health tab did not filter the table')
      }
      const beforeSwitch = requests.length
      for (const [cardIndex, options] of tabGroups.entries()) {
        const card = cards.nth(cardIndex)
        const buttons = card.locator('.tab-top-switch button')
        assert.equal(await buttons.count(), options.length)
        for (const [index, series] of options.entries()) {
          await buttons.nth(index).press(index % 2 ? 'Space' : 'Enter')
          assert.equal(await buttons.nth(index).getAttribute('aria-pressed'), 'true')
          const expected = series.slice().sort((left, right) => right.value - left.value)
          const rows = card.locator('.tab-top-item')
          await waitUntil(async() => await rows.count() === expected.length, 'Top5 switch did not show its data')
          assert.deepEqual(await rows.locator('.tab-top-value').evaluateAll((elements) => elements.map((element) => Number(element.textContent.match(/[\d.]+/)[0]))), expected.map((item) => item.value))
          for (const [position, item] of expected.entries()) {
            const name = await rows.nth(position).evaluate((element) => element.querySelector('.workload-top__name')?.getAttribute('title') || element.querySelector('.tab-top-name')?.getAttribute('title'))
            assert.ok(name.includes(item.label), `${path}: switching metrics changed value-to-name ordering: ${JSON.stringify({ cardIndex, index, position, name, expected: item.label })}`)
          }
        }
      }
      assert.equal(requests.length, beforeSwitch, 'Switching between loaded Top5 views must not issue monitoring requests')
      if (path === 'workloads') {
        assert.ok(workloadRankRequests.some((r) => r.sort === 'memory' && r.pageSize === '5'), `Expected memory Top5 request with page_size=5, got ${JSON.stringify(workloadRankRequests)}`)
        assert.ok(workloadRankRequests.some((r) => r.sort === 'compute' && r.pageSize === '5'), `Expected compute Top5 request with page_size=5, got ${JSON.stringify(workloadRankRequests)}`)
      }
      const originalLanguage = await page.locator('html').getAttribute('lang')
      for (const language of [originalLanguage, originalLanguage === 'en' ? 'zh-CN' : 'en']) {
        if (await page.locator('html').getAttribute('lang') !== language) {
          await page.getByRole('button', { name: language === 'en' ? 'English' : '中文', exact: true }).click()
          await page.waitForLoadState('networkidle')
        }
        for (const width of [1280, 1366]) {
          await page.setViewportSize({ width, height: 900 })
          const headers = await cards.locator('.home-block-header').evaluateAll((elements) => elements.map((header) => {
            const title = header.querySelector('.title')
            const group = header.querySelector('.tab-top-switch')
            const titleBox = title.getBoundingClientRect()
            const groupBox = group.getBoundingClientRect()
            const box = header.getBoundingClientRect()
            return {
              title: title.textContent.trim(), label: group.getAttribute('aria-label'), height: groupBox.height,
              titleFits: title.scrollWidth <= title.clientWidth + 1,
              groupFits: groupBox.left >= box.left && groupBox.right <= box.right + 1,
              separated: groupBox.top >= titleBox.bottom || titleBox.top >= groupBox.bottom || groupBox.left >= titleBox.right,
              fontSizes: [...group.querySelectorAll('button')].map((button) => getComputedStyle(button).fontSize)
            }
          }))
          for (const header of headers) {
            assert.ok(header.titleFits && header.groupFits && header.separated, `${path} ${language} ${width}: clipped Top5 header ${JSON.stringify(header)}`)
            assert.equal(header.label, header.title)
            assert.equal(header.height, 30)
            assert.ok(header.fontSizes.every((size) => size === '13px'))
          }
          if (path === 'nodes' || path === 'workloads') {
            await cards.first().scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `p7-${path}-${language}-${width}-compact-top5`)
          }
        }
      }
    }
  })
})

test('detail loading shells follow each page layout and container breakpoints', { timeout: 120_000 }, async(t) => {
  const target = await suite.getTarget()
  const fixtures = [
    { name: 'node', route: 'nodes/node-1?nodeName=node-1', api: /\/api\/v1\/nodes\/[^/?]+$/, charts: 2, legendCounts: [2, 2], shells: '.node-overview-panel',
      groups: { '.node-overview-panel': 2, '.node-system-resource-cards > li': 2 } },
    { name: 'card', route: 'accelerators/gpu-1', api: /\/api\/v1\/device\?/, charts: 4, legendCounts: [2, 2, 0, 0], shells: '.node-block, .resource-overview-block',
      groups: { '.fact-identities > .fact': 2, '.device-facts__grid > .fact': 2, '.fact--sensors > .fact__sensor': 2, '.resource-overview-cards > li': 2 } },
    { name: 'workload', route: 'workloads/pod-1/containers/worker', api: /\/api\/v1\/containers\/[^/]+\/[^/?]+$/,
      charts: 2, legendCounts: [0, 0], shells: '.basic-info-block, .workload-overview', groups: { '.basic-info-cards > .basic-info-card': 4, '.workload-overview .row-card': 5 } },
  ]
  const viewports = [
    { width: 1920 }, { width: 1440 }, { width: 1366 }, { width: 1280 },
    { width: 1024 }, { width: 600 }, { width: 1440, collapsed: true }, { width: 375, collapsed: true },
  ]
  for (const locale of ['en-US', 'zh-CN']) {
    for (const fixture of fixtures) {
      await t.test(`${fixture.name} ${locale}`, async() => {
        await suite.withPage({ locale, viewport: { width: 1440, height: 1000 } }, async(page) => {
          let release
          const gate = new Promise((resolve) => { release = resolve })
          const errors = []
          page.on('pageerror', (error) => errors.push(error.message))
          await page.route(fixture.api, async(route) => {
            const response = await route.fetch()
            await gate
            if (fixture.name === 'card') {
              await route.fulfill({ response, json: { ...await response.json(), mode: 'hami-core' } })
            } else {
              await route.fulfill({ response })
            }
          })
          const configure = async({ width, collapsed = false }) => {
            await page.setViewportSize({ width, height: 1000 })
            const buttonName = locale === 'zh-CN'
              ? (collapsed ? '收起侧栏' : '展开侧栏')
              : (collapsed ? 'Collapse sidebar' : 'Expand sidebar')
            const toggle = page.getByRole('button', { name: buttonName, exact: true })
            if (await toggle.count()) await toggle.click()
            await page.locator('.page-aside').evaluate(async(element) => {
              await Promise.all(element.getAnimations().map((animation) => animation.finished))
              await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
            })
            await waitForChartPaint(page)
          }
          const geometry = async() => {
            const groups = {}
            for (const [selector, count] of Object.entries(fixture.groups)) {
              const elements = page.locator(`.detail-page-state ${selector}`)
              assert.equal(await elements.count(), count, `${fixture.name}: ${selector} count`)
              groups[selector] = await elements.evaluateAll((items) => {
                const firstTop = items[0].getBoundingClientRect().top
                return items.map((item) => {
                  const { x, top, width } = item.getBoundingClientRect()
                  return { x, y: top - firstTop, width }
                })
              })
            }
            const charts = page.locator('.detail-page-state .metric-chart__body')
            assert.equal(await charts.count(), fixture.charts)
            if (await page.locator('[data-testid="detail-page-skeleton"]').count()) {
              const rows = await charts.evaluateAll((items) => items.map((item) => ({
                count: item.querySelectorAll('.t-skeleton__row').length,
                width: item.getBoundingClientRect().width,
              })))
              assert.deepEqual(rows.map(({ count }) => count), rows.map(({ width }, index) =>
                1 + (fixture.legendCounts[index] ? (width < 360 ? fixture.legendCounts[index] : 1) : 0)),
              'Loading charts must reserve the same horizontal or stacked legends as ready charts')
            }
            const chartSizes = await charts.evaluateAll((items) => items.map((item) => {
              const { x, width, height } = item.getBoundingClientRect()
              return { x, width, height }
            }))
            assert.ok(chartSizes.every(({ height }) => height === 250), 'Each loading and ready chart reserves 250px')
            const shells = await page.locator('.detail-page-state').locator(fixture.shells).evaluateAll((items) => items.map((item) => {
              const style = getComputedStyle(item)
              const title = item.querySelector(':scope > .home-block-header > .title')
              const content = item.querySelector(':scope > .home-block-content')
              const first = content?.firstElementChild
              return {
                title: title?.textContent.trim(),
                padding: [style.paddingTop, style.paddingRight, style.paddingBottom, style.paddingLeft],
                border: style.borderTopWidth,
                radius: style.borderTopLeftRadius,
                titleHeight: title?.getBoundingClientRect().height,
                titleGap: first && title ? first.getBoundingClientRect().top - title.getBoundingClientRect().bottom : null,
              }
            }))
            assert.equal(shells.length, 2, 'Basic information and resource overview must retain their own panels')
            for (const shell of shells) {
              assert.ok(shell.title, `${fixture.name}: a loading panel lost its known section title`)
              assert.deepEqual(shell.padding, ['12px', '16px', '16px', '16px'], `${fixture.name}: detail panel spacing drifted`)
              assert.equal(shell.border, '1px')
              assert.equal(shell.radius, '12px')
              assert.equal(shell.titleHeight, 28, `${fixture.name}: section title height differs from the detail convention`)
              assert.equal(shell.titleGap, 8, `${fixture.name}: section title and content must share the existing 8px gap`)
            }
            const filterSpacing = await page.locator('.detail-page-state .trend-time-filter').evaluate((element) => {
              const style = getComputedStyle(element)
              return [style.marginTop, style.marginBottom]
            })
            return { groups, chartSizes, shells, filterSpacing }
          }
          try {
            await page.goto(`${target}${basePath}${fixture.route}`, { waitUntil: 'domcontentloaded' })
            await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
            assert.equal(await page.locator('[data-testid="detail-page-skeleton"] [inert]').count(), 1)
            const pending = []
            for (const viewport of viewports) {
              await configure(viewport)
              pending.push(await geometry())
              if (viewport.width === 1280) await captureTrendScreenshot(page, `skeleton-${fixture.name}-${locale}-1280`)
            }
            release()
            await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
            for (const [index, viewport] of viewports.entries()) {
              await configure(viewport)
              if (fixture.name === 'card') {
                const mode = page.locator('.fact__mode > span').filter({ hasText: 'HAMi-core' })
                const lines = await mode.evaluate(el => el.getBoundingClientRect().height / parseFloat(getComputedStyle(el).lineHeight))
                assert.equal(lines, 1, `Split mode wraps at ${viewport.width}px in ${locale}`)
              }
              const resolved = await geometry()
              assert.deepEqual(resolved.shells, pending[index].shells, `${fixture.name} ${locale} ${viewport.width}: known panel geometry changes after loading`)
              assert.deepEqual(resolved.filterSpacing, pending[index].filterSpacing, `${fixture.name}: time controls change spacing after loading`)
              for (const [selector, boxes] of Object.entries(resolved.groups)) {
                for (const [card, box] of boxes.entries()) {
                  // Content can wrap after it arrives; compare row membership rather than guessing its height.
                  assert.equal(box.y === 0, pending[index].groups[selector][card].y === 0,
                    `${fixture.name} ${viewport.width}: ${selector} ${card} changes row after loading`)
                  // The model and node share the available width according to their names.
                  // Preserve the outside edges of that pair as the placeholders resolve.
                  if (selector === '.fact-identities > .fact' && boxes[0].y === boxes[1].y) {
                    const was = pending[index].groups[selector][card]
                    const edge = (rect) => card === 0 ? rect.x : rect.x + rect.width
                    assert.ok(Math.abs(edge(box) - edge(was)) <= 1, 'Device identity group shifted after loading')
                    continue
                  }
                  for (const field of ['x', 'width']) {
                    assert.ok(Math.abs(box[field] - pending[index].groups[selector][card][field]) <= 1,
                      `${fixture.name} ${locale} ${viewport.width}: ${selector} ${card} ${field} differs between loading ${pending[index].groups[selector][card][field]} and ready ${box[field]}`)
                  }
                }
              }
              for (const [chart, box] of resolved.chartSizes.entries()) {
                assert.ok(Math.abs(box.width - pending[index].chartSizes[chart].width) <= 1,
                  `${fixture.name} ${viewport.width}: chart column width changes after loading`)
              }
              if (viewport.width === 1280) await captureTrendScreenshot(page, `ready-${fixture.name}-${locale}-1280`)
            }
            assert.deepEqual(errors, [])
          } finally {
            release()
          }
        })
      })
    }
  }
})

test('detail pages expose truthful asynchronous resource states', async(t) => {
  const target = await suite.getTarget()

  await t.test('delayed card detail shows a busy skeleton before monitoring starts', async() => {
    const requestKey = 'gpu:gpu-delayed'
    const gate = suite.backend.createResponseGate(requestKey)
    await suite.withPage(async(page) => {
      const monitorRequests = trackMonitorRequests(page)
      const trendRequests = trackTrendRequests(page)
      try {
        await page.goto(
          `${target}${basePath}accelerators/gpu-delayed`,
          { waitUntil: 'domcontentloaded' }
        )
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
        await waitUntil(
          () => suite.backend.getRequestCount(requestKey) > 0,
          'Delayed card detail request did not reach the backend'
        )
        assert.equal(
          await page.locator('.detail-page-state').getAttribute('aria-busy'),
          'true'
        )
        assert.equal(
          monitorRequests.length + trendRequests.length,
          0,
          'Monitoring started before the card identity resolved'
        )

        gate.release()
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor({
          state: 'detached'
        })
        assert.equal(
          await page.locator('.detail-page-state').getAttribute('aria-busy'),
          'false'
        )
        await page.locator('.layout-title').filter({ hasText: 'gpu-delayed' }).waitFor()
        await waitUntil(
          () => trendRequests.length > 0,
          'Trends did not start after the card detail resolved'
        )
        assert.equal(monitorRequests.length, 0, 'Card detail must not issue legacy monitor queries')
      } finally {
        gate.release()
        suite.backend.deleteResponseGate(requestKey)
      }
    })
  })

  await t.test('zero-value card and task replies are missing, not malformed', async(t) => {
    await t.test('card', () => assertMissingDetail(
      target,
      `${basePath}accelerators/gpu-missing`
    ))
    await t.test('task', () => assertMissingDetail(
      target,
      `${basePath}workloads/pod-missing/containers/missing-worker`
    ))
  })

  await t.test('a failed node detail can be retried', async() => {
    const requestKey = 'node:node-retry'
    const initialAttempts = suite.backend.getRequestCount(requestKey)
    await suite.withPage(async(page) => {
      await page.goto(
        `${target}${basePath}nodes/node-retry?nodeName=node-retry`,
        { waitUntil: 'domcontentloaded' }
      )
      await page.locator('[data-testid="detail-page-error"]').waitFor()
      assert.equal(
        suite.backend.getRequestCount(requestKey) - initialAttempts,
        1
      )

      await page.locator('[data-testid="detail-page-retry"]').click()
      await page.locator(
        '.detail-page-state[data-detail-state="ready"]'
      ).waitFor()
      await page.locator('.layout-title').filter({ hasText: 'node-retry' }).waitFor()
      assert.equal(
        suite.backend.getRequestCount(requestKey) - initialAttempts,
        2
      )
    })
  })

  await t.test('route changes never expose metrics from the previous card', async() => {
    const requestKey = 'gpu:gpu-metric-new'
    const gate = suite.backend.createResponseGate(requestKey)
    await suite.withPage(async(page) => {
      try {
        await page.goto(
          `${target}${basePath}accelerators/gpu-metric-old`,
          { waitUntil: 'domcontentloaded' }
        )
        await page.locator(
          '.detail-page-state[data-detail-state="ready"]'
        ).waitFor()
        await page.waitForFunction(() =>
          [...document.querySelectorAll('.resource-card-footer-percent')]
            .some((element) => element.textContent?.trim() !== '--')
        )

        await page.evaluate(async() => {
          const app = document.querySelector('#app')?.__vue_app__
          await app?.config.globalProperties.$router.push(
            '/accelerators/gpu-metric-new'
          )
        })
        await page.locator('.layout-title').filter({ hasText: 'gpu-metric-new' }).waitFor()
        await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
        await waitUntil(
          () => suite.backend.getRequestCount(requestKey) > 0,
          'New card detail request did not reach the backend'
        )

        assert.equal(await page.locator('.resource-card-footer-percent').count(), 0)

        gate.release()
        await page.locator(
          '.detail-page-state[data-detail-state="ready"]'
        ).waitFor()
        await page.waitForFunction(() =>
          [...document.querySelectorAll('.resource-card-footer-percent')]
            .some((element) => element.textContent?.trim() !== '--')
        )
      } finally {
        gate.release()
        suite.backend.deleteResponseGate(requestKey)
      }
    })
  })

  await t.test('detail page header separator adapts to locale', async() => {
    await suite.withPage({ locale: 'en-US' }, async(page) => {
      await page.goto(
        `${target}${basePath}accelerators/gpu-metric-old`,
        { waitUntil: 'domcontentloaded' }
      )
      const title = page.locator('.layout-title')
      await title.filter({ hasText: ': gpu-metric-old' }).waitFor()
      assert.equal((await title.textContent())?.includes('\uff1a'), false)

      await page.getByRole('button', { name: '中文', exact: true }).click()
      await page.locator('html[lang="zh-CN"]').waitFor()
      await title.filter({ hasText: '\uff1agpu-metric-old' }).waitFor()
    })
  })
}, { timeout: 90_000 })

test('distribution legends keep each name and its count on one line', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const legends = {
      'count by (device_type)': [['NVIDIA-A100-SXM4-80GB', 59], ['Ascend910B3', 42], ['NVIDIA-H100-SXM5-80GB', 24], ['DCU', 12345]],
      'count by (provider)': [['Ascend', 13], ['NVIDIA', 11], ['Hygon', 2], ['Metax', 1]],
    }
    const devices = legends['count by (device_type)'].flatMap(([type, count]) =>
      Array.from({ length: Math.min(count, 125) }, (_, index) => ({
        type, uuid: type + index, nodeName: 'worker', nodeUid: 'node-uid', vendor: 'NVIDIA', health: true,
        coreUsed: 0, coreTotal: 100, memoryUsed: 0, memoryTotal: 100,
      })))
    await routePhysicalFixture(page, devices)
    await page.route('**/api/v1/devices', route => route.fulfill({ json: { list: devices } }))
    const legendNodes = legends['count by (provider)'].flatMap(([provider, count]) =>
      Array.from({ length: count }, (_, index) => ({
        name: `${provider.toLowerCase()}-node-${index}`,
        uid: `${provider.toLowerCase()}-${index}`,
        providers: [provider],
        isReady: true,
        isSchedulable: true,
        coreAllocationPercent: Math.max(0, 100 - index),
        computeUtilizationPercent: 40,
        memoryAllocationPercent: 50,
        memoryUsagePercent: 25,
      })))
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', legendNodes) }))
    const legendRows = () => page.locator('.nodeCard-legend li').evaluateAll((items) => items.map((item) => {
      const text = item.querySelector('.ellipsis-text')
      const range = document.createRange()
      range.selectNodeContents(text)
      const name = text.getBoundingClientRect()
      const row = item.getBoundingClientRect()
      const count = item.querySelector('.legend-count')
      const countBox = count.getBoundingClientRect()
      return {
        name: text.textContent.trim(),
        nameHeight: name.height,
        height: row.height,
        sameLine: Math.abs(name.top + name.bottom - countBox.top - countBox.bottom) < 2,
        countInside: countBox.left >= row.left - 0.5 && countBox.right <= row.right + 0.5,
        countInset: row.right - countBox.right,
        countWhole: count.scrollWidth <= count.clientWidth,
        cut: range.getBoundingClientRect().width - name.width > 0.001,
        focusable: text.getAttribute('tabindex') === '0',
      }
    }))

    for (const path of ['accelerators', 'nodes']) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'domcontentloaded' })
      // 1334 puts two English Top5 titles of different lengths on either side of the width that fits a title and its switch.
      for (const [width, height] of [[1280, 800], [1334, 768], [1512, 982], [1024, 768]]) {
        await page.setViewportSize({ width, height })
        await page.locator('.nodeCard-legend li').nth(3).waitFor()
        // Only a name the browser cuts takes focus; the check follows the resize.
        await waitUntil(
          async() => (await legendRows()).every((row) => row.cut === row.focusable),
          `${path} ${width}: focus does not follow which names are cut`
        )
        const rows = await legendRows()
        for (const row of rows) {
          assert.ok(row.nameHeight <= 18.5 && row.height <= 28 && row.sameLine && row.countInside && row.countWhole, `${path} ${width}: ${JSON.stringify(row)}`)
        }
        const insets = rows.map((row) => row.countInset)
        assert.ok(Math.max(...insets) - Math.min(...insets) < 0.5, `${path} ${width}: counts do not share a right edge`)
        await page.locator('.preview .tab-top-item').nth(1).waitFor()
        const cards = await page.locator('.preview > li').evaluateAll((items) => items.map((item) => ({
          top: Math.round(item.getBoundingClientRect().top),
          header: item.querySelector('.tab-top-switch')?.closest('.home-block-header').getBoundingClientRect().height,
          switchTop: item.querySelector('.tab-top-switch')?.getBoundingClientRect().top,
          firstItemTop: item.querySelector('.tab-top-item')?.getBoundingClientRect().top,
        })))
        if (width === 1512) {
          assert.equal(new Set(cards.map((card) => card.top)).size, 1, `${path} ${width}: the distribution and Top5 cards wrapped`)
        }
        const [, firstTop5, secondTop5] = cards
        if (firstTop5.top === secondTop5.top) {
          assert.ok(
            firstTop5.header === secondTop5.header &&
              Math.abs(firstTop5.switchTop - secondTop5.switchTop) < 0.5 &&
              Math.abs(firstTop5.firstItemTop - secondTop5.firstItemTop) < 0.5,
            `${path} ${width}: Top5 headers side by side differ ${JSON.stringify(cards)}`
          )
        }
      }
    }
  })
})

test('resource names navigate while decorative table icons do not', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, {
        items: [{
          name: 'worker', appName: 'job-1', podUid: 'pod-icon', namespace: 'default', nodeName: 'node-1',
          status: 'success', deviceIds: ['gpu-1'], allocatedCores: 10, allocatedMem: 256,
        }, {
          name: 'unidentified', appName: 'unidentified', namespace: 'default', status: 'success',
        }],
        total: 2,
    }))
    const cases = [
      {
        path: 'nodes',
        icon: '.node-table .node-name-icon-card',
        name: 'node-1',
        detail: 'nodes/node-1?nodeName=node-1',
      },
      {
        path: 'accelerators',
        icon: '.accelerator-table .card-id-cell-icon',
        name: 'gpu-1',
        detail: 'accelerators/gpu-1?nodeUid=node-1',
      },
      {
        path: 'workloads',
        icon: '.workload-table .task-name-icon-card',
        name: 'job-1',
        detail: 'workloads/dep-1',
      },
      {
        path: 'workloads?view=containers',
        icon: '.workload-table .task-name-icon-card',
        name: 'job-1 / worker',
        detail: 'workloads/pod-icon/containers/worker',
      },
    ]

    for (const entry of cases) {
      const listURL = `${target}${basePath}${entry.path}`
      await page.goto(listURL, { waitUntil: 'domcontentloaded' })
      const icon = page.locator(entry.icon).first()
      await icon.waitFor()
      await icon.click()
      await delay(100)
      assert.equal(page.url(), listURL, `${entry.path}: a decorative icon navigated`)
      assert.notEqual(await icon.evaluate((element) => getComputedStyle(element).cursor), 'pointer')
      const cell = icon.locator('..')
      assert.equal(await cell.evaluate((element) => getComputedStyle(element).columnGap), '10px')
      const name = cell.getByRole('link', { name: entry.name, exact: true })
      assert.equal(await name.getAttribute('href'), basePath + entry.detail)
      assert.ok(await name.evaluate((element) => parseFloat(getComputedStyle(element, '::after').width) > 0))
      if (entry.path === 'workloads?view=containers') {
        const plainName = page.locator('.workload-identity-primary').filter({ hasText: 'unidentified' })
        assert.equal(await plainName.evaluate((element) => element.tagName), 'SPAN')
        assert.equal(await plainName.evaluate((element) => getComputedStyle(element, '::after').content), 'none')
      }
      await name.focus()
      await name.press('Enter')
      await page.waitForURL(`${target}${basePath}${entry.detail}`)
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
    }
  })
}, { timeout: 30_000 })

test('list loading tables reuse visible column geometry and retain rows during refresh', { timeout: 120_000 }, async(t) => {
  const target = await suite.getTarget()
  const fixtures = [
    { name: 'node', route: 'nodes', api: /\/api\/v1\/nodes$/, table: '.node-table',
      layout: 'auto', widths: ['', '', '', '', ''], minWidths: ['200px', '200px', '100px', '280px', '280px'] },
    { name: 'card', route: 'accelerators', api: /\/api\/v1\/devices$/, table: '.accelerator-table',
      layout: 'fixed', widths: ['250px', '150px', '170px', '200px', '220px', '180px', '220px', '180px'],
      minWidths: ['', '', '', '', '', '', '', ''] },
    { name: 'workload', route: 'workloads?view=containers', api: workloadListPattern, table: '.workload-table',
      layout: 'auto', widths: ['', '', '', '180px', ''], minWidths: ['', '', '', '', ''] },
  ]
  const viewports = [1440, 600]
  const createGate = () => {
    let release
    const promise = new Promise((resolve) => { release = resolve })
    return { promise, release }
  }
  for (const locale of ['en-US', 'zh-CN']) {
    for (const fixture of fixtures) {
      await t.test(`${fixture.name} ${locale}`, async() => {
        await suite.withPage({ locale, viewport: { width: 1440, height: 1000 } }, async(page) => {
        const errors = []
        page.on('pageerror', (error) => errors.push(error.message))
        const initialGate = createGate()
        let gate = initialGate
        let fetched = 0
        await page.route(fixture.api, async(route) => {
          const heldGate = gate
          const response = await route.fetch()
          const payload = await response.json()
          if (fixture.name === 'workload') {
            payload.items = payload.items.map((item) => ({ ...item, createTime: '2026-09-12T00:00:00Z' }))
          }
          fetched += 1
          await heldGate.promise
          await route.fulfill({ response, json: payload })
        })
        const geometry = (selector) => page.locator(selector).evaluate((root) => {
          const table = root.querySelector('table')
          const content = root.querySelector('.t-table__content')
          const shell = root.closest('.stateful-table')
          const toolbar = shell.parentElement.querySelector('.table-toolbar')
          const cols = [...table.querySelectorAll('colgroup col')]
          const headers = [...table.querySelectorAll('thead th')]
          return {
            labels: headers.map((header) => header.textContent.trim()),
            layout: getComputedStyle(table).tableLayout,
            widths: cols.map((col) => col.style.width),
            minWidths: cols.map((col) => col.style.minWidth),
            headerWidths: headers.map((header) => header.getBoundingClientRect().width),
            rowHeight: table.querySelector('tbody tr').getBoundingClientRect().height,
            topOffset: table.getBoundingClientRect().top - toolbar.getBoundingClientRect().bottom,
            shellWidth: shell.getBoundingClientRect().width,
            contentWidth: content.getBoundingClientRect().width,
            overflowX: getComputedStyle(content).overflowX,
            forces720: [root, ...root.querySelectorAll('*')].some((element) => getComputedStyle(element).minWidth === '720px'),
          }
        })
        const configure = async(width) => {
          await page.setViewportSize({ width, height: 1000 })
          await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
        }
        const assertColumnContract = (measured, stage) => {
          const label = `${fixture.name} ${locale} ${stage}`
          assert.equal(measured.labels.length, fixture.widths.length, `${label}: visible column count`)
          assert.equal(measured.layout, fixture.layout, `${label}: table layout`)
          assert.deepEqual(measured.widths, fixture.widths, `${label}: declared column widths`)
          assert.deepEqual(measured.minWidths, fixture.minWidths, `${label}: declared minimum column widths`)
          assert.equal(measured.forces720, false, `${label}: a table descendant forces the old 720px skeleton width`)
          assert.equal(measured.overflowX, 'auto', `${label}: the table owns horizontal scrolling`)
          assert.ok(measured.contentWidth <= measured.shellWidth + 1, `${label}: scroll content escapes its table shell`)
        }
        try {
          await page.goto(`${target}${basePath}${fixture.route}`, { waitUntil: 'domcontentloaded' })
          const skeleton = page.locator('[data-testid="stateful-table-skeleton"]')
          await skeleton.waitFor()
          const placeholderTable = skeleton.locator('.stateful-table__skeleton-table')
          assert.equal(await placeholderTable.getAttribute('inert'), '')
          assert.equal(await placeholderTable.getAttribute('tabindex'), '0')
          await placeholderTable.evaluate((table) => table.focus())
          assert.equal(await skeleton.evaluate((element) => element.contains(document.activeElement)), false,
            'Programmatic focus must not enter an aria-hidden placeholder table')
          const lastToolbarButton = page.locator('.table-toolbar button').last()
          await lastToolbarButton.focus()
          await page.keyboard.press('Tab')
          assert.equal(await skeleton.evaluate((element) => element.contains(document.activeElement)), false,
            'Keyboard navigation must skip the inert placeholder table')
          await waitUntil(() => fetched > 0, `${fixture.name}: the initial backend response was not fetched`)
          const pending = []
          for (const width of viewports) {
            await configure(width)
            const measured = await geometry('.stateful-table__skeleton-table')
            assertColumnContract(measured, `loading ${width}`)
            assert.equal(await skeleton.locator('tbody tr').count(), 5, 'Loading rows are a fixed sample, not the result count')
            assert.ok(measured.rowHeight >= 40, `${fixture.name}: the loading row is smaller than its reserved icon container`)
            pending.push(measured)
            await page.locator('.stateful-table').scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `skeleton-list-${fixture.name}-${locale}-${width}`)
          }
          initialGate.release()
          await page.locator(`${fixture.table} tbody tr`).first().waitFor()
          await skeleton.waitFor({ state: 'hidden' })
          await lastToolbarButton.focus()
          await page.keyboard.press('Tab')
          assert.equal(await page.locator(fixture.table).evaluate((element) => element.contains(document.activeElement)), true,
            'Keyboard navigation must still enter the ready table from the last toolbar button')
          for (const [index, width] of viewports.entries()) {
            await configure(width)
            const resolved = await geometry(fixture.table)
            assertColumnContract(resolved, `ready ${width}`)
            assert.deepEqual(resolved.labels, pending[index].labels, `${fixture.name}: known column labels change after loading`)
            assert.ok(Math.abs(resolved.topOffset - pending[index].topOffset) < 1, `${fixture.name}: the table moves relative to its toolbar after loading`)
            if (fixture.name !== 'workload' || width === 1440) {
              assert.ok(Math.abs(resolved.rowHeight - pending[index].rowHeight) < 1, `${fixture.name} ${locale} ${width}: default row height changes from loading ${pending[index].rowHeight}px to ready ${resolved.rowHeight}px`)
            } else {
              // The narrow auto-layout workload row can wrap unknown text; report it without promising equal height.
              t.diagnostic(`workload ${locale} ${width}: loading row ${pending[index].rowHeight}px, ready row ${resolved.rowHeight}px`)
            }
            await page.locator('.stateful-table').scrollIntoViewIfNeeded()
            await captureTrendScreenshot(page, `ready-list-${fixture.name}-${locale}-${width}`)
            // Auto-layout columns may grow for real text. Only the fixed-layout card table promises equal widths.
            if (fixture.layout === 'fixed') {
              for (const [column, columnWidth] of resolved.headerWidths.entries()) {
                assert.ok(Math.abs(columnWidth - pending[index].headerWidths[column]) < 1,
                  `card ${locale} ${width}: column ${column} changes width from ${pending[index].headerWidths[column]} to ${columnWidth}`)
              }
            }
          }
          await configure(1440)
          const table = page.locator(fixture.table)
          const existingRow = await table.locator('tbody tr').first().elementHandle()
          const existingText = await table.innerText()
          const settled = await geometry(fixture.table)
          gate = createGate()
          const beforeRefresh = fetched
          const refreshName = locale === 'zh-CN' ? '刷新' : 'Refresh'
          await page.locator('.table-toolbar-right').getByRole('button', { name: refreshName, exact: true }).click()
          await waitUntil(() => fetched > beforeRefresh, `${fixture.name}: refresh did not fetch a response`)
          await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'attached' })
          assert.equal(await skeleton.count(), 0, `${fixture.name}: refresh replaced usable rows with loading placeholders`)
          assert.equal(await existingRow.evaluate((row) => row.isConnected), true, `${fixture.name}: refresh removed the previous row`)
          assert.equal(await table.innerText(), existingText, `${fixture.name}: refresh changed the previous content before a response`)
          assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'true')
          assert.ok(Math.abs((await geometry(fixture.table)).topOffset - settled.topOffset) < 1, `${fixture.name}: refresh moved the existing table`)
          await captureTrendScreenshot(page, `refresh-list-${fixture.name}-${locale}-1440`)
          gate.release()
          await page.locator('[data-testid="stateful-table-refreshing"]').waitFor({ state: 'detached' })
          assert.equal(await page.locator('.stateful-table').getAttribute('aria-busy'), 'false')
          assert.deepEqual(errors, [])
        } finally {
          initialGate.release()
          gate.release()
        }
        })
      })
    }
  }
})

test('previewBar unifies Nodes and Accelerators donuts with center totals, hover highlight, and clickable model filters', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } }, async(page) => {

    let nodesPayload = [
      { name: 'nv-01', uid: 'nv-01', providers: ['NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 75, computeUtilizationPercent: 40, memoryAllocationPercent: 60, memoryUsagePercent: 30 },
      { name: 'nv-02', uid: 'nv-02', providers: ['NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 50, computeUtilizationPercent: 30, memoryAllocationPercent: 40, memoryUsagePercent: 20 },
      { name: 'asc-01', uid: 'asc-01', providers: ['Ascend'], isReady: true, isSchedulable: true, coreAllocationPercent: 40, computeUtilizationPercent: 20, memoryAllocationPercent: 35, memoryUsagePercent: 15 },
      { name: 'mx-01', uid: 'mx-01', providers: ['Metax'], isReady: true, isSchedulable: true, coreAllocationPercent: 25, computeUtilizationPercent: 10, memoryAllocationPercent: 20, memoryUsagePercent: 10 },
    ]

    let currentDevices = [
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-a100-1', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 50, coreTotal: 100, memoryUsed: 40, memoryTotal: 80 },
      { nodeName: 'nv-02', nodeUid: 'nv-02', uuid: 'gpu-a100-2', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true, coreUsed: 30, coreTotal: 100, memoryUsed: 20, memoryTotal: 80 },
      { nodeName: 'asc-01', nodeUid: 'asc-01', uuid: 'npu-910b-1', type: 'Ascend910B3', vendor: 'Ascend', health: true, coreUsed: 40, coreTotal: 100, memoryUsed: 30, memoryTotal: 64 },
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-1', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
    ]

    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', nodesPayload) }))
    await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({ json: physicalFixture(currentDevices) }))
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { list: currentDevices } }))

    // 1. /nodes vendor donut: center total & vendor count (EN + ZH), a11y exposure, hover highlight, non-clickable rows, aligned card height.
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '3 vendors')
    const nodesA11y = await page.locator('.nodeCard').ariaSnapshot()
    assert.match(nodesA11y, /4/)
    assert.match(nodesA11y, /3 vendors/)
    const nodeRows = page.locator('.nodeCard-legend li')
    assert.equal(await nodeRows.count(), 3)
    assert.equal(await nodeRows.first().getAttribute('role'), null, 'Nodes vendor rows must stay non-filterable')

    await nodeRows.first().hover()
    assert.ok((await nodeRows.first().getAttribute('class')).includes('is-hovered'))
    assert.ok((await nodeRows.nth(1).getAttribute('class')).includes('is-dimmed'))
    await page.mouse.move(4, 4)

    const nodeHeights = await page.locator('.preview > li').evaluateAll((items) =>
      items.map((el) => Math.round(el.getBoundingClientRect().height))
    )
    assert.ok(Math.abs(nodeHeights[0] - nodeHeights[1]) <= 2, `Node donut card must match Top5 height: ${JSON.stringify(nodeHeights)}`)

    // DONUT-02: a single hybrid Hygon+NVIDIA node reports center total 1 + 2 vendors (never double-counted as 2).
    nodesPayload = [
      { name: 'hybrid-01', uid: 'hy-01', providers: ['Hygon', 'NVIDIA'], isReady: true, isSchedulable: true, coreAllocationPercent: 60, computeUtilizationPercent: 30, memoryAllocationPercent: 50, memoryUsagePercent: 25 },
    ]
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '1')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 vendors')
    assert.equal(await page.locator('.nodeCard-legend li').count(), 2)

    // Switch to ZH and confirm localized vendor count.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 家厂商')
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()

    // Empty /nodes distribution renders clean empty state without floating 0.
    nodesPayload = []
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard-empty').waitFor()
    assert.equal(await page.locator('.nodeCard .pie__center').count(), 0, 'Empty chart must not show floating 0')
    assert.match((await page.locator('.nodeCard-empty').textContent()).trim(), /No Data/)

    // 2. /accelerators model donut: center total & known model count (excluding Unknown), a11y exposure, hover highlight,
    // clickable & keyboard-accessible legend toggle, unknown non-clickable, and non-obstructing truncated model tooltip (DONUT-01).
    await page.setViewportSize({ width: 1280, height: 800 })
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '4')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), '2 models')
    const accelsA11y = await page.locator('.nodeCard').ariaSnapshot()
    assert.match(accelsA11y, /4/)
    assert.match(accelsA11y, /2 models/)
    const accelRows = page.locator('.nodeCard-legend li')
    assert.equal(await accelRows.count(), 3)

    const a100Row = accelRows.filter({ hasText: 'NVIDIA-A100-SXM4-80GB' })
    const ascendRow = accelRows.filter({ hasText: 'Ascend910B3' })
    const unknownRow = accelRows.filter({ hasText: 'Unknown model' })
    assert.equal(await a100Row.getAttribute('role'), 'button')
    assert.equal(await a100Row.getAttribute('aria-pressed'), 'false')
    assert.equal(await unknownRow.getAttribute('role'), null, 'Unknown model row on /accelerators must not be clickable')

    // DONUT-01: hover truncated model name to open its tooltip above the legend, then move directly up onto Ascend910B3 slice and click it.
    const a100Ellipsis = a100Row.locator('.ellipsis-text')
    const pieCanvas = page.locator('.nodeCard .pie canvas').first()
    await waitForCanvasSettled(pieCanvas, 'Accelerators donut animation did not settle')
    const a100Rgb = await a100Row.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const ascendRgb = await ascendRow.locator('.color-box').evaluate((el) => getComputedStyle(el).backgroundColor.match(/\d+/g).map(Number))
    const accelColors = { a100: a100Rgb, ascend: ascendRgb }
    const accelBaseline = await measureDonutOuterRadii(pieCanvas, accelColors)
    const a100SlicePt = await findDonutSlicePoint(pieCanvas, a100Rgb)
    const ascendSlicePt = await findDonutSlicePoint(pieCanvas, ascendRgb)
    assert.ok(a100SlicePt, 'Expected painted NVIDIA-A100-SXM4-80GB slice on accelerators donut')
    assert.ok(ascendSlicePt, 'Expected painted Ascend910B3 slice on accelerators donut')

    // Trigger tooltip via keyboard focus (stays open while pointer moves) and verify pointer-events: none lets click reach the slice underneath.
    await a100Ellipsis.focus()
    const modelTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip').filter({ hasText: 'NVIDIA-A100-SXM4-80GB' }).last()
    await modelTooltip.waitFor({ state: 'visible' })
    const popupPointerEvents = await page.locator('.ellipsis-tooltip-popup').last().evaluate((el) => getComputedStyle(el).pointerEvents)
    assert.equal(popupPointerEvents, 'none', 'Ellipsis tooltip popup must not intercept pointer events over donut')
    await page.mouse.click(ascendSlicePt.x, ascendSlicePt.y)
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')

    // Clear filter by clicking Ascend row, then verify DONUT-04 cases (a)-(d) on /accelerators.
    await ascendRow.click()
    await waitUntil(async() => (await ascendRow.getAttribute('aria-pressed')) === 'false', 'Clicking active Ascend row did not clear filter')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators clear-filter animation did not settle')

    // (a) Seeded 1-step jump: slice -> blank -> same legend row -> 1-step jump back to same slice.
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Direct Ascend slice hover did not highlight legend row')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'), 'Leaving Ascend slice did not clear highlight')
    await ascendRow.hover()
    assert.ok((await ascendRow.getAttribute('class')).includes('is-hovered'))
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators 1-step jump animation did not settle')
    assert.ok((await ascendRow.getAttribute('class')).includes('is-hovered'), 'Accelerators 1-step jump from legend back to same slice must preserve highlight')
    assert.ok((await a100Row.getAttribute('class')).includes('is-dimmed'), 'Accelerators 1-step jump from legend back to same slice must preserve sibling dimming')
    const accelAfterJump = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterJump.maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5, `Accelerators Ascend slice must stay expanded on 1-step return: ${JSON.stringify({ accelBaseline, accelAfterJump })}`)

    // (b) Leave to blank (no filter): canvas outer radius returns to baseline.
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators leave-to-blank animation did not settle')
    const accelAfterLeave = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterLeave.maxOverall <= accelBaseline.maxOverall + 1, `Accelerators slice stayed enlarged after leave to blank: ${JSON.stringify({ accelBaseline, accelAfterLeave })}`)

    // (c) Hover slice A (A100) -> slice B (Ascend) -> leave to blank: neither A nor B remains enlarged.
    await page.mouse.move(a100SlicePt.x, a100SlicePt.y, { steps: 1 })
    await waitUntil(async() => (await a100Row.getAttribute('class')).includes('is-hovered'), 'Hovering A100 slice did not highlight A100 row')
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Hovering Ascend slice did not highlight Ascend row')
    await waitForCanvasSettled(pieCanvas, 'Accelerators A->B transition did not settle')
    const accelHoverB = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelHoverB.maxByKey.ascend >= accelBaseline.maxByKey.ascend + 2.5, `Accelerators Ascend slice must expand on hover: ${JSON.stringify({ accelBaseline, accelHoverB })}`)
    assert.ok(accelHoverB.maxByKey.a100 <= accelBaseline.maxByKey.a100 + 1, `Accelerators A100 slice must shrink when moving to Ascend slice: ${JSON.stringify({ accelBaseline, accelHoverB })}`)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators B->blank transition did not settle')
    const accelAfterABLeave = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelAfterABLeave.maxOverall <= accelBaseline.maxOverall + 1, `Accelerators slices stayed enlarged after A->B->blank: ${JSON.stringify({ accelBaseline, accelAfterABLeave })}`)

    // (d) Filter A100 active -> hover Ascend slice -> leave to blank: Ascend resets to baseline, ONLY A100 stays highlighted.
    await a100Row.click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'NVIDIA-A100-SXM4-80GB')
    assert.equal(await a100Row.getAttribute('aria-pressed'), 'true')
    assert.ok((await a100Row.getAttribute('class')).includes('is-current'))
    assert.ok((await ascendRow.getAttribute('class')).includes('is-dimmed'))
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 2)
    await page.mouse.move(4, 4, { steps: 1 })
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 did not settle')
    await page.mouse.move(ascendSlicePt.x, ascendSlicePt.y, { steps: 1 })
    await waitUntil(async() => (await ascendRow.getAttribute('class')).includes('is-hovered'), 'Hovering Ascend slice while A100 filter active did not highlight Ascend')
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 + hover Ascend did not settle')
    await page.mouse.move(4, 4, { steps: 1 })
    await waitUntil(async() => !(await ascendRow.getAttribute('class')).includes('is-hovered'), 'Leaving Ascend slice while A100 filter active did not clear hover')
    await waitForCanvasSettled(pieCanvas, 'Accelerators filter A100 restore after Ascend->blank did not settle')
    const accelFilterRestored = await measureDonutOuterRadii(pieCanvas, accelColors)
    assert.ok(accelFilterRestored.maxByKey.ascend <= accelBaseline.maxByKey.ascend + 1, `Accelerators Ascend slice must reset to baseline after leaving with A100 filter active: ${JSON.stringify({ accelBaseline, accelFilterRestored })}`)
    assert.ok(accelFilterRestored.maxByKey.a100 >= accelBaseline.maxByKey.a100 + 2.5, `Accelerators A100 filter slice must remain highlighted after Ascend->blank: ${JSON.stringify({ accelBaseline, accelFilterRestored })}`)

    await a100Row.focus()
    await page.keyboard.press('Enter')
    await waitUntil(async() => (await a100Row.getAttribute('aria-pressed')) === 'false', 'Enter on active legend row did not clear model filter')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 4)

    await ascendRow.focus()
    await page.keyboard.press('Space')
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && url.searchParams.get('type') === 'Ascend910B3')
    assert.equal(await page.locator('.accelerator-table tbody tr').count(), 1)
    await unknownRow.click()
    await delay(80)
    assert.equal(new URL(page.url()).searchParams.get('type'), 'Ascend910B3', 'Clicking Unknown model row must not break active filter')

    // All-unknown inventory on /accelerators shows "Unknown model" instead of "1 model".
    currentDevices = [
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-1', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
      { nodeName: 'nv-01', nodeUid: 'nv-01', uuid: 'gpu-unk-2', type: '', vendor: 'NVIDIA', health: true, coreUsed: 10, coreTotal: 100, memoryUsed: 10, memoryTotal: 80 },
    ]
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    await page.locator('.nodeCard .pie__center-main').waitFor()
    assert.equal((await page.locator('.nodeCard .pie__center-main').textContent()).trim(), '2')
    assert.equal((await page.locator('.nodeCard .pie__center-sub').textContent()).trim(), 'Unknown model')
  })
})
