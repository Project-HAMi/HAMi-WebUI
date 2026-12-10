import assert from 'node:assert/strict'
import http from 'node:http'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { expectedIconIds } from '../../../packages/web/test/expected-icon-catalog.mjs'

import { createBrowserSuite } from './support/harness.mjs'
import {
  makeCard,
  makeContainer,
  makePod,
  makeWorkloadDetail,
  makeWorkloadListResponse,
} from './support/fixtures.mjs'
import {
  basePath,
  deepRoute,
  selectTrendRange,
  waitUntil,
  workloadGroupFixture,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

function escapeAttribute(value) {
  return value.replaceAll('&', '&amp;').replaceAll('"', '&quot;')
}

function proxyRequest(req, res, targetOrigin) {
  const target = new URL(req.url, targetOrigin)
  const upstream = http.request(target, {
    method: req.method,
    headers: req.headers,
  }, (upstreamResponse) => {
    res.writeHead(upstreamResponse.statusCode ?? 502, upstreamResponse.headers)
    upstreamResponse.pipe(res)
  })
  upstream.on('error', () => {
    res.writeHead(502)
    res.end('proxy failure')
  })
  req.pipe(upstream)
}

async function startParent({ iframeURL, proxyTarget, nestedParentURL }) {
  return suite.listen(http.createServer((req, res) => {
    if (req.url === '/parent') {
      const source = nestedParentURL ?? iframeURL
      res.writeHead(200, {
        'content-type': 'text/html; charset=utf-8',
        'cache-control': 'no-store',
      })
      res.end(`<!doctype html><title>Embedding host</title><iframe id="embedded" src="${escapeAttribute(source)}"></iframe>`)
      return
    }
    if (proxyTarget) {
      proxyRequest(req, res, proxyTarget)
      return
    }
    res.writeHead(404)
    res.end('not found')
  }))
}

async function loadAllowedFrame(parentURL, expectedFrameURL, { checkAPI = false, checkIcons = false } = {}) {
  await suite.withPage(async(page) => {
    const failedAssets = []
    const apiRequests = []
    page.on('request', (request) => {
      if (request.url().includes(`${basePath}api/v1/`) || request.url().includes(`${basePath}api/vgpu/`)) {
        apiRequests.push(request.url())
      }
    })
    page.on('requestfailed', (request) => {
      if (['script', 'stylesheet', 'image'].includes(request.resourceType())) {
        failedAssets.push(`${request.resourceType()}: ${request.url()}`)
      }
    })
    page.on('response', (response) => {
      if (
        ['script', 'stylesheet', 'image'].includes(response.request().resourceType()) &&
        response.status() >= 400
      ) {
        failedAssets.push(`${response.status()}: ${response.url()}`)
      }
    })

    await page.goto(`${parentURL}/parent`, { waitUntil: 'domcontentloaded' })
    const frame = await waitUntil(
      () => page.frames().find((candidate) => candidate.url() === expectedFrameURL),
      `Expected iframe navigation to ${expectedFrameURL}`,
    )
    await frame.waitForSelector('#app')
    await frame.waitForFunction(() => document.querySelector('#app')?.childElementCount > 0)
    if (checkIcons) {
      const svgSprite = await frame.evaluate(() => {
        const root = document.getElementById('__svg__icons__dom__')
        const symbolIDs = Array.from(
          root?.querySelectorAll('symbol') ?? [],
          (symbol) => symbol.id,
        )
        const renderedUse = Array.from(document.querySelectorAll('use')).find(
          (use) =>
            (use.getAttribute('href') || use.getAttribute('xlink:href')) ===
            '#icon-dashboard',
        )
        const renderedBox = renderedUse?.getBBox()
        const referencedSymbol = document.getElementById('icon-dashboard')
        return {
          present: Boolean(root),
          referencedSymbolTag: referencedSymbol?.tagName.toLowerCase(),
          renderedHeight: renderedBox?.height ?? 0,
          renderedWidth: renderedBox?.width ?? 0,
          symbolIDs,
          symbolCount: symbolIDs.length,
          uniqueSymbolCount: new Set(symbolIDs).size,
        }
      })
      assert.equal(svgSprite.present, true, 'SVG sprite root was not registered')
      assert.deepEqual(
        [...svgSprite.symbolIDs].sort(),
        [...expectedIconIds].sort(),
        'SVG sprite does not match the retained icon catalog',
      )
      assert.equal(
        svgSprite.uniqueSymbolCount,
        svgSprite.symbolCount,
        'SVG sprite contains duplicate symbol IDs',
      )
      assert.equal(svgSprite.referencedSymbolTag, 'symbol')
      assert.ok(svgSprite.renderedWidth > 0, 'Rendered SVG use has no width')
      assert.ok(svgSprite.renderedHeight > 0, 'Rendered SVG use has no height')
    }
    assert.equal(await frame.evaluate(() => new URL(document.baseURI).pathname), basePath)
    if (checkAPI) {
      await waitUntil(() => apiRequests.length > 0, 'SPA did not issue a base-prefixed API request')
    }
    assert.deepEqual(failedAssets, [])
  })
}

async function assertFrameBlocked(parentURL, targetOrigin) {
  await suite.withPage(async(page) => {
    const targetResponse = page.waitForResponse((response) =>
      response.request().resourceType() === 'document' &&
      response.url().startsWith(`${targetOrigin}${basePath}`),
    )
    await page.goto(`${parentURL}/parent`, { waitUntil: 'domcontentloaded' })
    const response = await targetResponse
    assert.equal(response.status(), 200)
    // Let Chromium apply the framing directive after receiving the document.
    await delay(100)
    assert.equal(
      page.frames().some((frame) => frame.url().startsWith(`${targetOrigin}${basePath}`)),
      false,
      `Browser committed a frame that CSP should block: ${targetOrigin}`,
    )
  })
}

test('runtime base path and framing policy work in Chromium', { timeout: 120_000 }, async(t) => {
  await t.test('unset policy preserves cross-origin embedding', async() => {
    const target = await suite.getTarget()
    const parent = await startParent({ iframeURL: `${target}${deepRoute}` })
    await loadAllowedFrame(parent, `${target}${deepRoute}`, { checkAPI: true, checkIcons: true })

    await suite.withPage(async(page) => {
      await page.goto(`${target}${basePath.slice(0, -1)}`, { waitUntil: 'domcontentloaded' })
      await page.waitForSelector('#app')
      await page.waitForFunction(() => document.querySelector('#app')?.childElementCount > 0)
      assert.equal(await page.evaluate(() => new URL(document.baseURI).pathname), basePath)
    })
  })

  await t.test('empty policy blocks frames but not top-level navigation', async() => {
    await suite.withCustomWebEntry({ frameAncestors: [] }, async(target) => {
      await suite.withPage(async(page) => {
        await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
        await page.waitForSelector('#app')
        assert.equal(new URL(page.url()).pathname, deepRoute)
      })

      const parent = await startParent({ iframeURL: `${target}${deepRoute}` })
      await assertFrameBlocked(parent, target)
    })
  })

  await t.test("'self' allows same-origin and rejects cross-origin parents", async() => {
    await suite.withCustomWebEntry({ frameAncestors: ["'self'"] }, async(target) => {
      const sameOriginParent = await startParent({
        iframeURL: deepRoute,
        proxyTarget: target,
      })
      await loadAllowedFrame(sameOriginParent, `${sameOriginParent}${deepRoute}`)

      const crossOriginParent = await startParent({ iframeURL: `${target}${deepRoute}` })
      await assertFrameBlocked(crossOriginParent, target)
    })
  })

  await t.test('explicit origin allows only the complete ancestor chain', async() => {
    let target = ''
    const allowedParentServer = http.createServer((req, res) => {
      if (req.url !== '/parent') {
        res.writeHead(404)
        res.end('not found')
        return
      }
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' })
      res.end(`<!doctype html><iframe id="embedded" src="${target}${deepRoute}"></iframe>`)
    })
    const allowedParent = await suite.listen(allowedParentServer)
    try {
      await suite.withCustomWebEntry({ frameAncestors: [allowedParent] }, async(customTarget) => {
        target = customTarget
        await loadAllowedFrame(allowedParent, `${target}${deepRoute}`)

        const unlistedParent = await startParent({ iframeURL: `${target}${deepRoute}` })
        await assertFrameBlocked(unlistedParent, target)

        const topParent = await startParent({
          nestedParentURL: `${allowedParent}/parent`,
        })
        await assertFrameBlocked(topParent, target)
      })
    } finally {
      await suite.closeServer(allowedParentServer)
    }
  })
})

test('unknown routes render a local, responsive HAMi page', { timeout: 60_000 }, async(t) => {
  const target = await suite.getTarget()
  const unknownRoute = `${basePath}missing/reports/does-not-exist?source=browser#summary`

  await t.test('top-level 404 retains URL without external requests', async() => {
    const requestedURLs = []
    await suite.withPage({
      locale: 'en-US',
      viewport: { width: 375, height: 667 },
    }, async(page) => {
      page.on('request', (request) => requestedURLs.push(request.url()))

      await page.goto(`${target}${unknownRoute}`, { waitUntil: 'domcontentloaded' })
      await page.locator('[data-testid="not-found-page"]').waitFor()
      await page.getByRole('heading', { name: 'Page not found' }).waitFor()
      await page.locator('.not-found-page .segmented-control').waitFor()

      const currentURL = new URL(page.url())
      assert.equal(`${currentURL.pathname}${currentURL.search}${currentURL.hash}`, unknownRoute)

      const overviewLink = page.locator('[data-testid="not-found-overview-link"]')
      const overviewURL = new URL(await overviewLink.getAttribute('href'), target)
      assert.equal(overviewURL.origin, new URL(target).origin)
      assert.equal(overviewURL.pathname, deepRoute)

      const targetOrigin = new URL(target).origin
      const externalRequests = requestedURLs.filter((requestURL) => {
        const parsed = new URL(requestURL)
        return ['http:', 'https:'].includes(parsed.protocol) && parsed.origin !== targetOrigin
      })
      assert.deepEqual(externalRequests, [])
    })
  })

  await t.test('the base-prefixed overview link works inside an iframe', async() => {
    const parent = await startParent({ iframeURL: `${target}${unknownRoute}` })
    await suite.withPage({ locale: 'en-US' }, async(page) => {
      await page.goto(`${parent}/parent`, { waitUntil: 'domcontentloaded' })
      const frame = await waitUntil(
        () => page.frames().find((candidate) => candidate.url() === `${target}${unknownRoute}`),
        `Expected iframe navigation to ${target}${unknownRoute}`,
      )
      const overviewLink = frame.locator('[data-testid="not-found-overview-link"]')
      await overviewLink.waitFor()
      assert.equal(new URL(await overviewLink.getAttribute('href'), target).pathname, deepRoute)

      await Promise.all([
        frame.waitForURL((url) => url.pathname === deepRoute),
        overviewLink.click(),
      ])
      await frame.locator('.home-page-title').waitFor()
    })
  })
})

test('About dialog layers Escape over tooltips and keeps overflowing vendor tabs keyboard-accessible', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 900 } }, async(page) => {
    const fullVersion = 'v2.11.0+test.123'
    await page.route('**/api/v1/about', (route) => route.fulfill({
      json: {
        checkedAt: '2026-11-17T12:00:00Z',
        kubernetesVersion: fullVersion,
        kubelets: [{ version: 'v1.30.4', nodes: 2 }],
        prometheus: { reachable: true, version: '2.53.1', metricsRefreshedAt: '2026-11-17T11:59:45Z' },
      },
    }))
    await page.goto(`${target}${deepRoute}`, { waitUntil: 'domcontentloaded' })
    await page.locator('.side-about').click()

    const prevBtn = page.getByRole('button', { name: 'Scroll vendor tabs left', exact: true })
    const nextBtn = page.getByRole('button', { name: 'Scroll vendor tabs right', exact: true })
    const tablist = page.locator('.environment-sources .source-tabs')
    await prevBtn.waitFor()
    assert.equal(await prevBtn.isDisabled(), true)
    assert.equal(await nextBtn.isDisabled(), false)
    const firstTab = tablist.locator('[role="tab"]').first()
    const lastTab = tablist.locator('[role="tab"]').last()
    await firstTab.focus()
    await page.keyboard.press('End')
    await waitUntil(async() => await nextBtn.isDisabled(), 'End key should scroll to the last vendor tab')
    assert.equal(await lastTab.getAttribute('aria-selected'), 'true')
    await page.keyboard.press('Home')
    await waitUntil(async() => await prevBtn.isDisabled(), 'Home key should scroll back to the first vendor tab')

    await page.locator('.about-report').click()
    await page.locator('.report-draft textarea').waitFor()
    await page.getByRole('link', { name: 'Continue to GitHub', exact: true }).waitFor()
    await page.getByRole('button', { name: 'Copy summary', exact: true }).waitFor()
    await page.locator('.report-back').click()

    const k8sBtn = page.getByRole('button', { name: 'Kubernetes', exact: true })
    await k8sBtn.focus()
    const kubeletTip = page.getByRole('tooltip').filter({ hasText: 'v1.30.4' })
    await kubeletTip.waitFor()
    assert.ok(await k8sBtn.getAttribute('aria-describedby'))
    await page.keyboard.press('Escape')
    await kubeletTip.waitFor({ state: 'hidden' })
    assert.equal(await page.locator('.about-dialog').isVisible(), true)
    await k8sBtn.hover()
    await kubeletTip.waitFor()
    await page.keyboard.press('Escape')
    await kubeletTip.waitFor({ state: 'hidden' })
    assert.equal(await page.locator('.about-dialog').isVisible(), true)

    const promBtn = page.getByRole('button', { name: 'Connected', exact: true })
    await promBtn.focus()
    const promTip = page.getByRole('tooltip').filter({ hasText: /Refreshed|Updated/i })
    await promTip.waitFor()
    assert.ok(await promBtn.getAttribute('aria-describedby'))
    await page.keyboard.press('Escape')
    await promTip.waitFor({ state: 'hidden' })
    assert.equal(await page.locator('.about-dialog').isVisible(), true)

    const version = page.getByRole('button', { name: fullVersion, exact: true })
    const hint = page.getByRole('tooltip').filter({ hasText: fullVersion })
    await version.focus()
    await hint.waitFor()
    await page.keyboard.press('Escape')
    await hint.waitFor({ state: 'hidden' })
    assert.equal(await version.evaluate((el) => el === document.activeElement), true)
    await page.keyboard.press('Escape')
    await page.locator('.about-dialog').waitFor({ state: 'hidden' })
  })
})

