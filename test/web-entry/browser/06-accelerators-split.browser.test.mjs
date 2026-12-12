import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import { makeContainerRecord, makePhysicalInventory } from './support/fixtures.mjs'
import {
  basePath,
  createGate,
  deepRoute,
  fulfillWorkloadFixture,
  localSearchRows,
  routePhysicalFixture,
  waitForSidebar,
  waitUntil,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('GPU resource cards stay compact across desktop, narrow, MIG, and bilingual cold-load states', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    let deviceMode = 'hami-core'
    let longValues = false
    await page.route('**/api/v1/device?**', async(route) => {
      const response = await route.fetch()
      const device = await response.json()
      return route.fulfill({
        json: {
          ...device,
          vendor: 'NVIDIA',
          mode: deviceMode,
          coreUsed: 85,
          coreTotal: 100,
          coreUnknownCount: 0,
          coreUsedKnown: true,
          memoryUsed: (longValues ? 2048.75 : 512.25) * 1024,
          memoryTotal: 1024.5 * 1024,
          utilizationRatio: 0.6425,
          memoryUsedBytes: String(Math.round(128.25 * 1024 * 1024)),
          memoryPhysicalBytes: String(Math.round(2048.5 * 1024 * 1024)),
        },
      })
    })
    const inspectLayout = () => page.locator('.resource-overview-cards').evaluate((element) => {
      const rect = (node) => {
        const { x, y, width, height, right, bottom } = node.getBoundingClientRect()
        return { x, y, width, height, right, bottom }
      }
      const overview = element.closest('.resource-overview-layout')
      const gauge = overview.querySelector('.resource-slot-card')
      return {
        ...rect(element),
        width: element.clientWidth,
        scrollWidth: element.scrollWidth,
        overview: { ...rect(overview), scrollWidth: overview.scrollWidth },
        gauge: gauge ? rect(gauge) : null,
        itemCount: element.children.length,
        cards: [...element.querySelectorAll('.resource-card')].map((card) => ({
          ...rect(card),
          rows: [...card.querySelectorAll('.resource-card-footer-item')].map((row) => {
            const title = row.querySelector('.resource-card-footer-title')
            const value = row.querySelector('.resource-card-footer-value')
            return {
              ...rect(row),
              title: rect(title),
              value: rect(value),
              titleFits: title.scrollWidth <= title.clientWidth + 1,
              valueFits: value.scrollWidth <= value.clientWidth + 1,
            }
          }),
        })),
      }
    })
    const assertLayout = async(context) => {
      const layout = await inspectLayout()
      assert.equal(layout.itemCount, 2, `${context}: gauge must not replace either resource card`)
      assert.ok(layout.scrollWidth <= layout.width + 1, `${context}: resource cards overflow`)
      assert.ok(layout.overview.scrollWidth <= layout.overview.width + 1, `${context}: resource overview overflows`)
      assert.equal(Boolean(layout.gauge), deviceMode === 'hami-core', `${context}: slot gauge must follow sharing mode`)
      if (!layout.gauge) {
        assert.ok(Math.abs(layout.x - layout.overview.x) < 1 && Math.abs(layout.width - layout.overview.width) < 1,
          `${context}: hidden slot gauge leaves an empty column`)
      } else if (layout.overview.width >= 900) {
        assert.ok(layout.gauge.right <= layout.x, `${context}: gauge overlaps resource cards`)
        assert.ok(Math.abs(layout.gauge.y - layout.y) < 1 && Math.abs(layout.gauge.height - layout.height) < 1)
      } else {
        assert.ok(layout.gauge.bottom <= layout.y, `${context}: narrow layout must place gauge above cards`)
      }
      for (const row of layout.cards.flatMap((card) => card.rows)) {
        assert.ok(row.titleFits && row.valueFits, `${context}: metric text is clipped`)
        assert.ok(row.title.x >= row.x - 1 && row.value.right <= row.right + 1)
        assert.ok(row.value.bottom <= row.bottom + 1)
      }
      const [compute, memory] = layout.cards
      if (page.viewportSize().width >= 1024) {
        assert.ok(Math.abs(compute.y - memory.y) < 1, `${context}: desktop viewport must keep cards side by side`)
      } else {
        assert.ok(memory.y >= compute.bottom, `${context}: narrow viewport must stack cards`)
      }
    }

    // F04 cold-load bilingual check for 512.3 GiB (50%) + 1366 expanded layout.
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    assert.equal(
      (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
      '512.3 GiB (50%)',
    )
    await page.locator('.resource-overview-layout .workload-progress-ring').waitFor()
    await assertLayout('en, hami-core, 1366px, expanded')

    // Cold-load ZH check for 512.3 GiB (50%).
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    assert.equal(
      (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
      '512.3 GiB (50%)',
    )
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()

    // Long values at 390px collapsed sidebar.
    longValues = true
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '2048.8 GiB' }).waitFor()
    assert.equal(
      (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
      '2048.8 GiB (199.98%)',
    )
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await waitForSidebar(page)
    await page.setViewportSize({ width: 390, height: 900 })
    await assertLayout('en, hami-core, 390px, collapsed, long values')

    // MIG mode hides the slot gauge without leaving an empty column.
    deviceMode = 'mig'
    await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
    await waitForSidebar(page)
    await page.setViewportSize({ width: 1024, height: 900 })
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '2048.8 GiB' }).waitFor()
    await assertLayout('en, mig, 1024px, expanded')
  })
})

