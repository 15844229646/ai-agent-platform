<template>
  <div class="not-found">
    <a-result status="404" title="页面不存在" subtitle="检查地址是否正确，或者从左侧菜单重新进入。">
      <template #extra>
        <a-button type="primary" @click="goHome">回到概览</a-button>
      </template>
    </a-result>
  </div>
</template>

<script setup lang="ts">
import { useRouter } from 'vue-router'

const router = useRouter()

function goHome() {
  void router.push('/dashboard')
}
</script>

<style scoped>
.not-found {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 100vh;
  background: var(--app-bg);
}
</style>