test('browser language boots English without Chinese leaks and runtime switching updates TDesign services', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    await page.goto(`${target}${basePath}overview`, { waitUntil: 'domcontentloaded' })
    await page.locator('html[lang="en"]').waitFor()
    const englishButton = page.getByRole('button', { name: 'English', exact: true })
    await englishButton.waitFor()
    assert.equal(await englishButton.getAttribute('aria-pressed'), 'true')

    await selectTrendRange(page, 'custom')
    const customInput = page.locator('.trend-time-filter-custom .t-range-input')
    await customInput.click()
    const pickerPopup = page.locator('.trend-time-filter-popup')
    await pickerPopup.waitFor({ state: 'visible' })
    await pickerPopup.locator('.t-date-picker__footer button').filter({ hasText: 'Confirm' }).click()
    await pickerPopup.waitFor({ state: 'hidden' })

    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await customInput.click()
    await pickerPopup.waitFor({ state: 'visible' })
    await pickerPopup.locator('.t-date-picker__footer button').filter({ hasText: '确定' }).click()
    await pickerPopup.waitFor({ state: 'hidden' })

    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.locator('html[lang="en"]').waitFor()
    assert.equal(await englishButton.getAttribute('aria-pressed'), 'true')
  })
})

test('legacy base+query redirect and scope=physical bookmark resolve cleanly in the browser', { timeout: 30_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    await page.goto(`${target}${basePath}admin/vgpu/node/admin?schedulingEligibility=unschedulable`, { waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.href === `${target}${basePath}nodes?schedulingEligibility=unschedulable`)
    await page.locator('.node-admin-page').waitFor()

    await page.goto(`${target}${basePath}accelerators?scope=physical&type=NVIDIA&q=gpu`, { waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname === `${basePath}accelerators` && !url.searchParams.has('scope'))
    assert.deepEqual(Object.fromEntries(new URL(page.url()).searchParams), { type: 'NVIDIA', q: 'gpu' })
    await page.locator('.accelerator-table tbody').getByRole('link', { name: 'gpu-1', exact: true }).waitFor()
    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname === `${basePath}nodes`)
  })
})

