import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createBrowserSuite } from './support/harness.mjs'
import {
  basePath,
  captureTrendScreenshot,
  deepRoute,
  overviewTrendCount,
  selectTrendRange,
  trackMonitorRequests,
  trackTrendRequests,
  trendPages,
  trendRangeButton,
  waitUntil,
} from './support/helpers.mjs'
import { assertSingleTrendBatch, waitForTrendBatch } from './support/trends-helpers.mjs'

const suite = createBrowserSuite()

async function openTrendPage(page, url, seriesCount = overviewTrendCount) {
  const requests = trackTrendRequests(page)
  await page.goto(url, { waitUntil: 'domcontentloaded' })
  await waitForTrendBatch(page, requests, seriesCount)
  return requests
}

// Read local picker values in the browser's zone, independently of the query formatter.
async function localRangeAsUTC(page, values) {
  return page.evaluate((timestamps) => timestamps.map((value) => {
    const [year, month, day, hour, minute, second] = value.split(/[- :]/).map(Number)
    return new Date(year, month - 1, day, hour, minute, second).toISOString().replace('.000Z', 'Z')
  }), values)
}

async function stablePopupBounds(popup) {
  let previous
  return waitUntil(async() => {
    const bounds = await popup.boundingBox()
    const snapshot = JSON.stringify(bounds)
    const animating = await popup.evaluate((element) => element.getAnimations({ subtree: true }).some((animation) => animation.playState === 'running'))
    const settled = bounds && !animating && snapshot === previous
    previous = snapshot
    return settled ? bounds : false
  }, 'Popup placement did not settle')
}

async function customTimestampFieldsFit(filter) {
  return filter.locator('.trend-time-filter-custom input').evaluateAll((elements) => elements.length === 2 && elements.every((element) => {
    const width = element.getBoundingClientRect().width
    const context = document.createElement('canvas').getContext('2d')
    const style = getComputedStyle(element)
    context.font = style.font
    return context.measureText(element.value).width <= width - parseFloat(style.paddingLeft) - parseFloat(style.paddingRight)
  }))
}

async function withCalendarDraftProbe(run) {
  const target = await suite.getTarget()
  await suite.withPage({
    locale: 'en-US', timezoneId: 'UTC', viewport: { width: 1440, height: 900 }, reducedMotion: 'no-preference'
  }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    await selectTrendRange(page, 'custom')
    const filter = page.locator('.trend-time-filter')
    const inputs = [
      filter.getByRole('textbox', { name: 'Start Time', exact: true }),
      filter.getByRole('textbox', { name: 'End Time', exact: true })
    ]
    const panel = page.locator('.trend-time-filter-popup:visible')
    const applied = await Promise.all(inputs.map((input) => input.inputValue()))
    assert.equal(requests.length, overviewTrendCount, 'Opening custom controls must not issue another range batch')
    await run({ page, filter, inputs, panel, applied, requests })
  })
}

async function openCalendarDraftProbe({ page, inputs, panel }, index, draft, timing) {
  if (timing === 'early') {
    // Control the observed input-before-popup ordering, without altering product code.
    // Advancing the virtual clock is not a wall-clock sleep.
    await page.clock.pauseAt(new Date('2026-10-07T12:05:00Z'))
  }
  await inputs[index].click()
  if (timing === 'ready') await stablePopupBounds(panel)
  await inputs[index].fill(draft)
  assert.equal(await inputs[index].inputValue(), draft)
  if (timing === 'early') {
    assert.equal(await panel.count(), 0, 'The early case must type before the popup is visible')
    await page.clock.resume()
  }
  await stablePopupBounds(panel)
  assert.equal(await inputs[index].inputValue(), draft, 'Opening alone must preserve the typed draft')
}

async function hoverCalendarDraftProbe({ inputs, panel }, index) {
  // End days before the start day are disabled, so the end previews today.
  const day = index === 0 ? '3' : '7'
  const cell = panel
    .locator('.t-date-picker__cell:not(.t-date-picker__cell--additional):not(.t-date-picker__cell--disabled)')
    .filter({ hasText: new RegExp(`^${day}$`) }).first()
  // Real mouse movement exercises the user-visible calendar preview and its exit.
  await cell.hover()
  await inputs[index].hover()
}

