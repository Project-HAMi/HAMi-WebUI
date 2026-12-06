<template>
  <div v-if="tags.length" class="active-filter-tags" role="region" :aria-label="$t('common.filterTitle')">
    <span v-for="tag in tags" :key="tag.key" class="active-filter-chip">
      <span class="active-filter-chip__label">{{ tag.label }}</span>
      <span class="active-filter-chip__value" :title="tag.value">{{ tag.value }}</span>
      <button
        type="button"
        class="active-filter-chip__remove"
        :aria-label="$t('common.removeFilter', { label: tag.label })"
        @click="$emit('remove', tag.key)"
      >
        <CloseIcon aria-hidden="true" />
      </button>
    </span>
    <button type="button" class="active-filter-tags__clear" @click="$emit('clear')">
      {{ $t('common.clearFilters') }}
    </button>
  </div>
</template>

<script setup>
import { CloseIcon } from 'tdesign-icons-vue-next';

defineProps({
  // [{ key, label, value }]
  tags: { type: Array, default: () => [] },
});
defineEmits(['remove', 'clear']);
</script>

<style scoped lang="scss">
.active-filter-tags {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin: 4px 0 -4px;

  &__clear {
    padding: 2px 4px;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: var(--td-brand-color, #2563eb);
    font: inherit;
    font-size: 12px;
    line-height: 20px;
    cursor: pointer;

    &:hover {
      text-decoration: underline;
      text-underline-offset: 3px;
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color, #2563eb);
      outline-offset: 1px;
    }
  }
}

.active-filter-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  max-width: 280px;
  height: 26px;
  padding: 0 5px 0 9px;
  border: 1px solid #dce4eb;
  border-radius: 6px;
  background: #f5f7fa;
  font-size: 12px;
  line-height: 18px;

  &__label {
    flex: none;
    color: #697886;
  }

  &__value {
    min-width: 0;
    overflow: hidden;
    color: #1d2b3a;
    font-weight: 500;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__remove {
    display: inline-flex;
    flex: none;
    align-items: center;
    justify-content: center;
    width: 18px;
    height: 18px;
    padding: 0;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: #697886;
    font-size: 13px;
    cursor: pointer;

    &:hover {
      background: #e4ebf1;
      color: #1d2b3a;
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color, #2563eb);
      outline-offset: 1px;
    }
  }
}
</style>
