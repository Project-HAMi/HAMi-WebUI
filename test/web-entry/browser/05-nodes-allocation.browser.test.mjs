import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import { makeNode, makePhysicalInventory } from './support/fixtures.mjs'
import {
  basePath,
  captureTrendScreenshot,
  coverageFixture,
  createGate,
  fulfillWorkloadFixture,
  listFixture,
  localSearchRows,
  waitForSidebar,
  waitUntil,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

const allocationNode = { uid: '4fbeb06d-b761-47cb-ba21-6b94cee70023', name: 'allocation-node-001' }
const allocationDeviceIDs = Array.from({ length: 8 }, (_, index) => `GPU-c4ac69${String(index + 1).padStart(2, '0')}-dad4-5833-a440-68ebcad8e1cf`)

function nodeAllocationFixture(count = 8) {
  const devices = allocationDeviceIDs.slice(0, count).map((uuid) => ({
    uuid, nodeUid: allocationNode.uid, nodeName: allocationNode.name, nodeAllocationComplete: true,
    type: 'NVIDIA-A100-SXM4-80GB-with-a-long-inventory-model-name', vendor: 'NVIDIA',
    mode: 'hami-core', unconfigured: false, health: true,
    vgpuUsed: 2, vgpuTotal: 10, memoryUsed: 12288, memoryTotal: 81920,
    coreUsed: 30, coreTotal: 100, coreUsedKnown: true,
  }))
  const containers = ['worker-0', 'worker-1'].map((name, index) => ({
    name, appName: 'eight-device-job', podUid: '57d04cdc-7597-4585-bd2d-63d562b9863b', namespace: 'research',
    nodeUid: allocationNode.uid, nodeName: allocationNode.name, status: 'success',
    deviceIds: devices.map(({ uuid }) => uuid),
    devices: devices.map(({ uuid }) => ({
      id: uuid, allocatedMem: (index + 1) * 4096, allocatedCores: (index + 1) * 10,
      allocatedCoresKnown: true, allocationShape: 'soft',
    })),
  }))
  return { devices, containers: count ? containers : [] }
}

async function installNodeAllocationFixture(page, state) {
  const requests = []
  page.on('request', (request) => {
    const parsed = new URL(request.url())
    const path = parsed.pathname
    if (/\/api\/v1\/(?:devices|nodes\/[^/]+\/containers)$/.test(path)) {
      requests.push({
        path: path.endsWith('/devices') ? '/devices' : '/containers',
        query: Object.fromEntries(parsed.searchParams),
      })
    }
  })
  await page.route(`**/api/v1/nodes/${allocationNode.uid}`, (route) => route.fulfill({ json: {
    ...allocationNode, ip: '192.0.2.30', isReady: true, isSchedulable: true,
    inventoryCoverage: coverageFixture('device', state.devices.length),
    type: ['NVIDIA'], providers: ['NVIDIA'], cardCnt: state.devices.length,
    vgpuUsed: state.devices.length * 2, vgpuTotal: state.devices.length * 10,
    coreUsed: state.devices.length * 30, coreTotal: state.devices.length * 100,
    memoryUsed: state.devices.length * 12288, memoryTotal: state.devices.length * 81920,
  } }))
  await page.route('**/api/v1/devices?*', (route) => route.fulfill({ json: {
    code: 0, list: state.devices, total: state.devices.length,
  } }))
  await page.route(`**/api/v1/nodes/${allocationNode.uid}/containers?*`, (route) => route.fulfill({
    status: state.containerStatus ?? 200,
    json: state.containerPayload ?? { code: 0, allocationNodeUid: allocationNode.uid, items: state.containers, total: state.containers.length },
  }))
  return requests
}

function assertNodeAllocationRequests(requests) {
  assert.deepEqual(requests.map(({ path }) => path).sort(), ['/containers', '/devices'], 'Node allocation must use two batch requests without per-device detail or workload requests')
  assert.deepEqual(requests.find(({ path }) => path === '/devices').query, { node_name: allocationNode.name, node_uid: allocationNode.uid })
  assert.deepEqual(requests.find(({ path }) => path === '/containers').query, { node_name: allocationNode.name })
}

test('node and GPU detail pages do not fetch cluster-wide pending Pods', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    let schedulingRequests = 0
    page.on('request', (request) => { if (request.url().includes('/v1/scheduling/')) schedulingRequests += 1 })
    for (const path of ['nodes/node-1?nodeName=node-1', 'accelerators/gpu-1']) {
      await page.goto(`${target}${basePath}${path}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.equal(await page.locator('.scheduling-tabs').count(), 0)
      assert.equal(schedulingRequests, 0)
    }
  })
}, { timeout: 30_000 })

test('node device allocation uses two node-scoped batches and shows at most four devices initially', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const state = nodeAllocationFixture()
    const requests = await installNodeAllocationFixture(page, state)
    for (const count of [0, 1, 4, 5, 8]) {
      Object.assign(state, nodeAllocationFixture(count))
      const start = requests.length
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=incorrect-url-name`, { waitUntil: 'domcontentloaded' })
      const section = page.getByRole('region', { name: 'Device allocation', exact: true })
      await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
      const cards = section.locator('article[data-device-id]:visible')
      assert.equal(await cards.count(), Math.min(count, 4), `Node with ${count} devices has the wrong initial visible count`)
      if (!count) await section.getByText('No device records for this node', { exact: true }).waitFor()
      assertNodeAllocationRequests(requests.slice(start))
      const expand = section.getByRole('button', { name: `Show ${count - 4} more ${count === 5 ? 'device' : 'devices'}`, exact: true })
      assert.equal(await expand.count(), count > 4 ? 1 : 0)
      if (count) {
        const deviceLink = cards.first().getByRole('link', { name: `View device ${allocationDeviceIDs[0]}`, exact: true })
        assert.equal(await deviceLink.getAttribute('href'), `${basePath}accelerators/${allocationDeviceIDs[0]}?nodeUid=${allocationNode.uid}`)
        assert.match(await cards.first().textContent(), /2 workloads/)
        assert.doesNotMatch(await cards.first().textContent(), /[·•]/)
      }
      if (count > 4) {
        await expand.click()
        assert.equal(await cards.count(), count)
        await section.getByRole('button', { name: 'Show fewer', exact: true }).click()
        assert.equal(await cards.count(), 4)
        assertNodeAllocationRequests(requests.slice(start))
      }
    }
  })
}, { timeout: 45_000 })

