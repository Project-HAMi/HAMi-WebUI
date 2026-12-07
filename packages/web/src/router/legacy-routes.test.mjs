import assert from 'node:assert/strict';
import test from 'node:test';
import { createMemoryHistory, createRouter } from 'vue-router';

import {
  legacyRoutes,
  legacyWorkloadDetail,
  normalizePhysicalScopeRedirect,
} from './legacy-routes.mjs';

const stub = { template: '<div />' };

function createTestRouter() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/overview', name: 'overview', component: stub },
      { path: '/nodes', name: 'nodes', component: stub },
      { path: '/nodes/:uid', name: 'node-detail', component: stub },
      { path: '/accelerators', name: 'accelerators', component: stub },
      { path: '/accelerators/:uuid', name: 'accelerator-detail', component: stub },
      { path: '/workloads', name: 'workloads', component: stub },
      { path: '/workloads/:uid', name: 'workload-group-detail', component: stub },
      { path: '/workloads/:podUid/containers/:container', name: 'workload-detail', component: stub },
      ...legacyRoutes,
    ],
  });
  router.beforeEach(normalizePhysicalScopeRedirect);
  return router;
}

test('legacyRoutes redirect all earlier 1.x paths to their 2.0 destinations', async () => {
  const router = createTestRouter();
  const cases = [
    ['/admin/vgpu', '/nodes'],
    ['/admin/vgpu/monitor', '/overview'],
    ['/admin/vgpu/monitor/overview', '/overview'],
    ['/admin/vgpu/node/admin', '/nodes'],
    ['/admin/vgpu/node/admin?schedulingEligibility=unschedulable', '/nodes?schedulingEligibility=unschedulable'],
    ['/admin/vgpu/node/admin/node-uid-1', '/nodes/node-uid-1'],
    ['/admin/vgpu/card/admin', '/accelerators'],
    ['/admin/vgpu/card/admin/GPU-123', '/accelerators/GPU-123'],
    ['/admin/vgpu/task/admin', '/workloads'],
    ['/admin/vgpu/task/admin/detail?name=worker&podUid=pod-1&nodeName=n1', '/workloads/pod-1/containers/worker?nodeName=n1'],
    ['/admin/vgpu/task/admin/detail?name=worker&status=abnormal', '/workloads?status=abnormal'],
    ['/admin/vgpu/task/admin/detail?podUid=pod-1', '/workloads'],
  ];

  for (const [from, expected] of cases) {
    await router.push(from);
    assert.equal(router.currentRoute.value.fullPath, expected, `${from} -> ${expected}`);
  }
});

test('legacyWorkloadDetail unwraps array queries and preserves extra params', () => {
  assert.deepEqual(
    legacyWorkloadDetail({
      query: {
        name: ['worker', 'ignored'],
        podUid: ['pod-9'],
        schedulingEligibility: 'unschedulable',
      },
    }),
    {
      name: 'workload-detail',
      params: { podUid: 'pod-9', container: 'worker' },
      query: { schedulingEligibility: 'unschedulable' },
    },
  );
  assert.deepEqual(
    legacyWorkloadDetail({
      query: { name: 'worker', schedulingEligibility: 'unschedulable' },
    }),
    {
      name: 'workloads',
      query: { schedulingEligibility: 'unschedulable' },
    },
  );
});

test('normalizePhysicalScopeRedirect strips scope=physical with replace while keeping filters and hash', async () => {
  assert.deepEqual(
    normalizePhysicalScopeRedirect({
      name: 'accelerators',
      path: '/accelerators',
      query: { scope: 'physical', type: 'A100', q: 'gpu-1' },
      hash: '#top',
    }),
    {
      path: '/accelerators',
      query: { scope: undefined, type: 'A100', q: 'gpu-1' },
      hash: '#top',
      replace: true,
    },
  );
  assert.equal(
    normalizePhysicalScopeRedirect({
      name: 'accelerators',
      path: '/accelerators',
      query: { type: 'A100' },
      hash: '',
    }),
    undefined,
  );
  assert.equal(
    normalizePhysicalScopeRedirect({
      name: 'nodes',
      path: '/nodes',
      query: { scope: 'physical' },
      hash: '',
    }),
    undefined,
  );

  const router = createTestRouter();
  await router.push('/accelerators?scope=physical&type=A100&q=gpu-1#list');
  assert.equal(router.currentRoute.value.fullPath, '/accelerators?type=A100&q=gpu-1#list');
});
