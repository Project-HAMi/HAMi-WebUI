import assert from 'node:assert/strict'

import { waitUntil } from './helpers.mjs'

export async function waitForTrendBatch(page, requests, expected, message = 'Expected exactly one trend batch per activation') {
  await waitUntil(() => requests.length >= expected, `Expected ${expected} trend requests`)
  // The refresh control is enabled again once the current batch settles.
  await page.locator('.trend-time-filter-refresh:enabled').waitFor()
  assert.equal(requests.length, expected, message)
}

export async function assertSingleTrendBatch(page, requests, expected, message) {
  await waitForTrendBatch(page, requests, expected, message)
  // These cases install the browser clock before navigation. Advance it to
  // catch a second submit scheduled by a debounce or an input handler.
  await page.clock.runFor(500)
  assert.equal(requests.length, expected, message)
}
