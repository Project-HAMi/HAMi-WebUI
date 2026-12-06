import assert from 'node:assert/strict'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createBrowserSuite } from './support/harness.mjs'
import {
  basePath,
  fulfillWorkloadFixture,
  mockLocalSearchLists,
  waitUntil,
  workloadGroupFixture,
  workloadGroupListPattern,
  workloadListPattern,
} from './support/helpers.mjs'

const suite = createBrowserSuite()

test('workload group detail renders topology, spec-complete pod inspector without 404s or fake trends, members view, and redirects', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {
    let trendCalls = 0
    await page.route('**/api/v1/telemetry/trends*', (route) => {
      trendCalls += 1
      return route.continue()
    })

    const detailPayload = {
      summary: {
        owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-train', uid: 'ptj-1' },
        namespace: 'ml-prod',
        status: 'degraded',
        pods: 2,
        readyPods: 1,
        pendingPods: 0,
        abnormalPods: 1,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        nodes: [{ uid: 'n1', name: 'gpu-node-1' }],
        representativePodUid: 'pod-abn',
        representativeContainer: 'log-sidecar',
        createTime: '',
      },
      redirectUid: 'ptj-1',
      groups: [
        { key: 'role:worker', kind: 'role', name: 'worker', newest: false, podUids: ['pod-ok', 'pod-abn'], pendingPods: 0, abnormalPods: 1 },
      ],
      pods: [
        {
          podUid: 'pod-ok',
          name: 'qwen-train-worker-0',
          namespace: 'ml-prod',
          nodeName: 'gpu-node-1',
          nodeUid: 'n1',
          ready: true,
          pending: false,
          status: 'success',
          representativeContainer: 'trainer',
          createTime: '2026-04-01T08:00:00Z',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
          containers: [
            {
              name: 'init-weights', kind: 'init', status: 'closed', allocationState: 'released', detailSupported: false,
              allocatedMem: 0, devices: [],
            },
            {
              name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true,
              allocatedMem: 8192, allocatedCores: 50, allocatedCoresKnown: true,
              devices: [{ id: 'GPU-12345678-1234-1234-1234-1234567890ab', allocatedMem: 8192, allocatedCores: 50 }],
            },
            {
              name: 'metrics-agent', kind: 'sidecar', status: 'success', allocationState: 'unrequested', detailSupported: false,
              allocatedMem: 0, devices: [],
            },
          ],
        },
        {
          podUid: 'pod-abn',
          name: 'qwen-train-worker-1',
          namespace: 'ml-prod',
          nodeName: 'gpu-node-1',
          nodeUid: 'n1',
          ready: false,
          pending: false,
          status: 'error',
          statusDetail: { reason: 'CrashLoopBackOff' },
          representativeContainer: 'log-sidecar',
          createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'log-sidecar', kind: 'sidecar', status: 'error', statusDetail: { reason: 'CrashLoopBackOff' },
              allocationState: 'unrequested', detailSupported: false, devices: [],
            },
          ],
        },
      ],
      cards: [
        {
          deviceId: 'GPU-12345678-1234-1234-1234-1234567890ab', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
          mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '16384',
          podUids: ['pod-ok'],
        },
      ],
    }

    await page.route('**/api/v1/workloads/old-rs-uid*', (route) => route.fulfill({ json: detailPayload }))
    await page.route('**/api/v1/workloads/ptj-1*', (route) => route.fulfill({ json: { ...detailPayload, redirectUid: '' } }))

    await page.goto(`${target}${basePath}workloads/old-rs-uid`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.topology-canvas').waitFor()
    // Inspector stays hidden until a node is selected.
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Select running Pod: GPU container + released init visible; healthy CPU sidecar collapsed until toggled; only detailSupported links.
    await page.locator('.topology-pod', { hasText: 'qwen-train-worker-0' }).click()
    const inspector = page.locator('.workload-inspector')
    await inspector.waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'trainer' }).count(), 1)
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'init-weights' }).count(), 0)
    assert.equal(await inspector.locator('.inspector-row', { hasText: 'init-weights' }).count(), 1)
    assert.equal(await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).count(), 0)
    await inspector.getByRole('button', { name: /Show 1 CPU container/ }).click()
    await inspector.locator('.inspector-row', { hasText: 'metrics-agent' }).waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'metrics-agent' }).count(), 0)

    // Select workload root and click "Locate issue": switches to abnormal Pod with explicit diagnosis strip and no 404 link for CPU sidecar.
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-issue').getByRole('button', { name: 'Locate issue', exact: true }).click()
    await inspector.locator('.inspector-abnormal-strip').waitFor()
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /log-sidecar/)
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /CrashLoopBackOff/)
    assert.equal(await inspector.locator('.inspector-abnormal-strip a').count(), 0)
    await inspector.locator('.inspector-row', { hasText: 'log-sidecar' }).waitFor()
    assert.equal(await inspector.locator('a.inspector-row', { hasText: 'log-sidecar' }).count(), 0)
    // CPU-only scheduled Pod inspector retains its node link in header actions.
    assert.equal(await inspector.locator('.inspector-head__actions a').count(), 1)
    assert.match(await inspector.locator('.inspector-head__actions').textContent(), /gpu-node-1/)

    // Select GPU card inside dashed Node box: full 40-char UUID renders without ellipsis or tooltip when untruncated,
    // uses single-line tooltip when overflowing in a narrow card, Card Inspector omits redundant node link (retained on node box), and zero trend fan-out fires.
    assert.equal(await page.locator('.topology-node-box').count(), 1)
    assert.match(await page.locator('.topology-node-box a.topology-node-box__link').textContent(), /gpu-node-1/)
    await page.setViewportSize({ width: 1440, height: 900 })
    await delay(50)
    const gpuCard = page.locator('.gpu-card', { hasText: 'A100-80GB' })
    const gpuCardId = gpuCard.locator('.gpu-card__id .ellipsis-text')
    const fullGpuUuid = 'GPU-12345678-1234-1234-1234-1234567890ab'
    assert.equal((await gpuCardId.textContent()).trim(), fullGpuUuid)
    assert.equal((await gpuCardId.textContent()).includes('…'), false)
    assert.equal(await gpuCardId.evaluate((el) => el.scrollWidth <= el.clientWidth), true, '40-char GPU UUID must fit without overflow at 1440x900')
    await gpuCardId.hover()
    await delay(380)
    assert.equal(await page.locator('[role="tooltip"].vgpu-long-text-tooltip').count(), 0)
    await page.mouse.move(0, 0)

    await gpuCard.evaluate((el) => { el.style.width = '180px' })
    await delay(50)
    await gpuCardId.hover()
    const cardTooltip = page.locator('[role="tooltip"].vgpu-long-text-tooltip.vgpu-single-line-tooltip').filter({ hasText: fullGpuUuid }).last()
    await cardTooltip.waitFor({ state: 'visible' })
    assert.equal(await cardTooltip.evaluate((el) => getComputedStyle(el).whiteSpace), 'nowrap')
    await page.mouse.move(0, 0)
    await gpuCard.evaluate((el) => { el.style.width = '' })
    await page.setViewportSize({ width: 1440, height: 1000 })

    await gpuCard.click()
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal(await inspector.locator('.inspector-head__actions a').count(), 1)
    assert.doesNotMatch(await inspector.locator('.inspector-head__actions').textContent(), /gpu-node-1/)
    assert.match(await inspector.locator('.inspector-head__actions a').textContent(), /GPU details/)
    assert.equal((await inspector.locator('.inspector-head__uuid').textContent()).trim(), fullGpuUuid)
    assert.equal(trendCalls, 0, 'Workload detail inspector must not fire telemetry trend requests')

    // Navigating to a workload with ?deviceId=&nodeUid= (e.g. from DeviceSplit peer link) auto-selects that GPU card and can still close cleanly.
    await page.goto(`${target}${basePath}workloads/ptj-1?deviceId=${fullGpuUuid}&nodeUid=n1`, { waitUntil: 'networkidle' })
    await inspector.locator('.inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    await inspector.getByRole('button', { name: 'Close details', exact: true }).click()
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Switch to Members tab: unsupported pod shows plain text (zero 404) and empty createTime shows "--".
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').waitFor()
    assert.equal(await page.locator('.workload-members-table a[href$="/workloads/pod-ok/containers/trainer"]').count(), 1)
    assert.equal(await page.locator('.workload-members-table a[href*="/pod-abn/"]').count(), 0)
    assert.equal(await page.locator('.workload-members-table').getByText('NaN').count(), 0)
  })
})

test('workload detail enforces pending phase peak, excludes non-running restarts, and distinguishes cardMemoryComplete from co-tenancy', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    const pendingInitPeakPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-init-peak', uid: 'pending-init-peak' },
        namespace: 'training', status: 'pending', pods: 2, readyPods: 0, pendingPods: 2, abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [], createTime: '',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-sc-first', 'pod-init-first'], pendingPods: 2, abnormalPods: 0 }],
      pods: [
        {
          podUid: 'pod-sc-first', name: 'pending-sc-first', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'gpu-sidecar', kind: 'sidecar', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '2048', unit: 'MiB' }] },
            },
            {
              name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '8192', unit: 'MiB' }] },
            },
            {
              name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false,
            },
          ],
        },
        {
          podUid: 'pod-init-first', name: 'pending-init-first', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '8192', unit: 'MiB' }] },
            },
            {
              name: 'gpu-sidecar', kind: 'sidecar', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'count', value: '1' }, { kind: 'memory', value: '2048', unit: 'MiB' }] },
            },
            {
              name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false,
            },
          ],
        },
      ],
      cards: [],
    }

    const pendingRawPeakPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-raw-peak', uid: 'pending-raw-peak' },
        namespace: 'training', status: 'pending', pods: 3, readyPods: 0, pendingPods: 3, abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [], createTime: '',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-raw-peak', 'pod-raw-qty', 'pod-raw-sum'], pendingPods: 3, abnormalPods: 0 }],
      pods: [
        {
          podUid: 'pod-raw-peak', name: 'pending-raw-peak-0', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'amd.com/gpu', value: '8' }] },
            },
            {
              name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'amd.com/gpu', value: '1' }] },
            },
          ],
        },
        {
          podUid: 'pod-raw-qty', name: 'pending-raw-qty', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'init-prep', kind: 'init', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '1Gi' }] },
            },
            {
              name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '8Gi' }] },
            },
          ],
        },
        {
          podUid: 'pod-raw-sum', name: 'pending-raw-sum', namespace: 'training',
          ready: false, pending: true, status: 'pending', representativeContainer: 'trainer', createTime: '',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '2Gi' }] },
            },
            {
              name: 'helper', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
              request: { resources: [{ kind: 'raw', name: 'example.com/gpu-memory', value: '8Gi' }] },
            },
          ],
        },
      ],
      cards: [],
    }

    const closedJobPayload = {
      summary: {
        owner: { apiVersion: 'batch/v1', kind: 'Job', name: 'closed-job-restarted', uid: 'closed-job-restarted' },
        namespace: 'batch', status: 'closed', pods: 1, readyPods: 0, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-closed-0'], pendingPods: 0, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-closed-0', name: 'closed-job-restarted-0', namespace: 'batch', nodeName: 'gpu-node-1', nodeUid: 'n1',
        ready: false, pending: false, status: 'closed', representativeContainer: 'runner', createTime: '2026-12-03T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{
          name: 'runner', kind: 'regular', status: 'closed', allocationState: 'released', detailSupported: false, devices: [],
          statusDetail: { containerState: 'Terminated', reason: 'Completed', restartCount: 2, lastTerminationReason: 'Error', lastExitCode: 1 },
        }],
      }],
      cards: [],
    }

    const nonRunningRestartPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'non-running-restarts', uid: 'non-running-restarts' },
        namespace: 'lab', status: 'waiting', pods: 3, readyPods: 0, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T10:30:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-wait-0', 'pod-term-0', 'pod-ctr-wait'], pendingPods: 0, abnormalPods: 0 }],
      pods: [
        {
          podUid: 'pod-wait-0', name: 'non-running-wait-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
          ready: false, pending: false, status: 'waiting', representativeContainer: 'worker', createTime: '2026-12-03T10:30:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{
            name: 'worker', kind: 'regular', status: 'waiting', allocationState: 'unrequested', detailSupported: false, devices: [],
            statusDetail: { containerState: 'Waiting', reason: 'PodInitializing', restartCount: 2 },
          }],
        },
        {
          podUid: 'pod-term-0', name: 'non-running-term-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
          ready: false, pending: false, status: 'terminating', representativeContainer: 'worker', createTime: '2026-12-03T10:31:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{
            name: 'worker', kind: 'regular', status: 'terminating', allocationState: 'unrequested', detailSupported: false, devices: [],
            statusDetail: { containerState: 'Running', restartCount: 3 },
          }],
        },
        {
          podUid: 'pod-ctr-wait', name: 'non-running-ctr-wait', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
          ready: false, pending: false, status: 'success', representativeContainer: 'worker', createTime: '2026-12-03T10:32:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{
            name: 'worker', kind: 'regular', status: 'waiting', allocationState: 'unrequested', detailSupported: false, devices: [],
            statusDetail: { containerState: 'Waiting', reason: 'CreateContainerConfigError', restartCount: 1 },
          }],
        },
      ],
      cards: [],
    }

    const incompleteFreePayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'incomplete-free', uid: 'incomplete-free' },
        namespace: 'lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'n1', name: 'gpu-node-1' }], createTime: '2026-12-03T11:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-inc-0'], pendingPods: 0, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-inc-0', name: 'incomplete-free-0', namespace: 'lab', nodeName: 'gpu-node-1', nodeUid: 'n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'worker', createTime: '2026-12-03T11:00:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: false,
          allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true,
          devices: [{ id: 'GPU-inc-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
        }],
      }],
      cards: [{
        deviceId: 'GPU-inc-0', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
        cardMemoryComplete: false, otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['pod-inc-0'],
      }],
    }

    const rbacCoTenancyPayload = {
      ...incompleteFreePayload,
      summary: {
        ...incompleteFreePayload.summary,
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'rbac-cotenancy', uid: 'rbac-cotenancy' },
      },
      cards: [{
        deviceId: 'GPU-inc-0', nodeUid: 'n1', nodeName: 'gpu-node-1', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
        cardMemoryComplete: true, otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['pod-inc-0'],
      }],
    }

    await page.route('**/api/v1/workloads/pending-init-peak*', (route) => route.fulfill({ json: pendingInitPeakPayload }))
    await page.route('**/api/v1/workloads/pending-raw-peak*', (route) => route.fulfill({ json: pendingRawPeakPayload }))
    await page.route('**/api/v1/workloads/closed-job-restarted*', (route) => route.fulfill({ json: closedJobPayload }))
    await page.route('**/api/v1/workloads/non-running-restarts*', (route) => route.fulfill({ json: nonRunningRestartPayload }))
    await page.route('**/api/v1/workloads/incomplete-free*', (route) => route.fulfill({ json: incompleteFreePayload }))
    await page.route('**/api/v1/workloads/rbac-cotenancy*', (route) => route.fulfill({ json: rbacCoTenancyPayload }))

    // 1. Declaration-order phase peak: [sidecar, init, regular] => 2 cards, 10 GiB vs [init, sidecar, regular] => 1 card, 8 GiB, and raw per-resource peak.
    await page.goto(`${target}${basePath}workloads/pending-init-peak`, { waitUntil: 'networkidle' })
    const scFirstText = await page.locator('.topology-pod', { hasText: 'pending-sc-first' }).locator('.topology-pod__resource').textContent()
    assert.match(scFirstText, /2 cards/)
    assert.match(scFirstText, /10 GiB/)
    const initFirstText = await page.locator('.topology-pod', { hasText: 'pending-init-first' }).locator('.topology-pod__resource').textContent()
    assert.match(initFirstText, /1 card/)
    assert.match(initFirstText, /8 GiB/)
    assert.doesNotMatch(initFirstText, /2 cards|10 GiB/)
    await page.locator('.topology-root').click()
    const inspector = page.locator('.workload-inspector')
    const alertChipsText = await inspector.locator('.inspector-alert__chips').textContent()
    assert.match(alertChipsText, /3 cards/)
    assert.match(alertChipsText, /18 GiB/)

    await page.goto(`${target}${basePath}workloads/pending-raw-peak`, { waitUntil: 'networkidle' })
    const rawPodText = await page.locator('.topology-pod', { hasText: 'pending-raw-peak-0' }).locator('.topology-pod__resource').textContent()
    assert.match(rawPodText, /amd\.com\/gpu: 8/)
    assert.doesNotMatch(rawPodText, /amd\.com\/gpu: [19]\b/)
    const rawQtyText = await page.locator('.topology-pod', { hasText: 'pending-raw-qty' }).locator('.topology-pod__resource').textContent()
    assert.match(rawQtyText, /example\.com\/gpu-memory: 8Gi/)
    assert.doesNotMatch(rawQtyText, /1Gi|9Gi/)
    const rawSumText = await page.locator('.topology-pod', { hasText: 'pending-raw-sum' }).locator('.topology-pod__resource').textContent()
    assert.match(rawSumText, /example\.com\/gpu-memory: 10Gi/)
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-issue').waitFor()
    assert.match(await inspector.locator('.inspector-issue').textContent(), /3 members pending/)

    // 2. Closed Job/Pod and Waiting/Terminating/non-running restarted Pods suppress running-restarted recovery strips.
    await page.goto(`${target}${basePath}workloads/closed-job-restarted`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    assert.doesNotMatch(await inspector.textContent(), /running members? restarted/i)
    await page.locator('.topology-pod', { hasText: 'closed-job-restarted-0' }).click()
    await inspector.locator('.inspector-row', { hasText: 'runner' }).waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    assert.doesNotMatch(await inspector.textContent(), /Running container restarted/)

    await page.goto(`${target}${basePath}workloads/non-running-restarts`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.waitFor()
    assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    for (const podName of ['non-running-wait-0', 'non-running-term-0', 'non-running-ctr-wait']) {
      await page.locator('.topology-pod', { hasText: podName }).click()
      await inspector.locator('.inspector-row', { hasText: 'worker' }).waitFor()
      assert.equal(await inspector.locator('.inspector-recovery-strip').count(), 0)
    }

    // 3. cardMemoryComplete === false && otherWorkloadCountComplete === false shows 'Other / unattributed', '≥32 GiB / 80 GiB', 'Free ≤ 48 GiB', and GpuCard '≥';
    //    cardMemoryComplete === true && otherWorkloadCountComplete === false shows 'Other / unattributed', '32 GiB / 80 GiB', exact 'Free 48 GiB', and GpuCard without '≥'.
    await page.goto(`${target}${basePath}workloads/incomplete-free`, { waitUntil: 'networkidle' })
    const incGpuCard = page.locator('.gpu-card', { hasText: 'GPU-inc-0' })
    await incGpuCard.waitFor()
    assert.equal((await incGpuCard.locator('.gpu-card__whole').textContent()).trim(), '≥32 GiB / 80 GiB')
    assert.match(await incGpuCard.locator('.gpu-card__usage').getAttribute('title'), /≥32 GiB \/ 80 GiB/)
    assert.match(await incGpuCard.getAttribute('aria-label'), /≥32 GiB \/ 80 GiB/)
    await page.locator('.topology-root').click()
    const incOther = inspector.locator('.inspector-legend__item', { hasText: 'Other / unattributed' })
    await incOther.waitFor()
    assert.match(await incOther.textContent(), /16 GiB/)
    assert.match(await inspector.locator('.inspector-meter__total').first().textContent(), /≥32 GiB \/ 80 GiB/)
    const freeItem = inspector.locator('.inspector-legend__item', { hasText: 'Free' })
    assert.match(await freeItem.textContent(), /≤ 48 GiB/)

    await page.goto(`${target}${basePath}workloads/rbac-cotenancy`, { waitUntil: 'networkidle' })
    const exactGpuCard = page.locator('.gpu-card', { hasText: 'GPU-inc-0' })
    await exactGpuCard.waitFor()
    assert.equal((await exactGpuCard.locator('.gpu-card__whole').textContent()).trim(), '32 GiB / 80 GiB')
    const exactCardTitle = await exactGpuCard.locator('.gpu-card__usage').getAttribute('title')
    assert.match(exactCardTitle, /32 GiB \/ 80 GiB/)
    assert.doesNotMatch(exactCardTitle, /≥/)
    const exactCardAria = await exactGpuCard.getAttribute('aria-label')
    assert.match(exactCardAria, /32 GiB \/ 80 GiB/)
    assert.doesNotMatch(exactCardAria, /≥/)
    await page.locator('.topology-root').click()
    const otherUnattributed = inspector.locator('.inspector-legend__item', { hasText: 'Other / unattributed' })
    await otherUnattributed.waitFor()
    assert.match(await otherUnattributed.textContent(), /16 GiB/)
    assert.equal((await inspector.locator('.inspector-meter__total').first().textContent()).trim(), '32 GiB / 80 GiB')
    const exactFree = inspector.locator('.inspector-legend__item', { hasText: 'Free' })
    assert.match(await exactFree.textContent(), /48 GiB/)
    assert.doesNotMatch(await exactFree.textContent(), /≤/)
  })
})