test('node device allocation keyboard expansion and occupancy drawer preserve identity and focus', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const state = nodeAllocationFixture()
    const requests = await installNodeAllocationFixture(page, state)
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
    await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
    const section = page.getByRole('region', { name: 'Device allocation', exact: true })
    const expand = section.getByRole('button', { name: 'Show 4 more devices', exact: true })
    await expand.focus()
    await expand.press('Enter')
    const fifth = section.locator(`article[data-device-id="${allocationDeviceIDs[4]}"]`)
    const fifthLink = fifth.getByRole('link', { name: `View device ${allocationDeviceIDs[4]}`, exact: true })
    await waitUntil(() => fifthLink.evaluate((element) => element === document.activeElement), 'Keyboard expansion did not focus the first newly revealed device')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 8)
    const opener = fifth.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[4]}`, exact: true })
    const earlyEscape = await opener.evaluate(async(button) => {
      button.focus()
      button.click()
      // Flush Vue's render and nextTick focus while staying ahead of TDesign's
      // deferred open timer, the same opening window that lost Escape in CI.
      await Promise.resolve()
      await Promise.resolve()
      const dialog = document.querySelector('.node-occupancy-drawer')
      const focusedBeforeEscape = document.activeElement === dialog
      const openBeforeEscape = dialog.classList.contains('t-drawer--open')
      document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
      await Promise.resolve()
      await Promise.resolve()
      const dismissedBeforeTimers = dialog.getAttribute('aria-hidden') === 'true' && !dialog.hasAttribute('role')
      // Drain the already queued visibility updates before checking that an
      // older open callback cannot leave the dismissed drawer open again.
      await new Promise((resolve) => setTimeout(resolve, 0))
      return {
        focusedBeforeEscape,
        openBeforeEscape,
        dismissedBeforeTimers,
        openAfterTimers: dialog.classList.contains('t-drawer--open'),
        contentAfterTimers: Boolean(dialog.querySelector('.node-occupancy')),
      }
    })
    assert.deepEqual(earlyEscape, {
      focusedBeforeEscape: true,
      openBeforeEscape: false,
      dismissedBeforeTimers: true,
      openAfterTimers: false,
      contentAfterTimers: false,
    }, 'Escape during the focused opening phase must dismiss the drawer without a deferred reopen')
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Early Escape did not restore the originating device occupancy entry')
    await opener.click()
    const drawer = page.getByRole('dialog', { name: 'Device occupancy', exact: true })
    await drawer.waitFor()
    assert.match(await drawer.textContent(), new RegExp(allocationDeviceIDs[4]))
    for (const container of state.containers) {
      const link = drawer.locator(`a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`)
      assert.equal(await link.count(), 1, 'Every distinct container must retain its real workload destination')
    }
    const meters = drawer.locator('.split-meters')
    await meters.waitFor()
    assert.deepEqual((await meters.locator('.split-meter__value').allTextContents()).map((value) => value.trim()), ['12 GiB / 80 GiB', '30% / 100%'], 'The drawer must show the same memory and compute allocations as the device card')
    const readParts = () => meters.locator('.split-meter__track').evaluateAll((tracks) => tracks.map((track) =>
      Array.from(track.querySelectorAll('.split-meter__part')).map((part) => ({
        active: part.classList.contains('is-active'),
        fill: getComputedStyle(part).backgroundColor,
        visible: part.getBoundingClientRect().width > 0,
      }))))
    const restingParts = await readParts()
    assert.deepEqual(restingParts.map((parts) => parts.length), [2, 2], 'Both quota bars must retain the two distinct workload allocations')
    assert.ok(restingParts.flat().every((part) => part.visible && !part.active))
    await captureTrendScreenshot(page, 'node-device-allocation-drawer')
    for (const [index, container] of state.containers.entries()) {
      const destination = `a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`
      const link = drawer.locator(destination)
      const holder = drawer.locator('.split-row').filter({ has: page.locator(destination) })
      await holder.hover()
      await waitUntil(async() => (await readParts()).every((parts, trackIndex) => parts.every((part, partIndex) =>
        part.active === (partIndex === index) && (partIndex === index ? part.fill !== restingParts[trackIndex][partIndex].fill : part.fill === restingParts[trackIndex][partIndex].fill))), 'Hover must highlight only the selected workload in both allocation bars')
      if (!index) await captureTrendScreenshot(page, 'node-device-allocation-drawer-highlight')
      await drawer.locator('.device-split__device').hover()
      await waitUntil(async() => JSON.stringify(await readParts()) === JSON.stringify(restingParts), 'Leaving a workload must restore both allocation bars')
      await link.focus()
      await waitUntil(async() => (await readParts()).every((parts) => parts.every((part, partIndex) => part.active === (partIndex === index))), 'Keyboard focus must identify the same workload segments as pointer hover')
      await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).focus()
      await waitUntil(async() => JSON.stringify(await readParts()) === JSON.stringify(restingParts), 'Moving keyboard focus out of a workload must clear the segment highlight')
    }
    await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).focus()
    await page.keyboard.press('Shift+Tab')
    assert.equal(await drawer.evaluate((element) => element.contains(document.activeElement)), true, 'Reverse tabbing escaped the modal drawer')
    await page.keyboard.press('Tab')
    assert.equal(await drawer.evaluate((element) => element.contains(document.activeElement)), true, 'Tabbing past the last drawer link escaped to the page')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Escape did not restore the originating device occupancy entry')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 8)
    await opener.press('Enter')
    await drawer.waitFor()
    await drawer.getByRole('button', { name: 'Close device occupancy', exact: true }).click()
    await drawer.waitFor({ state: 'hidden' })
    await waitUntil(() => opener.evaluate((element) => element === document.activeElement), 'Closing the drawer did not restore its entry')
    const collapse = section.getByRole('button', { name: 'Show fewer', exact: true })
    await collapse.focus()
    await collapse.press('Enter')
    assert.equal(await section.locator('article[data-device-id]:visible').count(), 4)
    await waitUntil(() => section.getByRole('button', { name: 'Show 4 more devices', exact: true }).evaluate((element) => element === document.activeElement), 'Collapsing lost the surviving expansion control focus')
    assertNodeAllocationRequests(requests)
  })
}, { timeout: 30_000 })

test('node device allocation remains readable in Chinese and English across common widths', async() => {
  const target = await suite.getTarget()
  const state = nodeAllocationFixture(4)
  Object.assign(state.devices[1], {
    mode: 'mig', memoryUsed: 51200, coreUsed: 56,
    migProfiles: [
      { name: '3g.40gb', placements: [{ start: 0, size: 4 }] },
      { name: '1g.10gb', placements: [{ start: 4, size: 1 }, { start: 5, size: 1 }, { start: 6, size: 1 }] },
    ],
  })
  for (const [index, container] of state.containers.entries()) {
    Object.assign(container.devices[1], {
      allocationShape: 'mig', allocatedMem: index ? 10240 : 40960,
      allocatedCores: index ? 14 : 42, template: index ? '1g.10gb' : '3g.40gb',
      migStart: index ? 4 : 0, migSize: index ? 1 : 4,
    })
  }
  Object.assign(state.devices[3], {
    type: 'NVIDIA H100', mode: 'mig', vgpuUsed: 1, memoryUsed: 81920, coreUsed: 100,
    migProfiles: [{ name: '7g.80gb', placements: [{ start: 0, size: 8 }] }],
  })
  Object.assign(state.containers[0].devices[3], {
    allocationShape: 'mig', allocatedMem: 81920, allocatedCores: 100,
    template: '7g.80gb', migStart: 0, migSize: 8,
  })
  state.containers[1].devices = state.containers[1].devices.filter((device) => device.id !== allocationDeviceIDs[3])
  state.containers[1].deviceIds = state.containers[1].deviceIds.filter((id) => id !== allocationDeviceIDs[3])
  for (const locale of ['zh-CN', 'en-US']) {
    await suite.withPage({ locale, viewport: { width: 1366, height: 900 } }, async(page) => {
      await installNodeAllocationFixture(page, state)
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
      const section = page.getByRole('region', { name: locale === 'zh-CN' ? '设备分配' : 'Device allocation', exact: true })
      await section.waitFor()
      assert.equal(await section.locator('article[data-device-id]:visible').count(), 4)
      assert.match(await section.locator(`article[data-device-id="${allocationDeviceIDs[1]}"]`).textContent(), /3g\.40gb/)
      const layouts = [1280, 1366, 1440, 1920, 390].map((width) => ({ width, collapsed: false }))
      layouts.push({ width: 390, collapsed: true })
      for (const { width, collapsed } of layouts) {
        await page.setViewportSize({ width, height: 900 })
        if (collapsed) {
          await page.getByRole('button', { name: locale === 'zh-CN' ? '收起侧栏' : 'Collapse sidebar', exact: true }).click()
          await waitForSidebar(page)
          await waitUntil(async() => (await section.boundingBox()).width > 250, 'The collapsed sidebar did not release space for narrow node details')
        }
        await section.scrollIntoViewIfNeeded()
        const geometry = await section.evaluate((element) => {
          const rect = element.getBoundingClientRect()
          const cards = Array.from(element.querySelectorAll('article[data-device-id]')).filter((card) => card.getClientRects().length).map((card) => {
            const box = card.getBoundingClientRect()
            const name = card.querySelector('.device-split__name')
            const mode = card.querySelector('.device-split__mode')
            const nameBox = name.getBoundingClientRect()
            const modeBox = mode.getBoundingClientRect()
            return {
              x: box.x, y: box.y, right: box.right, bottom: box.bottom,
              nameSingleLine: nameBox.height <= Number.parseFloat(getComputedStyle(name).lineHeight) + 1,
              nameVisible: nameBox.width > 0,
              modeOnNameLine: Math.abs(nameBox.top + nameBox.height / 2 - modeBox.top - modeBox.height / 2) < 1,
              overflow: card.scrollWidth > card.clientWidth + 1,
              overflowingContent: Array.from(card.querySelectorAll('*')).filter((child) => {
                const style = getComputedStyle(child)
                return child.getClientRects().length && child.scrollWidth > child.clientWidth + 1 && style.overflowX === 'visible'
              }).map((child) => ({
                selector: child.className, clientWidth: child.clientWidth, scrollWidth: child.scrollWidth,
                text: child.textContent.trim().slice(0, 80),
              })),
              escapedActions: Array.from(card.querySelectorAll('a, button')).some((action) => {
                const actionBox = action.getBoundingClientRect()
                return actionBox.left < box.left - 1 || actionBox.right > box.right + 1
              }),
            }
          })
          return { left: rect.left, right: rect.right, overflow: element.scrollWidth > element.clientWidth + 1, cards }
        })
        await captureTrendScreenshot(page, `node-device-allocation-${locale}-${width}${collapsed ? '-collapsed-sidebar' : ''}`)
        for (const index of [1, 3]) {
          const migCard = section.locator(`article[data-device-id="${allocationDeviceIDs[index]}"]`)
          const identity = await migCard.locator('.device-split__device').boundingBox()
          const summary = await migCard.locator('.device-split__summary').boundingBox()
          assert.ok(summary && summary.y >= identity.y + identity.height - 1, `${locale} ${index === 1 ? 'long' : 'short'} MIG summary must stay below the device identity at ${width}`)
          assert.ok(Math.abs(summary.x - identity.x) < 1, `${locale} MIG summary must align with the device identity at ${width}`)
        }
        assert.equal(geometry.overflow, false, `${locale} allocation section overflows at ${width}: ${JSON.stringify(geometry)}`)
        for (const card of geometry.cards) {
          assert.equal(card.overflow, false, `${locale} allocation card overflows at ${width}: ${JSON.stringify(card)}`)
          assert.equal(card.nameSingleLine && card.nameVisible && card.modeOnNameLine, true, `${locale} long names must stay on one line beside the mode at ${width}`)
          assert.equal(card.escapedActions, false, `${locale} device or occupancy link escapes its card at ${width}`)
          assert.ok(card.x >= geometry.left - 1 && card.right <= geometry.right + 1)
        }
        if (width >= 1280) {
          assert.ok(Math.abs(geometry.cards[0].y - geometry.cards[1].y) < 1, `Expected two device cards per row at ${width}`)
          assert.ok(geometry.cards[2].y >= geometry.cards[0].bottom)
        } else {
          assert.ok(geometry.cards[1].y >= geometry.cards[0].bottom, 'A narrow allocation section must use a single column')
          const mode = section.locator('.device-split__mode').first().locator('[title]')
          assert.equal(await mode.getAttribute('title'), locale === 'zh-CN' ? 'HAMi-core 模式' : 'HAMi-core mode', 'A truncated mode tag must retain its complete name')
        }
        assert.equal(await section.locator('article[data-device-id]:visible').count(), 4, 'Narrow layouts must retain the default four devices')
        if (width === 1280) {
          const name = section.locator('.device-split__name .ellipsis-text').first()
          assert.equal(await name.evaluate((element) => element.scrollWidth > element.clientWidth && getComputedStyle(element).textOverflow === 'ellipsis'), true, 'A long model must use an end ellipsis rather than displacing its mode')
          const tooltip = page.getByRole('tooltip').filter({ hasText: state.devices[0].type })
          await name.hover()
          await tooltip.waitFor()
          assert.equal((await tooltip.textContent()).trim(), state.devices[0].type, 'Hover must expose the full model name')
          await section.getByRole('heading').hover()
          await tooltip.waitFor({ state: 'hidden' })
          await name.focus()
          await tooltip.waitFor()
          assert.equal((await tooltip.textContent()).trim(), state.devices[0].type, 'Keyboard focus must expose the same full model name')
          await name.press('Escape')
          await tooltip.waitFor({ state: 'hidden' })
          await section.getByRole('button', { name: locale === 'zh-CN' ? '刷新设备分配' : 'Refresh device allocation', exact: true }).focus()
        }
      }
    })
  }
}, { timeout: 45_000 })

test('node device allocation never turns failed or incomplete holder data into free capacity', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } }, async(page) => {
    const state = nodeAllocationFixture(4)
    await installNodeAllocationFixture(page, state)
    for (const scenario of [
      { label: 'failed request', status: 503, payload: { code: 503, message: 'holder snapshot temporarily unavailable' }, text: 'Allocation data unavailable' },
      { label: 'older server ignores allocation scope', status: 200, payload: { items: state.containers }, text: 'Allocation data unavailable' },
      { label: 'missing items field', status: 200, payload: { code: 0 }, text: 'Allocation data unavailable' },
      { label: 'empty list despite inventory allocations', status: 200, payload: { code: 0, allocationNodeUid: allocationNode.uid, items: [], total: 0 }, text: 'Allocation details are incomplete' },
    ]) {
      state.containerStatus = scenario.status
      state.containerPayload = scenario.payload
      await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
      const section = page.getByRole('region', { name: 'Device allocation', exact: true })
      const cards = section.locator('article[data-device-id]:visible')
      assert.equal(await cards.count(), 4, `${scenario.label}: device inventory disappeared with its holders`)
      assert.equal(await cards.getByText(scenario.text, { exact: true }).count(), 4, scenario.label)
      assert.equal(await cards.getByText('No allocations', { exact: true }).count(), 0, `${scenario.label}: missing holders appeared idle`)
      assert.equal(await cards.getByText('0 workloads', { exact: true }).count(), 0, `${scenario.label}: an unverified zero looked complete`)
      assert.equal(await cards.locator('.split-meter__track').count(), 0, `${scenario.label}: incomplete snapshots must not draw apparent free capacity`)
      assert.equal(await cards.getByText('12 GiB', { exact: true }).count(), 4, `${scenario.label}: known inventory allocation must remain visible`)
      assert.equal(await cards.getByRole('button', { name: /View occupancy for/ }).count(), 0, `${scenario.label}: no confirmed holders should produce an empty drawer`)
    }
    state.containerStatus = 200
    state.containerPayload = undefined
    const section = page.getByRole('region', { name: 'Device allocation', exact: true })
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await waitUntil(async() => await section.locator('.split-meters').count() === 4, 'A refreshed complete snapshot did not recover allocation meters')
    assert.equal(await section.getByText('2 workloads', { exact: true }).count(), 4)

    Object.assign(state, nodeAllocationFixture(1))
    Object.assign(state.devices[0], { mode: 'mig', vgpuUsed: 1, memoryUsed: 10240, coreUsed: 0 })
    state.containers = [state.containers[0]]
    state.containers[0].devices = [{ id: allocationDeviceIDs[0], allocationShape: 'mig', template: '1g.10gb', allocatedCoresKnown: false }]
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
    const card = section.locator('article[data-device-id]')
    await card.getByText('Allocation details are incomplete', { exact: true }).waitFor()
    assert.equal(await card.getByText('10 GiB', { exact: true }).count(), 1, 'Known inventory memory was discarded with missing allocation fields')
    assert.equal(await card.getByText('1g.10gb', { exact: true }).count(), 1, 'A known MIG profile must survive missing placement metadata')
    assert.equal(await card.locator('.split-mig').count(), 0, 'Missing MIG placement metadata must not produce an invented partition map')
    assert.equal(await card.getByText('0%', { exact: true }).count(), 0, 'An occupied device with unknown compute reservations appeared unallocated')
    await card.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[0]}`, exact: true }).click()
    const drawer = page.getByRole('dialog', { name: 'Device occupancy', exact: true })
    await drawer.waitFor()
    assert.equal((await drawer.locator('.split-row__memory').textContent()).trim(), 'Memory --')
    assert.equal((await drawer.locator('.split-row__compute').textContent()).trim(), 'Compute unknown', 'Missing compute allocation must remain unknown in the holder drawer')
    assert.match(await drawer.locator('.split-row__part').textContent(), /1g\.10gb/)
    assert.equal(await drawer.locator('.split-meters, .split-mig, .split-strip').count(), 0, 'Incomplete holder metadata must not become invented capacity in the drawer')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    state.devices[0].mode = 'hami-core'
    state.containers[0].devices[0].allocationShape = 'soft'
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
    await card.getByText('Allocation details are incomplete', { exact: true }).waitFor()
    await card.getByRole('button', { name: `View occupancy for ${allocationDeviceIDs[0]}`, exact: true }).click()
    await drawer.waitFor()
    assert.equal(await drawer.locator('.split-meters').count(), 0, 'Shared workloads with missing quotas must not display fabricated zero allocation bars')
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    Object.assign(state, nodeAllocationFixture(1))
    Object.assign(state.devices[0], { nodeAllocationComplete: false, vgpuUsed: 1, memoryUsed: 2048 })
    state.containers = [state.containers[0]]
    state.containers[0].devices[0].allocatedMem = 2048
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await card.getByText('Known allocated memory', { exact: true }).waitFor()
    assert.equal(await card.getByText('2 GiB', { exact: true }).count(), 1)
    assert.equal(await card.locator('.split-meter__track').count(), 0)
    await card.getByRole('button', { name: /View occupancy for/ }).click()
    await drawer.waitFor()
    assert.equal(await drawer.locator('a[href*="/workloads/"]').count(), 1)
    await page.keyboard.press('Escape')
    await drawer.waitFor({ state: 'hidden' })
    state.devices[0].nodeAllocationComplete = true
    Object.assign(state.devices[0], { vgpuUsed: 0, memoryUsed: 0, coreUsed: 0 })
    state.containers = []
    await section.getByRole('button', { name: 'Refresh device allocation', exact: true }).click()
    await card.getByText('No allocations', { exact: true }).waitFor()
    assert.equal(await card.locator('.split-meter__track').count(), 2, 'A complete, genuinely idle device must retain valid zero allocation meters')
  })
}, { timeout: 45_000 })

