<template>
  <RouterLink
    v-if="row.type !== null"
    class="model-name"
    :to="{ name: 'accelerators', query: { type: row.type } }"
    :title="row.type"
  >
    <VendorMark :vendor="row.vendor" :size="15" />
    <span>{{ row.type }}</span>
  </RouterLink>
  <span v-else class="model-name model-name--unknown" :title="unknown">{{ unknown }}</span>
</template>

<script setup>
import VendorMark from '../../components/VendorMark.vue';
import { RouterLink } from 'vue-router';

defineProps({
  row: { type: Object, required: true },
  unknown: { type: String, required: true },
});
</script>

<style scoped>
.model-name {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
  max-width: 100%;
  vertical-align: middle;
  color: inherit;
  text-decoration: none;
  transition: color 140ms ease;
}
.model-name span {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.model-name--unknown {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: #697886;
}
a.model-name:hover {
  color: var(--td-brand-color, #2563eb);
  text-decoration: underline;
  text-underline-offset: 3px;
}
a.model-name:focus-visible {
  outline: 2px solid var(--td-brand-color, #2563eb);
  outline-offset: 2px;
  border-radius: 3px;
}
</style>