test('Shanghai container and New York spring-forward overview submit and refresh exact UTC ranges', async(t) => {
  const target = await suite.getTarget()
  const cases = [
    {
      timezoneId: 'Asia/Shanghai', trendPage: trendPages[3], now: '2026-10-07T12:00:00Z',
      local: ['2026-10-06 18:12:34', '2026-10-06 19:23:45'],
      utc: ['2026-10-06T10:12:34Z', '2026-10-06T11:23:45Z'],
    },
    {
      timezoneId: 'America/New_York', trendPage: trendPages[0], now: '2026-03-09T12:00:00Z',
      local: ['2026-03-08 01:30:00', '2026-03-08 03:30:00'],
      utc: ['2026-03-08T06:30:00Z', '2026-03-08T07:30:00Z'],
    },
  ]
  for (const fixture of cases) {
    const [route, seriesCount] = fixture.trendPage
    await t.test(`${fixture.timezoneId} ${route}`, async() => {
      await suite.withPage({ locale: 'en-US', timezoneId: fixture.timezoneId, reducedMotion: 'reduce' }, async(page) => {
        await page.clock.install({ time: new Date(fixture.now) })
        const requests = await openTrendPage(page, `${target}${basePath}${route}`, seriesCount)
        await selectTrendRange(page, 'custom')
        const filter = page.locator('.trend-time-filter')
        const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
        const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
        await start.click()
        await page.locator('.trend-time-filter-popup:visible').getByText(`Local time · ${fixture.timezoneId}`, { exact: true }).waitFor()
        await start.fill(fixture.local[0])
        await end.click()
        await end.fill(fixture.local[1])
        await end.press('Enter')
        await assertSingleTrendBatch(page, requests, seriesCount * 2, 'Custom Enter must apply once')
        assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
        for (const request of requests.slice(seriesCount)) {
          assert.deepEqual([request.range.start, request.range.end], fixture.utc)
        }
        await start.click()
        await start.fill('2025-01-01 01:02:03')
        await page.locator(route === 'overview' ? '.home-page-title' : '.layout-title').first().click()
        await waitUntil(async() => await start.inputValue() === fixture.local[0], 'Leaving a local draft must restore the applied range')
        assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
        assert.equal(requests.length, seriesCount * 2, 'Canceling a local draft must not query')
        await page.clock.setSystemTime(new Date(new Date(fixture.now).getTime() + 61_999))
        await start.click()
        await start.fill('2025-01-01 01:02:03')
        await filter.getByRole('button', { name: 'Refresh trends', exact: true }).click()
        await assertSingleTrendBatch(page, requests, seriesCount * 3, 'Custom refresh must discard the draft and query once')
        assert.deepEqual([await start.inputValue(), await end.inputValue()], fixture.local)
        for (const request of requests.slice(seriesCount * 2)) {
          assert.deepEqual([request.range.start, request.range.end], fixture.utc)
        }
      })
    })
  }
})

test('explicit custom refresh cancels drafts, preserves applied dates and can retry after failure', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    const filter = page.locator('.trend-time-filter')
    const refresh = filter.getByRole('button', { name: 'Refresh trends', exact: true })
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await start.click()
    await start.fill(applied[0])
    await end.click()
    await end.fill(applied[1])
    await end.press('Enter')
    await waitForTrendBatch(page, requests, overviewTrendCount * 2)
    for (const width of [960, 1000, 1024]) {
      await filter.evaluate(async(element, width) => {
        element.style.width = `${width}px`
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      }, width)
      assert.ok(await customTimestampFieldsFit(filter), `Full timestamps must remain readable at the ${width}px container boundary`)
      assert.equal(requests.length, overviewTrendCount * 2, 'Resizing custom controls must not query')
    }
    await filter.evaluate((element) => { element.style.width = '' })

    await page.clock.setSystemTime(new Date('2026-10-07T12:05:00Z'))
    await start.click()
    await start.fill('2026-10-02 01:02:03')
    await refresh.click()
    await page.locator('.trend-time-filter-popup:visible').waitFor({ state: 'hidden' })
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 3, 'Refreshing a custom range must request once without applying the draft')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    assert.equal(await trendRangeButton(page, 'custom').getAttribute('aria-pressed'), 'true')
    assert.equal(await page.locator('.t-message').count(), 0)
    for (const request of requests.slice(overviewTrendCount * 2)) assert.deepEqual([request.range.start, request.range.end], await localRangeAsUTC(page, applied))

    let fail = true
    await page.route(/\/api\/(?:vgpu\/)?v1\/(?:monitor\/query\/range-vector|telemetry\/trends)/, (route) => fail
      ? route.fulfill({ status: 500, body: 'injected refresh failure' })
      : route.continue())
    await refresh.press('Enter')
    await page.locator('.metric-chart__refresh--error').first().waitFor()
    await waitForTrendBatch(page, requests, overviewTrendCount * 4)
    assert.equal(await refresh.isEnabled(), true, 'A failed refresh must allow another attempt')
    fail = false
    await refresh.press('Space')
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 5, 'Retry must request exactly one batch')
    assert.equal(await page.locator('.metric-chart__refresh--error').count(), 0)
    await waitUntil(() => refresh.isEnabled(), 'A completed retry must enable refresh again')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    for (const request of requests.slice(overviewTrendCount * 3)) assert.deepEqual([request.range.start, request.range.end], await localRangeAsUTC(page, applied))
    await captureTrendScreenshot(page, 'p7-custom-refresh-applied')
  })
})