test('node device allocation retains the same allocation display when opening device and workload details', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(page) => {
    const state = nodeAllocationFixture()
    const requests = await installNodeAllocationFixture(page, state)
    await page.route('**/api/v1/device?**', (route) => {
      const id = new URL(route.request().url()).searchParams.get('id')
      return route.fulfill({ json: state.devices.find((device) => device.uuid === id) || {} })
    })
    await page.route('**/v1/gpu?**', (route) => {
      const uid = new URL(route.request().url()).searchParams.get('uid')
      return route.fulfill({ json: state.devices.find((device) => device.uuid === uid) || {} })
    })
    await page.route('**/api/v1/containers?*', (route) => fulfillWorkloadFixture(route, { items: state.containers }))
    await page.route('**/api/v1/containers/*/*', (route) => {
      const [, rawPodUid = '', rawName = ''] = new URL(route.request().url()).pathname.match(/\/api\/v1\/containers\/([^/]+)\/([^/]+)$/) || []
      const container = state.containers.find((item) => item.podUid === decodeURIComponent(rawPodUid) && item.name === decodeURIComponent(rawName))
      return route.fulfill({ json: container ? {
        ...container, type: state.devices[0].type,
        allocatedDevices: container.devices.length,
        allocatedMem: container.devices.reduce((sum, allocation) => sum + allocation.allocatedMem, 0),
        allocatedCores: container.devices.reduce((sum, allocation) => sum + allocation.allocatedCores, 0),
      } : {} })
    })
    const allocationDisplay = async(split) => {
      await split.locator('.split-meters').waitFor()
      const values = (await split.locator('.split-meter__value').allTextContents()).map((value) => value.trim())
      const parts = await split.locator('.split-meter__track').evaluateAll((tracks) => tracks.map((track) =>
        Array.from(track.querySelectorAll('.split-meter__part')).filter((part) => part.getBoundingClientRect().width > 0).length))
      return { values, parts }
    }
    await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
    await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
    const firstCard = page.getByRole('region', { name: 'Device allocation', exact: true })
      .locator(`article[data-device-id="${allocationDeviceIDs[0]}"]`)
    const nodeSplit = firstCard.locator('.device-split')
    const nodeDisplay = await allocationDisplay(nodeSplit)
    assert.deepEqual(nodeDisplay, { values: ['12 GiB / 80 GiB', '30% / 100%'], parts: [2, 2] })
    assert.equal(await nodeSplit.locator('.split-row').count(), 0, 'The node summary must leave detailed holders in its occupancy drawer')
    assert.ok((await nodeSplit.locator('.device-split__model').textContent()).includes(state.devices[0].type))
    assertNodeAllocationRequests(requests)
    await nodeSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'node-shared-device-split')

    await firstCard.getByRole('link', { name: `View device ${allocationDeviceIDs[0]}`, exact: true }).click()
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators/${allocationDeviceIDs[0]}` && url.searchParams.get('nodeUid') === allocationNode.uid)
    const deviceSplit = page.locator('.device-split-block .device-split[aria-busy="false"]')
    assert.deepEqual(await allocationDisplay(deviceSplit), nodeDisplay, 'The device detail changed the allocation values or collapsed the per-holder segments')
    assert.equal(await deviceSplit.locator('.split-row').count(), 2)
    await deviceSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'device-shared-device-split')

    const container = state.containers[0]
    await deviceSplit.locator(`a[href="${basePath}workloads/${container.podUid}/containers/${container.name}"]`).click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads/${container.podUid}/containers/${container.name}`)
    const workloadSplits = page.locator('.workload-split .device-split[aria-busy="false"]')
    await waitUntil(async() => await workloadSplits.count() === 8, 'The eight-device workload lost one of its allocation displays')
    const workloadSplit = workloadSplits.filter({ has: page.locator(`a[href="${basePath}accelerators/${allocationDeviceIDs[0]}?nodeUid=${allocationNode.uid}"]`) })
    assert.deepEqual(await allocationDisplay(workloadSplit), nodeDisplay, 'The workload detail changed the same device allocation values or segments')
    assert.equal(await workloadSplit.locator('.split-row.is-current').count(), 1, 'The selected container must remain highlighted in its device allocation')
    assert.equal(await workloadSplit.locator('.split-row').count(), 2)
    assert.ok((await workloadSplit.locator('.device-split__model').textContent()).includes(state.devices[0].type))
    await workloadSplit.scrollIntoViewIfNeeded()
    await captureTrendScreenshot(page, 'workload-shared-device-split')
  })
}, { timeout: 30_000 })

