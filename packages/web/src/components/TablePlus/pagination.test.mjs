import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { createI18n } from 'vue-i18n';

import en from '../../locales/en.js';
import zh from '../../locales/zh.js';

const paginationSource = readFileSync(new URL('./Pagination.vue', import.meta.url), 'utf8');

test('pagination total pluralizes zero, singular, and plural item counts in English and Chinese', () => {
  assert.match(
    paginationSource,
    /t\('common\.paginationTotal',\s*\{\s*total:\s*props\.total\s*\},\s*props\.total\)/,
  );

  const enI18n = createI18n({
    legacy: false,
    locale: 'en',
    fallbackLocale: 'en',
    messages: { en, zh },
  });
  assert.equal(enI18n.global.t('common.paginationTotal', { total: 0 }, 0), '0 items');
  assert.equal(enI18n.global.t('common.paginationTotal', { total: 1 }, 1), '1 item');
  assert.equal(enI18n.global.t('common.paginationTotal', { total: 2 }, 2), '2 items');
  assert.equal(enI18n.global.t('common.paginationTotal', { total: 187 }, 187), '187 items');

  const zhI18n = createI18n({
    legacy: false,
    locale: 'zh',
    fallbackLocale: 'en',
    messages: { en, zh },
  });
  assert.equal(zhI18n.global.t('common.paginationTotal', { total: 0 }, 0), '共 0 条数据');
  assert.equal(zhI18n.global.t('common.paginationTotal', { total: 1 }, 1), '共 1 条数据');
  assert.equal(zhI18n.global.t('common.paginationTotal', { total: 187 }, 187), '共 187 条数据');
});