test('narrow trend presets preserve selection, keyboard focus and exactly one refresh per activation', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'UTC' }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    const filter = page.locator('.trend-time-filter')
    const selected = trendRangeButton(page, '1h')
    const presets = filter.getByRole('group', { name: 'Time range', exact: true })
    for (const [name, label] of [
      ['1 Hour', '1h'], ['3 Hours', '3h'], ['6 Hours', '6h'], ['24 Hours', '24h'],
      ['7 Days', '7d'], ['30 Days', '30d'], ['Custom', 'Custom']
    ]) {
      assert.equal((await presets.getByRole('button', { name, exact: true }).innerText()).trim(), label)
    }
    await selected.focus()
    await filter.evaluate((element) => { element.style.width = '600px' })
    const narrow = filter.locator('.trend-time-filter-select')
    const input = narrow.getByRole('textbox', { name: 'Time range', exact: true })
    await narrow.waitFor()
    assert.equal(await input.getAttribute('aria-description'), '1 Hour')
    await waitUntil(async() => await narrow.evaluate((element) => element.contains(document.activeElement)), 'Narrow mode must retain focus on the visible preset entry')
    assert.equal(requests.length, overviewTrendCount)
    await filter.evaluate((element) => { element.style.width = '900px' })
    await selected.waitFor()
    await waitUntil(async() => await selected.evaluate((element) => element === document.activeElement || element.contains(document.activeElement)), 'Wide mode must return focus to the selected preset')
    assert.equal(requests.length, overviewTrendCount)
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await input.press('Enter')
    const options = page.locator('.t-select-option:visible')
    await options.first().waitFor()
    await stablePopupBounds(page.locator('.t-popup:visible').filter({ has: page.locator('.t-select-option') }))
    await captureTrendScreenshot(page, 'p7-en-360-preset-menu')
    assert.deepEqual((await options.allTextContents()).map((label) => label.trim()), (await filter.locator('.segmented-control__option').allTextContents()).map((label) => label.trim()))
    assert.equal(requests.length, overviewTrendCount, 'Opening presets must not refresh')
    await input.press('Escape')
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(requests.length, overviewTrendCount, 'Escape must not refresh')
    assert.ok(await narrow.evaluate((element) => element.contains(document.activeElement)))

    await input.press('Space')
    await options.first().waitFor()
    for (let index = 0; index < 4; index += 1) await input.press('ArrowDown')
    await input.press('Enter')
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 2, 'A keyboard selection must publish once')
    assert.equal(new Date(requests.at(-1).range.end) - new Date(requests.at(-1).range.start), 24 * 60 * 60 * 1000)

    const initialEnd = requests.at(-1).range.end
    await page.clock.setSystemTime(new Date('2026-10-07T12:01:01Z'))
    await selectTrendRange(page, '24h')
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 3, 'Reselecting the current dropdown item must refresh once')
    assert.notEqual(requests.at(-1).range.end, initialEnd)
    await filter.evaluate((element) => { element.style.width = '900px' })
    await trendRangeButton(page, '24h').waitFor()
    await waitUntil(async() => await trendRangeButton(page, '24h').evaluate((element) => element === document.activeElement), 'Returning to wide mode must focus the current non-default preset')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await waitUntil(async() => await narrow.evaluate((element) => element.contains(document.activeElement)), 'Returning to narrow mode must preserve selector focus')
    await narrow.click()
    await options.first().waitFor()
    await input.press('Tab')
    await page.keyboard.press('Tab')
    await filter.evaluate((element) => { element.style.width = '900px' })
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(await filter.evaluate((element) => element.contains(document.activeElement)), false, 'Closing a hidden dropdown after Tab must not pull focus back')
    assert.equal(requests.length, overviewTrendCount * 3, 'Hiding an open dropdown must not select an option')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    await narrow.click()
    await options.first().waitFor()
    await page.locator('.home-page-title').click()
    await options.first().waitFor({ state: 'hidden' })
    assert.equal(requests.length, overviewTrendCount * 3, 'Outside dismissal must not refresh')
    await filter.evaluate((element) => { element.style.width = '900px' })
    await trendRangeButton(page, '24h').waitFor()
    assert.equal(await trendRangeButton(page, '24h').getAttribute('aria-pressed'), 'true')
    assert.equal(await filter.evaluate((element) => element.contains(document.activeElement)), false, 'Resizing after clicking the page title must not steal focus back')
    assert.equal(requests.length, overviewTrendCount * 3, 'Returning to wide mode must preserve the selected range')
    await captureTrendScreenshot(page, 'p7-preset-keyboard-wide')
    await filter.evaluate((element) => { element.style.width = '360px' })
    await narrow.waitFor()
    const refresh = filter.getByRole('button', { name: 'Refresh trends', exact: true })
    const [filterBounds, refreshBounds] = await Promise.all([filter.boundingBox(), refresh.boundingBox()])
    assert.ok(Math.abs(refreshBounds.x + refreshBounds.width - filterBounds.x - filterBounds.width) <= 1, 'Compact refresh must stay at the right edge')
    await page.clock.setSystemTime(new Date('2026-10-07T12:02:02Z'))
    await refresh.click()
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 4, 'Compact refresh must publish exactly once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], ['2026-10-06T12:02:02Z', '2026-10-07T12:02:02Z'])
  })
})