test('node allocation loading follows identity and both allocation snapshots without inventing results', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  for (const { width, first } of [{ width: 1440, first: 'devices' }, { width: 375, first: 'containers' }]) {
    await t.test(`${width}px ${first} first`, async() => {
      await suite.withPage({ locale: 'en-US', viewport: { width, height: 1000 } }, async(page) => {
        const requests = await installNodeAllocationFixture(page, nodeAllocationFixture())
        const gates = Object.fromEntries(['node', 'devices', 'containers'].map((key) => [
          key, { ...createGate(), delivered: false },
        ]))
        for (const [key, pattern] of [
          ['node', `**/api/v1/nodes/${allocationNode.uid}`],
          ['devices', '**/api/v1/devices?*'],
          ['containers', `**/api/v1/nodes/${allocationNode.uid}/containers?*`],
        ]) {
          await page.route(pattern, async(route) => {
            await gates[key].promise
            await route.fallback()
            gates[key].delivered = true
          })
        }
        try {
          await page.goto(`${target}${basePath}nodes/${allocationNode.uid}?nodeName=${allocationNode.name}`, { waitUntil: 'domcontentloaded' })
          await page.locator('[data-testid="detail-page-skeleton"]').waitFor()
          if (width === 375) {
            await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
            // Compare allocation layouts at the same content width.
            await waitForSidebar(page)
          }
          assert.equal(await page.locator('.node-allocation').count(), 0, 'Unknown node identity must not imply four real devices or a split mode')
          assert.equal(requests.length, 0, 'Allocation requests need the resolved node identity')
          await captureTrendScreenshot(page, `skeleton-node-identity-${width}`)

          gates.node.release()
          const section = page.getByRole('region', { name: 'Device allocation', exact: true })
          await section.locator('.node-device--loading').first().waitFor()
          await waitUntil(() => requests.length === 2, 'Resolved node identity did not start the two scoped snapshots')
          assert.equal(await page.locator('.detail-page-state').getAttribute('data-detail-state'), 'ready')
          assert.equal(await section.getAttribute('aria-busy'), 'true')
          assert.equal(await section.locator('.node-device--loading[aria-hidden="true"]').count(), 4)
          assert.equal(await section.locator('article[data-device-id]').count(), 0)
          assert.equal(await section.locator('button[aria-haspopup="dialog"]').count(), 0, 'Sample placeholders cannot expose occupancy actions')
          const placeholderBoxes = await section.locator('.node-device--loading').evaluateAll((items) => items.map((item) => {
            const { x, width } = item.getBoundingClientRect()
            return { x, width }
          }))
          await section.scrollIntoViewIfNeeded()
          await captureTrendScreenshot(page, `skeleton-node-allocation-${width}`)

          gates[first].release()
          await waitUntil(() => gates[first].delivered, 'The first allocation snapshot did not finish')
          assert.equal(await section.getAttribute('aria-busy'), 'true', 'One snapshot cannot establish complete occupancy')
          assert.equal(await section.locator('.node-device--loading').count(), 4)
          assert.equal(await section.locator('.split-meter__part, .split-mig__segment').count(), 0, 'An unfinished holder snapshot must not suggest free capacity')
          gates[first === 'devices' ? 'containers' : 'devices'].release()
          await section.locator('article[data-device-id]').first().waitFor()
          assert.equal(await section.getAttribute('aria-busy'), 'false')
          assert.equal(await section.locator('.node-device--loading').count(), 0)
          assert.equal(await section.locator('article[data-device-id]').count(), 4)
          assert.equal(await section.getByRole('button', { name: 'Show 4 more devices', exact: true }).count(), 1)
          const readyBoxes = await section.locator('article[data-device-id]').evaluateAll((items) => items.map((item) => {
            const { x, width } = item.getBoundingClientRect()
            return { x, width }
          }))
          for (const [index, box] of readyBoxes.entries()) {
            assert.ok(Math.abs(box.x - placeholderBoxes[index].x) < 1 && Math.abs(box.width - placeholderBoxes[index].width) < 1,
              'Known two-column or one-column allocation geometry must not change when snapshots complete')
          }
          assertNodeAllocationRequests(requests)
          await captureTrendScreenshot(page, `ready-node-allocation-${width}`)
        } finally {
          Object.values(gates).forEach((gate) => gate.release())
          await page.unrouteAll({ behavior: 'wait' })
        }
      })
    })
  }
})