test('workload detail surfaces allocation shape, co-tenancy promotion, missing capacity, silent sidecar OOM restarts, and requested_unobserved requests', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    const migProfiles = [
      { name: '1g.10gb', memoryMb: 10240, sliceCount: 1, core: 14, placements: [0, 1, 2, 3, 4, 5, 6].map((start) => ({ start, size: 1 })) },
      { name: '3g.40gb', memoryMb: 40960, sliceCount: 4, core: 42, placements: [{ start: 0, size: 4 }, { start: 4, size: 4 }] },
    ]
    const eightMixedIds = Array.from({ length: 8 }, (_, idx) => `GPU-mix-${idx}`)
    const mixedPayload = {
      summary: {
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'eight-mixed', uid: 'eight-mixed' },
        namespace: 'training',
        status: 'success',
        pods: 1,
        readyPods: 1,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 8, vgpuCount: 8, computeCores: 714, coresKnown: true, memoryMib: '583680' },
        nodes: [{ uid: 'n-mix', name: 'node-mix' }],
        createTime: '2026-12-03T12:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['eight-mixed'] }],
      pods: [{
        podUid: 'eight-mixed', name: 'eight-mixed', namespace: 'training', nodeName: 'node-mix', nodeUid: 'n-mix',
        ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
        createTime: '2026-12-03T12:00:00Z',
        allocated: { hasAllocation: true, cardCount: 8, vgpuCount: 8, computeCores: 714, coresKnown: true, memoryMib: '583680' },
        containers: [{
          name: 'trainer', kind: 'regular', status: 'success', image: 'nvcr.io/nvidia/pytorch:24.09',
          allocationState: 'allocated', detailSupported: true, allocatedMem: 583680, allocatedCores: 714, allocatedCoresKnown: true,
          devices: eightMixedIds.map((id, idx) => (idx === 7
            ? { id, type: 'A100-80GB', allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1, allocatedMem: 10240, allocatedCores: 14, allocatedCoresKnown: true }
            : { id, type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 81920, allocatedCores: 100, allocatedCoresKnown: true }
          )),
        }],
      }],
      cards: eightMixedIds.map((deviceId, idx) => ({
        deviceId, nodeUid: 'n-mix', nodeName: 'node-mix', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: idx === 7 ? 'mig' : 'hami-core',
        memoryMib: idx === 7 ? '10240' : '81920', memoryTotalMib: '81920', cardMemoryMib: idx === 7 ? '10240' : '81920',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['eight-mixed'],
      })),
    }

    const guardsPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'guards-sts', uid: 'guards-sts' },
        namespace: 'lab',
        status: 'success',
        pods: 5,
        readyPods: 5,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 2, computeCores: 150, coresKnown: true, memoryMib: '81920' },
        nodes: [
          { uid: 'n-ascend', name: 'ascend-node-1' },
          { uid: 'n-hygon', name: 'hygon-node-1' },
          { uid: 'n-cpu', name: 'cpu-node-1' },
        ],
        createTime: '2026-12-03T15:00:00Z',
      },
      groups: [{
        key: 'all', kind: 'all', name: '',
        // Place restarted pod at index 4 (> GROUP_POD_LIMIT=4) to verify collapsed-group auto-expand!
        podUids: ['g-0', 'g-1', 'g-2', 'g-3', 'g-restarted'],
      }],
      pods: [
        {
          podUid: 'g-0', name: 'guards-sts-0', namespace: 'lab', nodeName: 'ascend-node-1', nodeUid: 'n-ascend',
          ready: true, pending: false, status: 'success', representativeContainer: 'train',
          createTime: '2026-12-03T15:00:00Z',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 100, coresKnown: true, memoryMib: '65536' },
          containers: [{
            name: 'train', kind: 'regular', status: 'success', image: 'mindspore:2.3',
            allocationState: 'allocated', detailSupported: true, allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true,
            devices: [{ id: 'NPU-1', type: 'Ascend 910B2', allocationShape: 'whole', allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true }],
          }],
        },
        {
          podUid: 'g-1', name: 'guards-sts-1', namespace: 'lab', nodeName: 'hygon-node-1', nodeUid: 'n-hygon',
          ready: true, pending: false, status: 'success', representativeContainer: 'worker',
          createTime: '2026-12-03T15:01:00Z',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
          containers: [{
            name: 'worker', kind: 'regular', status: 'success', image: 'dcu:1.0',
            allocationState: 'allocated', detailSupported: true, allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true,
            devices: [{ id: 'DCU-0', type: 'DCU', allocationShape: '', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
          }],
        },
        ...['g-2', 'g-3'].map((uid, i) => ({
          podUid: uid, name: `guards-sts-${i + 2}`, namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu',
          ready: true, pending: false, status: 'success', representativeContainer: 'leader',
          createTime: '2026-12-03T15:02:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{ name: 'leader', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
        })),
        {
          podUid: 'g-restarted', name: 'guards-sts-4', namespace: 'lab', nodeName: 'cpu-node-1', nodeUid: 'n-cpu',
          ready: true, pending: false, status: 'success', statusDetail: null,
          representativeContainer: 'leader', createTime: '2026-12-03T15:03:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            { name: 'leader', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] },
            {
              name: 'envoy', kind: 'sidecar', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [],
              statusDetail: { containerState: 'Running', ready: true, restartCount: 3, lastTerminationReason: 'OOMKilled', lastExitCode: 137 },
            },
          ],
        },
      ],
      cards: [
        {
          deviceId: 'NPU-1', nodeUid: 'n-ascend', nodeName: 'ascend-node-1', vendor: 'Ascend', model: 'Ascend 910B2',
          mode: 'template', memoryMib: '65536', memoryTotalMib: '65536', cardMemoryMib: '65536',
          otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['g-0'],
        },
        {
          deviceId: 'DCU-0', nodeUid: 'n-hygon', nodeName: 'hygon-node-1', vendor: 'Hygon', model: 'DCU',
          mode: '', memoryMib: '16384', memoryTotalMib: '0', cardMemoryMib: '16384',
          otherWorkloadCount: 0, otherWorkloadCountComplete: false, podUids: ['g-1'],
        },
      ],
    }

    const mtPayload = {
      summary: {
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'mt-slice-gap', uid: 'mt-slice-gap' },
        namespace: 'mthreads-lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [{ uid: 'n-mt', name: 'mthreads-node-1' }], createTime: '2026-12-03T14:20:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['mt-slice-gap'] }],
      pods: [{
        podUid: 'mt-slice-gap', name: 'mt-slice-gap', namespace: 'mthreads-lab', nodeName: 'mthreads-node-1', nodeUid: 'n-mt',
        ready: true, pending: false, status: 'success', representativeContainer: 'musa-worker',
        createTime: '2026-12-03T14:20:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        containers: [{
          name: 'musa-worker', kind: 'regular', status: 'success', image: 'torch-musa:2.2',
          allocationState: 'requested_unobserved', detailSupported: false, devices: [],
          request: {
            resources: [
              { kind: 'count', value: '1' },
              { kind: 'memory_percentage', value: '50', unit: '%' },
              { kind: 'raw', name: 'mthreads.com/vgpu', value: '1' },
            ],
          },
        }],
      }],
      cards: [],
    }

    // 4. Edge-case payload: over-allocation card, verify co-tenancy clickable, >4 own pods on one card,
    //    truncated split resetting on card switch, CrashLoopBackOff OOMKilled cgroup note, and split GPU/CPU English spacing.
    const edgePods = Array.from({ length: 5 }, (_, i) => ({
      podUid: `e-${i}`, name: `edge-dep-${i}`, namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
      ready: i !== 0, pending: false, status: i === 0 ? 'error' : 'success',
      representativeContainer: 'app', createTime: '2026-12-03T16:00:00Z',
      ...(i === 0 ? {
        statusDetail: {
          containerState: 'Waiting', reason: 'CrashLoopBackOff', restartCount: 4,
          lastTerminationReason: 'OOMKilled', lastExitCode: 137,
        },
      } : {}),
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 20, coresKnown: true, memoryMib: '16384' },
      containers: [{
        name: 'app', kind: 'regular', status: i === 0 ? 'error' : 'success', image: 'vllm:1.0',
        ...(i === 0 ? {
          statusDetail: {
            containerState: 'Waiting', reason: 'CrashLoopBackOff', restartCount: 4,
            lastTerminationReason: 'OOMKilled', lastExitCode: 137,
          },
        } : {}),
        allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true,
        devices: [{ id: 'GPU-over-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
      }],
    }))
    const edgePayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'edge-dep', uid: 'edge-dep' },
        namespace: 'lab', status: 'degraded', pods: 7, readyPods: 6, pendingPods: 0, abnormalPods: 1,
        allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 6, computeCores: 120, coresKnown: true, memoryMib: '98304' },
        nodes: [
          { uid: 'n-edge-a', name: 'gpu-node-a' },
          { uid: 'n-edge-cpu', name: 'cpu-node-b' },
          { uid: 'n-edge-cpu-2', name: 'cpu-node-c' },
        ],
        createTime: '2026-12-03T16:00:00Z',
      },
      groups: [{
        key: 'all', kind: 'all', name: '',
        podUids: [...edgePods.map((p) => p.podUid), 'e-cpu', 'e-cpu-2'],
        pendingPods: 0, abnormalPods: 1,
      }],
      pods: [
        ...edgePods,
        {
          podUid: 'e-cpu', name: 'edge-dep-cpu', namespace: 'lab', nodeName: 'cpu-node-b', nodeUid: 'n-edge-cpu',
          ready: true, pending: false, status: 'success', representativeContainer: 'router',
          createTime: '2026-12-03T16:00:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{ name: 'router', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
        },
        {
          podUid: 'e-cpu-2', name: 'edge-dep-cpu-2', namespace: 'lab', nodeName: 'cpu-node-c', nodeUid: 'n-edge-cpu-2',
          ready: true, pending: false, status: 'success', representativeContainer: 'router',
          createTime: '2026-12-03T16:00:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{ name: 'router', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false, devices: [] }],
        },
      ],
      cards: [
        {
          deviceId: 'GPU-over-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
          mode: 'hami-core', memoryMib: '81920', memoryTotalMib: '81920', cardMemoryMib: '98304',
          otherWorkloadCount: 1, otherWorkloadCountComplete: true, podUids: edgePods.map((p) => p.podUid),
        },
        {
          deviceId: 'GPU-verify-1', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
          mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '32768',
          otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['e-0'],
        },
      ],
    }

    const bareNoDetailPayload = {
      summary: {
        owner: { apiVersion: 'v1', kind: 'Pod', name: 'bare-no-detail', uid: 'bare-no-detail' },
        namespace: 'lab', status: 'success', pods: 1, readyPods: 1, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'n-edge-a', name: 'gpu-node-a' }], createTime: '2026-12-03T16:10:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['bare-no-detail'] }],
      pods: [{
        podUid: 'bare-no-detail', name: 'bare-no-detail', namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
        ready: true, pending: false, status: 'success', representativeContainer: 'worker',
        createTime: '2026-12-03T16:10:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'success', image: 'cuda:12',
          allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true,
          devices: [{ id: 'GPU-over-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
        }],
      }],
      cards: [{
        deviceId: 'GPU-over-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '16384', memoryTotalMib: '81920', cardMemoryMib: '16384',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['bare-no-detail'],
      }],
    }

    const singleSharedPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'shared-single-gpu', uid: 'shared-single-gpu' },
        namespace: 'lab', status: 'success', pods: 2, readyPods: 2, pendingPods: 0, abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 2, computeCores: 60, coresKnown: true, memoryMib: '32768' },
        nodes: [{ uid: 'n-edge-a', name: 'gpu-node-a' }], createTime: '2026-12-03T16:20:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['ss-0', 'ss-1'] }],
      pods: [0, 1].map((i) => ({
        podUid: `ss-${i}`, name: `shared-single-gpu-${i}`, namespace: 'lab', nodeName: 'gpu-node-a', nodeUid: 'n-edge-a',
        ready: true, pending: false, status: 'success', representativeContainer: 'worker',
        createTime: '2026-12-03T16:20:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 30, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'worker', kind: 'regular', status: 'success',
          allocationState: 'allocated', detailSupported: false, allocatedMem: 16384, allocatedCores: 30, allocatedCoresKnown: true,
          devices: [{ id: 'GPU-shared-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 30, allocatedCoresKnown: true }],
        }],
      })),
      cards: [{
        deviceId: 'GPU-shared-0', nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '32768', memoryTotalMib: '81920', cardMemoryMib: '32768',
        otherWorkloadCount: 0, otherWorkloadCountComplete: true, podUids: ['ss-0', 'ss-1'],
      }],
    }

    await page.route('**/api/v1/workloads/eight-mixed*', (route) => route.fulfill({ json: mixedPayload }))
    await page.route('**/api/v1/workloads/guards-sts*', (route) => route.fulfill({ json: guardsPayload }))
    await page.route('**/api/v1/workloads/mt-slice-gap*', (route) => route.fulfill({ json: mtPayload }))
    await page.route('**/api/v1/workloads/edge-dep*', (route) => route.fulfill({ json: edgePayload }))
    await page.route('**/api/v1/workloads/bare-no-detail*', (route) => route.fulfill({ json: bareNoDetailPayload }))
    await page.route('**/api/v1/workloads/shared-single-gpu*', (route) => route.fulfill({ json: singleSharedPayload }))
    await page.route('**/api/v1/device?*', (route) => {
      const id = new URL(route.request().url()).searchParams.get('id')
      if (id === 'GPU-mix-7') {
        return route.fulfill({
          json: {
            uuid: 'GPU-mix-7', nodeUid: 'n-mix', nodeName: 'node-mix', vendor: 'NVIDIA', type: 'A100-80GB',
            mode: 'mig', health: true, vgpuUsed: 1, vgpuTotal: 7, coreUsed: 14, coreTotal: 100,
            memoryUsed: 10240, memoryTotal: 81920, migProfiles, temperatureCelsius: 62, powerWatts: 170,
          },
        })
      }
      if (id === 'NPU-1') {
        return route.fulfill({
          json: {
            uuid: 'NPU-1', nodeUid: 'n-ascend', nodeName: 'ascend-node-1', vendor: 'Ascend', type: 'Ascend 910B2',
            mode: 'template', health: true, vgpuUsed: 1, vgpuTotal: 4, coreUsed: 100, coreTotal: 100,
            memoryUsed: 65536, memoryTotal: 65536, temperatureCelsius: 58, powerWatts: 210,
          },
        })
      }
      if (id === 'GPU-over-0' || id === 'GPU-verify-1') {
        return route.fulfill({
          json: {
            uuid: id, nodeUid: 'n-edge-a', nodeName: 'gpu-node-a', vendor: 'NVIDIA', type: 'A100-80GB',
            mode: 'hami-core', health: true, vgpuUsed: 5, vgpuTotal: 10, coreUsed: 100, coreTotal: 100,
            memoryUsed: id === 'GPU-over-0' ? 98304 : 32768, memoryTotal: 81920,
          },
        })
      }
      return route.continue()
    })
    await page.route(workloadListPattern, (route) => {
      const devId = new URL(route.request().url()).searchParams.get('device_id')
      if (devId === 'GPU-mix-7') {
        return fulfillWorkloadFixture(route, {
          items: [{
            name: 'trainer', appName: 'eight-mixed', podUid: 'eight-mixed', namespace: 'training',
            nodeName: 'node-mix', nodeUid: 'n-mix', status: 'success', vendor: 'NVIDIA', type: 'A100-80GB',
            deviceIds: ['GPU-mix-7'], allocatedDevices: 1, allocatedCores: 14, allocatedCoresKnown: true, allocatedMem: 10240,
            owner: mixedPayload.summary.owner,
            devices: [{ id: 'GPU-mix-7', allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1, allocatedMem: 10240, allocatedCores: 14, allocatedCoresKnown: true }],
          }],
        })
      }
      if (devId === 'NPU-1') {
        return fulfillWorkloadFixture(route, {
          items: [{
            name: 'train', appName: 'guards-sts-0', podUid: 'g-0', namespace: 'lab',
            nodeName: 'ascend-node-1', nodeUid: 'n-ascend', status: 'success', vendor: 'Ascend', type: 'Ascend 910B2',
            deviceIds: ['NPU-1'], allocatedDevices: 1, allocatedCores: 100, allocatedCoresKnown: true, allocatedMem: 65536,
            owner: guardsPayload.summary.owner,
            devices: [{ id: 'NPU-1', allocationShape: 'whole', allocatedMem: 65536, allocatedCores: 100, allocatedCoresKnown: true }],
          }],
        })
      }
      if (devId === 'GPU-over-0') {
        return route.fulfill({
          json: {
            items: [{
              name: 'app', appName: 'edge-dep-0', podUid: 'e-0', namespace: 'lab',
              nodeName: 'gpu-node-a', nodeUid: 'n-edge-a', status: 'error', vendor: 'NVIDIA', type: 'A100-80GB',
              deviceIds: ['GPU-over-0'], allocatedDevices: 1, allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 16384,
              owner: edgePayload.summary.owner,
              devices: [{ id: 'GPU-over-0', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
            }],
            total: 120,
          },
        })
      }
      if (devId === 'GPU-verify-1') {
        return fulfillWorkloadFixture(route, {
          items: [{
            name: 'app', appName: 'edge-dep-0', podUid: 'e-0', namespace: 'lab',
            nodeName: 'gpu-node-a', nodeUid: 'n-edge-a', status: 'error', vendor: 'NVIDIA', type: 'A100-80GB',
            deviceIds: ['GPU-verify-1'], allocatedDevices: 1, allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 16384,
            owner: edgePayload.summary.owner,
            devices: [{ id: 'GPU-verify-1', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 20, allocatedCoresKnown: true }],
          }],
        })
      }
      return route.continue()
    })

    // 1. Topology cards stay free of mode/co-tenancy text clutter; Card Inspector uses clean UUID header + aligned facts strip + DeviceSplit.
    await page.goto(`${target}${basePath}workloads/eight-mixed`, { waitUntil: 'networkidle' })
    await page.locator('.gpu-card', { hasText: 'GPU-mix-7' }).waitFor()
    assert.equal(await page.locator('.topology-node-box__summary').count(), 0, 'Node boxes must not render verbose mode/co-tenancy headers')
    assert.equal(await page.locator('.gpu-card__allocation').count(), 0, 'GPU cards must not render redundant mode/co-tenancy text')
    await page.locator('.topology-root').click()
    const inspector = page.locator('.workload-inspector')
    await inspector.locator('.inspector-panel--allocation').waitFor()
    const mixedShapesText = await inspector.locator('.inspector-panel__shapes').textContent()
    assert.match(mixedShapesText, /7 × HAMi-core/)
    assert.match(mixedShapesText, /1 × MIG 1g\.10gb/)

    await page.locator('.gpu-card', { hasText: 'GPU-mix-7' }).click()
    await inspector.locator('.device-split__summary').waitFor()
    assert.equal(await inspector.locator('.inspector-head__top .t-tag').count(), 0, 'Card Inspector must not duplicate mode in a tag')
    assert.equal((await inspector.locator('.inspector-head__uuid').textContent()).trim(), 'GPU-mix-7')
    const migFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(migFactsText, /MIG 1g\.10gb/)
    assert.match(migFactsText, /62 ℃/)
    assert.match(migFactsText, /170 W/)
    assert.match(await inspector.locator('.device-split__summary').textContent(), /estimated per profile independently/)
    assert.equal((await inspector.textContent()).includes('·'), false, 'Inspector must not render visible middle dots')

    // 2. Ascend ModeTemplate + ShapeWhole, Hygon unknown capacity guard, and silent Running sidecar OOM
    //    with collapsed-group auto-expand + Members table Restarts jump.
    await page.goto(`${target}${basePath}workloads/guards-sts`, { waitUntil: 'networkidle' })
    const npuCard = page.locator('.gpu-card', { hasText: 'NPU-1' })
    const dcuCard = page.locator('.gpu-card', { hasText: 'DCU-0' })
    await npuCard.waitFor()
    assert.equal(await dcuCard.locator('.gpu-card__bar').count(), 0, 'Capacity-unknown card must suppress the progress bar')
    assert.match(await dcuCard.textContent(), /Capacity unknown/)

    // Ascend Card Inspector shows Whole card alongside distinct Template split subtext and NPU wording without comma soup.
    await npuCard.click()
    await inspector.locator('.inspector-facts').waitFor()
    await inspector.locator('.inspector-fact--sensor').first().waitFor()
    const npuFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(npuFactsText, /Whole card/)
    assert.match(npuFactsText, /Template split/)
    assert.match(npuFactsText, /Temperature.*58 ℃/)
    assert.match(npuFactsText, /Power.*210 W/)
    assert.equal((await inspector.locator('.inspector-head__actions a').textContent()).trim(), 'NPU details')
    assert.equal((await inspector.locator('.inspector-section--split .inspector-section__title').textContent()).trim(), 'Split and sharing on this NPU')

    // Root Inspector surfaces silent Running restarts, graphical co-tenancy/node panels, and auto-expands collapsed Pod on click.
    await page.locator('.topology-root').click()
    const recoveryStrip = inspector.locator('.inspector-recovery-strip')
    await recoveryStrip.waitFor()
    const recoveryStyle = await recoveryStrip.evaluate((el) => {
      const style = window.getComputedStyle(el)
      return { bg: style.backgroundColor, border: style.borderTopColor }
    })
    assert.deepEqual(recoveryStyle, { bg: 'rgb(247, 249, 252)', border: 'rgb(230, 236, 242)' }, 'Recovery alert must share neutral alert surface without pastel override')
    const rootText = await inspector.textContent()
    assert.match(rootText, /1 running member restarted/)
    assert.match(rootText, /3 total/)
    assert.match(rootText, /1 OOMKilled/)
    assert.match(rootText, /Some card capacities unknown/)
    assert.equal(rootText.includes('API Version'), false)
    assert.equal(rootText.includes('·'), false)
    await recoveryStrip.getByRole('button', { name: 'Locate member' }).click()
    // Group auto-expanded so guards-sts-4 is visible and selected!
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()
    await inspector.locator('.inspector-recovery-strip').waitFor()
    const podInspectorText = await inspector.textContent()
    assert.match(podInspectorText, /Running container restarted/)
    assert.match(podInspectorText, /envoy/)
    assert.match(podInspectorText, /OOMKilled/)
    assert.match(podInspectorText, /3 restarts/)
    assert.match(podInspectorText, /exit 137/)
    assert.match(podInspectorText, /host memory or \/dev\/shm cgroup kill, not CUDA VRAM exhaustion/)
    const envoyRowText = await inspector.locator('.inspector-row', { hasText: 'envoy' }).textContent()
    assert.match(envoyRowText, /3 restarts/)
    assert.match(envoyRowText, /OOMKilled/)
    assert.match(envoyRowText, /exit 137/)

    // Members table shows conditional Restarts column and clicking it jumps to Topology + selects that Pod.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    await page.locator('.workload-members-table').getByRole('button', { name: '3 restarts' }).click()
    await page.locator('.topology-pod.is-selected', { hasText: 'guards-sts-4' }).waitFor()

    // 3. Bare Running Pod requested_unobserved surfaces its declared resource request pill (including memory_percentage + raw).
    await page.goto(`${target}${basePath}workloads/mt-slice-gap`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const mtRow = inspector.locator('.inspector-row', { hasText: 'musa-worker' })
    await mtRow.waitFor()
    const mtPill = mtRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    await mtPill.waitFor()
    assert.deepEqual(
      await mtPill.locator('.task-gpu-cell-info > span').allInnerTexts(),
      ['1', '--', '50%', 'mthreads.com/vgpu: 1']
    )
    assert.equal(
      await mtPill.getAttribute('title'),
      'Requested: 1 card, compute unknown, 50% memory, mthreads.com/vgpu: 1'
    )

    // 4. Over-allocation card warning, clickable co-tenancy verify segment, >2 own pods (+3), truncated reset on card switch,
    //    CrashLoopBackOff OOMKilled cgroup note, and structured node table.
    await page.goto(`${target}${basePath}workloads/edge-dep`, { waitUntil: 'networkidle' })
    const overCard = page.locator('.gpu-card', { hasText: 'GPU-over-0' })
    await overCard.waitFor()
    assert.match(await overCard.locator('.gpu-card__whole.is-warning').textContent(), /Card reserved 96 GiB \/ 80 GiB/)

    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-overview').waitFor()
    const edgeOverviewText = await inspector.locator('.inspector-overview').textContent()
    assert.match(edgeOverviewText, /Shared1\(1 other\)/)
    assert.match(edgeOverviewText, /Verify1/)
    assert.match(edgeOverviewText, /gpu-node-a/)
    assert.match(edgeOverviewText, /cpu-node-b/)
    assert.match(edgeOverviewText, /CPU only/)

    // Clicking GPU-over-0 shows >2 own pods (+3), concise HAMi-core without mode echo, and DeviceSplit truncation notice.
    await overCard.click()
    await inspector.locator('.device-split__summary .is-warning').waitFor()
    const overFactsText = await inspector.locator('.inspector-facts').textContent()
    assert.match(overFactsText, /HAMi-core(?! mode)/)
    assert.match(await inspector.locator('.inspector-card-members').textContent(), /\+3/)
    assert.match(await inspector.locator('.device-split__summary').textContent(), /120/)

    // Switching to non-truncated GPU-verify-1 via Root Inspector Verify legend button clears stale truncated notice.
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-legend__btn', { hasText: 'Verify' }).click()
    await inspector.locator('.device-split__summary').waitFor()
    assert.doesNotMatch(await inspector.locator('.device-split__summary').textContent(), /120|truncated/i, 'Truncated notice must clear on non-truncated card')

    // CrashLoopBackOff with lastTerminationReason=OOMKilled shows cgroup /dev/shm note.
    await page.locator('.topology-pod', { hasText: 'edge-dep-0' }).click()
    await inspector.locator('.inspector-abnormal-strip').waitFor()
    assert.match(await inspector.locator('.inspector-abnormal-strip').textContent(), /host memory or \/dev\/shm cgroup kill, not CUDA VRAM exhaustion/)

    // 5. Single-container bare Pod with detailSupported=false still shows unified allocated decimal compute/memory pill.
    await page.goto(`${target}${basePath}workloads/bare-no-detail`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const bareRow = inspector.locator('.inspector-row', { hasText: 'worker' })
    await bareRow.waitFor()
    const barePill = bareRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    await barePill.waitFor()
    assert.deepEqual(
      await barePill.locator('.task-gpu-cell-info > span').allInnerTexts(),
      ['1', '0.5', '16 GiB']
    )
    assert.equal(
      await barePill.getAttribute('title'),
      '1 card, 0.5 card-equiv compute, 16 GiB memory'
    )

    // 5b. Two members sharing one GPU surface structured sharing status in Node placement table in EN & ZH.
    await page.goto(`${target}${basePath}workloads/shared-single-gpu`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-panel--nodes').waitFor()
    assert.match(await inspector.locator('.inspector-panel--nodes').textContent(), /gpu-node-a.*2 sharing/)

    // 6. Chinese locale preserves concise aligned tiles, graphical bars, and non-duplicated HAMi-core label.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await inspector.locator('.inspector-panel--nodes').waitFor()
    assert.match(await inspector.locator('.inspector-panel--nodes').textContent(), /gpu-node-a.*2 成员共用/)
    await page.goto(`${target}${basePath}workloads/guards-sts`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await inspector.locator('.inspector-overview').waitFor()
    const zhOverview = await inspector.locator('.inspector-overview').textContent()
    assert.match(zhOverview, /Ascend 910B2/)
    assert.match(zhOverview, /DCU/)
    assert.match(zhOverview, /1 × 整卡/)
    assert.match(zhOverview, /仅本负载/)
    assert.match(zhOverview, /状态未知/)
    await page.locator('.gpu-card', { hasText: 'NPU-1' }).click()
    await inspector.locator('.inspector-facts').waitFor()
    const zhNpuFacts = await inspector.locator('.inspector-facts').textContent()
    assert.match(zhNpuFacts, /整卡/)
    assert.match(zhNpuFacts, /模板切分/)
    assert.equal((await inspector.locator('.inspector-head__actions a').textContent()).trim(), '查看 NPU 详情')
    assert.equal((await inspector.locator('.inspector-section--split .inspector-section__title').textContent()).trim(), '这张卡的切分与共享')

    await page.goto(`${target}${basePath}workloads/edge-dep`, { waitUntil: 'networkidle' })
    await page.locator('.gpu-card', { hasText: 'GPU-over-0' }).click()
    await inspector.locator('.inspector-facts').waitFor()
    const zhHamiFacts = await inspector.locator('.inspector-facts').textContent()
    assert.match(zhHamiFacts, /HAMi-core(?!\s*模式)/)
  })
})

test('workload detail unifies decimal resource pills and unready running Pod cues', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    const unreadyPillPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'unready-pill-dep', uid: 'unready-pill-dep' },
        namespace: 'serving',
        status: 'success',
        statusDetail: { podReady: 'False' },
        pods: 2,
        readyPods: 1,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'n-up', name: 'gpu-node-up' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{
        key: 'rs-a',
        kind: 'replicaset',
        name: 'unready-pill-dep-rs',
        podUids: ['pod-unready-run', 'pod-pending-dec'],
      }],
      pods: [
        {
          podUid: 'pod-unready-run',
          name: 'unready-pill-dep-0',
          namespace: 'serving',
          nodeName: 'gpu-node-up',
          nodeUid: 'n-up',
          ready: false,
          pending: false,
          status: 'success',
          statusDetail: { podReady: 'False' },
          representativeContainer: 'server',
          createTime: '2026-12-05T10:00:00Z',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
          containers: [
            {
              name: 'server',
              kind: 'regular',
              status: 'success',
              statusDetail: { podReady: 'False' },
              image: 'registry.example.com/vllm:latest',
              allocationState: 'allocated',
              detailSupported: true,
              allocatedMem: 16384,
              allocatedCores: 50,
              allocatedCoresKnown: true,
              devices: [{ id: 'GPU-up-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
            },
            {
              name: 'sidecar-pending',
              kind: 'sidecar',
              status: 'pending',
              allocationState: 'requested_unobserved',
              detailSupported: false,
              request: {
                resources: [
                  { kind: 'count', value: '1' },
                  { kind: 'core', value: '25', unit: '%' },
                  { kind: 'memory', value: '4096', unit: 'MiB' },
                ],
              },
            },
          ],
        },
        {
          podUid: 'pod-pending-dec',
          name: 'unready-pill-dep-1',
          namespace: 'serving',
          ready: false,
          pending: true,
          status: 'pending',
          representativeContainer: 'server',
          createTime: '2026-12-05T10:01:00Z',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [
            {
              name: 'server',
              kind: 'regular',
              status: 'pending',
              allocationState: 'requested_unobserved',
              detailSupported: false,
              request: {
                resources: [
                  { kind: 'count', value: '1' },
                  { kind: 'core', value: '40', unit: '%' },
                  { kind: 'memory', value: '8192', unit: 'MiB' },
                ],
              },
            },
          ],
        },
      ],
      cards: [{
        deviceId: 'GPU-up-0',
        nodeUid: 'n-up',
        nodeName: 'gpu-node-up',
        vendor: 'NVIDIA',
        model: 'A100-80GB',
        mode: 'hami-core',
        memoryMib: '16384',
        memoryTotalMib: '81920',
        cardMemoryMib: '16384',
        cardMemoryComplete: true,
        otherWorkloadCount: 0,
        otherWorkloadCountComplete: true,
        podUids: ['pod-unready-run'],
      }],
    }

    const unknownReadyPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'unknown-ready-dep', uid: 'unknown-ready-dep' },
        namespace: 'serving',
        status: 'success',
        statusDetail: { podReady: 'Unknown' },
        pods: 1,
        readyPods: 0,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'n-up', name: 'gpu-node-up' }],
        createTime: '2026-12-05T10:02:00Z',
      },
      groups: [{
        key: 'all',
        kind: 'all',
        name: '',
        podUids: ['pod-unknown-ready'],
      }],
      pods: [{
        podUid: 'pod-unknown-ready',
        name: 'unknown-ready-dep-0',
        namespace: 'serving',
        nodeName: 'gpu-node-up',
        nodeUid: 'n-up',
        ready: false,
        pending: false,
        status: 'success',
        statusDetail: { podReady: 'Unknown' },
        representativeContainer: 'server',
        createTime: '2026-12-05T10:02:00Z',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '16384' },
        containers: [{
          name: 'server',
          kind: 'regular',
          status: 'success',
          statusDetail: { podReady: 'Unknown' },
          allocationState: 'allocated',
          detailSupported: true,
          allocatedMem: 16384,
          allocatedCores: 50,
          allocatedCoresKnown: true,
          devices: [{ id: 'GPU-up-0', type: 'A100-80GB', allocationShape: 'soft', allocatedMem: 16384, allocatedCores: 50, allocatedCoresKnown: true }],
        }],
      }],
      cards: [{
        deviceId: 'GPU-up-0',
        nodeUid: 'n-up',
        nodeName: 'gpu-node-up',
        vendor: 'NVIDIA',
        model: 'A100-80GB',
        mode: 'hami-core',
        memoryMib: '16384',
        memoryTotalMib: '81920',
        cardMemoryMib: '16384',
        cardMemoryComplete: true,
        otherWorkloadCount: 0,
        otherWorkloadCountComplete: true,
        podUids: ['pod-unknown-ready'],
      }],
    }

    await page.route('**/api/v1/workloads/unready-pill-dep*', (route) => route.fulfill({ json: unreadyPillPayload }))
    await page.route('**/api/v1/workloads/unknown-ready-dep*', (route) => route.fulfill({ json: unknownReadyPayload }))

    await page.goto(`${target}${basePath}workloads/unready-pill-dep`, { waitUntil: 'networkidle' })

    // 1. Header WorkloadGroupStatus keeps Running + non-green icon + 1/2 + group-scoped readiness ? help tooltip.
    const headerGroupStatus = page.locator('.workload-group-status')
    await headerGroupStatus.waitFor()
    const headerIconHref = await headerGroupStatus.locator('svg use').first().evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(headerIconHref || '', /#icon-status-unmanaged$/)
    assert.equal((await headerGroupStatus.locator('.workload-group-status__ready').textContent()).trim(), '1/2')
    await headerGroupStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const enHeaderTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Workload Pods are running, but some Pods are not ready yet.',
    }).last()
    await enHeaderTip.waitFor({ state: 'visible' })

    // 2. Topology unready Running Pod renders unmanaged status icon, "Not ready" sublabel, and Pod-scoped readiness tooltip.
    const unreadyPod = page.locator('.topology-pod', { hasText: 'unready-pill-dep-0' })
    await unreadyPod.waitFor()
    const unreadyUseHref = await unreadyPod.locator('svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(unreadyUseHref || '', /#icon-status-unmanaged$/)
    assert.equal((await unreadyPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), 'Not ready')
    assert.match(await unreadyPod.locator('.topology-pod__name').getAttribute('title'), /Pod containers are running, but the Pod is not ready yet\./)

    // 3. Topology pending Pod formats compute as decimal card-equiv instead of %.
    const pendingPod = page.locator('.topology-pod', { hasText: 'unready-pill-dep-1' })
    const pendingResText = await pendingPod.locator('.topology-pod__resource').textContent()
    assert.match(pendingResText, /0\.4 card-equiv compute/)
    assert.match(pendingResText, /8 GiB/)
    assert.doesNotMatch(pendingResText, /40%/)

    // 4. WorkloadInspector Group member table uses unified .task-gpu-cell / .task-gpu-cell--requested decimal pills + Pod-scoped unready status.
    await page.locator('.topology-group__head').click()
    const inspector = page.locator('.workload-inspector')
    const groupAllocRow = inspector.locator('tbody tr', { hasText: 'unready-pill-dep-0' })
    await groupAllocRow.waitFor()
    const groupMemberIcon = await groupAllocRow.locator('.workload-status svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(groupMemberIcon || '', /#icon-status-unmanaged$/)
    await groupAllocRow.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    const groupAllocPill = groupAllocRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    assert.deepEqual(await groupAllocPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.5', '16 GiB'])
    assert.equal(await groupAllocPill.getAttribute('title'), '1 card, 0.5 card-equiv compute, 16 GiB memory')

    const groupReqRow = inspector.locator('tbody tr', { hasText: 'unready-pill-dep-1' })
    const groupReqPill = groupReqRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    assert.deepEqual(await groupReqPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.4', '8 GiB'])
    assert.equal(await groupReqPill.getAttribute('title'), 'Requested: 1 card, 0.4 card-equiv compute, 8 GiB memory')

    // 5. WorkloadInspector Pod header + containers table use Pod-scoped unready status and unified .task-gpu-cell pills.
    await unreadyPod.click()
    const podHeadStatus = inspector.locator('.inspector-head__top .workload-status[data-workload-status="success"]')
    await podHeadStatus.waitFor()
    const podHeadIcon = await podHeadStatus.locator('svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(podHeadIcon || '', /#icon-status-unmanaged$/)
    await podHeadStatus.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    const serverContainerRow = inspector.locator('.inspector-row', { hasText: 'server' })
    await serverContainerRow.waitFor()
    assert.deepEqual(
      await serverContainerRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested) .task-gpu-cell-info > span').allInnerTexts(),
      ['1', '0.5', '16 GiB']
    )
    const sidecarRow = inspector.locator('.inspector-row', { hasText: 'sidecar-pending' })
    const sidecarPill = sidecarRow.locator('.task-gpu-cell.task-gpu-cell--requested')
    assert.deepEqual(await sidecarPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.25', '4 GiB'])
    assert.equal(await sidecarPill.getAttribute('title'), 'Requested: 1 card, 0.25 card-equiv compute, 4 GiB memory')

    // 6. WorkloadMembersTable uses Pod-scoped unready status and unified .task-gpu-cell / .task-gpu-cell--requested decimal pills.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    const membersTable = page.locator('.workload-members-table')
    await membersTable.waitFor()
    const memberAllocRow = membersTable.locator('tbody tr', { hasText: /dep-0/ })
    const memberAllocPill = memberAllocRow.locator('.task-gpu-cell:not(.task-gpu-cell--requested)')
    await memberAllocPill.waitFor()
    const memberIcon = await memberAllocRow.locator('.workload-status svg use').evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(memberIcon || '', /#icon-status-unmanaged$/)
    await memberAllocRow.getByRole('button', { name: 'View workload status details' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Pod containers are running, but the Pod is not ready yet.',
    }).last().waitFor({ state: 'visible' })
    assert.deepEqual(await memberAllocPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.5', '16 GiB'])
    const memberReqPill = membersTable.locator('tbody tr', { hasText: /dep-1/ }).locator('.task-gpu-cell.task-gpu-cell--requested')
    await memberReqPill.waitFor()
    assert.deepEqual(await memberReqPill.locator('.task-gpu-cell-info > span').allInnerTexts(), ['1', '0.4', '8 GiB'])

    // 7. Chinese locale localizes "未就绪", group- vs Pod-scoped readiness tooltips, and decimal card-equiv compute label.
    await page.getByRole('button', { name: '中文', exact: true }).click()
    await page.locator('html[lang="zh-CN"]').waitFor()
    await page.getByRole('button', { name: '拓扑', exact: true }).click()
    await unreadyPod.waitFor()
    assert.equal((await unreadyPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), '未就绪')
    assert.match(await unreadyPod.locator('.topology-pod__name').getAttribute('title'), /Pod 内容器已运行，但 Pod 整体尚未就绪。/)
    assert.match(await pendingPod.locator('.topology-pod__resource').textContent(), /0\.4 卡等效算力/)
    await headerGroupStatus.getByRole('button', { name: '查看工作负载状态说明' }).focus()
    const zhHeaderTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: '工作负载内 Pod 已运行，但部分 Pod 尚未就绪。',
    }).last()
    await zhHeaderTip.waitFor({ state: 'visible' })

    // 8. Unknown podReadiness surfaces scoped readinessUnknown on header ? help (group) and Topology pod cue (pod).
    await page.goto(`${target}${basePath}workloads/unknown-ready-dep`, { waitUntil: 'networkidle' })
    const unknownPod = page.locator('.topology-pod', { hasText: 'unknown-ready-dep-0' })
    await unknownPod.waitFor()
    assert.equal((await unknownPod.locator('.topology-pod__sub.is-unready').textContent()).trim(), '未就绪')
    assert.match(await unknownPod.locator('.topology-pod__name').getAttribute('title'), /Pod 内容器已运行，但 Pod 整体就绪状态未知。/)
    assert.equal((await headerGroupStatus.locator('.workload-group-status__ready').textContent()).trim(), '0/1')
    const unknownGroupIcon = await headerGroupStatus.locator('svg use').first().evaluate((el) => el.getAttribute('href') || el.getAttribute('xlink:href'))
    assert.match(unknownGroupIcon || '', /#icon-status-unmanaged$/)
    await headerGroupStatus.getByRole('button', { name: '查看工作负载状态说明' }).focus()
    await page.locator('.t-tooltip .t-popup__content').filter({
      hasText: '工作负载内 Pod 已运行，但部分 Pod 的就绪状态未知。',
    }).last().waitFor({ state: 'visible' })
  })
})

test('pending group forwards scheduling feedback and creation wait across list, detail, members, and inspector', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    const createdAt = '2026-12-05T10:00:00Z'
    await page.clock.setFixedTime(new Date('2026-12-05T10:25:00Z'))
    const schedulingSummary = {
      uid: 'pod-pend-sched',
      name: 'pending-sched-dep-0',
      namespace: 'training',
      stage: 'waiting',
      schedulerName: 'hami-scheduler',
      reasonCodes: ['CardInsufficientMemory'],
    }
    const pendingSummary = {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'pending-sched-dep', uid: 'pending-sched-dep' },
      namespace: 'training',
      status: 'pending',
      pods: 1,
      readyPods: 0,
      pendingPods: 1,
      abnormalPods: 0,
      allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
      nodes: [],
      createTime: createdAt,
      scheduling: schedulingSummary,
    }
    const pendingDetailPayload = {
      summary: pendingSummary,
      groups: [{
        key: 'rs-0',
        kind: 'replicaset',
        name: 'pending-sched-dep-rs',
        podUids: ['pod-pend-sched'],
      }],
      pods: [{
        podUid: 'pod-pend-sched',
        name: 'pending-sched-dep-0',
        namespace: 'training',
        ready: false,
        pending: true,
        status: 'pending',
        representativeContainer: 'trainer',
        createTime: createdAt,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: schedulingSummary,
        containers: [{
          name: 'trainer',
          kind: 'regular',
          status: 'pending',
          allocationState: 'requested_unobserved',
          detailSupported: false,
          request: {
            resources: [
              { kind: 'count', value: '1' },
              { kind: 'memory', value: '32768', unit: 'MiB' },
            ],
          },
        }],
      }],
      cards: [],
    }

    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: {
        items: [pendingSummary],
        total: 1,
        statusCounts: { all: 1, pending: 1, waiting: 0, success: 0, abnormal: 0, closed: 0 },
        namespaceCounts: { training: 1 },
        nodeCounts: {},
        deviceCounts: {},
        namespaceAllocations: [],
        clusterCapacity: { memoryMib: '81920', computeCores: 100 },
      },
    }))
    await page.route('**/api/v1/workloads/pending-sched-dep*', (route) => route.fulfill({ json: pendingDetailPayload }))

    // 1. /workloads Group list forwards WorkloadGroupSummary.scheduling & createTime into ? help tooltip.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const listRow = page.locator('.workload-table tbody tr', { hasText: 'pending-sched-dep' })
    await listRow.waitFor()
    await listRow.getByRole('button', { name: 'View workload status details' }).focus()
    const listTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await listTip.waitFor({ state: 'visible' })
    const listTipText = await listTip.innerText()
    assert.match(listTipText, /Waiting for 25m/)
    assert.doesNotMatch(listTipText, /No scheduling feedback is available yet/)

    // 2. WorkloadDetail header forwards summary.scheduling & createTime into ? help tooltip.
    await page.goto(`${target}${basePath}workloads/pending-sched-dep`, { waitUntil: 'networkidle' })
    const headerStatus = page.locator('.workload-group-status')
    await headerStatus.waitFor()
    await headerStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const detailTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await detailTip.waitFor({ state: 'visible' })
    const detailTipText = await detailTip.innerText()
    assert.match(detailTipText, /Waiting for 25m/)
    assert.doesNotMatch(detailTipText, /No scheduling feedback is available yet/)

    // 3. WorkloadInspector Group member sub-table forwards pod.scheduling & createTime.
    await page.locator('.topology-group__head').click()
    const inspector = page.locator('.workload-inspector')
    const groupRow = inspector.locator('tbody tr', { hasText: 'pending-sched-dep-0' })
    await groupRow.waitFor()
    await groupRow.getByRole('button', { name: 'View workload status details' }).focus()
    const groupTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await groupTip.waitFor({ state: 'visible' })
    assert.match(await groupTip.innerText(), /Waiting for 25m/)

    // 4. WorkloadInspector Pod header forwards pod.scheduling & createTime.
    await page.locator('.topology-pod', { hasText: 'pending-sched-dep-0' }).click()
    const podHeadStatus = inspector.locator('.inspector-head__top .workload-status[data-workload-status="pending"]')
    await podHeadStatus.waitFor()
    await podHeadStatus.getByRole('button', { name: 'View workload status details' }).focus()
    const podTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await podTip.waitFor({ state: 'visible' })
    assert.match(await podTip.innerText(), /Waiting for 25m/)

    // 5. WorkloadMembersTable forwards pod.scheduling & createTime.
    await page.getByRole('button', { name: 'Members', exact: true }).click()
    const membersTable = page.locator('.workload-members-table')
    const memberRow = membersTable.locator('tbody tr', { hasText: /dep-0/ })
    await memberRow.waitFor()
    await memberRow.getByRole('button', { name: 'View workload status details' }).focus()
    const memberTip = page.locator('.t-tooltip .t-popup__content').filter({
      hasText: 'Insufficient allocatable GPU memory',
    }).last()
    await memberTip.waitFor({ state: 'visible' })
    assert.match(await memberTip.innerText(), /Waiting for 25m/)
  })
})