test('custom trend drafts survive resizing and narrow calendars keep confirmation reachable', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 }, timezoneId: 'America/Argentina/Buenos_Aires', reducedMotion: 'no-preference' }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    let start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    let end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = [await start.inputValue(), await end.inputValue()]
    const panel = page.locator('.trend-time-filter-popup:visible')
    const timeZone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
    await start.click()
    const startElement = await start.elementHandle()
    await start.press('ControlOrMeta+A')
    assert.deepEqual(await start.evaluate((el) => [el.selectionStart, el.selectionEnd]), [0, applied[0].length])
    const rawDraft = '2026-10-03 10:12:'
    await start.fill(rawDraft)
    await page.setViewportSize({ width: 375, height: 667 })
    await stablePopupBounds(panel)
    assert.ok(await startElement.evaluate((el) => el.isConnected && el === document.activeElement), 'Narrowing the page must retain the focused date input')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], [rawDraft, applied[1]])
    assert.equal(requests.length, overviewTrendCount)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.getByRole('button', { name: 'Switch to 中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    start = filter.getByRole('textbox', { name: '开始时间', exact: true })
    end = filter.getByRole('textbox', { name: '结束时间', exact: true })
    await waitUntil(async() => await start.inputValue() === applied[0], 'Clicking the language button must cancel an unconfirmed draft')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
    assert.equal(requests.length, overviewTrendCount, 'Changing language must not apply the canceled draft')

    await start.click()
    await start.fill(rawDraft)
    await page.setViewportSize({ width: 375, height: 667 })
    await stablePopupBounds(panel)
    assert.equal(await start.inputValue(), rawDraft, 'Changing calendar height must not turn scroll anchoring into a time edit')
    assert.ok(await start.evaluate((element) => element === document.activeElement), 'Viewport changes must not steal date-input focus')
    const selected = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await start.fill(selected[0])
    await end.click()
    await end.fill(selected[1])
    await panel.waitFor()
    const note = panel.getByText(`本地时间 · ${timeZone}`, { exact: true })
    await note.waitFor()
    const confirm = panel.getByRole('button', { name: '确定', exact: true })
    const bounds = await stablePopupBounds(panel)
    const [label, button] = await Promise.all([note.boundingBox(), confirm.boundingBox()])
    assert.ok(bounds.x >= 0 && bounds.y >= 0 && bounds.x + bounds.width <= 376 && bounds.y + bounds.height <= 668, 'Calendar must fit the 375×667 viewport')
    assert.ok(label.x >= 0 && label.y >= 0 && label.x + label.width <= 375 && label.y + label.height <= 667, 'The complete long timezone label must fit')
    assert.ok(label.x + label.width <= button.x || label.y + label.height <= button.y, 'The timezone label must leave confirmation unobstructed')
    await confirm.scrollIntoViewIfNeeded()
    assert.ok(await confirm.evaluate((element) => {
      const rect = element.getBoundingClientRect()
      return rect.x >= 0 && rect.y >= 0 && rect.right <= innerWidth && rect.bottom <= innerHeight &&
        element.contains(document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2))
    }), 'Calendar confirmation must be visible and clickable')
    assert.equal(requests.length, overviewTrendCount, 'Narrow calendar drafts must not submit early')
    await confirm.click()
    await panel.waitFor({ state: 'hidden' })
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 2, 'Narrow confirmation must apply exactly once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, selected))
    assert.ok(await end.evaluate((element) => element === document.activeElement))
    assert.ok(await customTimestampFieldsFit(filter), 'Narrow fields must show complete timestamps without horizontal scrolling')
    await captureTrendScreenshot(page, 'p7-zh-375-custom-applied')

    await end.click()
    await panel.waitFor()
    const beforeWheel = await end.inputValue()
    await panel.locator('.t-time-picker__panel-body-scroll').nth(1).hover()
    await page.mouse.wheel(0, 60)
    await waitUntil(async() => await end.inputValue() !== beforeWheel, 'Real mouse wheel must still edit the time')
    const afterWheel = await end.inputValue()
    assert.ok(Number.isFinite(new Date(afterWheel).getTime()))
    assert.equal(requests.length, overviewTrendCount * 2, 'Wheel editing must not submit before confirmation')
    await confirm.click()
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 3, 'Confirming a wheel edit must fetch exactly once')
    assert.equal(requests.at(-1).range.end, (await localRangeAsUTC(page, [afterWheel]))[0])
  })
})

