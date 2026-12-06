<template>
  <span ref="popoverWrapRef" class="filter-popover-wrap">
    <t-popup
      v-model:visible="open"
      trigger="click"
      placement="bottom-left"
      :attach="attachToWrap"
      :popper-options="popperOptions"
      :overlay-inner-style="{ padding: 0 }"
      overlay-class-name="filter-popover-overlay"
      overlay-inner-class-name="filter-popover-surface"
    >
    <t-button
      ref="trigger"
      variant="outline"
      theme="default"
      class="filter-popover-trigger"
      :class="{ 'is-active': activeCount > 0 || open }"
      :aria-expanded="open"
      aria-haspopup="dialog"
      @keydown.esc="dismiss"
    >
      <template #icon><FilterIcon aria-hidden="true" /></template>
      <span class="filter-popover-trigger__content">
        <span>{{ $t('common.filter') }}</span>
        <span v-if="activeCount" class="filter-popover-trigger__count">{{ activeCount }}</span>
      </span>
    </t-button>
    <template #content>
      <section
        v-if="open && activeFacet"
        ref="dialogRef"
        class="filter-popover"
        :class="{ 'is-single': facets.length <= 1 }"
        role="dialog"
        :aria-label="panelTitle"
        @keydown.esc.stop.prevent="dismiss"
        @keydown.tab="onDialogTab"
      >
        <header class="filter-popover__header">
          <h3 class="filter-popover__title">{{ panelTitle }}</h3>
          <div class="filter-popover__header-actions">
            <button
              v-if="activeCount > 0"
              type="button"
              class="filter-popover__reset"
              @click="$emit('clear')"
            >
              {{ $t('common.reset') }}
            </button>
            <button
              type="button"
              class="filter-popover__close"
              :aria-label="$t('common.close')"
              @click="dismiss"
            >
              <CloseIcon aria-hidden="true" />
            </button>
          </div>
        </header>

        <div class="filter-popover__body">
          <nav
            v-if="facets.length > 1"
            class="filter-popover__rail"
            :aria-label="$t('common.filterTitle')"
          >
            <button
              v-for="facet in facets"
              :key="facet.key"
              type="button"
              class="filter-rail-item"
              :class="{ 'is-active': facet.key === activeKey }"
              :aria-current="facet.key === activeKey ? 'true' : undefined"
              @click="selectFacet(facet.key)"
            >
              <span class="filter-rail-item__label">{{ facet.label }}</span>
              <span v-if="facet.value" class="filter-rail-item__dot" aria-hidden="true" />
            </button>
          </nav>

          <div class="filter-popover__pane">
            <div class="filter-popover__search">
              <SearchIcon class="filter-popover__search-icon" aria-hidden="true" />
              <input
                ref="searchInput"
                v-model="searchText"
                type="text"
                role="combobox"
                aria-autocomplete="list"
                aria-expanded="true"
                :aria-controls="listboxDomId"
                :aria-activedescendant="highlightedOptionId"
                class="filter-popover__search-input"
                :placeholder="$t('common.searchFilter', { label: activeFacet.label })"
                :aria-label="$t('common.searchFilter', { label: activeFacet.label })"
                @keydown.down.prevent="moveHighlight(1)"
                @keydown.up.prevent="moveHighlight(-1)"
                @keydown.enter="onSearchEnter"
              />
              <button
                v-if="searchText"
                type="button"
                class="filter-popover__search-clear"
                :aria-label="$t('common.clearFilters')"
                @click="searchText = ''"
              >
                <CloseCircleFilledIcon aria-hidden="true" />
              </button>
            </div>

            <div
              ref="optionsRef"
              :id="listboxDomId"
              class="filter-popover__options"
              role="listbox"
              :aria-label="activeFacet.label"
              @keydown.down.prevent="moveHighlight(1, { focusOption: true })"
              @keydown.up.prevent="moveHighlight(-1, { focusOption: true })"
            >
              <button
                v-if="!trimmedSearch"
                :id="`${instanceId}-opt-0`"
                type="button"
                role="option"
                class="filter-option"
                :class="{ 'is-selected': !activeFacet.value, 'is-highlighted': highlightedIndex === 0 }"
                :aria-selected="!activeFacet.value"
                @focus="onOptionFocus(0, $event)"
                @click="pickOption('')"
              >
                <span class="filter-option__check" aria-hidden="true">
                  <CheckIcon v-if="!activeFacet.value" />
                </span>
                <span class="filter-option__all">{{ activeFacet.allLabel || $t('common.allOption') }}</span>
              </button>

              <button
                v-for="(opt, idx) in visibleOptions.options"
                :id="`${instanceId}-opt-${idx + optionIndexOffset}`"
                :key="opt.value"
                type="button"
                role="option"
                class="filter-option"
                :class="{ 'is-selected': activeFacet.value === opt.value, 'is-highlighted': highlightedIndex === idx + optionIndexOffset }"
                :aria-selected="activeFacet.value === opt.value"
                @focus="onOptionFocus(idx + optionIndexOffset, $event)"
                @click="pickOption(opt.value)"
              >
                <span class="filter-option__check" aria-hidden="true">
                  <CheckIcon v-if="activeFacet.value === opt.value" />
                </span>
                <SelectOptionLabel
                  :label="opt.label"
                  :hints="opt.hints"
                  :count="opt.count"
                  :count-label="opt.countLabel"
                />
              </button>

              <p v-if="visibleOptions.hidden > 0" class="filter-popover__more">
                {{ $t('common.moreOptionsHidden', { count: visibleOptions.hidden }) }}
              </p>
              <p v-if="!visibleOptions.options.length && trimmedSearch" class="filter-popover__empty">
                {{ $t('common.noMatchingResults') }}
              </p>
            </div>
          </div>
        </div>
      </section>
    </template>
    </t-popup>
  </span>
