import assert from 'node:assert/strict';
import test from 'node:test';

import {
  detailTitleSeparator,
  resolveLanguage,
  toDocumentLanguage,
} from '../src/locales/language.mjs';
import en from '../src/locales/en.js';
import zh from '../src/locales/zh.js';

const leafKeyPaths = (messages) => {
  const paths = [];
  const walk = (value, prefix = '') => {
    Object.entries(value).forEach(([key, entry]) => {
      const path = prefix ? `${prefix}.${key}` : key;
      if (entry && typeof entry === 'object' && !Array.isArray(entry)) {
        walk(entry, path);
        return;
      }
      paths.push(path);
    });
  };
  walk(messages);
  return paths.sort();
};

test('a supported saved preference overrides the browser language', () => {
  assert.equal(resolveLanguage('en', 'zh-CN'), 'en');
  assert.equal(resolveLanguage('zh', 'en-US'), 'zh');
});

test('Chinese browser locales resolve to Chinese', () => {
  assert.equal(resolveLanguage(undefined, 'zh'), 'zh');
  assert.equal(resolveLanguage(undefined, 'zh-CN'), 'zh');
  assert.equal(resolveLanguage(undefined, 'zh_TW'), 'zh');
});

test('other browser locales use the English fallback', () => {
  assert.equal(resolveLanguage(undefined, 'en-US'), 'en');
  assert.equal(resolveLanguage(undefined, 'ja-JP'), 'en');
  assert.equal(resolveLanguage(undefined, undefined), 'en');
});

test('an invalid saved preference does not become an application locale', () => {
  assert.equal(resolveLanguage('fr', 'zh-CN'), 'zh');
  assert.equal(resolveLanguage('zh-CN', 'en-US'), 'en');
});

test('application locales map to document language tags', () => {
  assert.equal(toDocumentLanguage('en'), 'en');
  assert.equal(toDocumentLanguage('zh'), 'zh-CN');
  assert.equal(toDocumentLanguage('fr'), 'en');
});

test('detailTitleSeparator uses full-width colon for Chinese and colon-space otherwise', () => {
  assert.equal(detailTitleSeparator('en'), ': ');
  assert.equal(detailTitleSeparator('en-US'), ': ');
  assert.equal(detailTitleSeparator('zh'), '：');
  assert.equal(detailTitleSeparator('zh-CN'), '：');
  assert.equal(detailTitleSeparator(''), ': ');
});

test('English and Chinese expose the same translation keys', () => {
  assert.deepEqual(leafKeyPaths(en), leafKeyPaths(zh));
});

test('PR 2 workload and overview locale keys align across English and Chinese', () => {
  const requiredKeys = [
    ['task.group.unreadyCount', en.task.group.unreadyCount, zh.task.group.unreadyCount],
    ['task.group.schedulingResourceNamesHint', en.task.group.schedulingResourceNamesHint, zh.task.group.schedulingResourceNamesHint],
    ['dashboard.resourceSummary.workloadStatusHelp', en.dashboard.resourceSummary.workloadStatusHelp, zh.dashboard.resourceSummary.workloadStatusHelp],
    ['task.group.cardsCount', en.task.group.cardsCount, zh.task.group.cardsCount],
    ['task.group.columnDevices', en.task.group.columnDevices, zh.task.group.columnDevices],
    ['task.group.gpuCount', en.task.group.gpuCount, zh.task.group.gpuCount],
  ];
  for (const [key, enVal, zhVal] of requiredKeys) {
    assert.equal(typeof enVal, 'string', `${key} missing in en`);
    assert.equal(typeof zhVal, 'string', `${key} missing in zh`);
    assert.ok(enVal.trim().length > 0, `${key} empty in en`);
    assert.ok(zhVal.trim().length > 0, `${key} empty in zh`);
  }
  assert.match(en.task.group.unreadyCount, /\{count\}/);
  assert.match(zh.task.group.unreadyCount, /\{count\}/);
  assert.match(en.task.group.cardsCount, /\{count\}/);
  assert.match(zh.task.group.cardsCount, /\{count\}/);
  assert.match(en.task.group.schedulingResourceNamesHint, /hami\.deviceConfig/);
  assert.match(zh.task.group.schedulingResourceNamesHint, /hami\.deviceConfig/);
  assert.match(en.task.group.schedulingResourceNamesHint, /scheduling\.resourceNames/);
  assert.match(zh.task.group.schedulingResourceNamesHint, /scheduling\.resourceNames/);
});