test('router recovers once from transient chunk 404 during rolling upgrade and avoids reload loops', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US' }, async(page) => {
    let injectTransient404 = false
    let injectPermanent404 = false
    let transientDropped = false
    let documentNavigations = 0
    const preloadedAssets = new Set()

    page.on('request', (request) => {
      if (request.frame() === page.mainFrame() && request.resourceType() === 'document') {
        documentNavigations += 1
      }
    })

    await page.route('**/static/*.js', async(route) => {
      const url = route.request().url()
      if (injectTransient404 && !transientDropped && !preloadedAssets.has(url)) {
        transientDropped = true
        injectTransient404 = false
        return route.fulfill({ status: 404, contentType: 'text/plain; charset=utf-8', body: 'not found' })
      }
      if (injectPermanent404 && !preloadedAssets.has(url)) {
        return route.fulfill({ status: 404, contentType: 'text/plain; charset=utf-8', body: 'not found' })
      }
      preloadedAssets.add(url)
      return route.continue()
    })

    await page.goto(`${target}${basePath}overview`, { waitUntil: 'domcontentloaded' })
    await page.getByRole('link', { name: 'Nodes', exact: true }).waitFor()
    await page.locator('.home-bottom-trend-row .echarts canvas').first().waitFor()
    await page.locator('.model-distribution').waitFor()

    // Phase 1: a transient 404 on the lazy Nodes chunk recovers via a single controlled reload.
    documentNavigations = 0
    injectTransient404 = true
    await page.getByRole('link', { name: 'Nodes', exact: true }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/nodes'))
    await page.locator('.node-admin-page').waitFor()
    await waitUntil(() => transientDropped && documentNavigations >= 1, 'Expected one controlled reload on transient chunk 404')
    assert.equal(documentNavigations, 1, 'Transient chunk 404 should trigger exactly one reload')
    await page.locator('.node-table tbody tr').first().waitFor()

    // Phase 2: a permanent 404 on the lazy Workloads chunk must trigger at most one reload, never a loop.
    documentNavigations = 0
    injectPermanent404 = true
    await page.getByRole('link', { name: 'Workloads', exact: true }).click()
    await waitUntil(() => documentNavigations === 1, 'Expected a single recovery reload attempt on persistent chunk 404')
    await delay(300)
    assert.equal(documentNavigations, 1, 'Persistent chunk 404 must not enter an infinite reload loop')
  })
})