</template>

<script setup>
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue';
import { useI18n } from 'vue-i18n';
import { CheckIcon, CloseCircleFilledIcon, CloseIcon, FilterIcon, SearchIcon } from 'tdesign-icons-vue-next';
import SelectOptionLabel from '@/components/SelectOptionLabel.vue';
import { limitOptions } from '@/utils/keyword-search.mjs';

let filterPopoverCounter = 0;

const props = defineProps({
  // [{ key, label, value, allLabel?, options: [{ value, label, hints?, count?, countLabel? }] }]
  facets: { type: Array, default: () => [] },
});
const emit = defineEmits(['select', 'clear']);

const { t } = useI18n();
const instanceId = `filter-popover-${++filterPopoverCounter}`;
const listboxDomId = `${instanceId}-listbox`;
const open = ref(false);
const activeKey = ref('');
const searchText = ref('');
const highlightedIndex = ref(-1);
const trigger = ref(null);
const popoverWrapRef = ref(null);
const dialogRef = ref(null);
const searchInput = ref(null);
const optionsRef = ref(null);
const attachToWrap = () => popoverWrapRef.value || document.body;

const activeCount = computed(() => props.facets.filter((facet) => Boolean(facet.value)).length);
const activeFacet = computed(() => (
  props.facets.find((facet) => facet.key === activeKey.value) || props.facets[0] || null
));
const panelTitle = computed(() => (
  props.facets.length === 1 && activeFacet.value ? activeFacet.value.label : t('common.filterTitle')
));

watch(() => props.facets, (list) => {
  if (!list.length) return;
  if (!list.some((facet) => facet.key === activeKey.value)) {
    activeKey.value = list[0].key;
  }
}, { immediate: true });

