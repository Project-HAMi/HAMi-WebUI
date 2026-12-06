<template>
  <div class="home-block" :class="{ 'home-block--detail': variant === 'detail' }">
    <div class="home-block-header" v-if="title">
      <div class="title">
        <span class="title__text">{{ title }}</span>
        <slot name="title-suffix" />
      </div>
      <div class="extra">
        <slot name="extra" />
      </div>
    </div>
    <div class="home-block-content"><slot /></div>
  </div>
</template>

<script setup>
defineProps({
  title: String,
  variant: {
    type: String,
    default: 'default',
  },
});
</script>

<style lang="scss">
.home-block {
  border-radius: 12px;
  border: 1px solid #e4ebf1;
  background: #fff;
  margin-bottom: 16px;
  box-shadow: 0px 1px 1px 0px rgba(2, 5, 8, 0.02),
    0px 1px 4px 0px rgba(2, 5, 8, 0.06);
  padding: 20px;
  &-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    .title {
      display: inline-flex;
      align-items: center;
      gap: 4px;
      min-width: 0;
      color: #1d2b3a;
      font-family: var(--td-font-family);
      font-size: 16px;
      font-style: normal;
      font-weight: 500;
      line-height: 20px; /* 142.857% */
      margin-bottom: 0;

      &__text {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
      }
    }
  }
}

.home-block--detail {
  padding: 12px 16px 16px;
  box-shadow: none;

  > .home-block-header .title {
    line-height: 28px;
  }

  > .home-block-header + .home-block-content {
    padding-top: 8px;
  }
}
</style>
