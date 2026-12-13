import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  makeCard,
  makeContainer,
  makeContainerRecord,
  makeNode,
  makePod,
  makeRedirectWorkloadDetail,
  makeWorkloadDetail,
  makeWorkloadListResponse,
} from './support/fixtures.mjs'
import {
  basePath,
  createGate,
  fulfillWorkloadFixture,
  settleTimerWindow,
  waitForSidebar,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('workload group detail renders topology, UUID fit without trend fan-out, inspectors, members view, and deviceId auto-select', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    let trendCalls = 0
    await page.route('**/api/v1/telemetry/trends*', (route) => {
      trendCalls += 1
      return route.continue()
    })

    const fullGpuUuid = 'GPU-12345678-1234-1234-1234-1234567890ab'
    const detailPayload = makeRedirectWorkloadDetail({
      uid: 'ptj-1',
      name: 'qwen-train',
      namespace: 'ml-prod',
      createTime: '',
      summary: {
        status: 'degraded',
        representativePodUid: 'pod-abn',
        representativeContainer: 'log-sidecar',
      },
      groups: [
        { key: 'role:worker', kind: 'role', name: 'worker', newest: false, podUids: ['pod-ok', 'pod-abn'], pendingPods: 0, abnormalPods: 1 },
      ],
      pods: [
        makePod({
          podUid: 'pod-ok',
          name: 'qwen-train-worker-0',
          namespace: 'ml-prod',
          nodeName: 'gpu-node-1',
          nodeUid: 'n1',
          representativeContainer: 'trainer',
          createTime: '2026-04-01T08:00:00Z',
          containers: [
            makeContainer({ name: 'init-weights', kind: 'init', status: 'closed', allocationState: 'released', allocatedMem: 0, devices: [] }),
            makeContainer({ name: 'trainer', allocatedMem: 8192, allocatedCores: 50, devices: [{ id: fullGpuUuid, allocatedMem: 8192, allocatedCores: 50 }] }),
            makeContainer({ name: 'metrics-agent', kind: 'sidecar', allocationState: 'unrequested', allocatedMem: 0, devices: [] }),
          ],
        }),
        makePod({
          podUid: 'pod-abn',
          name: 'qwen-train-worker-1',
          namespace: 'ml-prod',
          nodeName: 'gpu-node-1',
          nodeUid: 'n1',
          ready: false,
          status: 'error',
          statusDetail: { reason: 'CrashLoopBackOff' },
          representativeContainer: 'log-sidecar',
          createTime: '',
          containers: [
            makeContainer({ name: 'log-sidecar', kind: 'sidecar', status: 'error', statusDetail: { reason: 'CrashLoopBackOff' }, allocationState: 'unrequested', devices: [] }),
          ],
        }),
      ],
      cards: [
        makeCard({ deviceId: fullGpuUuid, nodeUid: 'n1', nodeName: 'gpu-node-1', memoryMib: '8192', cardMemoryMib: '16384', podUids: ['pod-ok'] }),
      ],
    })

    await page.route('**/api/v1/workloads/ptj-1*', (route) => route.fulfill({ json: { ...detailPayload, redirectUid: '' } }))

    await page.goto(`${target}${basePath}workloads/ptj-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Pod inspector: GPU + released init visible; healthy CPU sidecar collapsed until toggled; only detailSupported links.
    await page.locator('.topology-pod', { hasText: 'qwen-train-worker-0' }).click()
    const inspector = page.locator('.workload-inspector')
    await inspector.waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'trainer' }).count(), 1)
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'init-weights' }).count(), 0)
    assert.equal(await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).count(), 0)
    await inspector.getByRole('button', { name: /Show 1 CPU container/ }).click()
    await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'metrics-agent' }).count(), 0)

    // Root -> Locate issue jumps to abnormal Pod with no 404 link for CPU sidecar.
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-issue').getByRole('button', { name: 'Locate issue', exact: true }).click()
    await inspector.locator('.inspector-abnormal-strip').waitFor()
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /log-sidecar/)
    assert.equal(await inspector.locator('.inspector-abnormal-strip a').count(), 0)
    assert.match(await inspector.locator('.inspector-head__actions').textContent(), /gpu-node-1/)

    // Full 40-char GPU UUID fits at 1440x900 without ellipsis and opens Card Inspector with zero trend fan-out.
    await page.setViewportSize({ width: 1440, height: 900 })
    const gpuCard = page.locator('.gpu-card', { hasText: 'A100-80GB' })
    const gpuCardId = gpuCard.locator('.gpu-card__id .ellipsis-text')
    assert.equal((await gpuCardId.textContent()).trim(), fullGpuUuid)
    assert.equal(await gpuCardId.evaluate((el) => el.scrollWidth <= el.clientWidth), true, '40-char GPU UUID must fit without overflow at 1440x900')
    await gpuCard.evaluate((el) => { el.style.width = '180px' })
    await gpuCardId.hover()
    const cardTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip.vgpu-single-line-tooltip').filter({ hasText: fullGpuUuid }).last()
    await cardTooltip.waitFor({ state: 'visible' })
    assert.equal(await cardTooltip.evaluate((el) => getComputedStyle(el).whiteSpace), 'nowrap')
    await page.mouse.move(0, 0)
    await gpuCard.evaluate((el) => { el.style.width = '' })

    await gpuCard.click()
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal((await inspector.locator('.inspector-head__uuid').textContent()).trim(), fullGpuUuid)
    assert.equal(trendCalls, 0, 'Workload detail inspector must not fire telemetry trend requests')

    // Query ?deviceId=&nodeUid= auto-selects card and closes cleanly.
    await page.goto(`${target}${basePath}workloads/ptj-1?deviceId=${fullGpuUuid}&nodeUid=n1`, { waitUntil: 'domcontentloaded' })
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    await inspector.getByRole('button', { name: 'Close details', exact: true }).click()
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Members tab preserves detailSupported link boundary.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').waitFor()
    assert.equal(await page.locator('.workload-members-table a[href$="/workloads/pod-ok/containers/trainer"]').count(), 1)
    assert.equal(await page.locator('.workload-members-table a[href*="/pod-abn/"]').count(), 0)
  })
})

test('workload topology interactions expand collapsed members, jump from Members restarts, and clear truncated notice on Verify', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    const guardsPayload = makeWorkloadDetail({
      uid: 'guards-sts',
      kind: 'StatefulSet',
      namespace: 'lab',
      createTime: '2026-12-03T15:00:00Z',
      // Place restarted pod at index 4 (> GROUP_POD_LIMIT=4) to verify collapsed-group auto-expand.
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['g-0', 'g-1', 'g-2', 'g-3', 'g-restarted'] }],
      pods: [
        ...['g-0', 'g-1', 'g-2', 'g-3'].map((uid, i) => makePod({
          podUid: uid, name: `guards-sts-${i}`, namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu', createTime: '2026-12-03T15:02:00Z',
          containers: [makeContainer({ name: 'leader', allocationState: 'unrequested', devices: [] })],
        })),
        makePod({
          podUid: 'g-restarted', name: 'guards-sts-4', namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu',
          statusDetail: null, createTime: '2026-12-03T15:03:00Z',
          containers: [
            makeContainer({ name: 'leader', allocationState: 'unrequested', devices: [] }),
            makeContainer({
              name: 'envoy', kind: 'sidecar', allocationState: 'unrequested', devices: [],
              statusDetail: { containerState: 'Running', ready: true, restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
            }),
          ],
        }),
      ],
      cards: [],
    })

    const edgePayload = makeWorkloadDetail({
      uid: 'edge-dep',
      namespace: 'lab',
      status: 'degraded',
      createTime: '2026-12-03T16:00:00Z',
      pods: [makePod({
        podUid: 'e-0', name: 'edge-dep-0', namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
        containers: [makeContainer({ name: 'app', detailSupported: false, deviceId: 'GPU-over-0', allocatedMem: 16384, allocatedCores: 20 })],
      })],
      cards: [
        makeCard({ deviceId: 'GPU-over-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', memoryMib: '81920', cardMemoryMib: '98304', otherWorkloadCount: 1, otherWorkloadCountComplete: true, podUids: ['e-0'] }),
        makeCard({ deviceId: 'GPU-verify-1', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', memoryMib: '16384', cardMemoryMib: '32768', otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['e-0'] }),
      ],
    })

    await page.route('**/api/v1/workloads/*', (route) => {
      const uid = new URL(route.request().url()).pathname.split('/').at(-1)
      if (uid === 'guards-sts') return route.fulfill({ json: guardsPayload })
      if (uid === 'edge-dep') return route.fulfill({ json: edgePayload })
      return route.continue()
    })
    await page.route('**/api/v1/device?*', (route) => {
      const id = new URL(route.request().url()).searchParams.get('id')
      if (id === 'GPU-over-0' || id === 'GPU-verify-1') {
        return route.fulfill({ json: {
          uuid: id, nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', type: 'A100-80GB',
          mode: 'hami-core', health: true, vgpuUsed: 5, vgpuTotal: 10, coreUsed: 100, coreTotal: 100,
          memoryUsed: id === 'GPU-over-0' ? 98304 : 32768, memoryTotal: 81920,
        } })
      }
      return route.continue()
    })
    await page.route(workloadListPattern, (route) => {
      const devId = new URL(route.request().url()).searchParams.get('device_id')
      const item = makeContainerRecord({
        name: 'app', appName: 'edge-dep-0', podUid: 'e-0', namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
        vendor: 'NVIDIA', type: 'A100-80GB', deviceIds: [devId], allocatedCores: 20, allocatedMem: 16384,
        owner: edgePayload.summary.owner,
        devices: [{ id: devId, allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
      })
      return devId === 'GPU-over-0'
        ? route.fulfill({ json: { items: [item], total: 120 } })
        : fulfillWorkloadFixture(route, { items: [item] })
    })

    // 1. Locate member auto-expands collapsed group (>4 pods) and selects guards-sts-4.
    await page.goto(`${target}${basePath}workloads/guards-sts`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-root').click()
    const inspector = page.locator('.workload-inspector')
    await inspector.locator('.inspector-recovery-strip').getByRole('button', { name: 'Locate member' }).click()
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()

    // 2. Members table Restarts button jumps back to Topology and selects that Pod.
    await inspector.locator('.inspector-close').click()
    await inspector.waitFor({ state: 'detached' })
    assert.equal(await page.locator('.topology-pod.is-selected').count(), 0)
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').getByRole('button', { name: '3 restarts' }).click()
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()

    // 3. Switching from truncated card (120 holders) to non-truncated card via Root Verify button clears stale truncation notice.
    await page.goto(`${target}${basePath}workloads/edge-dep`, { waitUntil: 'domcontentloaded' })
    await page.locator('.gpu-card', { hasText: 'GPU-over-0' }).click()
    await inspector.locator('.device-split__summary .is-warning').waitFor()
    assert.match(await inspector.locator('.device-split__summary').textContent(), /120/)
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-legend__btn', { hasText: 'Verify' }).click()
    await inspector.locator('.device-split__summary').waitFor()
    assert.doesNotMatch(await inspector.locator('.device-split__summary').textContent(), /120|truncated/i)
  })
})

test('compact topology renders bilingual 40/41 vs 41/41 counts, NodeLost dual counts, and narrow pod suffixes', async() => {
  const target = await suite.getTarget()
  const makeCompactPods = (readyCount, total = 41) => Array.from({ length: total }, (_, idx) => makePod({
    podUid: `compact-pod-${idx}`, name: `compact-worker-${idx}`, namespace: 'prod', ready: idx < readyCount,
    containers: [makeContainer({ allocatedMem: 1024, allocatedCores: 10, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] })],
  }))
  const compactPayload = (readyCount) => {
    const pods = makeCompactPods(readyCount, 41)
    return makeWorkloadDetail({
      uid: `compact-${readyCount}`, name: 'compact-train', kind: 'StatefulSet', namespace: 'prod',
      status: readyCount === 41 ? 'success' : 'waiting', pods,
      cards: [makeCard({ deviceId: 'GPU-0', memoryMib: '41984', podUids: pods.map((p) => p.podUid) })],
    })
  }
  const nodeLostPods = [
    ...makeCompactPods(39, 39),
    makePod({
      podUid: 'compact-pod-39', name: 'compact-worker-39', namespace: 'prod', nodeName: 'node-lost', nodeUid: 'n2',
      ready: true, status: 'unknown',
      containers: [makeContainer({ status: 'unknown', allocatedMem: 1024, allocatedCores: 10, devices: [{ id: 'GPU-1', allocatedMem: 1024 }] })],
    }),
    makePod({
      podUid: 'compact-pod-40', name: 'compact-worker-40', namespace: 'prod', ready: false,
      containers: [makeContainer({ allocatedMem: 1024, allocatedCores: 10, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] })],
    }),
  ]
  const nodeLostCompactPayload = makeWorkloadDetail({
    uid: 'compact-nodelost', kind: 'StatefulSet', namespace: 'prod', status: 'degraded', pods: nodeLostPods,
    cards: [makeCard({ deviceId: 'GPU-0', memoryMib: '40960', podUids: nodeLostPods.filter((p) => p.nodeUid === 'n1').map((p) => p.podUid) })],
  })
  const suffixPodA = 'my-very-long-inference-deployment-7f8d9c4b6-b6jp5'
  const suffixPodB = 'my-very-long-inference-deployment-7f8d9c4b6-lzqdf'
  const narrowSuffixPayload = makeWorkloadDetail({
    uid: 'kserve-infer', namespace: 'serving',
    groups: [{ key: 'rs', kind: 'replicaset', name: 'kserve-infer-7f8d9c4b6', podUids: ['p-a', 'p-b'], pendingPods: 0, abnormalPods: 0 }],
    pods: [
      makePod({ podUid: 'p-a', name: suffixPodA, namespace: 'serving', containers: [makeContainer({ name: 'vllm', allocatedMem: 4096, allocatedCores: 25, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] })] }),
      makePod({ podUid: 'p-b', name: suffixPodB, namespace: 'serving', containers: [makeContainer({ name: 'vllm', allocatedMem: 4096, allocatedCores: 25, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] })] }),
    ],
    cards: [makeCard({ deviceId: 'GPU-0', memoryMib: '8192', podUids: ['p-a', 'p-b'] })],
  })

  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const payloads = {
      'compact-40': compactPayload(40),
      'compact-41': compactPayload(41),
      'compact-nodelost': nodeLostCompactPayload,
      'kserve-infer': narrowSuffixPayload,
    }
    await page.route('**/api/v1/workloads/*', (route) => {
      const uid = new URL(route.request().url()).pathname.split('/').at(-1)
      return payloads[uid] ? route.fulfill({ json: payloads[uid] }) : route.continue()
    })
    const setLang = async(lang) => {
      await page.getByRole('button', { name: lang === 'zh-CN' ? '中文' : 'English', exact: true }).click()
      await page.locator(`html[lang="${lang}"]`).waitFor()
    }

    // F04: 40/41 distinguishes unready in EN & ZH.
    await page.goto(`${target}${basePath}workloads/compact-40`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-group__compact').waitFor()
    assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '40/41')
    assert.match((await page.locator('.topology-group__compact').textContent()).trim(), /1 member unready/)
    assert.doesNotMatch((await page.locator('.topology-group__compact').textContent()).trim(), /All ready/)
    await setLang('zh-CN')
    assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '40/41')
    assert.match((await page.locator('.topology-group__compact').textContent()).trim(), /1 个成员未就绪/)
    assert.doesNotMatch((await page.locator('.topology-group__compact').textContent()).trim(), /全部就绪/)

    // F04: 41/41 shows All ready in ZH & EN.
    await page.goto(`${target}${basePath}workloads/compact-41`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-group__compact').waitFor()
    assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '41/41')
    assert.equal(await page.locator('.topology-group__compact .is-unready').count(), 0)
    assert.match((await page.locator('.topology-group__compact').textContent()).trim(), /全部就绪/)
    await setLang('en')
    assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '41/41')
    assert.match((await page.locator('.topology-group__compact').textContent()).trim(), /All ready/)

    // NodeLost shows both abnormal and unready counts.
    await page.goto(`${target}${basePath}workloads/compact-nodelost`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-group__compact').waitFor()
    const nodeLostEn = (await page.locator('.topology-group__compact').textContent()).trim()
    assert.match(nodeLostEn, /1 member abnormal/)
    assert.match(nodeLostEn, /1 member unready/)

    // Narrow pod suffix preserves tailVisible and accessible name.
    await page.goto(`${target}${basePath}workloads/kserve-infer`, { waitUntil: 'domcontentloaded' })
    for (const [podName, expectedTail] of [[suffixPodA, '-b6jp5'], [suffixPodB, '-lzqdf']]) {
      const podBtn = page.getByRole('button', { name: new RegExp(podName) })
      await podBtn.waitFor()
      const nameEl = podBtn.locator('.topology-pod__name')
      assert.equal((await nameEl.textContent()).trim(), podName)
      assert.equal(await nameEl.getAttribute('title'), `${podName} (node-1)`)
      assert.equal(await podBtn.locator('[title]').count(), 1)
      const tailMetrics = await podBtn.evaluate((btn) => {
        const nameBox = btn.querySelector('.topology-pod__name').getBoundingClientRect()
        const tail = btn.querySelector('.topology-pod__name-tail')
        const tailBox = tail.getBoundingClientRect()
        return {
          tailText: tail.textContent,
          tailVisible: tail.scrollWidth <= tail.clientWidth + 1 && tailBox.right <= nameBox.right + 1,
        }
      })
      assert.equal(tailMetrics.tailText, expectedTail)
      assert.equal(tailMetrics.tailVisible, true)
    }
  })
})

test('workload detail handles duplicate-ID nodeUid forwarding, single-fetch redirectUid, Back clearing, dimming, drawer close, and FilterPopover IME', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    await page.clock.install({ time: new Date('2026-12-05T10:25:00Z') })
    let oldRsCalls = 0
    let ptjCalls = 0
    let dropSelectedPod = false

    const redirectDetailPayload = makeRedirectWorkloadDetail({ name: 'qwen-dup' })
    const multiCardPayload = makeWorkloadDetail({
      uid: 'ptj-multi', name: 'qwen-multi', kind: 'PyTorchJob', namespace: 'ml-prod',
      pods: [
        makePod({ podUid: 'pod-m1', name: 'qwen-multi-0', namespace: 'ml-prod', nodeName: 'node-1', nodeUid: 'uid-n1', containers: [makeContainer({ name: 'trainer', devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] })] }),
        makePod({ podUid: 'pod-m2', name: 'qwen-multi-1', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2', containers: [makeContainer({ name: 'trainer', devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] })] }),
      ],
      cards: [
        makeCard({ deviceId: 'GPU-dup', nodeUid: 'uid-n1', nodeName: 'node-1', vendor: 'Ascend', model: 'Ascend-910B2', mode: 'template', memoryTotalMib: '65536', podUids: ['pod-m1'] }),
        makeCard({ deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2', mode: 'template', memoryTotalMib: '65536', podUids: ['pod-m2'] }),
      ],
    })
    const makeDetailA = () => makeWorkloadDetail({
      uid: 'dep-a', name: 'svc-a', namespace: 'prod',
      groups: [{ key: 'rs-a', kind: 'revision', name: 'rs-a', newest: true, podUids: dropSelectedPod ? ['pod-keep'] : ['pod-keep', 'pod-drop'] }],
      pods: [
        makePod({ podUid: 'pod-keep', name: 'svc-a-keep', namespace: 'prod', containers: [makeContainer({ name: 'app', devices: [{ id: 'GPU-a0', allocatedMem: 8192 }] })] }),
        ...(dropSelectedPod ? [] : [makePod({ podUid: 'pod-drop', name: 'svc-a-drop', namespace: 'prod', containers: [makeContainer({ name: 'app', allocationState: 'unrequested' })] })]),
      ],
      cards: [makeCard({ deviceId: 'GPU-a0', model: 'A100', otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: true, podUids: ['pod-keep'] })],
    })
    const pendingScheduling = {
      uid: 'pod-b-pend',
      name: 'svc-b-pend-0',
      namespace: 'prod',
      stage: 'unschedulable',
      schedulerName: 'hami-scheduler',
      reasonCodes: ['CardInsufficientMemory'],
    }
    const detailB = makeWorkloadDetail({
      uid: 'dep-b', name: 'svc-b', namespace: 'prod', status: 'pending', createTime: '2026-12-05T10:00:00Z',
      summary: { scheduling: pendingScheduling },
      groups: [{ key: 'rs-b', kind: 'revision', name: 'rs-b', newest: true, podUids: ['pod-b-pend'], pendingPods: 1 }],
      pods: [makePod({
        podUid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', status: 'pending', createTime: '2026-12-05T10:00:00Z',
        scheduling: pendingScheduling,
        containers: [makeContainer({ name: 'trainer', status: 'pending', allocationState: 'requested_unobserved' })],
      })],
    })

    await page.route('**/api/v1/nodes', (route) => route.fulfill({
      json: { list: [makeNode({ name: 'node-1', uid: 'uid-n1', ip: '10.0.0.1' }), makeNode({ name: 'node-2', uid: 'uid-n2', ip: '10.0.0.2' })] },
    }))
    await page.route('**/api/v1/devices', (route) => route.fulfill({
      json: {
        list: [
          { uuid: 'GPU-dup', nodeName: 'node-1', nodeUid: 'uid-n1', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
          { uuid: 'GPU-dup', nodeName: 'node-2', nodeUid: 'uid-n2', type: 'Ascend-910B2', vendor: 'Ascend', health: true },
        ],
      },
    }))
    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: makeWorkloadListResponse([
        workloadGroupFixture({ uid: 'old-rs-uid', name: 'qwen-dup', namespace: 'ml-prod', nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }] }),
      ], { namespaceCounts: { prod: 1, staging: 1 }, deviceCounts: { 'GPU-dup': 1 } }),
    }))
    await page.route('**/api/v1/workloads/*', (route) => {
      const uid = new URL(route.request().url()).pathname.split('/').at(-1)
      if (uid === 'old-rs-uid') { oldRsCalls += 1; return route.fulfill({ json: redirectDetailPayload }) }
      if (uid === 'ptj-1') { ptjCalls += 1; return route.fulfill({ json: { ...redirectDetailPayload, redirectUid: '' } }) }
      if (uid === 'ptj-multi') return route.fulfill({ json: multiCardPayload })
      if (uid === 'dep-a') return route.fulfill({ json: makeDetailA() })
      if (uid === 'dep-b') return route.fulfill({ json: detailB })
      return route.continue()
    })
    await page.route('**/api/v1/scheduling/pods/prod/svc-b-pend-0*', (route) => route.fulfill({
      json: {
        pod: { uid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', stage: 'unschedulable', schedulerName: 'hami-scheduler', condition: { status: 'False', reason: 'Unschedulable', message: 'Insufficient nvidia.com/gpu' } },
        eventStatus: 'empty', events: [], eventsIncomplete: false,
      },
    }))

    // F02: Ambiguous duplicate-ID waits for /nodes + /devices and proves both options loaded before asserting nodeUid omission.
    const nodesReply = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/api/v1/nodes'))
    const devicesReply = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith('/api/v1/devices'))
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup`, { waitUntil: 'domcontentloaded' })
    await Promise.all([nodesReply, devicesReply])
    const ambiguousLink = page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' })
    await ambiguousLink.waitFor()
    await page.locator('.workload-filters .filter-popover-trigger').click()
    const dupPopover = page.locator('[role="dialog"].filter-popover')
    await dupPopover.waitFor({ state: 'visible' })
    await dupPopover.locator('.filter-rail-item', { hasText: 'Accelerator' }).click()
    await dupPopover.getByRole('option', { name: /GPU-dup.*node-1/ }).waitFor()
    await dupPopover.getByRole('option', { name: /GPU-dup.*node-2/ }).waitFor()
    const ambiguousHref = await ambiguousLink.getAttribute('href')
    assert.match(ambiguousHref, /deviceId=GPU-dup/)
    assert.doesNotMatch(ambiguousHref, /nodeUid=/)

    // PR #400: IME Enter inside FilterPopover must NOT select option; regular Enter must.
    await dupPopover.locator('.filter-rail-item', { hasText: 'Namespace' }).click()
    const searchInput = dupPopover.locator('.filter-popover__search-input')
    await searchInput.fill('stag')
    await searchInput.evaluate((el) => {
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }))
      const legacyEvent = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
      Object.defineProperty(legacyEvent, 'keyCode', { value: 229 })
      el.dispatchEvent(legacyEvent)
    })
    assert.equal(new URL(page.url()).searchParams.get('namespace'), null, 'IME Enter must not select filter option')
    await searchInput.press('Enter')
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'staging')
    await page.keyboard.press('Escape')

    // F01 + F02: Filtered click forwards nodeUid and redirects old-rs-uid -> ptj-1 with single fetch; Refresh hits canonical ptj-1; Back+revisit redirects cleanly.
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup&nodeName=node-2`, { waitUntil: 'domcontentloaded' })
    const qwenLink = page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' })
    await qwenLink.waitFor()
    await waitUntil(async() => /nodeUid=uid-n2/.test((await qwenLink.getAttribute('href')) || ''))
    await qwenLink.click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1') && url.searchParams.get('deviceId') === 'GPU-dup' && url.searchParams.get('nodeUid') === 'uid-n2')
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    await settleTimerWindow(page)
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(oldRsCalls, 1)
    assert.equal(ptjCalls, 0)

    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(() => ptjCalls === 1)
    await settleTimerWindow(page)
    assert.equal(ptjCalls, 1)

    await page.goBack({ waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads'))
    await page.goto(`${target}${basePath}workloads/old-rs-uid?deviceId=GPU-dup&nodeUid=uid-n2`, { waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    await settleTimerWindow(page)
    assert.equal(oldRsCalls, 2)
    assert.equal(ptjCalls, 1)

    // F01: Unfiltered old-UID deep link redirects to canonical ptj-1 without firing a duplicate canonical GET.
    await page.goto(`${target}${basePath}workloads/old-rs-uid`, { waitUntil: 'domcontentloaded' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1') && !url.searchParams.has('deviceId'))
    await page.locator('.topology-canvas').waitFor()
    await settleTimerWindow(page)
    assert.equal(oldRsCalls, 3)
    assert.equal(ptjCalls, 1)

    // Same mounted WorkloadDetail instance clears selection on Back.
    await page.goto(`${target}${basePath}workloads/ptj-multi?deviceId=GPU-dup`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-canvas').waitFor()
    await page.evaluate(async() => {
      window.__sameWorkloadDetailInstance = 'ptj-multi-spa'
      const app = document.querySelector('#app')?.__vue_app__
      await app?.config.globalProperties.$router.push('/workloads/ptj-multi?deviceId=GPU-dup&nodeUid=uid-n2')
    })
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.locator('.topology-node-box', { hasText: 'node-2' }).locator('.gpu-card.is-selected').count(), 1)
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-multi') && !url.searchParams.has('nodeUid'))
    await page.locator('.topology-canvas .gpu-card').first().waitFor({ state: 'visible' })
    await page.locator('.workload-inspector').waitFor({ state: 'detached' })
    assert.equal(await page.evaluate(() => window.__sameWorkloadDetailInstance), 'ptj-multi-spa')
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 0)

    // PR #400: Refresh removing selected Pod clears dimming; SPA Back from dep-b closes SchedulingDrawer.
    await page.goto(`${target}${basePath}workloads/dep-a`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).click()
    await page.locator('.workload-inspector').waitFor()
    assert.ok(await page.locator('.topology-canvas .is-dimmed').count() > 0)
    dropSelectedPod = true
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await page.locator('.topology-pod', { hasText: 'svc-a-keep' }).waitFor({ state: 'visible' })
    await waitUntil(async() => await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).count() === 0)
    assert.equal(await page.locator('.topology-canvas .is-dimmed').count(), 0)
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    await page.evaluate(() => document.querySelector('#app')?.__vue_app__?.config?.globalProperties?.$router?.push('/workloads/dep-b'))
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-b'))

    // F08: Verify scheduling reason and wait duration are forwarded across WorkloadDetail header, WorkloadMembersTable, and Pod Inspector.
    const assertPendingTooltip = async(scope) => {
      const btn = scope.getByRole('button', { name: 'View workload status details' })
      const ownDescription = await btn.evaluate((el) => {
        const id = el.getAttribute('aria-describedby')
        return id ? (document.getElementById(id)?.textContent ?? '') : ''
      })
      assert.match(ownDescription, /Insufficient allocatable GPU memory/)
      assert.match(ownDescription, /Waiting for 25m/)
      assert.doesNotMatch(ownDescription, /No scheduling feedback is available yet/)
      await btn.focus()
      const visibleTips = page.locator('.t-tooltip .t-popup__content:visible')
      await visibleTips.first().waitFor({ state: 'visible' })
      assert.equal(await visibleTips.count(), 1)
      const tipText = await visibleTips.first().innerText()
      assert.match(tipText, /Insufficient allocatable GPU memory/)
      assert.match(tipText, /Waiting for 25m/)
      assert.doesNotMatch(tipText, /No scheduling feedback is available yet/)
      await page.keyboard.press('Escape')
      await waitUntil(async() => await visibleTips.count() === 0)
    }
    await page.locator('.workload-group-status').waitFor()
    await assertPendingTooltip(page.locator('.workload-group-status'))
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    const memberRow = page.locator('.workload-members-table tbody tr', { hasText: /svc-b-pend-0/ })
    await memberRow.waitFor()
    await assertPendingTooltip(memberRow)
    await page.getByRole('button', { name: 'Topology', exact: true }).click()

    await page.locator('.topology-pod', { hasText: 'svc-b-pend-0' }).click()
    await assertPendingTooltip(page.locator('.workload-inspector .inspector-head__top .workload-status[data-workload-status="pending"]'))
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const drawer = page.getByRole('dialog')
    await drawer.waitFor({ state: 'visible' })
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-a'))
    await drawer.waitFor({ state: 'hidden' })
    await page.locator('.topology-pod', { hasText: 'svc-a-keep' }).waitFor({ state: 'visible' })
  })
})

test('FilterPopover traps focus, scrolls long lists on Tab, and preserves focus across rapid reopen', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const manyNamespaces = Array.from({ length: 18 }, (_, i) => `ns-${String(i + 1).padStart(2, '0')}`)
    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: makeWorkloadListResponse(
        manyNamespaces.slice(0, 10).map((ns, i) => workloadGroupFixture({ uid: `uid-${i}`, name: `app-${i}`, namespace: ns, memoryMib: '8192', computeCores: 50, nodes: [{ uid: 'node-1', name: 'gpu-node-01' }] })),
        { total: manyNamespaces.length, statusCounts: { all: manyNamespaces.length, success: manyNamespaces.length }, namespaceCounts: Object.fromEntries(manyNamespaces.map((ns) => [ns, 1])) },
      ),
    }))
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-table tbody tr').first().waitFor()
    const trigger = page.locator('.workload-filters .filter-popover-trigger')
    await trigger.focus()
    await page.keyboard.press('Enter')
    const dialog = page.locator('[role="dialog"].filter-popover')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => page.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))))

    const totalFocusables = await dialog.locator('button:not([disabled]), input:not([disabled])').count()
    let scrolledCount = 0
    for (let step = 0; step < totalFocusables + 2; step += 1) {
      await page.keyboard.press('Tab')
      const state = await page.evaluate(() => {
        const active = document.activeElement
        const dlg = document.querySelector('[role="dialog"].filter-popover')
        const list = document.querySelector('.filter-popover__options')
        const inside = Boolean(dlg?.contains(active))
        if (!active || !list || active.getAttribute('role') !== 'option') return { inside, isOption: false }
        const itemRect = active.getBoundingClientRect()
        const listRect = list.getBoundingClientRect()
        return {
          inside,
          isOption: true,
          scrollTop: list.scrollTop,
          visible: itemRect.top >= listRect.top - 1 && itemRect.bottom <= listRect.bottom + 1,
        }
      })
      assert.equal(state.inside, true, `Tab step ${step} escaped FilterPopover dialog`)
      if (state.isOption) {
        assert.equal(state.visible, true, `Tab step ${step} option must be scrolled into view`)
        if (state.scrollTop > 0) scrolledCount += 1
      }
    }
    assert.ok(scrolledCount > 0, 'Expected overflowing option list to scroll while Tabbing through 18 namespaces')
    await page.keyboard.press('Shift+Tab')
    assert.equal(await page.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement))), true)

    await page.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    assert.equal(await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger'))), true)

    await page.keyboard.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => page.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))))
    await page.keyboard.press('ArrowDown')
    await page.keyboard.press('ArrowDown')
    await page.keyboard.press('Enter')
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'ns-01')

    for (const gapMs of [0, 150]) {
      await page.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      if (gapMs > 0) await delay(gapMs)
      await page.keyboard.press('Enter')
      await dialog.waitFor({ state: 'visible' })
      await delay(260)
      assert.equal(await page.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))), true, `gapMs=${gapMs}: search input must hold focus after quick reopen`)
      await page.keyboard.press('ArrowDown')
      assert.ok(await page.evaluate(() => document.activeElement?.getAttribute('aria-activedescendant')))
    }
    await page.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
  })
})

test('heterogeneous container detail guards in-flight/404/wrong-node/409 links, rapid reopen, and narrow layout', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const hcuId = '38f99b2a-1832-5d4c-aac1-8d6198fbe279'
    const migId = 'GPU-781e12ad-6cd5-529a-b977-fb6f0617301f'
    const migNodeUid = 'fec7cf6b-dea1-4fd7-9fcb-0edbed919b54'
    const dupId = 'GPU-dup-container'
    const wrongNodeId = 'HCU-other-node-200'
    const delayedNodeUid = 'uid-node-lag'
    const delayedNodeName = 'node-watch-lag'

    const migPlusHcu = makeContainerRecord({
      name: 'worker-0', appName: 'mig-plus-hcu', podUid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab', namespace: 'lab-l0',
      nodeName: 'nvidia-a100-mig-bad-000', nodeUid: migNodeUid, type: 'NVIDIA', vendor: '',
      allocatedCores: 34, allocatedMem: 14336, allocationShape: '', deviceIds: [hcuId, migId],
      images: ['registry.k8s.io/pause:3.10'], createTime: '2026-10-26T00:47:22+08:00',
      devices: [
        { id: hcuId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
        { id: migId, type: 'NVIDIA', allocatedCores: 14, allocatedCoresKnown: true, allocatedMem: 10240, allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1 },
      ],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'mig-plus-hcu', uid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab' },
    })
    const delayedNodeContainer = makeContainerRecord({
      name: 'worker-0', appName: 'lagging-node-pod', podUid: 'pod-node-lag', namespace: 'lab-l0',
      nodeName: delayedNodeName, nodeUid: '', type: 'NVIDIA', vendor: '',
      allocatedCores: 70, allocatedMem: 12288, allocationShape: '', deviceIds: [dupId, wrongNodeId],
      images: ['registry.k8s.io/pause:3.10'], createTime: '2026-10-26T00:47:22+08:00',
      devices: [
        { id: dupId, type: 'NVIDIA', allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft', template: '' },
        { id: wrongNodeId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
      ],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'lagging-node-pod', uid: 'pod-node-lag' },
    })

    const gateDeviceLookup = createGate()
    const gateLagNodes = createGate()
    const dupContainerQueries = []
    await page.route('**/api/v1/nodes', async(route) => {
      await gateLagNodes.promise
      return route.fulfill({ json: { list: [{ uid: delayedNodeUid, name: delayedNodeName, ip: '10.0.0.9' }], total: 1 } })
    })
    await page.route('**/api/v1/containers/*/*', (route) => {
      const pathname = new URL(route.request().url()).pathname
      if (pathname.includes(migPlusHcu.podUid)) return route.fulfill({ json: migPlusHcu })
      if (pathname.includes(delayedNodeContainer.podUid)) return route.fulfill({ json: delayedNodeContainer })
      return route.continue()
    })
    await page.route('**/api/v1/devices', (route) => route.fulfill({
      json: { list: [{ uuid: migId, nodeUid: migNodeUid, nodeName: 'nvidia-a100-mig-bad-000', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true }] },
    }))
    await page.route('**/api/v1/device?*', async(route) => {
      const params = new URL(route.request().url()).searchParams
      const id = params.get('id')
      const nodeUid = params.get('node_uid') || ''
      if (id === migId || (id === hcuId && nodeUid === migNodeUid)) await gateDeviceLookup.promise
      if (id === migId) {
        return route.fulfill({ json: {
          uuid: migId, nodeUid: migNodeUid, nodeName: 'nvidia-a100-mig-bad-000', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA',
          mode: 'mig', health: false, vgpuUsed: 1, vgpuTotal: 7, coreUsed: 14, coreTotal: 100, coreUsedKnown: true, memoryUsed: 10240, memoryTotal: 81920,
          migProfiles: [{ name: '1g.10gb', memoryMb: 10240, sliceCount: 1, core: 14, placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
        } })
      }
      if (id === hcuId && nodeUid === migNodeUid) {
        return route.fulfill({ status: 404, json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'not found' } })
      }
      if (id === wrongNodeId) {
        if (!nodeUid) {
          return route.fulfill({ json: {
            uuid: wrongNodeId, nodeUid: 'uid-other-node', nodeName: 'other-node', type: 'HCU-WRONG-NODE', vendor: 'HCU',
            mode: '', health: true, vgpuUsed: 1, vgpuTotal: 4, coreUsed: 20, coreTotal: 100, coreUsedKnown: true, memoryUsed: 4096, memoryTotal: 65536,
          } })
        }
        return route.fulfill({ status: 404, json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'not found' } })
      }
      if (id === dupId) {
        if (!nodeUid) return route.fulfill({ status: 409, json: { code: 409, reason: 'AMBIGUOUS_DEVICE_ID', message: 'ambiguous' } })
        if (nodeUid === delayedNodeUid) {
          return route.fulfill({ json: {
            uuid: dupId, nodeUid: delayedNodeUid, nodeName: delayedNodeName, type: 'NVIDIA-H100-80GB', vendor: 'NVIDIA',
            mode: 'hami-core', health: true, vgpuUsed: 1, vgpuTotal: 4, coreUsed: 50, coreTotal: 100, coreUsedKnown: true, memoryUsed: 8192, memoryTotal: 81920,
          } })
        }
      }
      return route.continue()
    })
    await page.route('**/api/v1/containers?*', (route) => {
      const params = new URL(route.request().url()).searchParams
      const deviceId = params.get('device_id')
      const nodeUid = params.get('node_uid')
      const nodeName = params.get('node_name')
      if (deviceId === hcuId && nodeUid === migNodeUid) return fulfillWorkloadFixture(route, { items: [], total: 0 })
      if (deviceId === migId && nodeUid === migNodeUid) return fulfillWorkloadFixture(route, { items: [{ ...migPlusHcu, vendor: 'NVIDIA', devices: [migPlusHcu.devices[1]], deviceIds: [migId] }], total: 1 })
      if (deviceId === dupId) {
        dupContainerQueries.push({ nodeUid: nodeUid || '', nodeName: nodeName || '' })
        return fulfillWorkloadFixture(route, { items: [{ ...delayedNodeContainer, nodeUid: delayedNodeUid }], total: 1 })
      }
      if (deviceId === wrongNodeId) return fulfillWorkloadFixture(route, { items: [], total: 0 })
      return route.continue()
    })

    try {
      await page.goto(`${target}${basePath}workloads/${migPlusHcu.podUid}/containers/${migPlusHcu.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

      // In-flight lookups keep both DeviceSplit and Related GPU popup as plain text.
      assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] a.device-split__uuid').count(), 0)
      assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] span.device-split__uuid--plain').count(), 2)
      const trigger = page.locator('.gpu-eye-trigger')
      await trigger.focus()
      await page.keyboard.press('Enter')
      const popup = page.locator('.relative-gpu-tooltip-content')
      await popup.waitFor({ state: 'visible' })
      assert.equal(await popup.locator('a.node-link-container').count(), 0)
      assert.equal(await popup.locator('span.node-link-container--plain').count(), 2)

      // Release lookups: registered MIG upgrades to RouterLink while 404 HCU stays plain text.
      gateDeviceLookup.release()
      const migLink = popup.locator('a.node-link-container').first()
      await migLink.waitFor({ state: 'visible' })
      assert.equal(await popup.locator('a.node-link-container').count(), 1)
      assert.equal(await popup.locator('span.node-link-container--plain', { hasText: hcuId }).count(), 1)
      assert.equal(await migLink.getAttribute('href'), `${basePath}accelerators/${migId}?nodeUid=${migNodeUid}`)

      // Rapid Esc -> 0ms Space and 100ms Enter reopen stay visible and keyboard-navigable.
      for (const [gapMs, key] of [[0, 'Space'], [100, 'Enter']]) {
        await page.keyboard.press('Escape')
        await popup.waitFor({ state: 'detached' })
        assert.equal(await trigger.evaluate((el) => el === document.activeElement), true)
        if (gapMs > 0) await delay(gapMs)
        await page.keyboard.press(key)
        await popup.waitFor({ state: 'visible' })
        await delay(250)
        assert.equal(await popup.isVisible(), true)
        await page.keyboard.press('Tab')
        assert.equal(await migLink.evaluate((el) => el === document.activeElement), true)
      }
      await page.keyboard.press('Escape')
      await popup.waitFor({ state: 'detached' })

      // Split & Occupancy keeps 404 HCU as plain text with current container fallback and MIG as link.
      const splits = page.locator('.workload-split .device-split[aria-busy="false"]')
      await waitUntil(async() => (await splits.count()) === 2)
      const hcuSplit = splits.filter({ hasText: hcuId })
      assert.equal(await hcuSplit.locator('a.device-split__uuid').count(), 0)
      assert.equal(await hcuSplit.locator('.split-row.is-current').count(), 1)
      assert.equal(await splits.filter({ hasText: migId }).locator('a.device-split__uuid').count(), 1)

      // 720px expanded and 390px collapsed wrap Basic Info and Resource Overview without overlap/clipping.
      const assertOverviewCardsReadable = async(label) => {
        const check = await page.evaluate(() => {
          const hasOverlap = (elements) => {
            const rects = elements.map((el) => el.getBoundingClientRect())
            for (let i = 0; i < rects.length; i += 1) {
              for (let j = i + 1; j < rects.length; j += 1) {
                const a = rects[i]; const b = rects[j]
                if (a.left < b.right - 1 && a.right > b.left + 1 && a.top < b.bottom - 1 && a.bottom > b.top + 1) return true
              }
            }
            return false
          }
          const basicCards = Array.from(document.querySelectorAll('.basic-info-cards .basic-info-card'))
          const resourceCards = Array.from(document.querySelectorAll('.workload-overview .row-card'))
          const memCard = resourceCards[2]
          const memRect = memCard.getBoundingClientRect()
          return {
            basicOverlaps: hasOverlap(basicCards),
            overlaps: hasOverlap(resourceCards),
            titleClippedRight: memCard.querySelector('.row-card-title').getBoundingClientRect().right > memRect.right + 1,
            cardOverflow: memCard.scrollWidth > memCard.clientWidth + 1,
          }
        })
        assert.equal(check.basicOverlaps || check.overlaps || check.titleClippedRight || check.cardOverflow, false, `${label}: ${JSON.stringify(check)}`)
      }
      await page.setViewportSize({ width: 720, height: 800 })
      await waitForSidebar(page)
      await assertOverviewCardsReadable('EN 720px expanded')
      await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
      await page.setViewportSize({ width: 390, height: 800 })
      await waitForSidebar(page)
      await assertOverviewCardsReadable('EN 390px collapsed')

      // Navigate via Space -> Tab -> Enter to real ready accelerator detail page.
      await page.setViewportSize({ width: 1280, height: 800 })
      await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
      await waitForSidebar(page)
      await trigger.focus()
      await page.keyboard.press('Space')
      await popup.waitFor({ state: 'visible' })
      await page.keyboard.press('Tab')
      await page.keyboard.press('Enter')
      await page.waitForURL((url) => url.pathname === `${basePath}accelerators/${migId}` && url.searchParams.get('nodeUid') === migNodeUid)
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

      // Missing nodeUid fallback: wrong-node 200 rejected as missing; 409 recovers once /api/v1/nodes populates nodeUid.
      await page.goto(`${target}${basePath}workloads/${delayedNodeContainer.podUid}/containers/${delayedNodeContainer.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      await waitUntil(() => dupContainerQueries.some((q) => !q.nodeUid && q.nodeName === delayedNodeName))
      const wrongNodeSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: wrongNodeId })
      await wrongNodeSplit.waitFor()
      await wrongNodeSplit.locator('.split-row.is-current').waitFor({ state: 'visible' })
      assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0)
      assert.doesNotMatch(await wrongNodeSplit.textContent(), /64 GiB|HCU-WRONG-NODE/)
      gateLagNodes.release()
      const resolvedDupSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: dupId })
      await waitUntil(async() => (await resolvedDupSplit.locator('.split-row.is-current').count()) === 1)
      assert.ok(dupContainerQueries.some((q) => q.nodeUid === delayedNodeUid && !q.nodeName))
      assert.equal(await resolvedDupSplit.locator(`a.device-split__uuid[href="${basePath}accelerators/${dupId}?nodeUid=${delayedNodeUid}"]`).count(), 1)
      assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0)
    } finally {
      gateDeviceLookup.release()
      gateLagNodes.release()
    }
  })
})

test('workload detail keeps unknown whole-card memory as -- across placement and members while enforcing single active co-tenancy tooltip', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'zh-CN', viewport: { width: 1280, height: 900 } }, async(page) => {
    const unknownWholeDetail = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'mx-train', uid: 'wl-mx-1' },
        namespace: 'train',
        status: 'success',
        pods: 3,
        readyPods: 3,
        allocated: { hasAllocation: true, cardCount: 3, vgpuCount: 3, computeCores: 200, coresKnown: true, memoryMib: '0' },
        nodes: [
          { uid: 'node-uid-0', name: 'mx-node-0' },
          { uid: 'node-uid-1', name: 'mx-node-1' },
          { uid: 'node-uid-2', name: 'soft-node-2' },
        ],
      },
      pods: [
        {
          podUid: 'mx-train-0', name: 'mx-train-0', namespace: 'train', nodeName: 'mx-node-0', nodeUid: 'node-uid-0', ready: true, status: 'success',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 100, coresKnown: true },
          containers: [{
            name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
            devices: [{ id: 'mx-node-0-metax-0', type: 'MetaX', allocatedCores: 100, allocatedCoresKnown: true, allocationShape: 'whole' }],
            allocatedCores: 100, allocatedCoresKnown: true,
          }],
        },
        {
          podUid: 'mx-train-1', name: 'mx-train-1', namespace: 'train', nodeName: 'mx-node-1', nodeUid: 'node-uid-1', ready: true, status: 'success',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 100, coresKnown: true },
          containers: [{
            name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
            devices: [{ id: 'mx-node-1-metax-0', type: 'MetaX', allocatedCores: 100, allocatedCoresKnown: true, allocationShape: 'whole' }],
            allocatedCores: 100, allocatedCoresKnown: true,
          }],
        },
        {
          podUid: 'soft-zero-2', name: 'soft-zero-2', namespace: 'train', nodeName: 'soft-node-2', nodeUid: 'node-uid-2', ready: true, status: 'success',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 0, coresKnown: true, memoryMib: '0' },
          containers: [{
            name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
            devices: [{ id: 'soft-node-2-gpu-0', type: 'NVIDIA', allocatedCores: 0, allocatedCoresKnown: true, allocatedMem: 0, allocationShape: 'soft' }],
            allocatedCores: 0, allocatedCoresKnown: true, allocatedMem: 0,
          }],
        },
      ],
      cards: [
        { deviceId: 'mx-node-0-metax-0', nodeUid: 'node-uid-0', nodeName: 'mx-node-0', vendor: 'Metax', model: 'MetaX', podUids: ['mx-train-0'], otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: false },
        { deviceId: 'mx-node-1-metax-0', nodeUid: 'node-uid-1', nodeName: 'mx-node-1', vendor: 'Metax', model: 'MetaX', podUids: ['mx-train-1'], otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: false },
        { deviceId: 'soft-node-2-gpu-0', nodeUid: 'node-uid-2', nodeName: 'soft-node-2', vendor: 'NVIDIA', model: 'NVIDIA-A100', podUids: ['soft-zero-2'], memoryMib: '0', cardMemoryMib: '0', memoryTotalMib: '81920', otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: true },
      ],
      groups: [{ key: 'all', kind: 'all', podUids: ['mx-train-0', 'mx-train-1', 'soft-zero-2'] }],
    }

    const sharedCoTenancyDetail = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'shared-app', uid: 'wl-shared-1' },
        namespace: 'train',
        status: 'success',
        pods: 1,
        readyPods: 1,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'node-shared-0', name: 'gpu-shared-0' }],
      },
      pods: [{
        podUid: 'shared-app-0', name: 'shared-app-0', namespace: 'train', nodeName: 'gpu-shared-0', nodeUid: 'node-shared-0', ready: true, status: 'success',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'serve', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
          devices: [{ id: 'GPU-shared-0', type: 'NVIDIA', allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 16384, allocationShape: 'soft' }],
          allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 16384,
        }],
      }],
      cards: [{
        deviceId: 'GPU-shared-0', nodeUid: 'node-shared-0', nodeName: 'gpu-shared-0', vendor: 'NVIDIA', model: 'NVIDIA-A100',
        podUids: ['shared-app-0'], memoryMib: '16384', cardMemoryMib: '32768', memoryTotalMib: '81920',
        otherWorkloadCount: 1, otherWorkloadCountComplete: false, cardMemoryComplete: false,
      }],
      groups: [{ key: 'all', kind: 'all', podUids: ['shared-app-0'] }],
    }

    await page.route('**/api/v1/workloads/wl-mx-1*', (route) => route.fulfill({ json: unknownWholeDetail }))
    await page.route('**/api/v1/workloads/wl-shared-1*', (route) => route.fulfill({ json: sharedCoTenancyDetail }))
    await page.route('**/api/v1/device?*', (route) => route.fulfill({
      json: {
        uuid: 'GPU-shared-0', nodeUid: 'node-shared-0', nodeName: 'gpu-shared-0', type: 'NVIDIA-A100', vendor: 'NVIDIA',
        mode: 'hami-core', health: true, vgpuUsed: 2, vgpuTotal: 10, coreUsed: 50, coreTotal: 100, coreUsedKnown: true, memoryUsed: 32768, memoryTotal: 81920,
      },
    }))
    await page.route('**/api/v1/containers?*', (route) => fulfillWorkloadFixture(route, { items: [], total: 0 }))

    // 1. Multi-node native whole-card unknown memory shows -- in Placement and Members while keeping real soft 0 GiB.
    await page.goto(`${target}${basePath}workloads/wl-mx-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-root').click()
    const placementRows = page.locator('.inspector-panel--nodes .inspector-node')
    await placementRows.first().waitFor()
    const placementMemory = await placementRows.evaluateAll((rows) => rows.map((row) => ({
      name: row.querySelector('.inspector-node__link, .inspector-node__name')?.textContent?.trim(),
      memory: row.querySelector('.inspector-node__memory')?.textContent?.trim(),
    })))
    assert.deepEqual(placementMemory, [
      { name: 'mx-node-0', memory: '--' },
      { name: 'mx-node-1', memory: '--' },
      { name: 'soft-node-2', memory: '0 GiB' },
    ])

    await page.getByRole('button', { name: '成员', exact: true }).click()
    const memberRows = page.locator('.workload-members-table tbody tr')
    await memberRows.first().waitFor()
    const memberPills = await memberRows.evaluateAll((rows) => rows.map((row) => ({
      name: row.querySelector('td')?.textContent?.trim(),
      segments: Array.from(row.querySelectorAll('.task-gpu-cell-info > span')).map((el) => el.textContent.trim()),
      title: row.querySelector('.task-gpu-cell')?.getAttribute('title') || '',
    })))
    assert.deepEqual(memberPills.map((m) => [m.name, m.segments]), [
      ['mx-train-0', ['1', '1', '--']],
      ['mx-train-1', ['1', '1', '--']],
      ['soft-zero-2', ['1', '0', '0 GiB']],
    ])
    assert.doesNotMatch(memberPills[0].title, /0 GiB/)
    assert.doesNotMatch(memberPills[1].title, /0 GiB/)
    assert.match(memberPills[2].title, /0 GiB/)

    // 2. Shared co-tenancy bar focus + legend hover (and reverse) keeps one visible tooltip, preserves focus/Enter card select, and closes on Escape.
    const visiblePopupCount = () => page.locator('.t-popup__content:visible').count()
    await page.goto(`${target}${basePath}workloads/wl-shared-1`, { waitUntil: 'domcontentloaded' })
    await page.locator('.topology-root').click()
    const sharedBar = page.locator('.inspector-bar__seg--shared').first()
    const sharedLegend = page.locator('.inspector-legend__btn').first()
    await sharedBar.waitFor()
    await sharedBar.focus()
    const coTenancyPopup = page.locator('.t-popup__content:visible', { hasText: /分配明细不完整，可能还有其他共享负载/ }).first()
    await coTenancyPopup.waitFor()
    const barTipBox = await coTenancyPopup.boundingBox()
    assert.equal(await visiblePopupCount(), 1)
    await sharedLegend.hover()
    await waitUntil(async() => {
      const box = await coTenancyPopup.boundingBox()
      return Boolean(box && barTipBox && box.y > barTipBox.y + 8)
    }, 'Hovering shared legend did not move the active tooltip away from the bar')
    assert.equal(await visiblePopupCount(), 1)
    assert.equal(await sharedBar.evaluate((el) => el === document.activeElement), true)
    await page.keyboard.press('Escape')
    await waitUntil(async() => (await visiblePopupCount()) === 0)
    await page.mouse.move(4, 4)

    // Reverse: focus legend then hover bar -> 1 tooltip -> Enter selects GPU card.
    await sharedLegend.focus()
    await coTenancyPopup.waitFor()
    const legendTipBox = await coTenancyPopup.boundingBox()
    await sharedBar.hover()
    await waitUntil(async() => {
      const box = await coTenancyPopup.boundingBox()
      return Boolean(box && legendTipBox && box.y < legendTipBox.y - 8) && (await visiblePopupCount()) === 1
    }, 'Hovering shared bar did not replace the legend tooltip cleanly')
    assert.equal(await visiblePopupCount(), 1)
    assert.equal(await sharedLegend.evaluate((el) => el === document.activeElement), true)
    await page.keyboard.press('Enter')
    await page.locator('.inspector-head__uuid', { hasText: 'GPU-shared-0' }).waitFor()
    await waitUntil(async() => (await visiblePopupCount()) === 0)
  })
})