test('invalid Enter restores the range and its warning ignores IME and held Enter', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', reducedMotion: 'no-preference' }, async(page) => {
    await page.clock.install({ time: Date.now() })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    const applied = [await start.inputValue(), await end.inputValue()]
    const warning = page.locator('.t-message')

    await start.fill('2025-08-01 01:02:03')
    for (const options of [{ isComposing: true }, { keyCode: 229 }, { repeat: true }]) {
      await start.dispatchEvent('keydown', { key: 'Enter', code: 'Enter', ...options })
      assert.equal(await warning.count(), 0)
      assert.equal(requests.length, overviewTrendCount, 'Composition and key repeats must not submit a draft')
      assert.equal(await start.inputValue(), '2025-08-01 01:02:03')
    }
    await page.locator('.home-page-title').click()
    await waitUntil(async() => await start.inputValue() === applied[0], 'Cancel must restore the IME draft')
    // The warning animates across the title and pauses its countdown under the pointer.
    await page.mouse.move(0, 0)

    for (const [input, draft] of [[start, ''], [end, ''], [start, 'not-a-date'], [start, 'not-a-date']]) {
      await input.fill(draft)
      await input.press('Enter')
      await warning.waitFor()
      assert.equal(await warning.count(), 1, 'Repeating the same rejected input must replace its own warning')
      assert.equal(await filter.getByRole('status').textContent(), 'The time range is incomplete or invalid. The previous range has been restored.')
      assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
      assert.equal(requests.length, overviewTrendCount)
    }
    assert.equal(await filter.getByRole('status').getAttribute('aria-atomic'), 'true')
    assert.equal(await filter.locator('.t-is-error, [aria-invalid="true"]').count(), 0)
    await page.clock.fastForward(5500)
    await warning.waitFor({ state: 'detached' })
    await start.fill('not-a-date')
    await start.press('Enter')
    await warning.waitFor()
    assert.equal(await warning.count(), 1, 'The same error must be explained again after the earlier warning expires')
    assert.equal(requests.length, overviewTrendCount)
    await Promise.all([
      warning.waitFor({ state: 'detached', timeout: 1000 }),
      selectTrendRange(page, '3h')
    ])
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 2, 'Switching away from rejected input applies only the preset')
    assert.equal(await filter.getByRole('status').textContent(), '')

    await selectTrendRange(page, 'custom')
    await end.fill('')
    await end.press('Enter')
    await warning.waitFor()
    assert.equal(requests.length, overviewTrendCount * 2)
    await Promise.all([
      warning.waitFor({ state: 'detached', timeout: 1000 }),
      page.getByRole('link', { name: 'Nodes', exact: true }).click()
    ])
  })
})

