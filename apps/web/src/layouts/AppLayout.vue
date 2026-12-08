<template>
  <a-layout class="app-layout">
    <a-layout-sider :width="208" class="app-sider" collapsible breakpoint="lg">
      <div class="app-brand">
        <span class="app-brand-mark">AP</span>
        <div class="app-brand-text">
          <strong>AI Agent Platform</strong>
          <span>本地调度平台</span>
        </div>
      </div>

      <a-menu :selected-keys="selectedKeys" @menu-item-click="handleMenuClick">
        <a-menu-item key="/dashboard">
          <template #icon><icon-dashboard /></template>
          概览
        </a-menu-item>
        <a-menu-item key="/projects">
          <template #icon><icon-folder /></template>
          项目管理
        </a-menu-item>
        <a-menu-item key="/agents">
          <template #icon><icon-robot /></template>
          Agent 管理
        </a-menu-item>
        <a-menu-item key="/tasks">
          <template #icon><icon-unordered-list /></template>
          任务管理
        </a-menu-item>
        <a-menu-item key="/settings">
          <template #icon><icon-settings /></template>
          系统设置
        </a-menu-item>
      </a-menu>

      <div class="app-sider-footer">
        <a-tag :color="hubOnline ? 'green' : 'red'" size="small">
          {{ hubOnline ? 'Hub 已连接' : 'Hub 未连接' }}
        </a-tag>
        <span class="text-secondary mono">{{ hubVersion }}</span>
      </div>
    </a-layout-sider>

    <a-layout>
      <a-layout-header class="app-header">
        <div class="app-header-title">{{ currentTitle }}</div>
        <div class="app-header-actions">
          <a-button size="small" :loading="checkingHub" @click="checkHub">
            <template #icon><icon-refresh /></template>
            重新检查 Hub
          </a-button>
        </div>
      </a-layout-header>

      <a-layout-content class="app-content">
        <router-view />
      </a-layout-content>
    </a-layout>
  </a-layout>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { fetchSystemInfo } from '@/api/system'

const route = useRoute()
const router = useRouter()

const hubOnline = ref(false)
const hubVersion = ref('未连接')
const checkingHub = ref(false)

const currentTitle = computed(() => {
  const title = route.meta.title
  return typeof title === 'string' ? title : 'AI Agent Platform'
})

const selectedKeys = computed(() => {
  if (route.path.startsWith('/tasks')) {
    return ['/tasks']
  }
  return [route.path]
})

function handleMenuClick(key: string) {
  if (key !== route.path) {
    void router.push(key)
  }
}

async function checkHub() {
  checkingHub.value = true
  try {
    const info = await fetchSystemInfo()
    hubOnline.value = true
    hubVersion.value = `v${info.version}`
  } catch {
    hubOnline.value = false
    hubVersion.value = '未连接'
  } finally {
    checkingHub.value = false
  }
}

onMounted(() => {
  void checkHub()
})
</script>

<style scoped>
.app-layout {
  height: 100vh;
}

.app-sider {
  display: flex;
  flex-direction: column;
  background: #fff;
  border-right: 1px solid var(--app-border);
}

.app-brand {
  display: flex;
  align-items: center;
  gap: 10px;
  height: var(--app-header-height);
  padding: 0 16px;
  border-bottom: 1px solid var(--app-border);
}

.app-brand-mark {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  border-radius: 6px;
  background: #165dff;
  color: #fff;
  font-size: 12px;
  font-weight: 700;
  letter-spacing: 0.5px;
}

.app-brand-text {
  display: flex;
  flex-direction: column;
  line-height: 1.25;
}

.app-brand-text strong {
  font-size: 13px;
}

.app-brand-text span {
  font-size: 11px;
  color: var(--app-text-secondary);
}

.app-sider-footer {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: auto;
  padding: 12px 16px;
  border-top: 1px solid var(--app-border);
}

.app-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  height: var(--app-header-height);
  padding: 0 20px;
  background: #fff;
  border-bottom: 1px solid var(--app-border);
}

.app-header-title {
  font-size: 15px;
  font-weight: 600;
}

.app-content {
  overflow-y: auto;
  background: var(--app-bg);
}
</style>
