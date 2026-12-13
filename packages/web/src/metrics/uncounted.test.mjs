import assert from 'node:assert/strict';
import test from 'node:test';

import {
  hasUncounted,
  isNothingCounted,
  nothingCountedMessage,
  partialCountedMessage,
} from './uncounted.mjs';

test('zero measured over unknown allocations is withheld instead of shown as 0%', () => {
  assert.equal(isNothingCounted(0, 1), true);
  assert.equal(isNothingCounted('0', 1), true);
  assert.equal(isNothingCounted(0, null), true);
  assert.equal(isNothingCounted(5, 1), false);
  assert.equal(isNothingCounted(5, null), false);
  assert.equal(isNothingCounted(0, 0), false);
  assert.equal(isNothingCounted(0, undefined), false);
});

test('partial and nothing-counted messages distinguish known and unread uncounted counts', () => {
  assert.equal(hasUncounted(0), false);
  assert.equal(hasUncounted(undefined), false);
  assert.equal(hasUncounted(3), true);
  assert.equal(hasUncounted(null), true);
  const t = (key, params) => `${key}${params ? `:${params.count}` : ''}`;
  assert.equal(partialCountedMessage(t, 3), 'dashboard.metricPartialCounted:3');
  assert.equal(partialCountedMessage(t, null), 'dashboard.metricPartialUnknown');
  assert.equal(nothingCountedMessage(t, 3), 'dashboard.metricNothingCounted:3');
  assert.equal(nothingCountedMessage(t, null), 'dashboard.metricNothingCountedUnknown');
});