test('PR 2 compact topology distinguishes 40/41 unready from 41/41 all ready and preserves narrow pod suffixes', async() => {
  const target = await suite.getTarget()
  const makeCompactPods = (readyCount, total = 41) => Array.from({ length: total }, (_, idx) => ({
    podUid: `compact-pod-${idx}`,
    name: `compact-worker-${idx}`,
    namespace: 'prod',
    nodeName: 'node-1',
    nodeUid: 'n1',
    ready: idx < readyCount,
    pending: false,
    status: 'success',
    representativeContainer: 'worker',
    allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
    containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
  }))
  const compactPayload = (readyCount) => {
    const pods = makeCompactPods(readyCount, 41)
    return {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'compact-train', uid: `compact-${readyCount}` },
        namespace: 'prod',
        status: readyCount === 41 ? 'success' : 'waiting',
        pods: 41,
        readyPods: readyCount,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 41, computeCores: 410, coresKnown: true, memoryMib: '41984' },
        nodes: [{ uid: 'n1', name: 'node-1' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: pods.map((p) => p.podUid), pendingPods: 0, abnormalPods: 0 }],
      pods,
      cards: [{
        deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
        mode: 'hami-core', memoryMib: '41984', memoryTotalMib: '81920', cardMemoryMib: '41984',
        podUids: pods.map((p) => p.podUid),
      }],
    }
  }
  const nodeLostPods = [
    ...makeCompactPods(39, 39),
    {
      podUid: 'compact-pod-39',
      name: 'compact-worker-39',
      namespace: 'prod',
      nodeName: 'node-lost',
      nodeUid: 'n2',
      ready: true,
      pending: false,
      status: 'unknown',
      representativeContainer: 'worker',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'unknown', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-1', allocatedMem: 1024 }] }],
    },
    {
      podUid: 'compact-pod-40',
      name: 'compact-worker-40',
      namespace: 'prod',
      nodeName: 'node-1',
      nodeUid: 'n1',
      ready: false,
      pending: false,
      status: 'success',
      representativeContainer: 'worker',
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 10, coresKnown: true, memoryMib: '1024' },
      containers: [{ name: 'worker', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 1024 }] }],
    },
  ]
  const nodeLostCompactPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'StatefulSet', name: 'compact-nodelost', uid: 'compact-nodelost' },
      namespace: 'prod',
      status: 'degraded',
      pods: 41,
      readyPods: 40,
      pendingPods: 0,
      abnormalPods: 1,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 41, computeCores: 410, coresKnown: true, memoryMib: '41984' },
      nodes: [{ uid: 'n1', name: 'node-1' }, { uid: 'n2', name: 'node-lost' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'all', kind: 'all', name: '', podUids: nodeLostPods.map((p) => p.podUid), pendingPods: 0, abnormalPods: 1 }],
    pods: nodeLostPods,
    cards: [{
      deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '40960', memoryTotalMib: '81920', cardMemoryMib: '40960',
      podUids: nodeLostPods.filter((p) => p.nodeUid === 'n1').map((p) => p.podUid),
    }],
  }
  const suffixPodA = 'my-very-long-inference-deployment-7f8d9c4b6-b6jp5'
  const suffixPodB = 'my-very-long-inference-deployment-7f8d9c4b6-lzqdf'
  const narrowSuffixPayload = {
    summary: {
      owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'kserve-infer', uid: 'kserve-infer' },
      namespace: 'serving',
      status: 'success',
      pods: 2,
      readyPods: 2,
      pendingPods: 0,
      abnormalPods: 0,
      allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 2, computeCores: 50, coresKnown: true, memoryMib: '8192' },
      nodes: [{ uid: 'n1', name: 'node-1' }],
      createTime: '2026-12-05T10:00:00Z',
    },
    groups: [{ key: 'rs', kind: 'replicaset', name: 'kserve-infer-7f8d9c4b6', podUids: ['p-a', 'p-b'], pendingPods: 0, abnormalPods: 0 }],
    pods: [
      {
        podUid: 'p-a', name: suffixPodA, namespace: 'serving', nodeName: 'node-1', nodeUid: 'n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'vllm',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 25, coresKnown: true, memoryMib: '4096' },
        containers: [{ name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] }],
      },
      {
        podUid: 'p-b', name: suffixPodB, namespace: 'serving', nodeName: 'node-1', nodeUid: 'n1',
        ready: true, pending: false, status: 'success', representativeContainer: 'vllm',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 25, coresKnown: true, memoryMib: '4096' },
        containers: [{ name: 'vllm', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-0', allocatedMem: 4096 }] }],
      },
    ],
    cards: [{
      deviceId: 'GPU-0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100-80GB',
      mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '8192',
      podUids: ['p-a', 'p-b'],
    }],
  }

  for (const locale of ['en-US', 'zh-CN']) {
    await suite.withPage({ locale, viewport: { width: 1280, height: 800 } }, async(page) => {
      await page.route('**/api/v1/workloads/compact-40*', (route) => route.fulfill({ json: compactPayload(40) }))
      await page.route('**/api/v1/workloads/compact-41*', (route) => route.fulfill({ json: compactPayload(41) }))
      await page.route('**/api/v1/workloads/compact-nodelost*', (route) => route.fulfill({ json: nodeLostCompactPayload }))
      await page.route('**/api/v1/workloads/kserve-infer*', (route) => route.fulfill({ json: narrowSuffixPayload }))
      // F01: 40/41 must show unready count and NOT "All ready" / "全部就绪".
      await page.goto(`${target}${basePath}workloads/compact-40`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '40/41')
      const compact40Text = (await page.locator('.topology-group__compact').textContent()).trim()
      if (locale === 'zh-CN') {
        assert.match(compact40Text, /1 个成员未就绪/)
        assert.doesNotMatch(compact40Text, /全部就绪/)
      } else {
        assert.match(compact40Text, /1 member unready/)
        assert.doesNotMatch(compact40Text, /All ready/)
      }

      // F01: 41/41 must show "All ready" / "全部就绪" and no unready count.
      await page.goto(`${target}${basePath}workloads/compact-41`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      assert.equal((await page.locator('.topology-group__count').textContent()).trim(), '41/41')
      const compact41Text = (await page.locator('.topology-group__compact').textContent()).trim()
      assert.equal(await page.locator('.topology-group__compact .is-unready').count(), 0)
      if (locale === 'zh-CN') {
        assert.match(compact41Text, /全部就绪/)
      } else {
        assert.match(compact41Text, /All ready/)
      }

      // Round 1.5 Finding 3: NodeLost (ready: true, abnormal) + unready running worker-40 shows BOTH abnormal and 1 unready.
      await page.goto(`${target}${basePath}workloads/compact-nodelost`, { waitUntil: 'networkidle' })
      await page.locator('.topology-group__compact').waitFor()
      const nodeLostText = (await page.locator('.topology-group__compact').textContent()).trim()
      if (locale === 'zh-CN') {
        assert.match(nodeLostText, /1 个成员异常/)
        assert.match(nodeLostText, /1 个成员未就绪/)
      } else {
        assert.match(nodeLostText, /1 member abnormal/)
        assert.match(nodeLostText, /1 member unready/)
      }

      if (locale === 'en-US') {
        // P2-14: Narrow desktop viewport preserves prefix + suffix visually, full accessible textContent, getByRole exact name, and single :title tooltip.
        await page.goto(`${target}${basePath}workloads/kserve-infer`, { waitUntil: 'networkidle' })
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
      }
    })
  }
})