test('deep-link Back falls back to owning list while in-app Back preserves filter history', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  const deepLinkCases = [
    {
      name: 'node detail',
      url: `${target}${basePath}nodes/node-1`,
      expectedPathname: `${basePath}nodes`,
      expectedSearch: '',
    },
    {
      name: 'container detail',
      url: `${target}${basePath}workloads/pod-1/containers/worker`,
      expectedPathname: `${basePath}workloads`,
      expectedSearch: '?view=containers',
    },
  ]

  for (const item of deepLinkCases) {
    await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
      await page.goto(item.url, { waitUntil: 'domcontentloaded' })
      await page.locator('.layout-page-header__back').waitFor()
      await page.locator('.layout-page-header__back').click()
      await page.waitForURL((url) => url.pathname === item.expectedPathname && url.search === item.expectedSearch)
      assert.equal(await page.evaluate(() => window.history.state?.back ?? null), null, `${item.name} deep-link Back must replace history entry`)
    })
  }

  // In-app navigation from a filtered list preserves active query filters on Back.
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const filteredGroup = workloadGroupFixture({
      uid: 'wl-filtered',
      name: 'npu-crash',
      namespace: 'lab-npu',
      status: 'abnormal',
      abnormalPods: 1,
      readyPods: 0,
      nodes: [{ uid: 'node-1', name: 'node-1' }],
    })
    await page.route('**/api/v1/workloads?*', (route) => route.fulfill({
      json: makeWorkloadListResponse([filteredGroup], { deviceCounts: { 'gpu-1': 1 } }),
    }))
    await page.route('**/api/v1/workloads/wl-filtered*', (route) => route.fulfill({
      json: makeWorkloadDetail({
        uid: 'wl-filtered',
        name: 'npu-crash',
        namespace: 'lab-npu',
        summary: filteredGroup,
        pods: [makePod({
          podUid: 'pod-npu',
          name: 'npu-crash-0',
          namespace: 'lab-npu',
          nodeName: 'node-1',
          nodeUid: 'node-1',
          ready: false,
          status: 'error',
          createTime: '2026-09-12T00:00:00Z',
          containers: [makeContainer({ status: 'error', deviceId: 'gpu-1', allocatedMem: 8192, allocatedCores: 50 })],
        })],
        cards: [makeCard({
          deviceId: 'gpu-1', nodeUid: 'node-1', nodeName: 'node-1', vendor: 'Ascend', model: 'Ascend910B2',
          memoryMib: '8192', memoryTotalMib: '65536', podUids: ['pod-npu'],
        })],
      }),
    }))
    await page.goto(`${target}${basePath}workloads?status=abnormal&namespace=lab-npu`, { waitUntil: 'domcontentloaded' })
    const link = page.locator('.workload-table a.workload-group-name', { hasText: 'npu-crash' })
    await link.waitFor()
    await link.click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads/wl-filtered`)
    await page.locator('.topology-canvas').waitFor()
    await page.locator('.layout-page-header__back').click()
    await page.waitForURL((url) => url.pathname === `${basePath}workloads`
      && url.searchParams.get('status') === 'abnormal'
      && url.searchParams.get('namespace') === 'lab-npu')
    await page.locator('.workload-table a.workload-group-name', { hasText: 'npu-crash' }).waitFor()
  })
})