test('node pagination keeps the detail return position and adjusts to filters and a shorter list', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    let nodes = Array.from({ length: 25 }, (_, i) => ({
      ...localSearchRows.nodes[0], name: `gpu-${i + 1}`, uid: `node-${i + 1}`,
    }))
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', nodes) }))
    const rows = page.locator('.node-table tbody tr')
    const expectPage = async(firstNode, count) => {
      await rows.first().getByText(firstNode, { exact: true }).waitFor()
      assert.equal(await rows.count(), count)
    }
    await page.goto(`${target}${basePath}nodes?q=gpu&page=2`, { waitUntil: 'domcontentloaded' })
    await expectPage('gpu-11', 10)
    await page.reload({ waitUntil: 'domcontentloaded' })
    await expectPage('gpu-11', 10)
    await page.locator('.table-plus-pagination').getByText('3', { exact: true }).click()
    await expectPage('gpu-21', 5)
    await rows.first().getByRole('link', { name: 'gpu-21', exact: true }).click()
    await page.waitForURL('**/nodes/node-21?*')
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await expectPage('gpu-21', 5)

    nodes = nodes.slice(0, 12)
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await expectPage('gpu-11', 2)
    const search = page.getByPlaceholder('Search name, IP or model', { exact: true })
    await search.fill('GPU ')
    await page.waitForURL((url) => url.searchParams.get('q') === 'GPU')
    await expectPage('gpu-11', 2)
    await search.fill('a100')
    await expectPage('gpu-1', 10)
    assert.equal(await page.locator('.table-plus-pagination-total').innerText(), '12 items')
    const footer = page.locator('.table-plus-pagination')
    await footer.getByText('2', { exact: true }).click()
    await expectPage('gpu-11', 2)
    await footer.getByRole('textbox').click()
    await page.getByText('20 / page', { exact: true }).click()
    await expectPage('gpu-1', 12)
    await page.waitForURL((url) => url.searchParams.get('pageSize') === '20' && !url.searchParams.has('page'))
    await page.reload({ waitUntil: 'domcontentloaded' })
    await expectPage('gpu-1', 12)
  })
})