test('device holders show shared meters, MIG diagram, and workload detail highlight without cluster-wide pending queries', { timeout: 45_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    let schedulingRequests = 0
    page.on('request', (request) => {
      if (request.url().includes('/v1/scheduling/')) schedulingRequests += 1
    })
    const cases = [
      { name: 'occupied shared device', mode: 'hami-core', shape: 'soft', allocatedMem: 4096 },
      { name: 'MIG device', mode: 'mig', shape: 'mig', allocatedMem: 5120, template: '1g.5gb', migStart: 0, migSize: 1 },
    ]
    let current = cases[0]
    const workload = () => ({
      name: 'worker', appName: 'example-job', podUid: 'pod-split', namespace: 'research',
      nodeName: 'node-1', nodeUid: 'node-1', status: 'success', type: 'NVIDIA',
      deviceIds: ['gpu-1'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: current.allocatedMem,
      devices: [{
        id: 'gpu-1', allocationShape: current.shape, allocatedCores: 25, allocatedCoresKnown: true,
        allocatedMem: current.allocatedMem, template: current.template,
        migStart: current.migStart, migSize: current.migSize,
      }],
    })
    await page.route('**/api/v1/device?*', (route) => route.fulfill({ json: {
      uuid: 'gpu-1', type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true, nodeSchedulable: true,
      mode: current.mode, vgpuUsed: 1, vgpuTotal: 10, coreTotal: 100, memoryTotal: 16_384,
      migProfiles: [{ name: '1g.5gb', placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
    } }))
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, { items: [workload()] }))
    await page.route('**/api/v1/containers/*/*', (route) => route.fulfill({ json: workload() }))

    for (const scenario of cases) {
      current = scenario
      await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'domcontentloaded' })
      const split = page.locator('.device-split-block .device-split[aria-busy="false"]')
      await split.waitFor()
      assert.equal(await split.locator('.split-meter').count(), scenario.mode === 'hami-core' ? 2 : 0)
      assert.doesNotMatch(await split.textContent(), /Shared by/)
      const holder = split.locator('.split-row')
      assert.equal(await holder.count(), 1)
      assert.match(await holder.locator('.split-row__link').getAttribute('href'), /workloads\/pod-split\/containers\/worker$/)
      if (scenario.mode === 'hami-core') {
        await holder.hover()
        assert.equal(await split.locator('.split-meter__part.is-active').count(), 2)
      } else {
        assert.equal(await split.locator('.split-mig').count(), 1)
        const migSummary = await split.locator('.device-split__summary').textContent()
        assert.match(migSummary, /1 instance allocated/)
        assert.match(migSummary, /Fits 1g\.5gb ×1/)
        assert.equal((await split.locator('.split-row__slot').textContent()).trim(), 'Slice 0')
      }
    }

    current = cases[0]
    await page.goto(`${target}${basePath}workloads/pod-split/containers/worker`, { waitUntil: 'domcontentloaded' })
    const workloadSplit = page.locator('.workload-split .device-split[aria-busy="false"]')
    await workloadSplit.waitFor()
    assert.match(await workloadSplit.locator('.device-split__summary').textContent(), /Shared by 1 of 10/)
    assert.equal(await workloadSplit.locator('.split-meter').count(), 2)
    assert.equal(await workloadSplit.locator('.split-row.is-current').count(), 1)
    assert.equal(schedulingRequests, 0, 'GPU detail must not fetch cluster-wide pending pods')
  })
})

