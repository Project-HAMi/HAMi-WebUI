import assert from 'node:assert/strict';
import test from 'node:test';

import {
  cardHealth,
  countCardNodeOptions,
  createCardTypeOptionCounter,
} from './card-health.mjs';

test('cardHealth classifies physical healthy, unhealthy, and unknown cards', () => {
  assert.equal(cardHealth({ health: true }), 'healthy');
  assert.equal(cardHealth({ health: false }), 'unhealthy');
  assert.equal(cardHealth({ health: undefined }), 'unknown');
  assert.equal(cardHealth({ health: true, isExternal: true }), 'unknown');
  assert.equal(cardHealth({ health: true, isExternal: true, physicalKey: 'n1:gpu-0' }), 'healthy');
});

test('local accelerator option counters scope node counts by model and mirror node pruning on model switches', () => {
  const cards = [
    { nodeName: 'node-a', type: 'A100' },
    { nodeName: 'node-a', type: 'A100' },
    { nodeName: 'node-b', type: 'H100' },
    { nodeName: 'node-b', type: 'A100' },
  ];
  const rawNodes = [
    { name: 'node-a', types: ['A100'] },
    { name: 'node-b', types: ['H100', 'A100'] },
  ];

  assert.deepEqual(Object.fromEntries(countCardNodeOptions(cards, undefined)), { 'node-a': 2, 'node-b': 2 });
  assert.deepEqual(Object.fromEntries(countCardNodeOptions(cards, 'H100')), { 'node-b': 1 });

  const typeCount = createCardTypeOptionCounter(cards, { nodeName: 'node-a', rawNodes, optionsReady: true });
  // A100 stays scoped to node-a (2), while H100 would drop node-a and show cluster-wide count (1).
  assert.equal(typeCount('A100'), 2);
  assert.equal(typeCount('H100'), 1);
  assert.equal(typeCount('L40'), 0);

  // Before optionsReady, type counts stay scoped to the URL-restored nodeName.
  const pendingTypeCount = createCardTypeOptionCounter(cards, { nodeName: 'node-a', rawNodes: [], optionsReady: false });
  assert.equal(pendingTypeCount('H100'), 0);
});