test('PR 2 handles nodeUid forwarding, single-fetch redirectUid, pending resourceNames hint, neutral topology copy, and error guard', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    let oldRsCalls = 0
    let ptjCalls = 0
    let releaseValidDetail
    const gateValidDetail = new Promise((resolve) => { releaseValidDetail = resolve })

    const redirectPayload = {
      summary: {
        owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-redirect', uid: 'ptj-1' },
        namespace: 'ml-prod',
        status: 'success',
        pods: 1,
        readyPods: 1,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        nodes: [{ uid: 'uid-n2', name: 'node-2' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      redirectUid: 'ptj-1',
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-1'], pendingPods: 0, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-1', name: 'qwen-redirect-0', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
        ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
      }],
      cards: [{
        deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
        mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192',
        podUids: ['pod-1'],
      }],
    }

    const npuPendingPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'npu-pending', uid: 'npu-pending' },
        namespace: 'npu',
        status: 'pending',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-npu-pend'], pendingPods: 1, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-npu-pend', name: 'npu-pending-0', namespace: 'npu', ready: false, pending: true, status: 'pending',
        representativeContainer: 'npu-worker', createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: null,
        containers: [{
          name: 'npu-worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
          request: {
            resources: [
              { kind: 'core', value: '50', unit: '%' },
              { kind: 'raw', name: 'huawei.com/Ascend910', value: '1', unit: '' },
            ],
          },
        }],
      }],
      cards: [],
    }

    const cpuPendingPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'mpi-launcher', uid: 'cpu-pending' },
        namespace: 'cpu',
        status: 'pending',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-cpu-pend'], pendingPods: 1, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-cpu-pend', name: 'mpi-launcher-0', namespace: 'cpu', ready: false, pending: true, status: 'pending',
        representativeContainer: 'launcher', createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: null,
        containers: [{ name: 'launcher', kind: 'regular', status: 'pending', allocationState: 'unrequested', detailSupported: false }],
      }],
      cards: [],
    }

    await page.route('**/api/v1/nodes', (route) => route.fulfill({
      json: {
        list: [
          { name: 'node-1', uid: 'uid-n1', ip: '10.0.0.1', isSchedulable: true, isReady: true },
          { name: 'node-2', uid: 'uid-n2', ip: '10.0.0.2', isSchedulable: true, isReady: true },
        ],
      },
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
      json: {
        items: [
          workloadGroupFixture({
            uid: 'dep-dup',
            name: 'qwen-dup',
            namespace: 'ml-prod',
            nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
          }),
        ],
        total: 1,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { 'ml-prod': 1 },
        nodeCounts: { 'node-1': 1, 'node-2': 1 },
        deviceCounts: { 'GPU-dup': 1 },
      },
    }))
    await page.route('**/api/v1/workloads/old-rs-uid*', (route) => {
      oldRsCalls += 1
      return route.fulfill({ json: redirectPayload })
    })
    await page.route('**/api/v1/workloads/ptj-1*', (route) => {
      ptjCalls += 1
      return route.fulfill({ json: { ...redirectPayload, redirectUid: '' } })
    })
    await page.route('**/api/v1/workloads/npu-pending*', (route) => route.fulfill({ json: npuPendingPayload }))
    await page.route('**/api/v1/workloads/cpu-pending*', (route) => route.fulfill({ json: cpuPendingPayload }))
    await page.route('**/api/v1/workloads/missing-404*', (route) => route.fulfill({
      status: 404,
      json: { code: 404, reason: 'WORKLOAD_GROUP_NOT_FOUND', message: 'not found' },
    }))
    await page.route('**/api/v1/workloads/error-500*', (route) => route.fulfill({
      status: 500,
      json: { code: 500, reason: 'INTERNAL', message: 'boom' },
    }))
    await page.route('**/api/v1/workloads/delayed-valid*', async(route) => {
      await gateValidDetail
      return route.fulfill({ json: { ...redirectPayload, redirectUid: '', summary: { ...redirectPayload.summary, owner: { ...redirectPayload.summary.owner, uid: 'delayed-valid' } } } })
    })

    // R2.2 (1): Node+Card filter forwards nodeUid; ambiguous deviceId without nodeName omits nodeUid.
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup&nodeName=node-2`, { waitUntil: 'networkidle' })
    const scopedHref = await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).getAttribute('href')
    assert.match(scopedHref, /deviceId=GPU-dup/)
    assert.match(scopedHref, /nodeUid=uid-n2/)

    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup`, { waitUntil: 'networkidle' })
    const ambiguousHref = await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).getAttribute('href')
    assert.match(ambiguousHref, /deviceId=GPU-dup/)
    assert.doesNotMatch(ambiguousHref, /nodeUid=/)

    // R2.2 (2): redirectUid issues exactly 1 request (0 second request to ptj-1), and retry fetches canonical ptj-1.
    await page.goto(`${target}${basePath}workloads/old-rs-uid`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.topology-canvas').waitFor()
    assert.equal(oldRsCalls, 1)
    assert.equal(ptjCalls, 0)
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(() => ptjCalls === 1, 'Retry/Refresh after redirect must fetch canonical UID ptj-1')
    await page.locator('.topology-canvas').waitFor()

    // F04: Neutral topology labels ("Accelerators", "Accelerators in Use", "1 card") + vendor-aware Card Inspector ("NPU details" / "GPU details").
    const colTitles = await page.locator('.topology-col__title').allTextContents()
    assert.equal(colTitles.some((txt) => txt.trim() === 'Accelerators in Use'), true)
    assert.equal(colTitles.some((txt) => /GPUs in Use/.test(txt)), false)
    const rootSummaryText = await page.locator('.topology-root__summary').textContent()
    assert.match(rootSummaryText, /Accelerators/)
    assert.doesNotMatch(rootSummaryText, /\bGPUs\b/)
    assert.equal((await page.locator('.topology-node-box__count').textContent()).trim(), '1 card')
    await page.locator('.gpu-card', { hasText: 'Ascend-910B2' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-head__actions a').textContent(), /NPU details/)

    // Also verify F04 neutral topology copy in zh-CN + NVIDIA GPU details contrast.
    await suite.withPage({ locale: 'zh-CN', viewport: { width: 1440, height: 1000 } }, async(zhPage) => {
      await zhPage.route('**/api/v1/workloads/ptj-1*', (route) => route.fulfill({
        json: {
          ...redirectPayload,
          redirectUid: '',
          cards: [
            ...redirectPayload.cards,
            {
              deviceId: 'GPU-nv-0', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'NVIDIA', model: 'A100',
              mode: 'hami-core', memoryMib: '0', memoryTotalMib: '81920', cardMemoryMib: '8192', podUids: [],
            },
          ],
        },
      }))
      await zhPage.goto(`${target}${basePath}workloads/ptj-1`, { waitUntil: 'networkidle' })
      const zhCols = await zhPage.locator('.topology-col__title').allTextContents()
      assert.equal(zhCols.some((txt) => txt.trim() === '占用的算力卡'), true)
      assert.equal(zhCols.some((txt) => /占用的 GPU/.test(txt)), false)
      const zhRootSummary = await zhPage.locator('.topology-root__summary').textContent()
      assert.match(zhRootSummary, /算力卡/)
      assert.doesNotMatch(zhRootSummary, /关联 GPU/)
      assert.equal((await zhPage.locator('.topology-node-box__count').textContent()).trim(), '2 卡')
      await zhPage.locator('.gpu-card', { hasText: 'Ascend-910B2' }).click()
      assert.match(await zhPage.locator('.workload-inspector .inspector-head__actions a').textContent(), /NPU 详情/)
      await zhPage.locator('.gpu-card', { hasText: 'A100' }).click()
      assert.match(await zhPage.locator('.workload-inspector .inspector-head__actions a').textContent(), /GPU 详情/)

      // Verify partial status with 0 ready pods renders "部分运行 0/2" instead of contradictory "部分就绪 0/2".
      await zhPage.route('**/api/v1/workloads/mpi-zero-ready*', (route) => route.fulfill({
        json: {
          ...redirectPayload,
          redirectUid: '',
          summary: {
            ...redirectPayload.summary,
            owner: { apiVersion: 'kubeflow.org/v1', kind: 'MPIJob', name: 'mpi-allreduce', uid: 'mpi-zero-ready' },
            status: 'partial',
            pods: 2,
            readyPods: 0,
            pendingPods: 1,
            abnormalPods: 0,
          },
        },
      }))
      await zhPage.goto(`${target}${basePath}workloads/mpi-zero-ready`, { waitUntil: 'networkidle' })
      const partialZeroText = (await zhPage.locator('.layout-header-title-run-state').textContent()).trim()
      assert.match(partialZeroText, /部分运行/)
      assert.doesNotMatch(partialZeroText, /部分就绪/)
      assert.match(partialZeroText, /0\/2/)
    })

    // R2.3: Accelerator-requesting pending Pod without scheduling shows scheduling.resourceNames hint; CPU-only pending Pod does NOT.
    await page.goto(`${target}${basePath}workloads/npu-pending`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    const npuRootNote = page.locator('.workload-inspector .inspector-alert__note')
    await npuRootNote.waitFor()
    assert.match(await npuRootNote.textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'npu-pending-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/cpu-pending`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)
    await page.locator('.topology-pod', { hasText: 'mpi-launcher-0' }).click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)

    // P2-13: SegmentedControl hidden on 404/error states, visible during loading and ready.
    await page.goto(`${target}${basePath}workloads/missing-404`, { waitUntil: 'networkidle' })
    await page.locator('[data-testid="detail-page-missing"]').waitFor({ state: 'visible' })
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 0)

    await page.goto(`${target}${basePath}workloads/error-500`, { waitUntil: 'networkidle' })
    await page.locator('[data-testid="detail-page-error"]').waitFor({ state: 'visible' })
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 0)

    const navPromise = page.goto(`${target}${basePath}workloads/delayed-valid`, { waitUntil: 'domcontentloaded' })
    await page.locator('.workload-detail-page .segmented-control').waitFor({ state: 'visible' })
    releaseValidDetail()
    await navPromise
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.locator('.workload-detail-page .segmented-control').count(), 1)
  })
})