test('accelerators restore page and node filters from the URL when the data arrives late', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const gpus = Array.from({ length: 25 }, (_, index) => ({ uuid: `GPU-${String(index).padStart(2, '0')}`, nodeName: 'gpu-node-a', nodeUid: 'node-a', vendor: 'NVIDIA', type: 'NVIDIA-A100-SXM4-80GB', health: true }))
    await routePhysicalFixture(page, gpus)
    const gate = createGate()
    let devicesRequested = false
    let nodesRequested = false
    await page.route('**/api/v1/devices', async(route) => {
      devicesRequested = true
      await gate.promise
      return route.fulfill({ json: { list: gpus } })
    })
    await page.route('**/api/v1/nodes', async(route) => {
      nodesRequested = true
      await gate.promise
      return route.fulfill({ json: { list: localSearchRows.nodes } })
    })
    const query = 'type=NVIDIA-A100-SXM4-80GB&nodeName=gpu-node-a&page=3'
    try {
      await page.goto(`${target}${basePath}accelerators?${query}`, { waitUntil: 'domcontentloaded' })
      await waitUntil(() => devicesRequested && nodesRequested, 'Expected gated devices and nodes requests to start')
      assert.equal(new URL(page.url()).search, `?${query}`, 'Loading must not rewrite the restored filters or page')
      gate.release()
      const rows = page.locator('.accelerator-table tbody tr')
      await waitUntil(async() => await rows.count() === 5, 'Page 3 of 25 rows must show the last 5 rows')
      assert.match(await rows.first().textContent(), /GPU-20/)
      assert.equal(new URL(page.url()).search, `?${query}`, 'The restored page and node must survive the late data')

      await page.locator('.t-pagination__number').filter({ hasText: /^2$/ }).click()
      await waitUntil(async() => await rows.count() === 10 && /GPU-10/.test(await rows.first().textContent()), 'Clicking page 2 must display rows 11-20')
      assert.equal(new URL(page.url()).searchParams.get('page'), '2')
    } finally {
      gate.release()
    }
  })
})

