import assert from 'node:assert/strict';
import test from 'node:test';

import { formatValidatedBytePair } from '../metrics/amount-format.mjs';
import {
  buildTrendRatioLookup,
  formatTrendRatioText,
  latestTrendRatio,
} from './trend-ratio.mjs';

const GIB = 1024 ** 3;
const MIB = 1024 ** 2;

test('formatValidatedBytePair validates bounds, preserves true zero, and switches MiB/GiB/TiB at 1 GiB boundary', () => {
  assert.equal(formatValidatedBytePair(0, GIB), '0 / 1 GiB');
  assert.equal(formatValidatedBytePair(0, GIB - MIB), '0 / 1,023 MiB');
  assert.equal(formatValidatedBytePair(256 * MIB, 512 * MIB), '256 / 512 MiB');
  assert.equal(formatValidatedBytePair(253 * GIB, 640 * GIB), '253 / 640 GiB');
  assert.equal(formatValidatedBytePair(819.2 * GIB, 10854.4 * GIB), '0.8 / 10.6 TiB');
  for (const [used, total] of [
    [null, GIB],
    ['', GIB],
    [undefined, GIB],
    [-1, GIB],
    [Number.NaN, GIB],
    [0, 0],
    [0, -GIB],
    [0, null],
    [0, ''],
  ]) {
    assert.equal(formatValidatedBytePair(used, total, ''), '');
    assert.equal(formatValidatedBytePair(used, total, '--'), '--');
  }
});

test('formatTrendRatioText formats shares, bytes (MiB/GiB/TiB), and multi-device sample counts', () => {
  assert.equal(formatTrendRatioText({ ratioUnit: 'shares', numerator: 5.9, denominator: 8 }), '5.9 / 8');
  assert.equal(formatTrendRatioText({ ratioUnit: 'shares', numerator: 0.25, denominator: 1 }), '0.25 / 1');
  assert.equal(formatTrendRatioText({ ratioUnit: 'shares', numerator: 0.004, denominator: 1 }), '<0.01 / 1');
  assert.equal(formatTrendRatioText({ ratioUnit: 'bytes', numerator: 253 * GIB, denominator: 640 * GIB }), '253 / 640 GiB');
  assert.equal(formatTrendRatioText({ ratioUnit: 'bytes', numerator: 256 * MIB, denominator: 512 * MIB }), '256 / 512 MiB');
  assert.equal(formatTrendRatioText({ ratioUnit: 'bytes', numerator: 819.2 * GIB, denominator: 10854.4 * GIB }), '0.8 / 10.6 TiB');
  assert.equal(
    formatTrendRatioText({ ratioUnit: 'devices', denominator: 8, formatDeviceCount: (n) => `${n} 卡` }),
    '8 卡',
  );
  assert.equal(
    formatTrendRatioText({ ratioUnit: 'devices', denominator: 1, singleDevice: true, formatDeviceCount: (n) => `${n} 卡` }),
    '',
  );
  assert.equal(formatTrendRatioText({ ratioUnit: 'shares', numerator: -1, denominator: 8 }), '');
  assert.equal(formatTrendRatioText({ ratioUnit: 'shares', numerator: 2, denominator: 0 }), '');
});

test('buildTrendRatioLookup and latestTrendRatio track aligned finite samples and skip trailing gaps', () => {
  const series = {
    ratioUnit: 'bytes',
    data: [
      { timestamp: 1000, value: 39.53, numerator: 253 * GIB, denominator: 640 * GIB },
      { timestamp: 2000, value: 45, numerator: 288 * GIB, denominator: 640 * GIB },
      { timestamp: 3000, value: null, numerator: null, denominator: null },
    ],
  };

  const lookup = buildTrendRatioLookup(series);
  assert.equal(lookup(1000), '253 / 640 GiB');
  assert.equal(lookup(2000), '288 / 640 GiB');
  assert.equal(lookup(3000), '');
  assert.equal(latestTrendRatio(series), '288 / 640 GiB');
});
