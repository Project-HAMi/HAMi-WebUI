import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  basePath,
  coverageFixture,
  deepRoute,
  fulfillWorkloadFixture,
  localSearchRows,
  routePhysicalFixture,
  waitUntil,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('GPU resource cards stay compact across panel widths and languages', async() => {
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
        gaugeContent: gauge ? rect(gauge.querySelector('.resource-slot-gauge')) : null,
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
    const toggleSidebar = async(name) => {
      await page.getByRole('button', { name, exact: true }).click()
      await page.locator('.page-aside').evaluate(async(element) => {
        await Promise.all(element.getAnimations().map((animation) => animation.finished))
      })
    }
    const assertLayout = async(context) => {
      const layout = await inspectLayout()
      assert.equal(layout.itemCount, 2, `${context}: gauge must not replace either resource card`)
      assert.equal(layout.cards.length, 2)
      assert.ok(layout.scrollWidth <= layout.width + 1, `${context}: resource cards overflow`)
      assert.ok(layout.overview.scrollWidth <= layout.overview.width + 1, `${context}: resource overview overflows`)
      assert.equal(Boolean(layout.gauge), deviceMode === 'hami-core', `${context}: slot gauge does not follow the sharing mode`)
      if (!layout.gauge) {
        assert.ok(Math.abs(layout.x - layout.overview.x) < 1 && Math.abs(layout.width - layout.overview.width) < 1,
          `${context}: hidden slot gauge leaves an empty column`)
      } else if (layout.overview.width >= 900) {
        assert.ok(layout.gauge.right <= layout.x, `${context}: gauge overlaps resource cards`)
        assert.ok(Math.abs(layout.gauge.y - layout.y) < 1 && Math.abs(layout.gauge.height - layout.height) < 1,
          `${context}: gauge and resource cards do not align in the wide layout`)
      } else {
        assert.ok(layout.gauge.bottom <= layout.y, `${context}: narrow layout does not place the gauge above both cards`)
        assert.ok(layout.gauge.height <= 150, `${context}: narrow gauge leaves excessive vertical space`)
        assert.ok(Math.abs(layout.gaugeContent.x + layout.gaugeContent.width / 2 -
          (layout.overview.x + layout.overview.width / 2)) < 1, `${context}: narrow gauge is not centered`)
      }
      const rows = layout.cards.flatMap((card) => card.rows)
      assert.equal(rows.length, 4)
      const narrow = layout.overview.width < 320
      if (!narrow) {
        assert.ok(Math.max(...rows.map((row) => row.height)) - Math.min(...rows.map((row) => row.height)) < 1,
          `${context}: metric rows have different heights`)
      }
      for (const row of rows) {
        if (narrow) {
          assert.ok(row.value.y >= row.title.bottom, `${context}: narrow metric row does not separate its label and reading`)
        } else {
          assert.ok(row.height <= 25 && row.value.y < row.title.bottom - 1,
            `${context}: metric row expands into separate label and value lines`)
          assert.ok(row.title.right <= row.value.x + 1, `${context}: label overlaps values`)
        }
        assert.ok(row.titleFits && row.valueFits, `${context}: metric text is clipped`)
        assert.ok(row.title.x >= row.x - 1 && row.title.right <= row.right + 1 &&
          row.value.x >= row.x - 1 && row.value.right <= row.right + 1,
        `${context}: metric content escapes its row`)
        assert.ok(row.value.bottom <= row.bottom + 1, `${context}: metric reading escapes its row vertically`)
      }
      const [compute, memory] = layout.cards
      if (page.viewportSize().width >= 1024) {
        assert.ok(Math.abs(compute.y - memory.y) < 1, `${context}: notebook viewport should keep both cards side by side`)
      } else {
        assert.ok(memory.y >= compute.bottom, `${context}: narrow viewport should stack complete cards`)
      }
      if (Math.abs(compute.y - memory.y) < 1) {
        assert.ok(Math.abs(compute.width - memory.width) < 1, `${context}: resource card widths differ`)
        assert.ok(Math.abs(compute.rows[0].y - memory.rows[0].y) < 1,
          `${context}: resource card rows are vertically misaligned`)
      }
    }
    await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
    await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    assert.equal(
      (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
      '512.3 GiB (50%)'
    )
    await page.locator('.resource-overview-layout .workload-progress-ring').waitFor()
    for (const language of ['en', 'zh-CN']) {
      if (language === 'zh-CN') await page.getByRole('button', { name: '中文', exact: true }).click()
      await page.locator(`html[lang="${language}"]`).waitFor()
      for (const [width, height] of [[1024, 768], [1280, 800], [1366, 768], [1440, 900], [1920, 1080], [768, 900]]) {
        await page.setViewportSize({ width, height })
        await assertLayout(`${language}, ${width}px, expanded`)
        await toggleSidebar(language === 'en' ? 'Collapse sidebar' : '收起侧栏')
        await assertLayout(`${language}, ${width}px, collapsed`)
        await toggleSidebar(language === 'en' ? 'Expand sidebar' : '展开侧栏')
      }
      for (const mode of ['hami-core', 'mig']) {
        deviceMode = mode
        longValues = true
        await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
        await page.locator('.resource-card-footer-metric').filter({ hasText: '2048.8 GiB' }).waitFor()
        assert.equal(
          (await page.locator('.resource-card-footer-reading').nth(2).textContent()).trim().replace(/\s+/g, ' '),
          '2048.8 GiB (199.98%)',
          `${language}, ${mode}: overallocated memory must keep its full value and percentage`
        )
        for (const width of [1024, 600]) {
          await page.setViewportSize({ width, height: 900 })
          await assertLayout(`${language}, ${mode}, ${width}px, expanded, long values`)
        }
        await toggleSidebar(language === 'en' ? 'Collapse sidebar' : '收起侧栏')
        for (const width of [375, 390]) {
          await page.setViewportSize({ width, height: 900 })
          await assertLayout(`${language}, ${mode}, ${width}px, collapsed, long values`)
        }
        await toggleSidebar(language === 'en' ? 'Expand sidebar' : '展开侧栏')
      }
      deviceMode = 'hami-core'
      longValues = false
      await page.setViewportSize({ width: 1366, height: 900 })
      await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
      await page.locator('.resource-card-footer-metric').filter({ hasText: '512.3 GiB' }).waitFor()
    }
  })
}, { timeout: 60_000 })