let focusRaf = 0;
const cancelPendingFocus = () => {
  if (focusRaf) {
    cancelAnimationFrame(focusRaf);
    focusRaf = 0;
  }
};
const isInputReadyForFocus = (inputEl) => {
  if (!inputEl || !dialogRef.value) return false;
  if (getComputedStyle(inputEl).visibility === 'hidden') return false;
  const popupEl = dialogRef.value.closest('.t-popup');
  if (popupEl) {
    if (getComputedStyle(popupEl).display === 'none') return false;
    if (
      popupEl.classList.contains('t-popup--animation-enter-from')
      || popupEl.classList.contains('t-popup--animation-leave-active')
      || popupEl.classList.contains('t-popup--animation-leave-to')
    ) {
      return false;
    }
  }
  return true;
};
const focusSearchInput = (deadline = performance.now() + 400, stableFrames = 0) => {
  focusRaf = 0;
  if (!open.value) return;
  const inputEl = searchInput.value;
  if (isInputReadyForFocus(inputEl)) {
    if (!dialogRef.value.contains(document.activeElement)) {
      inputEl.focus({ preventScroll: true });
    }
    if (dialogRef.value.contains(document.activeElement)) {
      // Confirm across two subsequent frames so a quick reopen after Esc
      // recovers if TDesign's enter/leave transition briefly toggles visibility.
      if (stableFrames >= 2) return;
      if (performance.now() < deadline) {
        focusRaf = requestAnimationFrame(() => focusSearchInput(deadline, stableFrames + 1));
      }
      return;
    }
  }
  if (performance.now() < deadline) {
    focusRaf = requestAnimationFrame(() => focusSearchInput(deadline, 0));
  }
};
const scheduleFocusSearchInput = () => {
  cancelPendingFocus();
  const deadline = performance.now() + 400;
  focusRaf = requestAnimationFrame(() => focusSearchInput(deadline, 0));
};
const onDocumentKeydown = (e) => {
  if (e.key !== 'Escape' || !open.value) return;
  e.stopPropagation();
  e.preventDefault();
  dismiss();
};
watch(open, (visible) => {
  if (visible) {
    document.addEventListener('keydown', onDocumentKeydown, true);
  } else {
    searchText.value = '';
    document.removeEventListener('keydown', onDocumentKeydown, true);
  }
});
onBeforeUnmount(() => {
  cancelPendingFocus();
  document.removeEventListener('keydown', onDocumentKeydown, true);
});

watch([open, searchInput], ([visible]) => {
  if (!visible) {
    cancelPendingFocus();
    return;
  }
  scheduleFocusSearchInput();
}, { flush: 'post' });

const selectFacet = (key) => {
  activeKey.value = key;
  searchText.value = '';
};

const trimmedSearch = computed(() => searchText.value.trim());
const visibleOptions = computed(() => limitOptions(activeFacet.value?.options || [], trimmedSearch.value));
const optionIndexOffset = computed(() => (trimmedSearch.value ? 0 : 1));
const navigableOptions = computed(() => {
  const items = [];
  if (!trimmedSearch.value) {
    items.push({ value: '', id: `${instanceId}-opt-0` });
  }
  for (const opt of visibleOptions.value.options) {
    const idx = items.length;
    items.push({ value: opt.value, id: `${instanceId}-opt-${idx}` });
  }
  return items;
});
const highlightedOptionId = computed(() => (
  highlightedIndex.value >= 0 && navigableOptions.value[highlightedIndex.value]
    ? navigableOptions.value[highlightedIndex.value].id
    : undefined
));

watch([open, activeKey, trimmedSearch], () => {
  highlightedIndex.value = -1;
});

const scrollOptionIntoView = (el) => {
  const list = optionsRef.value;
  if (!el || !list) return;
  const itemRect = el.getBoundingClientRect();
  const listRect = list.getBoundingClientRect();
  if (itemRect.top < listRect.top) {
    list.scrollTop -= listRect.top - itemRect.top + 4;
  } else if (itemRect.bottom > listRect.bottom) {
    list.scrollTop += itemRect.bottom - listRect.bottom + 4;
  }
};

const onOptionFocus = (idx, event) => {
  highlightedIndex.value = idx;
  scrollOptionIntoView(event?.currentTarget);
};

const moveHighlight = async (delta, { focusOption = false } = {}) => {
  const total = navigableOptions.value.length;
  if (!total) return;
  if (highlightedIndex.value < 0) {
    highlightedIndex.value = delta > 0 ? 0 : total - 1;
  } else {
    highlightedIndex.value = (highlightedIndex.value + delta + total) % total;
  }
  await nextTick();
  const opt = navigableOptions.value[highlightedIndex.value];
  const el = opt ? document.getElementById(opt.id) : null;
  scrollOptionIntoView(el);
  if (focusOption) el?.focus?.({ preventScroll: true });
};

