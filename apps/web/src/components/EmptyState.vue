<template>
  <div class="empty-state">
    <a-empty :description="description">
      <template v-if="hint !== ''" #image>
        <icon-exclamation-circle class="empty-icon" />
      </template>
      <slot />
    </a-empty>
    <p v-if="hint !== ''" class="empty-hint">{{ hint }}</p>
  </div>
</template>

<script setup lang="ts">
// 统一空态。第一阶段所有业务接口都是 501，页面必须显示「未实现」而不是假数据。
withDefaults(
  defineProps<{
    description?: string
    hint?: string
  }>(),
  {
    description: '暂无数据',
    hint: '',
  },
)
</script>

<style scoped>
.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 48px 16px;
}

.empty-icon {
  font-size: 44px;
  color: #c9cdd4;
}

.empty-hint {
  margin: 4px 0 0;
  max-width: 520px;
  text-align: center;
  font-size: 12px;
  color: var(--app-text-secondary);
  line-height: 1.6;
}
</style>