test('device holders omit duplicate shared counts while keeping allocation distribution and workload context', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const shared = { mode: 'hami-core', shape: 'soft', allocatedMem: 4096 }
    const cases = [
      { name: 'occupied shared device', ...shared },
      { name: 'idle shared device', ...shared, empty: true },
      { name: 'overallocated shared memory', ...shared, allocatedMem: 20_480, warning: '4 GiB over the device memory' },
      { name: 'MIG device', mode: 'mig', shape: 'mig', allocatedMem: 5120, template: '1g.5gb', migStart: 0, migSize: 1 },
      { name: 'template device', mode: 'template', shape: 'template', allocatedMem: 4096, template: 'vir01' },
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
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpu|device)\?/, (route) => route.fulfill({ json: {
      uuid: 'gpu-1', type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true,
      mode: current.mode, vgpuUsed: current.empty ? 0 : 1, vgpuTotal: 10, coreTotal: 100, memoryTotal: 16_384,
      migProfiles: [{ name: '1g.5gb', placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
    } }))
    await page.route(workloadListPattern, (route) => fulfillWorkloadFixture(route, {
      items: current.empty ? [] : [workload()],
    }))
    await page.route('**/api/v1/containers/*/*', (route) => route.fulfill({ json: workload() }))
    for (const scenario of cases) {
      current = scenario
      await page.goto(`${target}${basePath}accelerators/gpu-1`, { waitUntil: 'networkidle' })
      const split = page.locator('.device-split-block .device-split[aria-busy="false"]')
      await split.waitFor()
      assert.equal(await split.locator('.split-meter').count(), scenario.mode === 'hami-core' && !scenario.empty ? 2 : 0, `${scenario.name}: shared allocation distribution is missing or idle bars remain`)
      assert.doesNotMatch(await split.textContent(), /Shared by/, `${scenario.name}: duplicate shared count remains`)
      assert.equal(await split.locator('.split-row').count(), scenario.empty ? 0 : 1, scenario.name)
      if (scenario.empty) {
        assert.equal((await split.locator('.device-split__empty').textContent()).trim(), 'No workload holds this device.')
        assert.equal(await split.locator('.device-split__head').count(), 0, 'Idle shared device leaves an empty summary header')
        assert.ok((await split.boundingBox()).height <= 80, 'Idle shared device leaves an oversized empty panel')
      } else {
        const holder = split.locator('.split-row')
        assert.match(await holder.textContent(), /Compute 25%/)
        assert.match(await holder.locator('.split-row__memory').textContent(), /GiB/)
        assert.match(await holder.locator('.split-row__link').getAttribute('href'), /workloads\/pod-split\/containers\/worker$/)
        if (scenario.mode === 'hami-core') {
          await holder.hover()
          assert.equal(await split.locator('.split-meter__part.is-active').count(), 2, 'Holder hover no longer identifies its memory and compute shares')
        }
      }
      if (scenario.warning) {
        assert.equal((await split.locator('.device-split__item.is-warning').textContent()).trim(), scenario.warning)
      } else if (scenario.mode === 'hami-core') {
        assert.equal(await split.locator('.device-split__head').count(), 0, `${scenario.name}: empty summary header remains`)
      }
      if (scenario.mode === 'mig') {
        assert.equal(await split.locator('.split-mig').count(), 1, 'MIG placement diagram was removed')
        assert.match(await split.locator('.device-split__summary').textContent(), /1 instance allocated/)
        assert.match(await split.locator('.device-split__summary').textContent(), /Room for 1g\.5gb ×1/)
        assert.equal((await split.locator('.split-row__slot').textContent()).trim(), 'Slice 0')
      } else if (scenario.mode === 'template') {
        assert.equal(await split.locator('.split-strip').count(), 1, 'Template partition diagram was removed')
        assert.match(await split.locator('.device-split__summary').textContent(), /4 GiB of 16 GiB allocated/)
        assert.match(await split.locator('.split-row__part').textContent(), /vir01/)
      }
    }
    current = cases[0]
    await page.goto(`${target}${basePath}workloads/pod-split/containers/worker`, { waitUntil: 'networkidle' })
    const workloadSplit = page.locator('.workload-split .device-split[aria-busy="false"]')
    await workloadSplit.waitFor()
    assert.match(await workloadSplit.locator('.device-split__summary').textContent(), /Shared by 1 of 10/)
    assert.equal(await workloadSplit.locator('.split-meter').count(), 2, 'Workload detail lost its device allocation context')
    assert.equal(await workloadSplit.locator('.split-row.is-current').count(), 1, 'Current workload is no longer highlighted')
  })
}, { timeout: 60_000 })