const onSearchEnter = (event) => {
  // Enter confirming an IME composition must not prematurely select a filter option.
  if (event?.isComposing || event?.keyCode === 229) return;
  event?.preventDefault();
  if (highlightedIndex.value >= 0 && navigableOptions.value[highlightedIndex.value]) {
    pickOption(navigableOptions.value[highlightedIndex.value].value);
    return;
  }
  if (trimmedSearch.value && navigableOptions.value.length > 0) {
    pickOption(navigableOptions.value[0].value);
  }
};

const pickOption = (value) => {
  const facet = activeFacet.value;
  if (!facet) return;
  // Picking the active value toggles it off so one click clears a facet.
  const next = !value || facet.value === value ? undefined : value;
  emit('select', { key: facet.key, value: next });
};

const dismiss = () => {
  open.value = false;
  trigger.value?.$el?.focus?.({ preventScroll: true });
};

const onDialogTab = (e) => {
  const root = dialogRef.value;
  if (!root) return;
  const focusables = [...root.querySelectorAll('button:not([disabled]), input:not([disabled]), [tabindex]:not([tabindex="-1"])')]
    .filter((el) => el.offsetParent !== null);
  if (!focusables.length) return;
  const currentIdx = focusables.indexOf(document.activeElement);
  e.preventDefault();
  const targetIdx = e.shiftKey
    ? (currentIdx <= 0 ? focusables.length - 1 : currentIdx - 1)
    : (currentIdx < 0 || currentIdx >= focusables.length - 1 ? 0 : currentIdx + 1);
  const target = focusables[targetIdx];
  target?.focus({ preventScroll: true });
  if (target?.getAttribute?.('role') === 'option') {
    scrollOptionIntoView(target);
  }
};

const popperOptions = {
  strategy: 'fixed',
  modifiers: [
    { name: 'flip', enabled: false },
    { name: 'preventOverflow', options: { padding: 8 } },
    {
      name: 'availableHeight',
      enabled: true,
      phase: 'beforeWrite',
      requires: ['computeStyles'],
      fn({ state }) {
        const anchor = state.elements.reference.getBoundingClientRect();
        const room = document.documentElement.clientHeight - anchor.bottom - 16;
        state.elements.popper.style.setProperty('--filter-available-height', `${Math.max(180, room)}px`);
      },
    },
  ],
};
</script>

<style lang="scss">
.t-popup__content.filter-popover-surface {
  border: 1px solid #dce4eb;
  border-radius: 10px;
  padding: 0;
  box-shadow: 0 6px 24px rgb(32 48 64 / 12%);
  overflow: hidden;
}