test('overview, default management, health tabs and model legend share one physical inventory', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const node = { name: 'worker', uid: 'worker-uid', ready: true, schedulable: true }
    const device = { node: node.name, provider: 'NVIDIA', model: 'A100' }
    const devices = [
      { ...device, deviceId: 'gpu-ok', healthy: true },
      { ...device, deviceId: 'gpu-failed', healthy: false },
      { ...device, deviceId: 'gpu-unknown' },
    ]
    const registration = { nodeName: node.name, nodeUid: node.uid, type: device.model, vendor: device.provider }
    const list = [
      { ...registration, uuid: 'gpu-ok', health: false, isExternal: true },
      { ...registration, uuid: 'gpu-failed', health: false },
      { ...registration, uuid: 'ascend-module', type: 'Ascend910C', vendor: 'Ascend', health: true },
      { ...registration, uuid: 'external', isExternal: true, health: true },
    ]
    let currentDevices = devices
    let complete = true
    await page.route('**/api/v1/overview/inventory', (r) => r.fulfill({ json: makePhysicalInventory([node], currentDevices, { deviceComplete: complete }) }))
    await page.route('**/api/v1/devices', (r) => r.fulfill({ json: { list } }))
    const tabs = page.getByRole('group', { name: 'GPU Status', exact: true })
    const rows = page.locator('.accelerator-table tbody tr')
    await page.goto(target + deepRoute, { waitUntil: 'domcontentloaded' })
    await page.locator('[role="tab"][id$="-gpus"]').click()
    await page.getByRole('tabpanel').getByRole('link', { name: 'Abnormal: 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-failed', exact: true }).waitFor()
    assert.equal(await rows.count(), 1)
    await page.reload({ waitUntil: 'domcontentloaded' })
    await tabs.getByRole('button', { name: 'Abnormal 1', pressed: true }).waitFor()
    await tabs.getByRole('button', { name: 'Normal 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-ok' }).waitFor()
    await tabs.getByRole('button', { name: 'Unknown 1', exact: true }).click()
    await rows.getByText('gpu-unknown', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link', { name: 'gpu-unknown', exact: true }).count(), 0)
    assert.equal(await rows.getByRole('link', { name: node.name, exact: true }).count(), 1)
    await tabs.getByRole('button', { name: 'All 3' }).click()
    await waitUntil(async() => await rows.count() === 3, 'All physical devices remain available')
    assert.equal(await rows.getByText('ascend-module').count(), 0)
    assert.equal(await page.locator('.nodeCard-legend .legend-count').innerText(), '3 (100%)')

    await page.route('**/api/v1/devices', (r) => r.fulfill({ status: 503, json: {} }))
    await page.goto(target + basePath + 'accelerators?health=healthy', { waitUntil: 'domcontentloaded' })
    await tabs.getByRole('button', { name: 'Normal 1', pressed: true }).waitFor()
    await rows.getByText('gpu-ok', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link', { name: 'gpu-ok', exact: true }).count(), 0)
    assert.equal(await rows.getByRole('link', { name: node.name, exact: true }).count(), 1)
    complete = false
    currentDevices = []
    await page.reload({ waitUntil: 'domcontentloaded' })
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await tabs.getByRole('button', { name: 'All 0', exact: true }).count(), 0)
  })
})

test('accelerator detail preserves nodeUid across duplicate-ID navigation and scopes holders and trends', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const seenDevices = []
    const seenContainers = []
    const seenTrends = []
    const telemetryIdA = Buffer.from('DCU\0node-a\0DCU-3').toString('base64url')
    const telemetryIdB = Buffer.from('DCU\0node-b\0DCU-3').toString('base64url')
    const gateNodeA = createGate()
    const settledRequests = new Set()
    let nodeARequest = null
    page.on('requestfinished', (request) => settledRequests.add(request))
    page.on('requestfailed', (request) => settledRequests.add(request))

    await page.route('**/api/v1/device?**', async(route) => {
      const params = new URL(route.request().url()).searchParams
      const nodeUid = params.get('node_uid') || ''
      seenDevices.push({ id: params.get('id'), nodeUid })
      if (nodeUid === 'node-a') {
        nodeARequest = route.request()
        await gateNodeA.promise
      }
      return route.fulfill({ json: {
        uuid: 'DCU-3',
        type: 'DCU',
        vendor: 'Hygon',
        nodeName: nodeUid === 'node-b' ? 'worker-b' : 'worker-a',
        nodeUid,
        health: true,
        mode: 'hami-core',
        vgpuUsed: 1,
        vgpuTotal: 4,
        coreTotal: 100,
        memoryTotal: 16_384,
        telemetryDeviceId: nodeUid === 'node-b' ? telemetryIdB : telemetryIdA,
      } })
    })
    await page.route('**/api/v1/containers?*', (route) => {
      const params = new URL(route.request().url()).searchParams
      const nodeUid = params.get('node_uid') || ''
      seenContainers.push({ deviceId: params.get('device_id'), nodeUid })
      return fulfillWorkloadFixture(route, {
        items: [{
          name: `worker-${nodeUid}`,
          appName: `job-${nodeUid}`,
          podUid: `pod-${nodeUid}`,
          namespace: 'default',
          nodeName: nodeUid === 'node-b' ? 'worker-b' : 'worker-a',
          nodeUid,
          status: 'success',
          type: 'DCU',
          deviceIds: ['DCU-3'],
          allocatedDevices: 1,
          allocatedCores: 25,
          allocatedMem: 4096,
          devices: [{ id: 'DCU-3', allocationShape: 'soft', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 4096 }],
        }],
      })
    })
    await page.route('**/api/v1/telemetry/trends?**', (route) => {
      const params = new URL(route.request().url()).searchParams
      seenTrends.push({ deviceId: params.get('device_id'), nodeUid: params.get('node_uid') })
      return route.continue()
    })

    try {
      await page.goto(`${target}${basePath}accelerators/DCU-3?nodeUid=node-a`, { waitUntil: 'domcontentloaded' })
      await waitUntil(() => seenDevices.some((item) => item.nodeUid === 'node-a'), 'Pending node-a device request did not start')

      await page.evaluate(async() => {
        const app = document.querySelector('#app')?.__vue_app__
        await app?.config.globalProperties.$router.push('/accelerators/DCU-3?nodeUid=node-b')
      })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      await page.locator('.device-facts').getByText('worker-b', { exact: true }).waitFor()
      gateNodeA.release()
      await waitUntil(() => nodeARequest && settledRequests.has(nodeARequest), 'Stale node-a device request did not settle')
      await page.locator('.device-facts').getByText('worker-b', { exact: true }).waitFor()
      await waitUntil(() => seenContainers.some((item) => item.deviceId === 'DCU-3' && item.nodeUid === 'node-b'), 'Containers query did not scope to DCU-3 on node-b')
      await waitUntil(() => seenTrends.some((item) => item.deviceId === telemetryIdB && item.nodeUid === 'node-b'), 'Trends query did not use node-b telemetryDeviceId')
      assert.ok(!seenTrends.some((item) => item.deviceId === telemetryIdA), 'Stale node-a trends query ran under node-b route')
    } finally {
      gateNodeA.release()
    }
  })
})

