import assert from 'node:assert/strict';
import test from 'node:test';

import {
  formatFixedPercent,
  getResourceColor,
  roundToDecimal,
} from './index.js';

test('roundToDecimal formats fractional values with expected decimal precision', () => {
  assert.equal(roundToDecimal(512.34, 1), 512.3);
  assert.equal(roundToDecimal(2048.76, 1), 2048.8);
  assert.equal(roundToDecimal(29.6875, 2), 29.69);
  assert.equal(roundToDecimal(0.75, 2), 0.75);
  assert.equal(roundToDecimal(50, 2), 50);
  assert.equal(roundToDecimal(0, 2), 0);
  assert.throws(() => roundToDecimal('512.3', 1), TypeError);
});

test('formatFixedPercent renders fixed-decimal rates and falls back to -- for missing numbers', () => {
  assert.equal(formatFixedPercent(29.6875), '29.69%');
  assert.equal(formatFixedPercent(0), '0.00%');
  assert.equal(formatFixedPercent(100), '100.00%');
  assert.equal(formatFixedPercent(undefined), '--');
  assert.equal(formatFixedPercent(Number.NaN), '--');
});

test('getResourceColor classifies low, medium, and high utilization thresholds', () => {
  assert.equal(getResourceColor(0), '#16A34A');
  assert.equal(getResourceColor(49.9), '#16A34A');
  assert.equal(getResourceColor(50), '#2563EB');
  assert.equal(getResourceColor(79.9), '#2563EB');
  assert.equal(getResourceColor(80), '#DC2626');
});