.filter-popover {
  display: flex;
  flex-direction: column;
  width: min(448px, calc(100vw - 24px));
  background: #fff;

  &.is-single {
    width: min(304px, calc(100vw - 24px));
  }

  &__header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 10px 12px 10px 14px;
    border-bottom: 1px solid #edf1f5;
  }

  &__title {
    margin: 0;
    color: #1d2b3a;
    font-size: 14px;
    font-weight: 500;
    line-height: 20px;
  }

  &__header-actions {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  &__reset {
    padding: 2px 6px;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: var(--td-brand-color, #2563eb);
    font: inherit;
    font-size: 12px;
    line-height: 20px;
    cursor: pointer;

    &:hover {
      background: #eff6ff;
    }
  }

  &__close {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 24px;
    height: 24px;
    padding: 0;
    border: 0;
    border-radius: 4px;
    background: transparent;
    color: #697886;
    font-size: 15px;
    cursor: pointer;

    &:hover {
      background: #f1f4f7;
      color: #1d2b3a;
    }
  }

  &__body {
    display: flex;
    min-height: 200px;
    max-height: min(332px, calc(var(--filter-available-height, 380px) - 44px));
  }

  &__rail {
    display: flex;
    flex: none;
    flex-direction: column;
    gap: 4px;
    width: 118px;
    padding: 8px;
    border-right: 1px solid #edf1f5;
    background: #f7f9fc;
    box-sizing: border-box;
  }

  &__pane {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-width: 0;
    background: #fff;
  }

  &__search {
    display: flex;
    flex: none;
    align-items: center;
    gap: 6px;
    margin: 10px 10px 6px;
    padding: 0 8px;
    height: 32px;
    border: 1px solid #e4ebf1;
    border-radius: 6px;
    background: #f7f9fc;
    transition: border-color 140ms ease, background-color 140ms ease;

    &:focus-within {
      border-color: var(--td-brand-color, #2563eb);
      background: #fff;
    }
  }

  &__search-icon {
    flex: none;
    color: #939ea9;
    font-size: 14px;
  }

  &__search-input {
    flex: 1;
    min-width: 0;
    border: 0;
    background: transparent;
    color: #1d2b3a;
    font: inherit;
    font-size: 13px;
    outline: 0;

    &::placeholder {
      color: #939ea9;
    }
  }

  &__search-clear {
    display: inline-flex;
    flex: none;
    padding: 0;
    border: 0;
    background: transparent;
    color: #939ea9;
    font-size: 14px;
    cursor: pointer;

    &:hover {
      color: #526477;
    }
  }

  &__options {
    display: flex;
    flex: 1;
    flex-direction: column;
    gap: 2px;
    min-height: 0;
    padding: 4px 6px 8px;
    overflow-y: auto;
    overscroll-behavior: contain;
    scrollbar-width: thin;
    scrollbar-color: var(--app-scrollbar-thumb, #cbd5e1) transparent;
  }

  &__more,
  &__empty {
    margin: 0;
    padding: 8px 10px;
    color: #939ea9;
    font-size: 12px;
    line-height: 18px;
  }

  &__empty {
    padding: 24px 10px;
    text-align: center;
  }
}

.filter-rail-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 6px;
  width: 100%;
  padding: 7px 10px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: #526477;
  font: inherit;
  font-size: 13px;
  line-height: 18px;
  text-align: left;
  cursor: pointer;
  transition: background-color 140ms ease, color 140ms ease;

  &:hover {
    background: #eef2f6;
    color: #1d2b3a;
  }

  &.is-active {
    background: #fff;
    color: var(--td-brand-color, #2563eb);
    font-weight: 500;
    box-shadow: 0 1px 2px rgb(32 48 64 / 8%), 0 0 0 0.5px rgb(32 48 64 / 5%);
  }

  &__label {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  &__dot {
    flex: none;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--td-brand-color, #2563eb);
  }
}

.filter-option {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  width: 100%;
  padding: 7px 10px 7px 8px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: #324558;
  font: inherit;
  font-size: 13px;
  text-align: left;
  cursor: pointer;
  transition: background-color 120ms ease, color 120ms ease;

  &:hover {
    background: #f5f7fa;
  }

  &.is-highlighted {
    background: #f5f7fa;
    box-shadow: inset 0 0 0 1.5px #93b4f2;
  }

  &.is-selected {
    background: #eef4ff;
    color: var(--td-brand-color, #2563eb);

    .filter-option__all,
    .select-option-label__main {
      font-weight: 500;
    }
  }

  &:focus-visible {
    outline: 2px solid var(--td-brand-color, #2563eb);
    outline-offset: -2px;
  }

  &__all {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    line-height: 20px;
  }

  &__check {
    display: inline-flex;
    flex: none;
    align-items: center;
    justify-content: center;
    width: 16px;
    height: 20px;
    color: var(--td-brand-color, #2563eb);
    font-size: 15px;
  }
}

.filter-popover-wrap {
  display: inline-flex;
  flex: none;
}

.filter-popover-trigger {
  flex: none;
  height: 36px;
  border-radius: 6px;
  border-color: #e4ebf1;

  &.is-active {
    border-color: var(--td-brand-color, #2563eb);
    background: #f5f9ff;
    color: var(--td-brand-color, #2563eb);
  }

  &__content {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    line-height: 1;
  }

  &__count {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    box-sizing: border-box;
    min-width: 18px;
    height: 18px;
    padding: 0 5px;
    border-radius: 999px;
    background: var(--td-brand-color, #2563eb);
    color: #fff;
    font-family: -apple-system, BlinkMacSystemFont, 'SF Pro Text', Inter, sans-serif;
    font-size: 11px;
    font-weight: 600;
    line-height: 1;
    font-variant-numeric: tabular-nums;
  }
}
</style>