test('range warnings leave the desktop English and mobile Chinese controls and charts in place', async(t) => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-07T12:00:00Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const geometry = () => filter.evaluate((element) => {
      // On mobile the page content scrolls its own viewport when a textbox gains focus.
      const origin = element.closest('.home-layout').getBoundingClientRect().top
      const rect = (target) => {
        const bounds = target.getBoundingClientRect()
        return { top: bounds.top - origin, height: bounds.height }
      }
      return {
        filter: rect(element),
        radio: rect([...element.querySelectorAll('.trend-time-filter-presets, .trend-time-filter-select')].find(control => control.getClientRects().length)),
        picker: rect(element.querySelector('.trend-time-filter-custom')),
        chart: rect(document.querySelector('.home-bottom-row')),
        width: element.clientWidth,
        content: element.scrollWidth,
        right: element.getBoundingClientRect().right
      }
    })
    for (const [language, width, height] of [['en', 1440, 900], ['zh-CN', 375, 667]]) {
      const chinese = language === 'zh-CN'
      if (chinese) {
        await page.getByRole('button', { name: 'Switch to 中文', exact: true }).click()
        await page.locator('html[lang="zh-CN"]').waitFor()
        await page.setViewportSize({ width, height })
      }
      const start = filter.getByRole('textbox', { name: chinese ? '开始时间' : 'Start Time', exact: true })
      const end = filter.getByRole('textbox', { name: chinese ? '结束时间' : 'End Time', exact: true })
      const applied = [await start.inputValue(), await end.inputValue()]
      // ECharts throttles resizing; measure feedback after the surrounding layout settles.
      let previousGeometry
      let stableSince = Date.now()
      const before = await waitUntil(async() => {
        const current = await geometry()
        const currentGeometry = JSON.stringify(current)
        if (currentGeometry !== previousGeometry) {
          previousGeometry = currentGeometry
          stableSince = Date.now()
        }
        return Date.now() - stableSince >= 200 ? current : false
      }, `${language} layout did not settle at ${width}`)
      if (Math.abs(before.radio.top - before.picker.top) <= 1) {
        assert.ok(Math.abs(before.radio.height - before.picker.height) <= 1, `${language} control heights differ at ${width}`)
      } else {
        assert.ok(before.picker.top >= before.radio.top + before.radio.height, `${language} wrapped picker overlaps presets at ${width}`)
      }
      assert.ok(before.content <= before.width + 1, `${language} filter overflows at ${width}`)
      assert.ok(before.right <= width, `${language} filter leaves the viewport at ${width}`)

      await end.fill('2999-01-01 00:00:00')
      await end.press('Enter')
      const warning = page.locator('.t-message')
      await warning.waitFor()
      const expected = chinese
        ? '结束时间不能晚于当前时间，已恢复原范围。'
        : 'End time cannot be in the future. The previous range has been restored.'
      assert.equal(await warning.textContent(), expected)
      assert.equal(await warning.count(), 1)
      assert.equal(await filter.getByRole('status').textContent(), expected)
      assert.deepEqual([await start.inputValue(), await end.inputValue()], applied)
      assert.equal(requests.length, overviewTrendCount, 'Rejected edits must not fetch another range')
      assert.equal(await filter.locator('.t-is-error, [aria-invalid="true"], .t-input__tips').count(), 0)
      const after = await geometry()
      t.diagnostic(JSON.stringify({ language, width, before, after }))
      assert.equal(after.filter.height, before.filter.height, `${language} rejection changes filter height at ${width}`)
      assert.equal(after.chart.top, before.chart.top, `${language} rejection moves charts at ${width}`)
      assert.deepEqual(after.radio, before.radio, `${language} rejection moves preset buttons at ${width}`)
      assert.deepEqual(after.picker, before.picker, `${language} rejection moves the picker at ${width}`)

      await end.press('Enter')
      await warning.waitFor({ state: 'detached' })
      assert.equal(await filter.getByRole('status').textContent(), '', 'Accepting the restored range clears feedback')
      assert.equal(requests.length, overviewTrendCount, 'Accepting unchanged seconds must not refetch')
    }
  })
})