test('node rankings open the same node UID as the current table after a node is replaced', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const name = 'gpu-worker'
    let uid = 'old-node'
    let nodeListCalls = 0
    await page.route('**/api/v1/nodes', (route) => {
      nodeListCalls += 1
      return route.fulfill({ json: listFixture('nodes', [
        { name, uid, ip: '192.0.2.2', type: [], providers: ['NVIDIA'], computeUtilizationPercent: 80, isReady: true, isSchedulable: true },
        { name: 'registered', uid: 'registered-uid', ip: '192.0.2.3', type: ['A100'], providers: ['NVIDIA'], isReady: true, isSchedulable: true,
          coreTotal: 100, coreUsed: 0, coreAllocationPercent: 0, memoryTotal: 1024 },
      ]) })
    })
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    const row = page.locator('.node-table').getByRole('link', { name, exact: true })
    await row.waitFor()
    assert.equal(await row.getAttribute('href'), `${basePath}nodes/${uid}?nodeName=${name}`)
    const rows = page.locator('.node-table tbody tr')
    assert.equal(await rows.filter({ has: page.getByRole('link', { name, exact: true }) }).getByText('--', { exact: true }).count(), 2)
    const registered = rows.filter({ has: page.getByRole('link', { name: 'registered', exact: true }) })
    await registered.getByText('0%', { exact: true }).waitFor()
    assert.equal(await registered.getByText('--', { exact: true }).count(), 1, 'An unknown numerator must not become zero')
    const chart = page.locator('.home-block').filter({ has: page.locator('.tab-top-switch') }).first()
    await chart.locator('.tab-top-switch button').nth(1).click()
    const ranking = chart.getByText(name, { exact: true })
    await ranking.waitFor()
    uid = 'replacement-node'
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(async() => (await row.getAttribute('href')).includes(uid), 'Refresh must show the replacement')
    const detailRequest = page.waitForRequest((request) => new URL(request.url()).pathname.endsWith(`/api/v1/nodes/${uid}`))
    await ranking.click()
    await page.waitForURL(`**/nodes/${uid}?nodeName=${name}`)
    await detailRequest
    assert.equal(nodeListCalls, 2, 'Both links must use the same accelerator roster per load or refresh')
  })
})

test('Ascend node rates and capacity come from one inventory snapshot, with per-node physical allocation history', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    const node = { uid: 'ascend-uid', name: 'ascend-host', providers: ['Ascend'], coreAllocationPercent: 29.6875, memoryAllocationPercent: 0,
      computeUtilizationPercent: 25, memoryUsagePercent: 50,
      coreTotal: 800, memoryTotal: 8192, isReady: true, isSchedulable: true }
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: listFixture('nodes', [node]) }))
    await page.route(`**/api/v1/nodes/${node.uid}`, (route) => route.fulfill({ json: { ...node, inventoryCoverage: coverageFixture('device', 8) } }))
    const trendQueries = []
    page.on('request', (request) => {
      const parsed = new URL(request.url())
      if (parsed.pathname.endsWith('/api/v1/telemetry/trends')) {
        trendQueries.push(Object.fromEntries(parsed.searchParams))
      }
    })
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    const row = page.locator('.node-table tbody tr').first()
    await row.getByText('29.69%', { exact: true }).waitFor()
    await row.getByText('0%', { exact: true }).waitFor()
    const rankings = page.locator('.tab-top-list')
    await rankings.nth(0).getByText('29.69 %', { exact: true }).waitFor()
    await rankings.nth(1).getByText('0 %', { exact: true }).waitFor()
    await row.getByRole('link', { name: node.name, exact: true }).click()
    const cards = page.locator('.node-system-resource-cards .resource-card')
    await cards.first().getByText('29.69%', { exact: true }).waitFor()
    await cards.last().getByText('0.00%', { exact: true }).waitFor()
    assert.equal(await cards.first().locator('.resource-card-value').innerText(), '8')
    assert.equal(await cards.last().locator('.resource-card-value').innerText(), '8.00 GiB')
    await waitUntil(() => trendQueries.some((q) => q.scope === 'node' && q.node === node.name && q.node_uid === node.uid),
      'Node trends must scope /api/v1/telemetry/trends to the opened node')
    await cards.first().getByText('25.00%', { exact: true }).waitFor()
    await cards.last().getByText('50.00%', { exact: true }).waitFor()
  })
})