test('unconfigured accelerator allocation rates stay unavailable', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    const device = (uuid, fields) => ({
      uuid, type: 'NVIDIA', vendor: 'NVIDIA', nodeName: 'node-1', nodeUid: 'node-1', health: true,
      coreTotal: 100, coreUsed: 0, coreUsedKnown: true, memoryTotal: 24576, memoryUsed: 0, vgpuTotal: 10, vgpuUsed: 0,
      ...fields,
    })
    const devices = [
      device('unc-idle', { type: 'Ascend910', unconfigured: true, memoryTotal: 32768 }),
      device('unc-used', { type: 'Ascend910', unconfigured: true, memoryTotal: 32768, coreUsed: 30, memoryUsed: 8192, vgpuUsed: 1 }),
      device('cfg-idle', {}),
      device('share-unk', { coreUsedKnown: false, memoryUsed: 4096, vgpuUsed: 1 }),
      // The API does not send isExternal today; this guards the existing frontend branch only.
      device('external', { isExternal: true }),
    ]
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { code: 0, list: devices, total: devices.length } }))
    await routePhysicalFixture(page, devices)
    const rateCells = (uuid) => page.locator('.accelerator-table').evaluate((table, uuid) => {
      const headers = [...table.querySelectorAll('thead th')].map((th) => th.textContent.trim())
      const row = [...table.querySelectorAll('tbody tr')].find((tr) => tr.textContent.includes(uuid))
      const cell = (title) => row?.querySelectorAll('td')[headers.indexOf(title)]
      const read = (td) => ({ text: td?.textContent.trim(), ring: Boolean(td?.querySelector('.t-progress')) })
      return { compute: read(cell('Compute Allocation')), memory: read(cell('Memory Allocation')) }
    }, uuid)

    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    await page.locator('.accelerator-table tbody tr', { hasText: 'external' }).waitFor()
    const notCounted = { text: '--', ring: false }
    // An unconfigured device has no schedulable capacity, so neither rate reads as a real 0%.
    assert.deepEqual(await rateCells('unc-idle'), { compute: notCounted, memory: notCounted })
    assert.deepEqual(await rateCells('unc-used'), { compute: notCounted, memory: notCounted })
    // A configured device with nothing allocated keeps its real zero.
    assert.deepEqual(await rateCells('cfg-idle'), { compute: { text: '0%', ring: true }, memory: { text: '0%', ring: true } })
    // An unknown compute share hides only the compute rate.
    assert.deepEqual(await rateCells('share-unk'), { compute: notCounted, memory: { text: '16.67%', ring: true } })
    assert.deepEqual(await rateCells('external'), { compute: notCounted, memory: notCounted })
  })
})