test('calendar confirmation applies one range and canceled calendar edits keep it', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', timezoneId: 'UTC', viewport: { width: 1280, height: 900 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-10-06T12:00:00.123Z') })
    const requests = await openTrendPage(page, `${target}${deepRoute}`)
    const filter = page.locator('.trend-time-filter')
    await selectTrendRange(page, 'custom')
    const start = filter.getByRole('textbox', { name: 'Start Time', exact: true })
    const end = filter.getByRole('textbox', { name: 'End Time', exact: true })
    await start.click()
    const panel = page.locator('.t-date-range-picker__panel-container:visible')
    const day = (text) => panel.locator('.t-date-picker__cell:not(.t-date-picker__cell--additional)').filter({ hasText: new RegExp(`^${text}$`) })
    const monitorRequests = trackMonitorRequests(page)
    const applied = [await start.inputValue(), await end.inputValue()]
    const disabled = day('7')
    assert.ok((await disabled.getAttribute('class')).includes('t-date-picker__cell--disabled'))
    await disabled.hover()
    await disabled.click()
    await page.clock.runFor(500)
    assert.deepEqual([await start.inputValue(), await end.inputValue()], applied, 'A disabled future day cannot edit the range')
    assert.equal(requests.length, overviewTrendCount, 'Hovering or clicking a disabled day cannot fetch trends')
    assert.equal(monitorRequests.length, 0, 'Hovering or clicking a disabled day cannot fetch legacy monitoring')
    await day('1').click()
    await end.click()
    await day('2').click()
    await panel.locator('.t-time-picker__panel-body-scroll').first().getByText('04', { exact: true }).click()
    await waitUntil(async() => (await end.inputValue()).includes(' 04:'), 'Time column selection did not update the draft')
    assert.equal(requests.length, overviewTrendCount, 'Calendar drafts must not fetch before confirmation')
    const selected = [await start.inputValue(), await end.inputValue()]
    assert.ok(selected[0].startsWith('2026-10-01 '), JSON.stringify(selected))
    assert.ok(selected[1].startsWith('2026-10-02 '), JSON.stringify(selected))
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 2, 'Calendar confirmation must apply once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, selected))
    assert.equal(await panel.count(), 0, 'Confirm must finish editing and close the calendar')
    assert.ok(await end.evaluate((element) => element === document.activeElement), 'Confirm must return keyboard focus to the date input')

    await start.click()
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await waitUntil(async() => await panel.count() === 0, 'Confirming an unchanged range must also close the calendar')
    assert.equal(requests.length, overviewTrendCount * 2, 'Confirming the applied range must not fetch again')

    await start.fill('2025-08-01 01:02:03')
    await start.press('Tab')
    await end.press('Tab')
    await waitUntil(async() => await start.inputValue() === selected[0], 'Tabbing away after Confirm must discard unconfirmed input')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], selected)
    assert.equal(await panel.count(), 0)
    assert.equal(requests.length, overviewTrendCount * 2)

    await start.click()
    await end.click()
    await day('3').click()
    const nextSelected = [await start.inputValue(), await end.inputValue()]
    assert.ok(nextSelected[1].startsWith('2026-10-03 '), JSON.stringify(nextSelected))
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 3, 'A new calendar range after Confirm must apply once')
    assert.deepEqual([requests.at(-1).range.start, requests.at(-1).range.end], await localRangeAsUTC(page, nextSelected))
    assert.equal(await panel.count(), 0)

    await start.click()
    await day('4').click()
    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await waitUntil(async() => await end.inputValue() === '', 'Moving the start after the applied end must clear the end')
    assert.ok(await end.evaluate((el) => el === document.activeElement), 'The picker must focus the missing endpoint')
    assert.equal(requests.length, overviewTrendCount * 3, 'Choosing only a new start must not submit')
    await page.locator('.home-page-title').click()
    await waitUntil(async() => await start.inputValue() === nextSelected[0], 'Calendar cancellation did not restore the applied range')
    assert.deepEqual([await start.inputValue(), await end.inputValue()], nextSelected)
    assert.equal(requests.length, overviewTrendCount * 3)
  })
})

