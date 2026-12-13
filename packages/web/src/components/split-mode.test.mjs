import assert from 'node:assert/strict';
import test from 'node:test';
import { readdirSync } from 'node:fs';

import en from '../locales/en.js';
import zh from '../locales/zh.js';
import { getSplitIcon, getSplitModeKey, hasSplitChart, SPLIT_MODES } from './split-mode.mjs';

const lookup = (messages, key) => key.split('.').reduce((value, part) => value?.[part], messages);

test('registered split modes have copy and unknown ones stay blank', () => {
  assert.equal(getSplitModeKey('mig'), 'card.splitMode.mig');
  assert.equal(getSplitModeKey('enpu'), 'card.splitMode.enpu');
  assert.equal(lookup(zh, getSplitModeKey('hami-core')), 'HAMi-core');
  assert.equal(lookup(zh, getSplitModeKey('enpu')), 'ENPU');
  assert.equal(lookup(zh, getSplitModeKey('template')), '模板切分');
  assert.equal(lookup(zh, getSplitModeKey('sgpu')), 'sGPU');
  assert.equal(lookup(zh, getSplitModeKey('smlu')), 'sMLU');
  assert.equal(lookup(zh, getSplitModeKey('native-sharing')), '原生共享');
  assert.equal(lookup(zh, getSplitModeKey('whole')), '整卡');
  for (const mode of SPLIT_MODES) {
    assert.equal(typeof lookup(en, getSplitModeKey(mode)), 'string', mode);
    assert.equal(typeof lookup(zh, getSplitModeKey(mode)), 'string', mode);
  }
  for (const mode of ['', undefined, 'something-new']) {
    assert.equal(getSplitModeKey(mode), '');
  }
  assert.equal(hasSplitChart({ vendor: 'Metax', mode: 'sgpu' }), true);
  assert.equal(hasSplitChart({ vendor: 'HCU', mode: 'native-sharing' }), true);
  assert.equal(hasSplitChart({ vendor: 'HCU', mode: '' }), true);
  assert.equal(hasSplitChart({ vendor: 'FutureVendor', mode: '' }), false);
});

test('partitioned splits share one icon and HAMi-core another', () => {
  const icons = readdirSync(new URL('../icons/svg', import.meta.url)).map((file) => file.replace(/\.svg$/, ''));
  assert.equal(getSplitIcon('mig'), getSplitIcon('template'));
  assert.equal(getSplitIcon('hami-core'), getSplitIcon('soft'));
  assert.equal(getSplitIcon('enpu'), getSplitIcon('hami-core'));
  assert.equal(getSplitIcon('sgpu'), getSplitIcon('hami-core'));
  assert.equal(getSplitIcon('smlu'), getSplitIcon('hami-core'));
  assert.equal(getSplitIcon('native-sharing'), getSplitIcon('hami-core'));
  assert.notEqual(getSplitIcon('mig'), getSplitIcon('hami-core'));
  for (const key of ['mig', 'template', 'hami-core', 'enpu', 'sgpu', 'smlu', 'native-sharing', 'soft', 'whole']) {
    assert.ok(icons.includes(getSplitIcon(key)), `${key} -> ${getSplitIcon(key)}`);
  }
  assert.equal(getSplitIcon('unknown'), '');
  assert.equal(getSplitIcon(undefined), '');
});