test('accelerators restore page and node filters from the URL when the data arrives late', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const gpus = Array.from({ length: 25 }, (_, index) => ({ uuid: `GPU-${String(index).padStart(2, '0')}`, nodeName: 'gpu-node-a', nodeUid: 'node-a', vendor: 'NVIDIA', type: 'NVIDIA-A100-SXM4-80GB', health: true }))
    await routePhysicalFixture(page, gpus)
    let release
    const gate = new Promise((resolve) => { release = resolve })
    await page.route('**/api/v1/devices', async(route) => {
      await gate
      return route.fulfill({ json: { list: gpus } })
    })
    await page.route('**/api/v1/nodes', async(route) => {
      await gate
      return route.fulfill({ json: { list: localSearchRows.nodes } })
    })
    const query = 'type=NVIDIA-A100-SXM4-80GB&nodeName=gpu-node-a&page=3'
    await page.goto(`${target}${basePath}accelerators?${query}`, { waitUntil: 'domcontentloaded' })
    await page.waitForTimeout(500)
    assert.equal(new URL(page.url()).search, `?${query}`, 'Loading must not rewrite the restored filters or page')
    release()
    const rows = page.locator('.accelerator-table tbody tr')
    await waitUntil(async() => await rows.count() === 5, 'Page 3 of 25 rows must show the last 5 rows')
    assert.match(await rows.first().textContent(), /GPU-20/)
    assert.equal(new URL(page.url()).search, `?${query}`, 'The restored page and node must survive the late data')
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
    await page.route('**/api/v1/overview/inventory', r => r.fulfill({ json: { nodes: [node], devices: currentDevices,
      nodeCoverage: coverageFixture('node', 1), deviceCoverage: { ...coverageFixture('device', currentDevices.length), complete } } }))
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpus|devices)$/, r => r.fulfill({ json: { list } }))
    const tabs = page.getByRole('group', { name: 'GPU Status', exact: true })
    const rows = page.locator('.accelerator-table tbody tr')
    await page.goto(target + deepRoute)
    await page.locator('[role="tab"][id$="-gpus"]').click()
    await page.getByRole('tabpanel').getByRole('link', { name: 'Abnormal: 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-failed', exact: true }).waitFor()
    assert.equal(await rows.count(), 1)
    await page.reload()
    await tabs.getByRole('button', { name: 'Abnormal 1', pressed: true }).waitFor()
    await tabs.getByRole('button', { name: 'Normal 1', exact: true }).click()
    await rows.getByRole('link', { name: 'gpu-ok' }).waitFor()
    await tabs.getByRole('button', { name: 'Unknown 1', exact: true }).click()
    await rows.getByText('gpu-unknown', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link').count(), 0)
    await tabs.getByRole('button', { name: 'All 3' }).click()
    await waitUntil(async() => await rows.count() === 3, 'All physical devices remain available')
    await page.goto(target + basePath + 'accelerators')
    await tabs.getByRole('button', { name: 'All 3', pressed: true }).waitFor()
    assert.equal(await rows.count(), 3)
    assert.equal(await rows.getByText('ascend-module').count(), 0)
    assert.equal(await page.locator('.nodeCard-legend .legend-count').innerText(), '3 (100%)')
    assert.equal(await page.locator('.accelerator-table thead th').count(), 8)
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:gpus|devices)$/, r => r.fulfill({ status: 503, json: {} }))
    await page.goto(target + basePath + 'accelerators?health=healthy')
    await tabs.getByRole('button', { name: 'Normal 1', pressed: true }).waitFor()
    await rows.getByText('gpu-ok', { exact: true }).waitFor()
    assert.equal(await rows.getByRole('link').count(), 0)
    complete = false
    currentDevices = [devices[0]]
    await page.reload()
    await tabs.getByRole('button', { name: 'All 1', exact: true }).waitFor()
    await rows.getByText('gpu-ok', { exact: true }).waitFor()
    currentDevices = []
    await page.reload()
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await tabs.getByRole('button', { name: 'All 0', exact: true }).count(), 0)
  })
})