test('an early draft stays canceled on reopen and typing over a preview leaves the date parser intact', { timeout: 30_000 }, async() => {
  await withCalendarDraftProbe(async(context) => {
    const { page, inputs, panel, applied, requests } = context
    const errors = []
    page.on('pageerror', (error) => errors.push(error.message))
    page.on('console', (message) => { if (message.type() === 'error') errors.push(message.text()) })
    const incomplete = '2026-10-06 11:23:'
    await openCalendarDraftProbe(context, 1, incomplete, 'early')
    await hoverCalendarDraftProbe(context, 1)
    assert.equal(await inputs[1].inputValue(), incomplete)
    assert.equal(await inputs[0].inputValue(), applied[0])
    assert.ok(await inputs[1].evaluate((el) => el === document.activeElement))
    await inputs[1].fill('not-a-date')
    await hoverCalendarDraftProbe(context, 1)
    assert.equal(await inputs[1].inputValue(), 'not-a-date', 'Unparseable text must survive hover while it is still being edited')
    assert.equal(requests.length, overviewTrendCount)

    await page.locator('.home-page-title').click()
    await page.locator('.trend-time-filter-popup').waitFor({ state: 'hidden' })
    await waitUntil(async() => JSON.stringify(await Promise.all(inputs.map((input) => input.inputValue()))) === JSON.stringify(applied), 'Canceling must restore the applied range')
    assert.equal(requests.length, overviewTrendCount, 'Canceling an invalid draft must not submit')

    await inputs[1].click()
    await stablePopupBounds(panel)
    await hoverCalendarDraftProbe(context, 1)
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), applied, 'A reopened picker must not restore a previously canceled draft')
    assert.equal(requests.length, overviewTrendCount)

    await openCalendarDraftProbe(context, 0, '2026-10-03 10:12:34', 'ready')
    const cell = (day) => panel
      .locator('.t-date-picker__cell:not(.t-date-picker__cell--additional):not(.t-date-picker__cell--disabled)')
      .filter({ hasText: new RegExp(`^${day}$`) }).first()
    await cell('3').click()
    await inputs[0].hover()
    assert.equal(await inputs[0].inputValue(), '2026-10-03 10:12:34', 'Leaving a clicked date must retain the selection')
    await inputs[0].focus()
    await cell('4').hover()
    await cell('5').hover()
    await page.keyboard.press('ControlOrMeta+A')
    await page.keyboard.insertText('not-a-date')
    await inputs[0].hover()
    assert.equal(await inputs[0].inputValue(), 'not-a-date', 'Typing while the pointer stays over the calendar must replace the preview')
    assert.equal(await inputs[1].inputValue(), applied[1])
    await inputs[1].click()
    await cell('6').hover()
    await inputs[1].hover()
    assert.equal(await inputs[0].inputValue(), 'not-a-date', 'Hovering the other endpoint must preserve the invalid draft without parsing it')
    assert.equal(await inputs[1].inputValue(), applied[1])
    assert.equal(requests.length, overviewTrendCount, 'Neither a date pick nor invalid text may apply before confirmation')
    assert.deepEqual(errors, [], 'Invalid text must not reach the calendar date parser')
    await page.locator('.home-page-title').click()
    await panel.waitFor({ state: 'hidden' })
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), applied)
  })
})

test('a complete early calendar draft submits its own values exactly once after hover', { timeout: 30_000 }, async() => {
  await withCalendarDraftProbe(async(context) => {
    const { page, inputs, panel, requests } = context
    const selected = ['2026-10-03 10:12:34', '2026-10-06 11:23:45']
    await openCalendarDraftProbe(context, 0, selected[0], 'early')
    await hoverCalendarDraftProbe(context, 0)
    assert.equal(await inputs[0].inputValue(), selected[0])
    await inputs[1].click()
    await inputs[1].fill(selected[1])
    await hoverCalendarDraftProbe(context, 1)
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), selected)
    assert.equal(requests.length, overviewTrendCount, 'Hover must not apply the complete draft early')

    await panel.getByRole('button', { name: 'Confirm', exact: true }).click()
    await panel.waitFor({ state: 'hidden' })
    await assertSingleTrendBatch(page, requests, overviewTrendCount * 2, 'Confirmation must publish exactly one range-query batch')
    const expected = await localRangeAsUTC(page, selected)
    for (const request of requests.slice(overviewTrendCount)) {
      assert.deepEqual([request.range.start, request.range.end], expected, 'Confirmed requests must use the typed range, not stale applied dates')
    }
    assert.deepEqual(await Promise.all(inputs.map((input) => input.inputValue())), selected)
  })
})