test('Round 1.5 covers filtered redirect back/revisit, Ascend memory-only vs terminating hints, FilterPopover keyboard flow, and Container Namespace facet', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    let oldRsCalls = 0
    let ptjCalls = 0
    const containerQueries = []
    const redirectDetailPayload = {
      summary: {
        owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-dup', uid: 'ptj-1' },
        namespace: 'ml-prod',
        status: 'success',
        pods: 1,
        readyPods: 1,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        nodes: [{ uid: 'uid-n2', name: 'node-2' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      redirectUid: 'ptj-1',
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-1'], pendingPods: 0, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-1', name: 'qwen-dup-0', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
        ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
      }],
      cards: [{
        deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
        mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192',
        podUids: ['pod-1'],
      }],
    }
    const ascendMemOnlyPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'ascend-mem-only', uid: 'ascend-mem-only' },
        namespace: 'npu',
        status: 'pending',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-ascend-mem'], pendingPods: 1, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-ascend-mem', name: 'ascend-mem-only-0', namespace: 'npu', ready: false, pending: true, status: 'pending',
        representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: null,
        containers: [{
          name: 'worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
          request: { resources: [{ name: 'huawei.com/Ascend910B3-memory', kind: 'memory', value: '16384', unit: 'MiB' }] },
        }],
      }],
      cards: [],
    }
    const terminatingUnboundPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'term-unbound', uid: 'term-unbound' },
        namespace: 'gpu',
        status: 'terminating',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-term'], pendingPods: 1, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-term', name: 'term-unbound-0', namespace: 'gpu', ready: false, pending: true, status: 'terminating',
        representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: null,
        containers: [{
          name: 'worker', kind: 'regular', status: 'terminating', allocationState: 'requested_unobserved', detailSupported: false,
          request: { resources: [{ name: 'nvidia.com/gpu', kind: 'count', value: '1', unit: '' }] },
        }],
      }],
      cards: [],
    }
    const amdUnboundPayload = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'amd-unbound', uid: 'amd-unbound' },
        namespace: 'amd',
        status: 'pending',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-amd'], pendingPods: 1, abnormalPods: 0 }],
      pods: [{
        podUid: 'pod-amd', name: 'amd-unbound-0', namespace: 'amd', ready: false, pending: true, status: 'pending',
        representativeContainer: 'worker', createTime: '2026-12-05T10:00:00Z',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: null,
        containers: [{
          name: 'worker', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false,
          request: { resources: [{ name: 'amd.com/gpu', kind: 'count', value: '1', unit: '' }] },
        }],
      }],
      cards: [],
    }
    const multiCardPayload = {
      summary: {
        owner: { apiVersion: 'kubeflow.org/v1', kind: 'PyTorchJob', name: 'qwen-multi', uid: 'ptj-multi' },
        namespace: 'ml-prod',
        status: 'success',
        pods: 2,
        readyPods: 2,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 2, vgpuCount: 2, computeCores: 100, coresKnown: true, memoryMib: '16384' },
        nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
        createTime: '2026-12-05T10:00:00Z',
      },
      groups: [{ key: 'all', kind: 'all', name: '', podUids: ['pod-m1', 'pod-m2'], pendingPods: 0, abnormalPods: 0 }],
      pods: [
        {
          podUid: 'pod-m1', name: 'qwen-multi-0', namespace: 'ml-prod', nodeName: 'node-1', nodeUid: 'uid-n1',
          ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
          containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
        },
        {
          podUid: 'pod-m2', name: 'qwen-multi-1', namespace: 'ml-prod', nodeName: 'node-2', nodeUid: 'uid-n2',
          ready: true, pending: false, status: 'success', representativeContainer: 'trainer',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
          containers: [{ name: 'trainer', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-dup', allocatedMem: 8192 }] }],
        },
      ],
      cards: [
        {
          deviceId: 'GPU-dup', nodeUid: 'uid-n1', nodeName: 'node-1', vendor: 'Ascend', model: 'Ascend-910B2',
          mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192', podUids: ['pod-m1'],
        },
        {
          deviceId: 'GPU-dup', nodeUid: 'uid-n2', nodeName: 'node-2', vendor: 'Ascend', model: 'Ascend-910B2',
          mode: 'template', memoryMib: '8192', memoryTotalMib: '65536', cardMemoryMib: '8192', podUids: ['pod-m2'],
        },
      ],
    }

    await page.route('**/api/v1/nodes', (route) => route.fulfill({
      json: {
        list: [
          { name: 'node-1', uid: 'uid-n1', ip: '10.0.0.1', isSchedulable: true, isReady: true },
          { name: 'node-2', uid: 'uid-n2', ip: '10.0.0.2', isSchedulable: true, isReady: true },
        ],
      },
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
      json: {
        items: [
          workloadGroupFixture({
            uid: 'old-rs-uid',
            name: 'qwen-dup',
            namespace: 'ml-prod',
            nodes: [{ uid: 'uid-n1', name: 'node-1' }, { uid: 'uid-n2', name: 'node-2' }],
          }),
        ],
        total: 1,
        statusCounts: { all: 1, pending: 0, waiting: 0, success: 1, abnormal: 0, closed: 0 },
        namespaceCounts: { default: 1, stable: 1 },
        nodeCounts: { 'node-1': 1, 'node-2': 1 },
        deviceCounts: { 'GPU-dup': 1 },
      },
    }))
    await page.route(workloadListPattern, (route) => {
      const url = new URL(route.request().url())
      if (url.searchParams.get('page_size') !== '100') {
        containerQueries.push(Object.fromEntries(url.searchParams))
      }
      return fulfillWorkloadFixture(route, {
        items: [
          {
            name: 'c-stable', appName: 'stable-app', podUid: 'p-stable', namespace: 'stable',
            nodeName: 'node-1', nodeUid: 'uid-n1', status: 'success',
            allocatedDevices: 1, allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192,
            type: 'A100', vendor: 'NVIDIA', deviceIds: ['GPU-1'], devices: [{ id: 'GPU-1', allocatedMem: 8192 }],
          },
          {
            name: 'c-work', appName: 'work-app', podUid: 'p-work', namespace: 'work',
            nodeName: 'node-2', nodeUid: 'uid-n2', status: 'success',
            allocatedDevices: 1, allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192,
            type: 'A100', vendor: 'NVIDIA', deviceIds: ['GPU-2'], devices: [{ id: 'GPU-2', allocatedMem: 8192 }],
          },
        ],
        total: 2,
      })
    })
    await page.route('**/api/v1/workloads/old-rs-uid*', (route) => {
      oldRsCalls += 1
      return route.fulfill({ json: redirectDetailPayload })
    })
    await page.route('**/api/v1/workloads/ptj-1*', (route) => {
      ptjCalls += 1
      return route.fulfill({ json: { ...redirectDetailPayload, redirectUid: '' } })
    })
    await page.route('**/api/v1/workloads/ptj-multi*', (route) => route.fulfill({ json: multiCardPayload }))
    await page.route('**/api/v1/workloads/ascend-mem-only*', (route) => route.fulfill({ json: ascendMemOnlyPayload }))
    await page.route('**/api/v1/workloads/amd-unbound*', (route) => route.fulfill({ json: amdUnboundPayload }))
    await page.route('**/api/v1/workloads/term-unbound*', (route) => route.fulfill({ json: terminatingUnboundPayload }))

    // Finding 1: Filtered workload click redirecting old-rs-uid -> ptj-1 preserves GPU selection & inspector with single fetch,
    // and back/revisit to /workloads/old-rs-uid redirects cleanly to ptj-1 (never stuck on old-rs-uid).
    await page.goto(`${target}${basePath}workloads?deviceId=GPU-dup&nodeName=node-2`, { waitUntil: 'networkidle' })
    await page.locator('.workload-table a.workload-group-name', { hasText: 'qwen-dup' }).click()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1') && url.searchParams.get('deviceId') === 'GPU-dup' && url.searchParams.get('nodeUid') === 'uid-n2')
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(oldRsCalls, 1)
    assert.equal(ptjCalls, 0)

    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads'))
    await page.goto(`${target}${basePath}workloads/old-rs-uid?deviceId=GPU-dup&nodeUid=uid-n2`, { waitUntil: 'networkidle' })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-1'))
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(oldRsCalls, 2)
    assert.equal(ptjCalls, 0)

    // Edge-case 2: Navigating Back on the same mounted WorkloadDetail instance clears stale selection & inspector.
    await page.goto(`${target}${basePath}workloads/ptj-multi?deviceId=GPU-dup`, { waitUntil: 'networkidle' })
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 0)
    assert.equal(await page.locator('.workload-inspector').count(), 0)
    await page.evaluate(async() => {
      window.__sameWorkloadDetailInstance = 'ptj-multi-spa'
      const app = document.querySelector('#app')?.__vue_app__
      await app?.config.globalProperties.$router.push('/workloads/ptj-multi?deviceId=GPU-dup&nodeUid=uid-n2')
    })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-multi') && url.searchParams.get('nodeUid') === 'uid-n2')
    await page.locator('.workload-inspector .inspector-section--split').waitFor()
    assert.equal(await page.evaluate(() => window.__sameWorkloadDetailInstance), 'ptj-multi-spa')
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 1)
    assert.equal(await page.locator('.topology-node-box', { hasText: 'node-2' }).locator('.gpu-card.is-selected').count(), 1)
    assert.equal(await page.locator('.topology-node-box', { hasText: 'node-1' }).locator('.gpu-card.is-selected').count(), 0)
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/ptj-multi') && !url.searchParams.has('nodeUid'))
    await page.locator('.workload-inspector').waitFor({ state: 'detached' })
    await page.locator('.topology-canvas').waitFor()
    assert.equal(await page.evaluate(() => window.__sameWorkloadDetailInstance), 'ptj-multi-spa')
    assert.equal(await page.locator('.gpu-card.is-selected').count(), 0)
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // Finding 2: Memory-only Ascend & active unbound amd.com/gpu pending Pods show scheduling.resourceNames hint; terminating nvidia.com/gpu unbound Pod does NOT.
    await page.goto(`${target}${basePath}workloads/ascend-mem-only`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-alert__note').waitFor()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'ascend-mem-only-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/amd-unbound`, { waitUntil: 'networkidle' })
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-alert__note').waitFor()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)
    await page.locator('.topology-pod', { hasText: 'amd-unbound-0' }).click()
    assert.match(await page.locator('.workload-inspector .inspector-alert__note').textContent(), /scheduling\.resourceNames/)

    await page.goto(`${target}${basePath}workloads/term-unbound`, { waitUntil: 'networkidle' })
    const termPodCard = page.locator('.topology-pod', { hasText: 'term-unbound-0' })
    await termPodCard.waitFor()
    assert.equal((await termPodCard.locator('.topology-pod__sub').textContent()).trim(), 'Terminating')
    assert.equal(await termPodCard.locator('.topology-pod__sub.is-pending').count(), 0)
    assert.equal(await termPodCard.locator('.topology-pod__resource.is-warning').count(), 0)
    assert.equal((await termPodCard.locator('.topology-pod__resource').textContent()).trim(), 'No accelerator')
    await page.locator('.topology-root').click()
    await page.locator('.workload-inspector .inspector-issue').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert__note').count(), 0)
    await termPodCard.click()
    await page.locator('.workload-inspector').waitFor()
    assert.equal(await page.locator('.workload-inspector .inspector-alert').count(), 0)

    // Finding 5 & Edge-case 1: /workloads?view=containers unions namespaceCounts (default, stable) with tableData namespaces (work).
    await page.goto(`${target}${basePath}workloads?view=containers`, { waitUntil: 'networkidle' })
    await page.locator('.workload-filters .filter-popover-trigger').click()
    const wfPopover = page.locator('.filter-popover')
    await wfPopover.waitFor()
    await wfPopover.locator('.filter-rail-item', { hasText: 'Namespace' }).click()
    await wfPopover.getByRole('option', { name: /^default\b/ }).waitFor()
    await wfPopover.getByRole('option', { name: /^stable\b/ }).waitFor()
    const workOpt = wfPopover.getByRole('option', { name: 'work', exact: true })
    await workOpt.waitFor()
    await workOpt.click()
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'work', 'Container view must allow filtering by table-derived work namespace')
    await waitUntil(() => containerQueries.some((query) => query.namespace === 'work'), 'Expected a container list request with namespace=work')
    const workQuery = containerQueries.findLast((query) => query.namespace === 'work')
    assert.equal(workQuery.namespace, 'work')
  })

  // Finding 4: FilterPopover keyboard flow on Accelerators (Enter -> focus inside dialog, Tab cycling past last option stays inside, Esc returns focus, ArrowDown+Enter filters).
  await suite.withPage({ locale: 'en-US', viewport: { width: 1366, height: 900 } }, async(accelPage) => {
    await mockLocalSearchLists(accelPage)
    await accelPage.goto(`${target}${basePath}accelerators`, { waitUntil: 'networkidle' })
    const trigger = accelPage.locator('.table-toolbar .filter-popover-trigger')
    await trigger.focus()
    await accelPage.keyboard.press('Enter')
    const dialog = accelPage.locator('[role="dialog"].filter-popover')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement))), 'Focus must move inside FilterPopover dialog')
    const focusableCount = await dialog.locator('button:not([disabled]), input:not([disabled])').count()
    for (let step = 0; step < focusableCount + 2; step += 1) {
      await accelPage.keyboard.press('Tab')
      const tabInsideDialog = await accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement)))
      assert.equal(tabInsideDialog, true, `Tab step ${step} must keep focus inside FilterPopover dialog`)
    }
    await accelPage.keyboard.press('Shift+Tab')
    const shiftTabInsideDialog = await accelPage.evaluate(() => Boolean(document.querySelector('[role="dialog"].filter-popover')?.contains(document.activeElement)))
    assert.equal(shiftTabInsideDialog, true)
    await accelPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    const focusReturned = await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger')))
    assert.equal(focusReturned, true)

    await accelPage.keyboard.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    const searchInput = dialog.locator('.filter-popover__search-input')
    await searchInput.fill('a100')
    await accelPage.keyboard.press('ArrowDown')
    await accelPage.keyboard.press('Enter')
    await waitUntil(() => new URL(accelPage.url()).searchParams.get('type') === 'NVIDIA-A100-SXM4-80GB', 'ArrowDown + Enter must filter accelerators to NVIDIA-A100-SXM4-80GB')
    assert.equal(await accelPage.locator('.accelerator-table tbody tr').count(), 1)

    // F03 live regression: immediately reopen after Esc (0ms and 150ms gaps) must keep focus on search input,
    // keep ArrowDown working, and allow Esc to close back to the trigger.
    for (const gapMs of [0, 150]) {
      await accelPage.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      assert.equal(await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger'))), true)
      if (gapMs > 0) await new Promise((resolve) => setTimeout(resolve, gapMs))
      await accelPage.keyboard.press('Enter')
      await dialog.waitFor({ state: 'visible' })
      // Wait beyond TDesign's 200ms transition to ensure focus does not drop to document.body.
      await new Promise((resolve) => setTimeout(resolve, 260))
      const afterReopen = await accelPage.evaluate(() => ({
        tag: document.activeElement?.tagName,
        isSearch: Boolean(document.activeElement?.classList?.contains('filter-popover__search-input')),
      }))
      assert.equal(afterReopen.isSearch, true, `gapMs=${gapMs}: search input must hold focus after quick reopen, got ${JSON.stringify(afterReopen)}`)
      await accelPage.keyboard.press('ArrowDown')
      const highlighted = await accelPage.evaluate(() => document.activeElement?.getAttribute('aria-activedescendant'))
      assert.ok(highlighted, `gapMs=${gapMs}: ArrowDown must highlight an option after quick reopen`)
    }
    await accelPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    assert.equal(await accelPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover-trigger'))), true)
  })

  // F03 live regression: Tab through a long overflowing option list at 1280x800 must scroll every focused option into view,
  // and quick reopen after selecting a namespace + Esc (0ms / 150ms) must hold focus on the search input.
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(scrollPage) => {
    const manyNamespaces = Array.from({ length: 18 }, (_, i) => `ns-${String(i + 1).padStart(2, '0')}`)
    await scrollPage.route('**/api/v1/workloads**', (route) => {
      const url = new URL(route.request().url())
      if (url.pathname.endsWith('/api/v1/workloads')) {
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            items: manyNamespaces.slice(0, 10).map((ns, i) => ({
              owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: `app-${i}`, uid: `uid-${i}` },
              namespace: ns,
              status: 'success',
              pods: 1,
              readyPods: 1,
              pendingPods: 0,
              abnormalPods: 0,
              allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
              nodes: [{ uid: 'node-1', name: 'gpu-node-01' }],
            })),
            total: manyNamespaces.length,
            statusCounts: { all: manyNamespaces.length, success: manyNamespaces.length },
            namespaceCounts: Object.fromEntries(manyNamespaces.map((ns) => [ns, 1])),
          }),
        })
      }
      return route.continue()
    })
    await scrollPage.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    const trigger = scrollPage.locator('.workload-filters .filter-popover-trigger')
    await trigger.focus()
    await scrollPage.keyboard.press('Enter')
    const dialog = scrollPage.locator('[role="dialog"].filter-popover')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => scrollPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))), 'Search input must receive focus')
    const optionCount = await dialog.locator('[role="option"]').count()
    assert.ok(optionCount >= 18, `Expected >= 18 namespace options to force overflow, got ${optionCount}`)
    const totalFocusables = await dialog.locator('button:not([disabled]), input:not([disabled])').count()
    let scrolledCount = 0
    for (let step = 0; step < totalFocusables + 2; step += 1) {
      await scrollPage.keyboard.press('Tab')
      const state = await scrollPage.evaluate(() => {
        const active = document.activeElement
        const list = document.querySelector('.filter-popover__options')
        if (!active || !list || active.getAttribute('role') !== 'option') return { isOption: false }
        const itemRect = active.getBoundingClientRect()
        const listRect = list.getBoundingClientRect()
        return {
          isOption: true,
          text: active.textContent?.trim(),
          scrollTop: list.scrollTop,
          visible: itemRect.top >= listRect.top - 1 && itemRect.bottom <= listRect.bottom + 1,
          itemTop: itemRect.top,
          itemBottom: itemRect.bottom,
          listTop: listRect.top,
          listBottom: listRect.bottom,
        }
      })
      if (state.isOption) {
        assert.equal(state.visible, true, `Tab step ${step} option must be scrolled into view: ${JSON.stringify(state)}`)
        if (state.scrollTop > 0) scrolledCount += 1
      }
    }
    assert.ok(scrolledCount > 0, 'Expected overflowing option list to scroll while Tabbing through 18 namespaces')

    // Close and reopen cleanly, then select ns-01 via keyboard, Esc, and immediately reopen on /workloads (0ms and 150ms gaps).
    await scrollPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
    await scrollPage.keyboard.press('Enter')
    await dialog.waitFor({ state: 'visible' })
    await waitUntil(() => scrollPage.evaluate(() => Boolean(document.activeElement?.classList?.contains('filter-popover__search-input'))), 'Search input must focus on reopen')
    await scrollPage.keyboard.press('ArrowDown')
    await scrollPage.keyboard.press('ArrowDown')
    await scrollPage.keyboard.press('Enter')
    await waitUntil(() => new URL(scrollPage.url()).searchParams.get('namespace') === 'ns-01', 'Namespace filter ns-01 must apply')
    for (const gapMs of [0, 150]) {
      await scrollPage.keyboard.press('Escape')
      await dialog.waitFor({ state: 'hidden' })
      if (gapMs > 0) await new Promise((resolve) => setTimeout(resolve, gapMs))
      await scrollPage.keyboard.press('Enter')
      await dialog.waitFor({ state: 'visible' })
      await new Promise((resolve) => setTimeout(resolve, 260))
      const afterReopen = await scrollPage.evaluate(() => ({
        tag: document.activeElement?.tagName,
        isSearch: Boolean(document.activeElement?.classList?.contains('filter-popover__search-input')),
      }))
      assert.equal(afterReopen.isSearch, true, `workloads gapMs=${gapMs}: search input must hold focus after quick reopen, got ${JSON.stringify(afterReopen)}`)
      await scrollPage.keyboard.press('ArrowDown')
      assert.ok(await scrollPage.evaluate(() => document.activeElement?.getAttribute('aria-activedescendant')))
    }
    await scrollPage.keyboard.press('Escape')
    await dialog.waitFor({ state: 'hidden' })
  })
})

test('PR #400 regressions: refresh clears stale pod dimming, navigation closes scheduling drawer, and FilterPopover ignores IME Enter', async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1440, height: 1000 } }, async(page) => {

    let dropSelectedPod = false
    const makeDetailA = () => ({
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'svc-a', uid: 'dep-a' },
        namespace: 'prod',
        status: 'success',
        pods: dropSelectedPod ? 1 : 2,
        readyPods: dropSelectedPod ? 1 : 2,
        pendingPods: 0,
        abnormalPods: 0,
        allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
        nodes: [{ uid: 'n1', name: 'node-1' }],
      },
      groups: [{
        key: 'rs-a',
        kind: 'revision',
        name: 'rs-a',
        newest: true,
        podUids: dropSelectedPod ? ['pod-keep'] : ['pod-keep', 'pod-drop'],
      }],
      pods: [
        {
          podUid: 'pod-keep', name: 'svc-a-keep', namespace: 'prod', nodeUid: 'n1', nodeName: 'node-1',
          ready: true, pending: false, status: 'success', representativeContainer: 'app',
          allocated: { hasAllocation: true, cardCount: 1, vgpuCount: 1, computeCores: 50, coresKnown: true, memoryMib: '8192' },
          containers: [{ name: 'app', kind: 'regular', status: 'success', allocationState: 'allocated', detailSupported: true, devices: [{ id: 'GPU-a0', allocatedMem: 8192 }] }],
        },
        ...(dropSelectedPod ? [] : [{
          podUid: 'pod-drop', name: 'svc-a-drop', namespace: 'prod', nodeUid: 'n1', nodeName: 'node-1',
          ready: true, pending: false, status: 'success', representativeContainer: 'app',
          allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
          containers: [{ name: 'app', kind: 'regular', status: 'success', allocationState: 'unrequested', detailSupported: false }],
        }]),
      ],
      cards: [
        {
          deviceId: 'GPU-a0', nodeUid: 'n1', nodeName: 'node-1', vendor: 'NVIDIA', model: 'A100',
          mode: 'hami-core', memoryMib: '8192', memoryTotalMib: '81920', cardMemoryMib: '8192',
          otherWorkloadCount: 0, otherWorkloadCountComplete: true, cardMemoryComplete: true, podUids: ['pod-keep'],
        },
      ],
    })
    const detailB = {
      summary: {
        owner: { apiVersion: 'apps/v1', kind: 'Deployment', name: 'svc-b', uid: 'dep-b' },
        namespace: 'prod',
        status: 'pending',
        pods: 1,
        readyPods: 0,
        pendingPods: 1,
        abnormalPods: 0,
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        nodes: [],
      },
      groups: [{ key: 'rs-b', kind: 'revision', name: 'rs-b', newest: true, podUids: ['pod-b-pend'], pendingPods: 1 }],
      pods: [{
        podUid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod',
        ready: false, pending: true, status: 'pending', representativeContainer: 'trainer',
        allocated: { hasAllocation: false, cardCount: 0, vgpuCount: 0, coresKnown: true, memoryMib: '0' },
        scheduling: { uid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', stage: 'unschedulable', schedulerName: 'hami-scheduler' },
        containers: [{ name: 'trainer', kind: 'regular', status: 'pending', allocationState: 'requested_unobserved', detailSupported: false }],
      }],
      cards: [],
    }

    await page.route(workloadGroupListPattern, (route) => route.fulfill({
      json: {
        items: [
          workloadGroupFixture({ uid: 'dep-a', name: 'svc-a', namespace: 'prod' }),
          workloadGroupFixture({ uid: 'dep-b', name: 'svc-b', namespace: 'prod', status: 'pending' }),
        ],
        total: 2,
        statusCounts: { all: 2, success: 1, pending: 1, waiting: 0, abnormal: 0, closed: 0 },
        namespaceCounts: { prod: 2, staging: 1 },
        nodeCounts: { 'node-1': 1 },
        deviceCounts: { 'GPU-a0': 1 },
        namespaceAllocations: [{ namespace: 'prod', workloads: 2, memoryMib: '8192', computeCores: 50, coresKnown: true }],
        clusterCapacity: { memoryMib: '81920', computeCores: 100 },
      },
    }))
    await page.route('**/api/v1/workloads/dep-a*', (route) => route.fulfill({ json: makeDetailA() }))
    await page.route('**/api/v1/workloads/dep-b*', (route) => route.fulfill({ json: detailB }))
    await page.route('**/api/v1/scheduling/pods/prod/svc-b-pend-0*', (route) => route.fulfill({
      json: {
        pod: {
          uid: 'pod-b-pend', name: 'svc-b-pend-0', namespace: 'prod', stage: 'unschedulable', schedulerName: 'hami-scheduler',
          condition: { status: 'False', reason: 'Unschedulable', message: 'Insufficient nvidia.com/gpu' },
        },
        eventStatus: 'empty',
        events: [],
        eventsIncomplete: false,
      },
    }))

    // 1. IME composition Enter inside FilterPopover must NOT select an option; regular Enter must.
    await page.goto(`${target}${basePath}workloads`, { waitUntil: 'networkidle' })
    await page.locator('.workload-filters .filter-popover-trigger').click()
    const popover = page.locator('[role="dialog"].filter-popover')
    await popover.waitFor({ state: 'visible' })
    await popover.locator('.filter-rail-item', { hasText: 'Namespace' }).click()
    const searchInput = popover.locator('.filter-popover__search-input')
    await searchInput.fill('stag')
    await searchInput.evaluate((el) => {
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true }))
      const legacyEvent = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
      Object.defineProperty(legacyEvent, 'keyCode', { value: 229 })
      el.dispatchEvent(legacyEvent)
    })
    assert.equal(new URL(page.url()).searchParams.get('namespace'), null, 'IME Enter must not select filter option')
    await searchInput.press('Enter')
    await waitUntil(() => new URL(page.url()).searchParams.get('namespace') === 'staging', 'Regular Enter must select matching filter option')
    await page.keyboard.press('Escape')

    // 2. Refresh removing selected Pod must clear topology dimming (no stale selectedId dimming).
    await page.goto(`${target}${basePath}workloads/dep-a`, { waitUntil: 'networkidle' })
    await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).click()
    await page.locator('.workload-inspector').waitFor()
    assert.ok(await page.locator('.topology-canvas .is-dimmed').count() > 0)
    dropSelectedPod = true
    await page.getByRole('button', { name: 'Refresh', exact: true }).click()
    await waitUntil(async() => await page.locator('.topology-pod', { hasText: 'svc-a-drop' }).count() === 0, 'Refresh did not remove deleted pod')
    assert.equal(await page.locator('.topology-canvas .is-dimmed').count(), 0, 'Topology must not stay dimmed after selected pod disappears')
    assert.equal(await page.locator('.workload-inspector').count(), 0)

    // 3. Navigating Back to workload A closes workload B's SchedulingDrawer on the reused WorkloadDetail instance.
    await page.evaluate(() => {
      const app = document.querySelector('#app')?.__vue_app__
      return app?.config?.globalProperties?.$router?.push('/workloads/dep-b')
    })
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-b'))
    await page.locator('.topology-pod', { hasText: 'svc-b-pend-0' }).click()
    await page.locator('.workload-inspector').getByRole('button', { name: 'Check scheduling', exact: true }).click()
    const drawer = page.getByRole('dialog')
    await drawer.waitFor({ state: 'visible' })
    await drawer.getByText('No events found. They may not have been recorded yet or may have expired.').waitFor()
    await page.goBack()
    await page.waitForURL((url) => url.pathname.endsWith('/workloads/dep-a'))
    await drawer.waitFor({ state: 'hidden' })
    await page.locator('.topology-pod', { hasText: 'svc-a-keep' }).waitFor({ state: 'visible' })
  })
})

test('heterogeneous container detail renders accurate models, memory, occupancy, and keyboard accelerator links', { timeout: 60_000 }, async() => {
  const target = await suite.getTarget()
  await suite.withPage({ locale: 'en-US', viewport: { width: 1280, height: 800 } }, async(page) => {
    const hcuId = '38f99b2a-1832-5d4c-aac1-8d6198fbe279'
    const migId = 'GPU-781e12ad-6cd5-529a-b977-fb6f0617301f'
    const migNodeUid = 'fec7cf6b-dea1-4fd7-9fcb-0edbed919b54'
    const hcuNodeUid = '798aeaab-f396-42e5-91a6-417bfb94cf92'
    const migPlusHcu = {
      name: 'worker-0',
      appName: 'mig-plus-hcu',
      podUid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab',
      namespace: 'lab-l0',
      nodeName: 'nvidia-a100-mig-bad-000',
      nodeUid: migNodeUid,
      status: 'success',
      type: 'NVIDIA',
      vendor: '',
      allocatedDevices: 2,
      allocatedCores: 34,
      allocatedCoresKnown: true,
      allocatedMem: 14336,
      allocationShape: '',
      deviceIds: [hcuId, migId],
      images: ['registry.k8s.io/pause:3.10'],
      createTime: '2026-10-26T00:47:22+08:00',
      devices: [
        { id: hcuId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
        { id: migId, type: 'NVIDIA', allocatedCores: 14, allocatedCoresKnown: true, allocatedMem: 10240, allocationShape: 'mig', template: '1g.10gb', migStart: 0, migSize: 1 },
      ],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'mig-plus-hcu', uid: '35c7fb8e-e8ed-4259-8fbc-ec6ee723eaab' },
    }
    const hcuShare = {
      name: 'worker-0',
      appName: 'hcu-share',
      podUid: '3843a101-0c7d-4d7f-a15a-5f52a59f9a66',
      namespace: 'lab-team-a',
      nodeName: 'hygon-k100-000',
      nodeUid: hcuNodeUid,
      status: 'success',
      type: 'HCU',
      vendor: 'HCU',
      allocatedDevices: 1,
      allocatedCores: 25,
      allocatedCoresKnown: true,
      allocatedMem: 8192,
      allocationShape: '',
      deviceIds: [hcuId],
      images: ['registry.k8s.io/pause:3.10'],
      createTime: '2026-09-17T23:45:31+08:00',
      devices: [
        { id: hcuId, type: 'HCU', allocatedCores: 25, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: '', template: '' },
      ],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'hcu-share', uid: '3843a101-0c7d-4d7f-a15a-5f52a59f9a66' },
    }

    const dupId = 'GPU-dup-container'
    const wrongNodeId = 'HCU-other-node-200'
    const delayedNodeUid = 'uid-node-lag'
    const delayedNodeName = 'node-watch-lag'
    const delayedNodeContainer = {
      name: 'worker-0',
      appName: 'lagging-node-pod',
      podUid: 'pod-node-lag',
      namespace: 'lab-l0',
      nodeName: delayedNodeName,
      nodeUid: '',
      status: 'success',
      type: 'NVIDIA',
      vendor: '',
      allocatedDevices: 2,
      allocatedCores: 70,
      allocatedCoresKnown: true,
      allocatedMem: 12288,
      allocationShape: '',
      deviceIds: [dupId, wrongNodeId],
      images: ['registry.k8s.io/pause:3.10'],
      createTime: '2026-10-26T00:47:22+08:00',
      devices: [
        { id: dupId, type: 'NVIDIA', allocatedCores: 50, allocatedCoresKnown: true, allocatedMem: 8192, allocationShape: 'soft', template: '' },
        { id: wrongNodeId, type: 'HCU-K100_AI', allocatedCores: 20, allocatedCoresKnown: true, allocatedMem: 4096, allocationShape: '', template: '' },
      ],
      owner: { apiVersion: 'v1', kind: 'Pod', name: 'lagging-node-pod', uid: 'pod-node-lag' },
    }

    let releaseDevices
    const gateDevices = new Promise((resolve) => { releaseDevices = resolve })
    let releaseDeviceLookup
    const gateDeviceLookup = new Promise((resolve) => { releaseDeviceLookup = resolve })
    let releaseLagNodes
    const gateLagNodes = new Promise((resolve) => { releaseLagNodes = resolve })
    const dupContainerQueries = []
    await page.route('**/api/v1/nodes', async(route) => {
      await gateLagNodes
      return route.fulfill({
        json: {
          list: [{ uid: delayedNodeUid, name: delayedNodeName, ip: '10.0.0.9' }],
          total: 1,
        },
      })
    })
    await page.route('**/api/v1/containers/*/*', (route) => {
      const pathname = new URL(route.request().url()).pathname
      if (pathname.includes(migPlusHcu.podUid)) return route.fulfill({ json: migPlusHcu })
      if (pathname.includes(hcuShare.podUid)) return route.fulfill({ json: hcuShare })
      if (pathname.includes(delayedNodeContainer.podUid)) return route.fulfill({ json: delayedNodeContainer })
      return route.continue()
    })
    await page.route('**/api/v1/devices', async(route) => {
      await gateDevices
      return route.fulfill({
        json: {
          list: [
            { uuid: hcuId, nodeUid: hcuNodeUid, nodeName: 'hygon-k100-000', type: 'HCU-K100_AI', vendor: 'HCU', health: true },
            { uuid: migId, nodeUid: migNodeUid, nodeName: 'nvidia-a100-mig-bad-000', type: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', health: true },
          ],
        },
      })
    })
    await page.route('**/api/v1/device?*', async(route) => {
      const params = new URL(route.request().url()).searchParams
      const id = params.get('id')
      const nodeUid = params.get('node_uid') || ''
      if (id === migId || (id === hcuId && nodeUid === migNodeUid)) {
        await gateDeviceLookup
      }
      if (id === migId) {
        return route.fulfill({
          json: {
            uuid: migId,
            nodeUid: migNodeUid,
            nodeName: 'nvidia-a100-mig-bad-000',
            type: 'NVIDIA-A100-SXM4-80GB',
            vendor: 'NVIDIA',
            mode: 'mig',
            health: false,
            vgpuUsed: 1,
            vgpuTotal: 7,
            coreUsed: 14,
            coreTotal: 100,
            coreUsedKnown: true,
            memoryUsed: 10240,
            memoryTotal: 81920,
            migProfiles: [{ name: '1g.10gb', memoryMb: 10240, sliceCount: 1, core: 14, placements: [{ start: 0, size: 1 }, { start: 1, size: 1 }] }],
          },
        })
      }
      if (id === hcuId && nodeUid === hcuNodeUid) {
        return route.fulfill({
          json: {
            uuid: hcuId,
            nodeUid: hcuNodeUid,
            nodeName: 'hygon-k100-000',
            type: 'HCU-K100_AI',
            vendor: 'HCU',
            mode: '',
            health: false,
            vgpuUsed: 1,
            vgpuTotal: 4,
            coreUsed: 25,
            coreTotal: 100,
            coreUsedKnown: true,
            memoryUsed: 8192,
            memoryTotal: 65536,
          },
        })
      }
      if (id === hcuId && nodeUid === migNodeUid) {
        return route.fulfill({
          status: 404,
          json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'Accelerator device was not found' },
        })
      }
      if (id === wrongNodeId) {
        if (!nodeUid) {
          // Sole global match lives on another node; container detail must reject it by nodeName.
          return route.fulfill({
            json: {
              uuid: wrongNodeId,
              nodeUid: 'uid-other-node',
              nodeName: 'other-node',
              type: 'HCU-WRONG-NODE',
              vendor: 'HCU',
              mode: '',
              health: true,
              vgpuUsed: 1,
              vgpuTotal: 4,
              coreUsed: 20,
              coreTotal: 100,
              coreUsedKnown: true,
              memoryUsed: 4096,
              memoryTotal: 65536,
            },
          })
        }
        return route.fulfill({
          status: 404,
          json: { code: 404, reason: 'RESOURCE_GPU_NOT_FOUND', message: 'Accelerator device was not found' },
        })
      }
      if (id === dupId) {
        if (!nodeUid) {
          return route.fulfill({
            status: 409,
            json: { code: 409, reason: 'AMBIGUOUS_DEVICE_ID', message: 'Multiple devices share this ID' },
          })
        }
        if (nodeUid === delayedNodeUid) {
          return route.fulfill({
            json: {
              uuid: dupId,
              nodeUid: delayedNodeUid,
              nodeName: delayedNodeName,
              type: 'NVIDIA-H100-80GB',
              vendor: 'NVIDIA',
              mode: 'hami-core',
              health: true,
              vgpuUsed: 1,
              vgpuTotal: 4,
              coreUsed: 50,
              coreTotal: 100,
              coreUsedKnown: true,
              memoryUsed: 8192,
              memoryTotal: 81920,
            },
          })
        }
      }
      return route.continue()
    })
    await page.route('**/api/v1/containers?*', (route) => {
      const params = new URL(route.request().url()).searchParams
      const deviceId = params.get('device_id')
      const nodeUid = params.get('node_uid')
      const nodeName = params.get('node_name')
      if (deviceId === hcuId && nodeUid === migNodeUid) {
        // Return empty list to also verify 404 fallback merges the current container holder.
        return fulfillWorkloadFixture(route, { items: [], total: 0 })
      }
      if (deviceId === migId && nodeUid === migNodeUid) {
        return fulfillWorkloadFixture(route, {
          items: [{ ...migPlusHcu, vendor: 'NVIDIA', devices: [migPlusHcu.devices[1]], deviceIds: [migId] }],
          total: 1,
        })
      }
      if (deviceId === hcuId && nodeUid === hcuNodeUid) {
        return fulfillWorkloadFixture(route, { items: [hcuShare], total: 1 })
      }
      if (deviceId === dupId) {
        dupContainerQueries.push({ nodeUid: nodeUid || '', nodeName: nodeName || '' })
        return fulfillWorkloadFixture(route, {
          items: [{ ...delayedNodeContainer, nodeUid: delayedNodeUid }],
          total: 1,
        })
      }
      if (deviceId === wrongNodeId) {
        return fulfillWorkloadFixture(route, { items: [], total: 0 })
      }
      return route.continue()
    })

    try {
      await page.goto(`${target}${basePath}workloads/${migPlusHcu.podUid}/containers/${migPlusHcu.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

      // Before /api/v1/devices arrives, per-device types prevent flashing fake "NVIDIA x 2".
      const readModels = () => page.locator('.gpu-model-item').evaluateAll((items) => items.map((item) => (
        `${item.querySelector('.t-tag')?.textContent?.trim()} ${item.querySelector('.gpu-count')?.textContent?.trim()}`
      )))
      assert.deepEqual(await readModels(), ['HCU-K100_AI × 1', 'NVIDIA × 1'])

      // Heterogeneous multi-card memory shows accurate total instead of fabricated 7 GiB average.
      const memoryCard = page.locator('.workload-overview .row-card').nth(2)
      assert.equal((await memoryCard.locator('.row-card-title').textContent()).trim(), '14 GiB')
      assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), 'Total Card Memory')
      assert.doesNotMatch(await page.locator('.workload-overview').textContent(), /7 GiB/)

      // Release /api/v1/devices and confirm node-scoped model enrichment without clipping at 1280px.
      releaseDevices()
      await waitUntil(async() => (await readModels()).includes('NVIDIA-A100-SXM4-80GB × 1'), 'Expected NVIDIA device model to enrich after inventory loads')
      assert.deepEqual(await readModels(), ['HCU-K100_AI × 1', 'NVIDIA-A100-SXM4-80GB × 1'])
      const modelsClipped = await page.locator('.gpu-model-container').evaluate((el) => el.scrollWidth > el.clientWidth + 1)
      assert.equal(modelsClipped, false, 'Heterogeneous device model tags must wrap cleanly without clipping')

      // Verify 1280px desktop keeps all 5 resource overview cards on one single row.
      const desktopRowTops = await page.locator('.workload-overview .row-card').evaluateAll((cards) => (
        cards.map((card) => Math.round(card.getBoundingClientRect().top))
      ))
      assert.equal(new Set(desktopRowTops).size, 1, `1280px resource cards should stay on one row: ${JSON.stringify(desktopRowTops)}`)

      // P2-15 pending lookup: while node-scoped /api/v1/device is still in-flight, both DeviceSplit and Related GPU render plain text (zero bare/speculative links).
      assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] a.device-split__uuid').count(), 0, 'Pending DeviceSplit cards must not render bare UUID links')
      assert.equal(await page.locator('.workload-split .device-split[aria-busy="true"] span.device-split__uuid--plain').count(), 2)
      const trigger = page.locator('.gpu-eye-trigger')
      await trigger.focus()
      assert.equal(await trigger.getAttribute('aria-expanded'), 'false')
      assert.equal(await trigger.getAttribute('aria-haspopup'), null, 'Disclosure table button must not announce menu semantics')
      await page.keyboard.press('Enter')
      const popup = page.locator('.relative-gpu-tooltip-content')
      await popup.waitFor({ state: 'visible' })
      assert.equal(await trigger.getAttribute('aria-expanded'), 'true')
      assert.equal(await trigger.getAttribute('aria-controls'), 'related-gpu-popover-content')
      const popupTitle = (await popup.locator('.popup-title').textContent()).trim()
      assert.equal(popupTitle, 'Related GPU')
      assert.doesNotMatch(popupTitle, /：/)
      assert.equal(await popup.locator('a.node-link-container').count(), 0, 'Pending node-scoped lookups must not render speculative links')
      assert.equal(await popup.locator('span.node-link-container--plain').count(), 2)

      // Release /api/v1/device lookups: registered MIG card upgrades reactively to a real RouterLink while confirmed-404 HCU stays plain text.
      releaseDeviceLookup()
      const migLink = popup.locator('a.node-link-container').first()
      await migLink.waitFor({ state: 'visible' })
      assert.equal(await popup.locator('a.node-link-container').count(), 1, 'Only node-confirmed accelerators should render links')
      assert.equal(await popup.locator('span.node-link-container--plain', { hasText: hcuId }).count(), 1, 'Confirmed-missing 404 device must stay plain text in Related GPU popup')
      const migHref = await migLink.getAttribute('href')
      assert.equal(migHref, `${basePath}accelerators/${migId}?nodeUid=${migNodeUid}`)
      const popupRows = await popup.locator('tbody tr').allTextContents()
      assert.ok(popupRows.some((row) => row.includes('HCU-K100_AI') && row.includes(hcuId)))
      assert.ok(popupRows.some((row) => row.includes('NVIDIA-A100-SXM4-80GB') && row.includes(migId)))
      await page.keyboard.press('Tab')
      assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab from Related GPU trigger must focus the registered accelerator link')
      await page.keyboard.press('Escape')
      await popup.waitFor({ state: 'detached' })
      assert.equal(await trigger.getAttribute('aria-expanded'), 'false')
      assert.equal(await trigger.evaluate((el) => el === document.activeElement), true, 'Escape must restore focus to Related GPU trigger')
      // Closed popup must leave no focusable accelerator links in the DOM.
      assert.equal(await page.locator('.related-gpu-popover a.node-link-container').count(), 0)

      // Rapid Esc -> 0ms -> Space and Esc -> 100ms -> Enter reopen must keep the popup mounted and keyboard-navigable (no destroy-on-close race).
      await page.keyboard.press('Space')
      await popup.waitFor({ state: 'visible' })
      await delay(250)
      assert.equal(await popup.isVisible(), true, 'Immediate 0ms Space reopen must remain visible after leave transition window')
      await page.keyboard.press('Tab')
      assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab after 0ms Space reopen must reach the registered accelerator link')
      await page.keyboard.press('Escape')
      await popup.waitFor({ state: 'detached' })
      assert.equal(await trigger.evaluate((el) => el === document.activeElement), true)
      await delay(100)
      await page.keyboard.press('Enter')
      await popup.waitFor({ state: 'visible' })
      await delay(250)
      assert.equal(await popup.isVisible(), true, '100ms Enter reopen must remain visible after leave transition window')
      await page.keyboard.press('Tab')
      assert.equal(await migLink.evaluate((el) => el === document.activeElement), true, 'Tab after 100ms Enter reopen must reach the registered accelerator link')
      await page.keyboard.press('Escape')
      await popup.waitFor({ state: 'detached' })
      assert.equal(await trigger.evaluate((el) => el === document.activeElement), true)

      // Split & Occupancy keeps BOTH cards (including empty allocationShape HCU) without fake charts or false Abnormal badges.
      const splits = page.locator('.workload-split .device-split[aria-busy="false"]')
      await waitUntil(async() => (await splits.count()) === 2, 'Both HCU and MIG cards must render in Split & Occupancy')
      const hcuSplit = splits.filter({ hasText: hcuId })
      const migSplit = splits.filter({ hasText: migId })
      assert.equal(await hcuSplit.count(), 1)
      assert.equal(await migSplit.count(), 1)
      assert.match(await hcuSplit.textContent(), /HCU-K100_AI/)
      assert.match(await hcuSplit.textContent(), /4 GiB/)
      assert.match(await hcuSplit.textContent(), /Compute 20%/)
      assert.equal(await hcuSplit.locator('.split-row.is-current').count(), 1, '404 fallback must retain the current container as holder')
      assert.equal(await hcuSplit.locator('a.device-split__uuid').count(), 0, 'Confirmed-missing 404 device must not render a dead accelerator link')
      assert.equal((await hcuSplit.locator('span.device-split__uuid--plain').textContent()).trim(), hcuId)
      assert.equal(await hcuSplit.locator('.split-mig, .split-meters, .split-strip').count(), 0, 'Empty-mode HCU card must not fabricate a split chart')
      assert.equal(await hcuSplit.locator('.device-split__health').count(), 0)
      assert.equal(await migSplit.locator('a.device-split__uuid').count(), 1)
      assert.equal(await migSplit.locator('.split-mig').count(), 1)
      assert.match(await migSplit.textContent(), /10 GiB/)
      assert.equal(await migSplit.locator('.device-split__health').count(), 0, 'Unverified registration health must not trigger false Abnormal badge')

      // P1-12 narrow layout: 720px expanded sidebar (EN & ZH) and 390px collapsed wrap both Basic Info and Resource Overview cards cleanly without clipping or overlap.
      const assertOverviewCardsReadable = async(label) => {
        const check = await page.evaluate(() => {
          const hasOverlap = (elements) => {
            const rects = elements.map((el) => el.getBoundingClientRect())
            for (let i = 0; i < rects.length; i += 1) {
              for (let j = i + 1; j < rects.length; j += 1) {
                const a = rects[i]
                const b = rects[j]
                if (a.left < b.right - 1 && a.right > b.left + 1 && a.top < b.bottom - 1 && a.bottom > b.top + 1) {
                  return true
                }
              }
            }
            return false
          }
          const basicCards = Array.from(document.querySelectorAll('.basic-info-cards .basic-info-card'))
          const modelCard = basicCards[2]
          const modelCardRect = modelCard.getBoundingClientRect()
          const modelChildClipped = Array.from(modelCard.querySelectorAll('.gpu-model-item, .gpu-model-item .t-tag, .gpu-model-item .gpu-count'))
            .some((el) => el.getBoundingClientRect().right > modelCardRect.right + 1)
          const resourceCards = Array.from(document.querySelectorAll('.workload-overview .row-card'))
          const memCard = resourceCards[2]
          const memRect = memCard.getBoundingClientRect()
          const infoRect = memCard.querySelector('.row-card-content-info').getBoundingClientRect()
          const titleRect = memCard.querySelector('.row-card-title').getBoundingClientRect()
          return {
            basicOverlaps: hasOverlap(basicCards),
            modelChildClipped,
            modelCardOverflow: modelCard.scrollWidth > modelCard.clientWidth + 1,
            overlaps: hasOverlap(resourceCards),
            infoWidth: infoRect.width,
            titleClippedRight: titleRect.right > memRect.right + 1,
            cardOverflow: memCard.scrollWidth > memCard.clientWidth + 1,
          }
        })
        assert.equal(check.basicOverlaps, false, `${label}: basic info cards overlapped: ${JSON.stringify(check)}`)
        assert.equal(check.modelChildClipped, false, `${label}: GPU model tag/count overflowed outside card: ${JSON.stringify(check)}`)
        assert.equal(check.modelCardOverflow, false, `${label}: GPU model card overflowed: ${JSON.stringify(check)}`)
        assert.equal(check.overlaps, false, `${label}: resource cards overlapped: ${JSON.stringify(check)}`)
        assert.ok(check.infoWidth >= 60, `${label}: value container crushed: ${JSON.stringify(check)}`)
        assert.equal(check.titleClippedRight, false, `${label}: 14 GiB clipped outside card: ${JSON.stringify(check)}`)
        assert.equal(check.cardOverflow, false, `${label}: memory card overflowed: ${JSON.stringify(check)}`)
      }

      const waitForSidebar = () => page.locator('.page-aside').evaluate(async(element) => {
        await Promise.all(element.getAnimations().map((animation) => animation.finished))
        await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      })
      await page.setViewportSize({ width: 720, height: 800 })
      await waitForSidebar()
      await assertOverviewCardsReadable('EN 720px expanded')
      await page.getByRole('button', { name: 'Collapse sidebar', exact: true }).click()
      await page.setViewportSize({ width: 390, height: 800 })
      await waitForSidebar()
      await assertOverviewCardsReadable('EN 390px collapsed')
      await page.getByRole('button', { name: 'Expand sidebar', exact: true }).click()
      await page.setViewportSize({ width: 720, height: 800 })
      await waitForSidebar()
      await page.getByRole('button', { name: '中文', exact: true }).click()
      await page.locator('html[lang="zh-CN"]').waitFor()
      assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), '总显存')
      await assertOverviewCardsReadable('ZH 720px expanded')
      await page.setViewportSize({ width: 1280, height: 800 })
      await waitForSidebar()

      // Navigate via Space -> Tab -> Enter to a real ready accelerator detail page.
      await trigger.focus()
      await page.keyboard.press('Space')
      await popup.waitFor({ state: 'visible' })
      await page.keyboard.press('Tab')
      await page.keyboard.press('Enter')
      await page.waitForURL((url) => url.pathname === `${basePath}accelerators/${migId}` && url.searchParams.get('nodeUid') === migNodeUid)
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()

      // Registered empty-mode single-card container (hcu-share) preserves Single-card Memory and shows occupancy without a fake chart or false Abnormal badge.
      await page.getByRole('button', { name: 'English', exact: true }).click()
      await page.locator('html[lang="en"]').waitFor()
      await page.goto(`${target}${basePath}workloads/${hcuShare.podUid}/containers/${hcuShare.name}`, { waitUntil: 'networkidle' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      assert.equal((await memoryCard.locator('.row-card-title').textContent()).trim(), '8 GiB')
      assert.equal((await memoryCard.locator('.row-card-sub-title').textContent()).trim(), 'Single-card Memory')
      const singleHcuSplit = page.locator('.workload-split .device-split[aria-busy="false"]')
      await singleHcuSplit.waitFor()
      assert.match(await singleHcuSplit.locator('.device-split__summary').textContent(), /8 GiB of 64 GiB allocated/)
      assert.equal(await singleHcuSplit.locator('.split-mig, .split-meters, .split-strip').count(), 0)
      assert.equal(await singleHcuSplit.locator('.device-split__health').count(), 0)
      assert.equal(await singleHcuSplit.locator('.split-row.is-current').count(), 1)

      // When container detail omits nodeUid, listContainers falls back to nodeName, wrong-node 200 responses are rejected as missing, and 409 recovers once listNodes populates nodeUid.
      await page.goto(`${target}${basePath}workloads/${delayedNodeContainer.podUid}/containers/${delayedNodeContainer.name}`, { waitUntil: 'domcontentloaded' })
      await page.locator('.detail-page-state[data-detail-state="ready"]').waitFor()
      await waitUntil(() => dupContainerQueries.some((q) => !q.nodeUid && q.nodeName === delayedNodeName), 'Expected initial split holder query to scope by nodeName when nodeUid is empty')
      const wrongNodeSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: wrongNodeId })
      await wrongNodeSplit.waitFor()
      assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0, 'Wrong-node 200 device must not link to another node')
      assert.equal((await wrongNodeSplit.locator('span.device-split__uuid--plain').textContent()).trim(), wrongNodeId)
      assert.doesNotMatch(await wrongNodeSplit.textContent(), /64 GiB|HCU-WRONG-NODE/, 'Wrong-node 200 response must not adopt another node capacity or model')
      assert.match(await wrongNodeSplit.textContent(), /Device memory unknown/)
      assert.equal(await wrongNodeSplit.locator('.split-row.is-current').count(), 1)
      releaseLagNodes()
      const resolvedDupSplit = page.locator('.workload-split .device-split[aria-busy="false"]').filter({ hasText: dupId })
      await waitUntil(async() => (await resolvedDupSplit.locator('.split-row.is-current').count()) === 1, 'Expected split card to recover once listNodes resolves nodeUid')
      assert.ok(dupContainerQueries.some((q) => q.nodeUid === delayedNodeUid && !q.nodeName), 'Expected retry holder query to scope by resolved nodeUid')
      assert.equal(await resolvedDupSplit.locator(`a.device-split__uuid[href="${basePath}accelerators/${dupId}?nodeUid=${delayedNodeUid}"]`).count(), 1)
      assert.equal(await wrongNodeSplit.locator('a.device-split__uuid').count(), 0)
    } finally {
      releaseDevices?.()
      releaseDeviceLookup?.()
      releaseLagNodes?.()
    }
  })
})