test('device details distinguish missing physical health from a failed card and a registration-only module', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const node = { name: 'worker', uid: 'current-node' }
    const registration = { nodeName: node.name, nodeUid: node.uid, vendor: 'NVIDIA', type: 'A100', health: false }
    const devices = [
      { deviceId: 'missing', node: node.name, provider: 'NVIDIA' },
      { deviceId: 'failed', node: node.name, provider: 'NVIDIA', healthy: false },
      { deviceId: 'normal', node: node.name, provider: 'NVIDIA', healthy: true },
      { deviceId: 'old-node', node: node.name, provider: 'NVIDIA', healthy: true },
    ]
    await page.route('**/api/v1/overview/inventory', r => r.fulfill({ json: { nodes: [node], devices,
      nodeCoverage: coverageFixture('node', 1), deviceCoverage: { entity: 'device', observed: devices.length, complete: false } } }))
    await page.route('**/api/v1/device?**', r => {
      const uuid = new URL(r.request().url()).searchParams.get('id')
      const fields = uuid === 'module' ? { type: 'Ascend910C', vendor: 'Ascend', health: true }
        : uuid === 'old-node' ? { nodeUid: 'previous-node' } : {}
      return r.fulfill({ json: { ...registration, uuid, ...fields } })
    })
    const status = page.locator('.layout-header-title-run-state-label')
    for (const [id, expected] of [['missing', 'Unknown'], ['failed', 'Abnormal'], ['normal', 'Normal'], ['module', 'Normal'], ['old-node', 'Unknown'], ['unmatched', 'Unknown']]) {
      await page.goto(target + basePath + 'accelerators/' + id)
      await status.filter({ hasText: new RegExp('^' + expected + '$') }).waitFor()
    }
    await page.route('**/api/v1/overview/inventory', r => r.fulfill({ status: 503, json: {} }))
    await page.goto(target + basePath + 'accelerators/failed')
    await status.filter({ hasText: /^Unknown$/ }).waitFor()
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
    let releaseNodeA
    const gateNodeA = new Promise((resolve) => { releaseNodeA = resolve })

    await page.route('**/api/v1/device?**', async(route) => {
      const params = new URL(route.request().url()).searchParams
      const nodeUid = params.get('node_uid') || ''
      seenDevices.push({ id: params.get('id'), nodeUid })
      if (nodeUid === 'node-a') await gateNodeA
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
      releaseNodeA()
      await delay(100)
      await page.locator('.device-facts').getByText('worker-b', { exact: true }).waitFor()
      await waitUntil(() => seenContainers.some((item) => item.nodeUid === 'node-b'), 'Containers query did not scope to node-b')
      await waitUntil(() => seenTrends.some((item) => item.deviceId === telemetryIdB && item.nodeUid === 'node-b'), 'Trends query did not use node-b telemetryDeviceId')
      assert.ok(!seenTrends.some((item) => item.deviceId === telemetryIdA), 'Stale node-a trends query ran under node-b route')
    } finally {
      releaseNodeA()
    }
  })
})