test('shared-controller device holders preserve group links and pod/container wrapping at 390px', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    await page.route('**/api/v1/device?**', (route) => route.fulfill({ json: {
      uuid: 'gpu-shared', nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA',
      health: true, mode: 'hami-core', unconfigured: false, nodeAllocationComplete: true,
      vgpuUsed: 3, vgpuTotal: 10, coreUsed: 75, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
      memoryUsed: 24576, memoryTotal: 81920,
    } }))
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, {
      items: [
        makeContainerRecord({
          name: 'vllm', appName: 'llm-serve-7f8c-abc12', podUid: 'pod-llm-1', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA', deviceIds: ['gpu-shared'], allocatedCores: 25,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
        }),
        makeContainerRecord({
          name: 'vllm', appName: 'llm-serve-7f8c-def34', podUid: 'pod-llm-2', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA', deviceIds: ['gpu-shared'], allocatedCores: 25,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
        }),
        makeContainerRecord({
          name: 'main', appName: 'solo-app-0', podUid: 'pod-solo-1', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA', deviceIds: ['gpu-shared'], allocatedCores: 25,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'solo-app', uid: 'dep-solo' },
        }),
      ],
    }))

    await page.goto(`${target}${basePath}accelerators/gpu-shared?nodeUid=node-nvidia`, { waitUntil: 'domcontentloaded' })
    const sharedSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await sharedSplit.waitFor()
    const rows = sharedSplit.locator('.split-row')
    assert.equal(await rows.count(), 3)
    assert.equal(await sharedSplit.locator(`.split-row__link[href^="${basePath}workloads/dep-llm"]`).count(), 2)
    assert.deepEqual(
      (await sharedSplit.locator('.split-row__detail').allTextContents()).map((text) => text.trim()),
      ['llm-serve-7f8c-abc12 / vllm', 'llm-serve-7f8c-def34 / vllm'],
    )
    assert.equal(await rows.nth(2).locator('.split-row__detail').count(), 0)

    await page.setViewportSize({ width: 390, height: 900 })
    const narrowGeometry = await sharedSplit.evaluate((el) => {
      const box = el.getBoundingClientRect()
      const details = Array.from(el.querySelectorAll('.split-row__detail')).map((node) => {
        const rect = node.getBoundingClientRect()
        return { text: node.textContent.trim(), width: rect.width, height: rect.height, within: rect.right <= box.right + 1 }
      })
      return { overflow: el.scrollWidth > el.clientWidth + 1, details }
    })
    assert.equal(narrowGeometry.overflow, false, `Shared holder rows overflowed at 390px: ${JSON.stringify(narrowGeometry)}`)
    assert.ok(narrowGeometry.details.every((item) => item.width > 0 && item.height > 0 && item.within))
  })
})
