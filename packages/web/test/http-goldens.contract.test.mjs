import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import test from 'node:test';

import { parseDeviceSplitPage } from '../src/components/device-split.mjs';
import { readOverviewInventory } from '../src/api/overview-inventory.mjs';
import { classifyDetailPayload } from '../src/hooks/detail-resource-state.mjs';
import { REQUEST_STATUS } from '../src/hooks/request-state.mjs';
import { readClusterCapacity } from '../src/views/workloads/workload-group-display.mjs';
import { buildTopologyGraph } from '../src/views/workloads/workload-topology.mjs';

const goldensDir = resolve(new URL('../../../test/contracts/http-goldens', import.meta.url).pathname);

const loadGolden = (name) => JSON.parse(readFileSync(resolve(goldensDir, name), 'utf8'));

test('frontend contract parsers match serialized Kratos HTTP JSON goldens', () => {
  const overview = loadGolden('overview-inventory.json');
  const parsedOverview = readOverviewInventory(overview);
  assert.equal(parsedOverview.nodes.length, 1);
  assert.equal(parsedOverview.devices.length, 1);
  assert.equal(parsedOverview.devices[0].utilizationRatio, 0.42);
  assert.equal(parsedOverview.devices[0].memoryUsageRatio, 0.25);

  const emptyOverview = loadGolden('overview-inventory-empty.json');
  const parsedEmptyOverview = readOverviewInventory(emptyOverview);
  assert.deepEqual(parsedEmptyOverview.nodes, []);
  assert.deepEqual(parsedEmptyOverview.devices, []);
  assert.equal(parsedEmptyOverview.nodeCoverage.complete, true);

  const gpuDetail = loadGolden('api-v1-device-detail.json');
  assert.equal(
    classifyDetailPayload(gpuDetail, {
      identityKeys: ['uuid'],
      expectedIdentity: { uuid: 'GPU-1' },
    }),
    REQUEST_STATUS.READY,
  );

  const gpuNotFound = loadGolden('api-v1-device-not-found.json');
  assert.equal(gpuNotFound.code, 404);
  assert.equal(gpuNotFound.reason, 'RESOURCE_GPU_NOT_FOUND');
  assert.equal(
    classifyDetailPayload({}, { identityKeys: ['uuid'], expectedIdentity: { uuid: 'GPU-MISSING' } }),
    REQUEST_STATUS.MISSING,
  );

  const workloadsPage = loadGolden('api-v1-containers.json');
  const page = parseDeviceSplitPage(workloadsPage, 100);
  assert.equal(page.items.length, 1);
  assert.equal(page.totalContainers, 1);
  assert.equal(page.truncated, false);

  const workloadsEmpty = loadGolden('api-v1-containers-empty.json');
  const emptyPage = parseDeviceSplitPage(workloadsEmpty, 100);
  assert.deepEqual(emptyPage, { items: [], totalContainers: 0, truncated: false });

  const workloadGroups = loadGolden('api-v1-workloads.json');
  assert.equal(workloadGroups.total, 3);
  assert.equal(workloadGroups.items.length, 3);
  assert.equal(workloadGroups.statusCounts.pending, 1);
  assert.equal(workloadGroups.statusCounts.success, 2);
  assert.deepEqual(readClusterCapacity(workloadGroups), { memoryGiB: 80, compute: 1 });

  const workloadDetail = loadGolden('api-v1-workload-detail.json');
  assert.equal(
    classifyDetailPayload(workloadDetail.summary, {
      identityKeys: ['namespace'],
      expectedIdentity: { namespace: 'default' },
    }),
    REQUEST_STATUS.READY,
  );
  const graph = buildTopologyGraph(workloadDetail);
  assert.equal(graph.root.owner.uid, 'deploy-golden-vllm');
  assert.equal(graph.groups.length, 1);
  assert.equal(graph.groups[0].readyCount, 1);
  assert.equal(graph.cards.length, 1);
  assert.equal(graph.cards[0].coTenancy.state, 'shared');
  assert.equal(graph.cards[0].coTenancy.count, 1);
});