test('node detail distinguishes a removed node from an incomplete inventory or a missing API route', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    let response
    await page.route('**/api/v1/nodes/*', (route) => route.fulfill(response))
    for (const [status, json, state] of [
      [404, { reason: 'RESOURCE_NODE_NOT_FOUND' }, 'missing'],
      [503, { reason: 'NODE_INVENTORY_UNAVAILABLE' }, 'error'],
      [404, { reason: 'ROUTE_NOT_FOUND' }, 'error'],
      [200, { uid: 'removed-uid', name: 'old-server-node' }, 'error'],
    ]) {
      response = { status, json }
      await page.goto(`${target}${basePath}nodes/removed-uid`, { waitUntil: 'domcontentloaded' })
      await page.getByTestId(`detail-page-${state}`).waitFor()
    }
    await page.route('**/api/v1/nodes', (route) => route.fulfill({ json: { list: [] } }))
    await page.goto(`${target}${basePath}nodes`, { waitUntil: 'domcontentloaded' })
    await page.getByTestId('stateful-table-error').waitFor()
    assert.equal(await page.getByTestId('stateful-table-empty').count(), 0, 'An older roster cannot confirm there are no nodes')
  })
})

test('PR-UX-A fixes node unhealthy badges, Ascend vs neutral node wording, and unconfigured list tag clipping', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {

    const nodesByUid = {
      'node-h100': makeNode({
        uid: 'node-h100', name: 'nvidia-h100-001', ip: '192.0.2.50',
        providers: ['NVIDIA'], type: ['NVIDIA-H100-SXM5-80GB'], cardCnt: 2,
        coreTotal: 200, memoryTotal: 163840, coreAllocationPercent: 0, memoryAllocationPercent: 0,
        inventoryCoverage: coverageFixture('device', 2),
      }),
      'node-ascend': makeNode({
        uid: 'node-ascend', name: 'ascend-910b3-000', ip: '192.0.2.51',
        providers: ['Ascend'], type: ['Ascend910B3'], cardCnt: 8,
        coreTotal: 800, memoryTotal: 524288, coreAllocationPercent: 9.375, memoryAllocationPercent: 9.375,
        inventoryCoverage: coverageFixture('device', 8),
      }),
      'node-mixed': makeNode({
        uid: 'node-mixed', name: 'mixed-node-000', ip: '192.0.2.52',
        providers: ['Ascend', 'NVIDIA'], type: ['Ascend910B3', 'NVIDIA-A100'], cardCnt: 4,
        coreTotal: 400, memoryTotal: 262144, coreAllocationPercent: 10, memoryAllocationPercent: 10,
        inventoryCoverage: coverageFixture('device', 4),
      }),
      'node-incomplete': makeNode({
        uid: 'node-incomplete', name: 'ascend-910c-000', ip: '192.0.2.53',
        providers: ['Ascend'], type: ['Ascend910C'],
        inventoryCoverage: { entity: 'device', observed: 0, complete: false },
      }),
    }

    const h100Devices = [
      {
        uuid: 'GPU-bad-h100', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
        type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: false,
        vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
      },
      {
        uuid: 'GPU-missing-health', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
        type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: false,
        vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
      },
      {
        uuid: 'GPU-ok-h100', nodeUid: 'node-h100', nodeName: 'nvidia-h100-001', nodeAllocationComplete: true,
        type: 'NVIDIA-H100-SXM5-80GB', vendor: 'NVIDIA', mode: 'hami-core', unconfigured: false, health: true,
        vgpuUsed: 0, vgpuTotal: 10, memoryUsed: 0, memoryTotal: 81920, coreUsed: 0, coreTotal: 100, coreUsedKnown: true,
      },
    ]

    const listDevices = [
      {
        uuid: 'ascend-910-unconf-0', nodeUid: 'node-ascend-legacy', nodeName: 'ascend-910-legacy-000',
        type: 'Ascend910', vendor: 'Ascend', mode: 'template', health: true, unconfigured: true,
        coreTotal: 100, coreUsed: 0, coreUsedKnown: true, memoryTotal: 32768, memoryUsed: 0, vgpuTotal: 8, vgpuUsed: 0,
      },
      {
        uuid: 'k100-prec-0', nodeUid: 'node-hygon', nodeName: 'hygon-k100-000',
        type: 'HCU-K100_AI', vendor: 'NVIDIA', mode: '', health: true, unconfigured: false,
        coreTotal: 100, coreUsed: 25, coreUsedKnown: true, memoryTotal: 65536, memoryUsed: 8192, vgpuTotal: 4, vgpuUsed: 1,
      },
    ]

    const inventoryNodes = [
      { name: 'nvidia-h100-001', uid: 'node-h100' },
      { name: 'ascend-910-legacy-000', uid: 'node-ascend-legacy' },
      { name: 'hygon-k100-000', uid: 'node-hygon' },
    ]
    const inventoryDevices = [
      { node: 'nvidia-h100-001', deviceId: 'GPU-bad-h100', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA', healthy: false },
      { node: 'nvidia-h100-001', deviceId: 'GPU-missing-health', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA' },
      { node: 'nvidia-h100-001', deviceId: 'GPU-ok-h100', model: 'NVIDIA-H100-SXM5-80GB', provider: 'NVIDIA', healthy: true },
      { node: 'ascend-910-legacy-000', deviceId: 'ascend-910-unconf-0', model: 'Ascend910', provider: 'Ascend', healthy: true },
      { node: 'hygon-k100-000', deviceId: 'k100-prec-0', model: 'HCU-K100_AI', provider: 'NVIDIA', healthy: true },
    ]

    await page.route('**/api/v1/nodes/*/containers?*', (route) => {
      const uid = new URL(route.request().url()).pathname.split('/').at(-2)
      return route.fulfill({ json: { code: 0, allocationNodeUid: uid, items: [], total: 0 } })
    })
    await page.route('**/api/v1/nodes/*', (route) => {
      const uid = new URL(route.request().url()).pathname.split('/').at(-1)
      return route.fulfill({ json: nodesByUid[uid] || {} })
    })
    await page.route('**/api/v1/devices?*', (route) => {
      const nodeUid = new URL(route.request().url()).searchParams.get('node_uid')
      const list = nodeUid === 'node-h100' ? h100Devices : []
      return route.fulfill({ json: { code: 0, list, total: list.length } })
    })
    await page.route('**/api/v1/devices', (route) => route.fulfill({ json: { code: 0, list: listDevices, total: listDevices.length } }))
    await page.route('**/api/v1/overview/inventory', (route) => route.fulfill({
      json: makePhysicalInventory(inventoryNodes, inventoryDevices),
    }))

    const readNodeWording = async() => ({
      memoryTitle: (await page.locator('.node-system-resource-cards .resource-card-sub-title').nth(1).textContent()).trim(),
      trendTitles: (await page.locator('.line-box .home-block-header').allTextContents()).map((text) => text.trim()),
    })

    // 1. P1-07: confirmed unhealthy idle H100 displays Abnormal / 异常 alongside idle text, while omitted physical health stays unknown.
    await page.goto(`${target}${basePath}nodes/node-h100`, { waitUntil: 'domcontentloaded' })
    await page.locator('section.node-allocation[aria-busy="false"]').waitFor()
    for (const [locale, expectedBadge, sectionName, idleText] of [
      ['en', 'Abnormal', 'Device allocation', 'No allocations'],
      ['zh-CN', '异常', '设备分配', '暂无分配'],
    ]) {
      await page.setViewportSize({ width: 1280, height: 800 })
      if (locale === 'zh-CN') {
        await page.getByRole('button', { name: '中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
      }
      const section = page.getByRole('region', { name: sectionName, exact: true })
      const badCard = section.locator('article[data-device-id="GPU-bad-h100"]')
      const missingCard = section.locator('article[data-device-id="GPU-missing-health"]')
      const okCard = section.locator('article[data-device-id="GPU-ok-h100"]')
      await badCard.waitFor()
      assert.equal(await badCard.getAttribute('data-device-health'), 'unhealthy')
      assert.equal(await badCard.locator('.device-split.is-unhealthy').count(), 1)
      assert.equal((await badCard.locator('.device-split__health').textContent()).trim(), expectedBadge)
      assert.equal(await badCard.getByText(idleText, { exact: true }).count(), 1, 'Idle unhealthy card must reach complete state')
      assert.equal(await missingCard.getAttribute('data-device-health'), 'unknown')
      assert.equal(await missingCard.locator('.device-split.is-unhealthy').count(), 0)
      assert.equal(await missingCard.locator('.device-split__health').count(), 0, 'Omitted physical health must not show Abnormal even when registration health is false')
      assert.equal(await missingCard.getByText(idleText, { exact: true }).count(), 1)
      assert.equal(await okCard.getAttribute('data-device-health'), 'healthy')
      assert.equal(await okCard.locator('.device-split__health').count(), 0)
      assert.equal(await okCard.getByText(idleText, { exact: true }).count(), 1)
      for (const width of [1280, 390]) {
        await page.setViewportSize({ width, height: 800 })
        const overflow = await badCard.evaluate((el) => el.scrollWidth > el.clientWidth + 1)
        assert.equal(overflow, false, `Unhealthy card overflowed at ${width}px (${locale})`)
      }
    }

    // 2. P1-14 remaining: pure Ascend -> NPU, pure NVIDIA -> GPU, mixed/incomplete -> neutral Accelerator / 算力卡.
    await page.setViewportSize({ width: 1280, height: 800 })
    const wordingExpectations = [
      ['node-ascend', {
        zh: { memoryTitle: '可调度 NPU 显存', trendTitles: ['NPU 算力趋势', 'NPU 显存趋势'] },
        en: { memoryTitle: 'Schedulable NPU Memory', trendTitles: ['NPU Compute Trend', 'NPU Memory Trend'] },
      }],
      ['node-h100', {
        zh: { memoryTitle: '可调度 GPU 显存', trendTitles: ['GPU 算力趋势', 'GPU 显存趋势'] },
        en: { memoryTitle: 'Schedulable GPU Memory', trendTitles: ['GPU Compute Trend', 'GPU Memory Trend'] },
      }],
      ['node-mixed', {
        zh: { memoryTitle: '可调度算力卡显存', trendTitles: ['算力卡算力趋势', '算力卡显存趋势'] },
        en: { memoryTitle: 'Schedulable Accelerator Memory', trendTitles: ['Accelerator Compute Trend', 'Accelerator Memory Trend'] },
      }],
      ['node-incomplete', {
        zh: { memoryTitle: '可调度算力卡显存', trendTitles: ['算力卡算力趋势', '算力卡显存趋势'] },
        en: { memoryTitle: 'Schedulable Accelerator Memory', trendTitles: ['Accelerator Compute Trend', 'Accelerator Memory Trend'] },
      }],
    ]
    let currentLang = 'zh'
    const switchLang = async(next) => {
      if (currentLang === next) return
      await page.getByRole('button', { name: next === 'zh' ? '中文' : 'English', exact: true }).click()
      await page.locator(`html[lang="${next === 'zh' ? 'zh-CN' : 'en'}"]`).waitFor()
      currentLang = next
    }
    for (const [uid, expected] of wordingExpectations) {
      await page.goto(`${target}${basePath}nodes/${uid}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.deepEqual(await readNodeWording(), expected[currentLang], `${currentLang.toUpperCase()} wording mismatch for ${uid}`)
      const otherLang = currentLang === 'zh' ? 'en' : 'zh'
      await switchLang(otherLang)
      assert.deepEqual(await readNodeWording(), expected[otherLang], `${otherLang.toUpperCase()} wording mismatch for ${uid}`)
    }
    await switchLang('en')

    // 3. P1-10: EN Not configured badge in accelerators list does not clip horizontally or vertically at width 150.
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(`${target}${basePath}accelerators`, { waitUntil: 'domcontentloaded' })
    const row = page.locator('.accelerator-table tbody tr', { has: page.getByRole('link', { name: 'ascend-910-unconf-0', exact: true }) })
    await row.waitFor()
    for (const [width, height] of [[1440, 900], [1280, 800], [720, 800]]) {
      await page.setViewportSize({ width, height })
      const badgeGeometry = await row.evaluate((tr) => {
        const tag = tr.querySelector('.unconfigured-tag')
        const cell = tag?.closest('td')
        if (!tag || !cell) return null
        const tagRect = tag.getBoundingClientRect()
        const cellRect = cell.getBoundingClientRect()
        return {
          text: tag.textContent.trim(),
          width: tagRect.width,
          height: tagRect.height,
          clippedRight: tagRect.right > cellRect.right + 1,
          clippedLeft: tagRect.left < cellRect.left - 1,
          clippedBottom: tagRect.bottom > cellRect.bottom + 1,
          cellOverflow: cell.scrollWidth > cell.clientWidth + 1,
        }
      })
      assert.ok(badgeGeometry, 'Missing unconfigured status badge')
      assert.equal(badgeGeometry.text, 'Not configured')
      assert.equal(badgeGeometry.clippedRight, false, `Not configured badge clipped right at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.clippedLeft, false, `Not configured badge clipped left at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.clippedBottom, false, `Not configured badge clipped bottom at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.equal(badgeGeometry.cellOverflow, false, `Status cell overflowed at ${width}px: ${JSON.stringify(badgeGeometry)}`)
      assert.ok(badgeGeometry.width >= 60 && badgeGeometry.height >= 16)
    }

    // 4. P2-01 list parity: compute remaining preserves 2-decimal precision (0.75/1 instead of 0.8/1).
    const precRow = page.locator('.accelerator-table tbody tr', { has: page.getByRole('link', { name: 'k100-prec-0', exact: true }) })
    await precRow.waitFor()
    assert.equal((await precRow.locator('.card-remaining-statistics .count').first().textContent()).trim(), '0.75/1')
  })
})
