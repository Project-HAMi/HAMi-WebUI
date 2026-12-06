import assert from 'node:assert/strict';
import test from 'node:test';

import en from './en.js';
import zh from './zh.js';

test('the unified workload column describes both requested and allocated resources', () => {
  assert.equal(zh.task.resourceConfiguration, '算力配置');
  assert.equal(en.task.resourceConfiguration, 'Accelerator Configuration');
});

test('GPU counts use quantity language consistently', () => {
  assert.equal(zh.dashboard.gpuCardCount, 'GPU 数量');
  assert.equal(zh.task.gpuCardCount, 'GPU 数量');
});

test('interface copy calls GPU jobs workloads, not tasks', () => {
  const strings = (value, path = '') => (typeof value === 'string' ? [[path, value]]
    : Object.entries(value).flatMap(([key, item]) => strings(item, path ? `${path}.${key}` : key)));
  assert.deepEqual(strings(zh).filter(([, text]) => text.includes('任务')).map(([path]) => path), []);
  assert.deepEqual(strings(en).filter(([, text]) => /\btasks?\b/i.test(text)).map(([path]) => path), []);
  assert.equal(zh.task.title, zh.routes.tasks);
  assert.equal(en.task.title, en.routes.tasks);
});

test('overview workload status help describes workload groups and topology uses vendor-neutral accelerator copy', () => {
  assert.match(zh.dashboard.resourceSummary.workloadStatusHelp, /工作负载分组/);
  assert.doesNotMatch(zh.dashboard.resourceSummary.workloadStatusHelp, /按容器统计/);
  assert.match(en.dashboard.resourceSummary.workloadStatusHelp, /workload groups/i);
  assert.doesNotMatch(en.dashboard.resourceSummary.workloadStatusHelp, /Counts containers/i);

  assert.equal(en.task.group.cardsCount, '{count} card | {count} cards');
  assert.equal(en.task.group.columnDevices, 'Accelerators in Use');
  assert.equal(en.task.group.gpuCount, 'Accelerators');
  assert.equal(zh.task.group.cardsCount, '{count} 卡');
  assert.equal(zh.task.group.columnDevices, '占用的算力卡');
  assert.equal(zh.task.group.gpuCount, '算力卡');
  assert.equal(zh.task.group.deviceFilterLabel, '算力卡');
  assert.equal(zh.task.group.noAllocation, '暂未分配算力卡');
  assert.equal(zh.task.group.noGpu, '不占卡');
  assert.equal(zh.task.group.statusPartial, '部分就绪');
  assert.equal(zh.task.group.statusPartialRunning, '部分运行');
  assert.equal(en.task.group.statusPartial, 'Partly ready');
  assert.equal(en.task.group.statusPartialRunning, 'Partly running');

  assert.equal(zh.dashboard.acceleratorMemoryTotal, '可调度算力卡显存');
  assert.equal(zh.dashboard.acceleratorComputeTrend, '算力卡算力趋势');
  assert.equal(zh.dashboard.acceleratorMemoryTrend, '算力卡显存趋势');
  assert.equal(en.dashboard.acceleratorMemoryTotal, 'Schedulable Accelerator Memory');
  assert.equal(en.dashboard.acceleratorComputeTrend, 'Accelerator Compute Trend');
  assert.equal(en.dashboard.acceleratorMemoryTrend, 'Accelerator Memory Trend');

  assert.equal(zh.task.totalCardMemory, '总显存');
  assert.equal(en.task.totalCardMemory, 'Total Card Memory');
  assert.equal('schedulerHelp' in zh.scheduling, false);
  assert.equal('schedulerHelp' in en.scheduling, false);
});