test('PR-UX-A fixes unknown-mode occupancy, unconfigured split, compute precision, and shared-controller holders', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const containerQueries = []

    const devicesById = {
      'k100-0': {
        uuid: 'k100-0', nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', type: 'HCU-K100_AI', vendor: 'HCU',
        health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
        vgpuUsed: 1, vgpuTotal: 4, coreUsed: 25, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
        memoryUsed: 8192, memoryTotal: 65536, utilizationRatio: 0.25,
      },
      'c500-unknown': {
        uuid: 'c500-unknown', nodeName: 'metax-c500-000', nodeUid: 'node-metax', type: 'C500', vendor: 'Metax',
        health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
        vgpuUsed: 2, vgpuTotal: 4, coreUsed: 0, coreTotal: 100, coreUsedKnown: false, coreUnknownCount: 2,
        memoryUsed: 8192, memoryTotal: 65536,
      },
      'k100-partial-mem': {
        uuid: 'k100-partial-mem', nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', type: 'HCU-K100_AI', vendor: 'HCU',
        health: true, mode: '', unconfigured: false, nodeAllocationComplete: true,
        vgpuUsed: 1, vgpuTotal: 4, coreUsed: 25, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
        memoryUsed: 16384, memoryTotal: 65536,
      },
      'ascend-unconf': {
        uuid: 'ascend-unconf', nodeName: 'ascend-910-legacy-000', nodeUid: 'node-ascend-legacy', type: 'Ascend910', vendor: 'Ascend',
        health: false, mode: 'template', unconfigured: true, nodeAllocationComplete: true,
        vgpuUsed: 0, vgpuTotal: 8, coreUsed: 0, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
        memoryUsed: 0, memoryTotal: 32768,
      },
      'gpu-shared': {
        uuid: 'gpu-shared', nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA',
        health: true, mode: 'hami-core', unconfigured: false, nodeAllocationComplete: true,
        vgpuUsed: 3, vgpuTotal: 10, coreUsed: 75, coreTotal: 100, coreUsedKnown: true, coreUnknownCount: 0,
        memoryUsed: 24576, memoryTotal: 81920,
      },
    }

    const containersByDevice = {
      'k100-0': [{
        name: 'worker-0', appName: 'hcu-share', podUid: 'pod-hcu-1', namespace: 'lab-team-a',
        nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', status: 'success', type: 'HCU',
        deviceIds: ['k100-0'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
        devices: [{ id: 'k100-0', type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '' }],
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-share', uid: 'pod-hcu-1' },
      }],
      'c500-unknown': [],
      'k100-partial-mem': [{
        name: 'worker-0', appName: 'hcu-partial', podUid: 'pod-hcu-partial', namespace: 'lab-team-a',
        nodeName: 'hygon-k100-000', nodeUid: 'node-hygon', status: 'success', type: 'HCU',
        deviceIds: ['k100-partial-mem'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
        devices: [{ id: 'k100-partial-mem', type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '' }],
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-partial', uid: 'pod-hcu-partial' },
      }],
      'ascend-unconf': [],
      'gpu-shared': [
        {
          name: 'vllm', appName: 'llm-serve-7f8c-abc12', podUid: 'pod-llm-1', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
          deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
        },
        {
          name: 'vllm', appName: 'llm-serve-7f8c-def34', podUid: 'pod-llm-2', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
          deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'llm-serve', uid: 'dep-llm' },
        },
        {
          name: 'main', appName: 'solo-app-0', podUid: 'pod-solo-1', namespace: 'lab-team-a',
          nodeName: 'nvidia-a100-000', nodeUid: 'node-nvidia', status: 'success', type: 'NVIDIA',
          deviceIds: ['gpu-shared'], allocatedDevices: 1, allocatedCores: 25, allocatedMem: 8192,
          devices: [{ id: 'gpu-shared', type: 'NVIDIA', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft' }],
          owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'solo-app', uid: 'dep-solo' },
        },
      ],
    }

    await page.route('**/api/v1/device?**', (route) => {
      const id = new URL(route.request().url()).searchParams.get('id')
      return route.fulfill({ json: devicesById[id] || {} })
    })
    await page.route(workloadListPattern, (route) => {
      const params = new URL(route.request().url()).searchParams
      const deviceId = params.get('device_id') || ''
      containerQueries.push({ deviceId, nodeUid: params.get('node_uid') || '' })
      return fulfillWorkloadFixture(route, { items: containersByDevice[deviceId] || [] })
    })

    const readMetrics = () => page.locator('.resource-card-footer-reading').evaluateAll((nodes) =>
      nodes.map((node) => node.textContent.trim().replace(/\s+/g, ' ')))

    // 1. P1-06 + P2-01: unknown-mode K100 loads & displays holders without a split diagram, and preserves 0.25 compute precision without -- (--).
    await page.goto(`${target}${basePath}accelerators/k100-0?nodeUid=node-hygon`, { waitUntil: 'networkidle' })
    const k100Split = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await k100Split.waitFor()
    assert.ok(containerQueries.some((q) => q.deviceId === 'k100-0' && q.nodeUid === 'node-hygon'), 'Unknown-mode device must still load holders')
    assert.equal(await k100Split.locator('.split-strip, .split-mig, .split-meters').count(), 0, 'Unknown split mode must not render a split diagram')
    assert.match(await k100Split.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
    assert.equal(await k100Split.locator('.split-row').count(), 1)
    assert.match(await k100Split.locator('.split-row__link').textContent(), /lab-team-a \/ hcu-share/)
    assert.deepEqual(await readMetrics(), ['0.25 (25%)', '0.25 (25%)', '8 GiB (12.5%)', '--'])

    // 2. P1-06 + P2-01: allocated > 0 with empty attribution reports unknown attribution honestly and preserves nothingCounted note without -- (--).
    await page.goto(`${target}${basePath}accelerators/c500-unknown?nodeUid=node-metax`, { waitUntil: 'networkidle' })
    const c500Split = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await c500Split.waitFor()
    assert.match(await c500Split.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
    const c500Empty = (await c500Split.locator('.device-split__empty').textContent()).trim()
    assert.equal(c500Empty, '2 allocations are reported on this device, but occupying workloads could not be identified.')
    assert.doesNotMatch(c500Empty, /No workload holds this device/)
    const c500Readings = await readMetrics()
    assert.deepEqual(c500Readings, ['--', '--', '8 GiB (12.5%)', '--'])
    assert.match(await page.locator('.resource-card-sr-only').textContent(), /2 allocations have an unknown compute share/)

    // 2b. Equal holder count with higher device memoryUsed still marks incomplete and reports 16 GiB (not 8 GiB).
    await page.goto(`${target}${basePath}accelerators/k100-partial-mem?nodeUid=node-hygon`, { waitUntil: 'networkidle' })
    const partialSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await partialSplit.waitFor()
    assert.match(await partialSplit.locator('.device-split__summary').textContent(), /16 GiB of 64 GiB allocated/)
    assert.match(await partialSplit.locator('.device-split__item.is-warning').textContent(), /Showing visible app containers only/)

    // 3. P1-08: unconfigured Ascend910 never fabricates 32 GiB unallocated and adds no fault banner.
    await page.goto(`${target}${basePath}accelerators/ascend-unconf?nodeUid=node-ascend-legacy`, { waitUntil: 'networkidle' })
    const unconfSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await unconfSplit.waitFor()
    assert.equal(await unconfSplit.locator('.split-strip, .split-strip__rest').count(), 0)
    const unconfText = await unconfSplit.textContent()
    assert.match(unconfText, /Device not configured; allocatable capacity unknown/)
    assert.doesNotMatch(unconfText, /32 GiB unallocated|0 GiB of 32 GiB/)
    assert.deepEqual(await readMetrics(), ['--', '--', '--', '--'])
    assert.doesNotMatch(await page.locator('main, body').first().textContent(), /Please check GPU hardware issue|Please check NPU hardware issue/)

    // Switch to Chinese and verify unconfigured + unknown-attribution copy.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    assert.match(await unconfSplit.textContent(), /设备未配置，可分配容量未知/)
    assert.doesNotMatch(await unconfSplit.textContent(), /未分配 32 GiB|已分配 0 GiB \/ 32 GiB/)

    await page.goto(`${target}${basePath}accelerators/c500-unknown?nodeUid=node-metax`, { waitUntil: 'networkidle' })
    await c500Split.waitFor()
    assert.equal((await c500Split.locator('.device-split__empty').textContent()).trim(), '检测到 2 个分配记录，但暂无法确认具体占用工作负载。')

    // 4. PR #400 #14: shared-controller holders keep the workload group link and display pod / container secondary text with clean narrow wrapping.
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    await page.goto(`${target}${basePath}accelerators/gpu-shared?nodeUid=node-nvidia`, { waitUntil: 'networkidle' })
    const sharedSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    await sharedSplit.waitFor()
    const rows = sharedSplit.locator('.split-row')
    assert.equal(await rows.count(), 3)
    const llmLinks = sharedSplit.locator(`.split-row__link[href^="${basePath}workloads/dep-llm"]`)
    assert.equal(await llmLinks.count(), 2, 'Shared controller rows must retain their workload group RouterLink')
    assert.deepEqual(
      (await sharedSplit.locator('.split-row__detail').allTextContents()).map((text) => text.trim()),
      ['llm-serve-7f8c-abc12 / vllm', 'llm-serve-7f8c-def34 / vllm'],
      'Only shared-controller holders should show concise pod / container disambiguator text without hover',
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