test('workload detail renders unconfirmed allocations as unknown instead of zero or no accelerator', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'zh', viewport: { width: 1280, height: 900 } }, async(page) => {
    const unconfirmedDetail = {
      summary: {
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'unconfirmed-only', uid: 'pod-unc-1' },
        namespace: 'unc',
        status: 'success',
        pods: 1,
        readyPods: 1,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: false, hasUnconfirmed: true, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [{ uid: 'n1-uid', name: 'n1' }],
      },
      groups: [{ key: 'all', kind: 'all', name: 'all', podUids: ['pod-unc-1'], pendingPods: 0, abnormalPods: 0 }],
      pods: [
        {
          podUid: 'pod-unc-1',
          name: 'unconfirmed-only',
          namespace: 'unc',
          nodeName: 'n1',
          nodeUid: 'n1-uid',
          ready: true,
          pending: false,
          status: 'success',
          allocated: { hasAllocation: false, hasUnconfirmed: true, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            { name: 'app', kind: 'regular', image: 'nvcr.io/demo:1', status: 'success', allocationState: 'requested_unobserved', detailSupported: false },
          ],
        },
      ],
      cards: [],
    }

    await page.route('**/api/v1/workloads/pod-unc-1*', (route) => route.fulfill({ json: unconfirmedDetail }))
    await page.goto(`${target}${basePath}workloads/pod-unc-1`, { waitUntil: 'domcontentloaded' })
    const rootSummary = page.locator('.topology-root__summary dd')
    await rootSummary.first().waitFor()
    assert.deepEqual(await rootSummary.allInnerTexts(), ['--', '--', '--'])
    assert.equal((await page.locator('.topology-empty').innerText()).trim(), '分配未确认')

    await page.getByRole('button', { name: '成员', exact: true }).click()
    const memberRow = page.locator('.workload-members-table tbody tr').first()
    await memberRow.waitFor()
    const memberText = await memberRow.innerText()
    assert.match(memberText, /分配未确认/)
    assert.doesNotMatch(memberText, /不占卡/)
  })
})
