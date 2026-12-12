<template>
  <span class="alloc-sort-header">
    <span
      class="alloc-sort-header__label"
      :class="{ 'is-active': Boolean(direction) }"
      :title="sortTitle"
      @click="emit('toggle')"
    >
      {{ title }}
    </span>
    <MetricHelp v-if="description" :description="description" :help-label="helpLabel" />
    <button
      type="button"
      class="alloc-sort-header__trigger"
      :class="{ 'is-active': Boolean(direction) }"
      :aria-label="sortTitle"
      :title="sortTitle"
      @click="emit('toggle')"
    >
      <svg viewBox="0 0 10 14" width="10" height="14" aria-hidden="true">
        <path
          d="M5 1.5L8.5 5.5H1.5L5 1.5Z"
          class="alloc-sort-header__arrow"
          :class="{ 'is-on': direction === 'asc' }"
        />
        <path
          d="M5 12.5L1.5 8.5H8.5L5 12.5Z"
          class="alloc-sort-header__arrow"
          :class="{ 'is-on': direction === 'desc' }"
        />
      </svg>
    </button>
  </span>
</template>

<script setup>
import { computed } from 'vue';
import { useI18n } from 'vue-i18n';
import MetricHelp from './MetricHelp.vue';

const props = defineProps({
  title: { type: String, required: true },
  description: { type: String, default: '' },
  helpLabel: { type: String, default: '' },
  direction: { type: String, default: '' },
});
const emit = defineEmits(['toggle']);
const { t } = useI18n();

const sortTitle = computed(() => {
  if (props.direction === 'desc') return t('common.sortDescHint', { field: props.title });
  if (props.direction === 'asc') return t('common.sortAscHint', { field: props.title });
  return t('common.sortDefaultHint', { field: props.title });
});
</script>

<style scoped lang="scss">
.alloc-sort-header {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  white-space: nowrap;

  &__label {
    cursor: pointer;
    user-select: none;
    transition: color 140ms ease;

    &:hover,
    &.is-active {
      color: #1d2b3a;
    }
  }

  &__trigger {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 16px;
    height: 18px;
    padding: 0;
    border: 0;
    border-radius: 3px;
    background: transparent;
    cursor: pointer;

    &:hover .alloc-sort-header__arrow:not(.is-on) {
      fill: #8693a0;
    }

    &:focus-visible {
      outline: 2px solid var(--td-brand-color, #2563eb);
      outline-offset: 1px;
    }
  }

  &__arrow {
    fill: #c2ccd6;
    transition: fill 140ms ease;

    &.is-on {
      fill: var(--td-brand-color, #2563eb);
    }
  }
}
</style>
