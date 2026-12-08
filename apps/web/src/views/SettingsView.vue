<template>
  <div class="page">
    <h1 class="page-title">系统设置</h1>
    <p class="page-description">
      Hub 运行状态、OpenCode 可用性与项目授权目录。设置项分两类：启动级配置需要改配置文件并重启，运行级设置改完即时生效。
    </p>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
      <template #action>
        <a-button size="mini" @click="loadSystemInfo">重试</a-button>
      </template>
    </a-alert>

    <a-spin :loading="loading">
      <div class="panel section-panel">
        <h2 class="panel-title">Hub 状态</h2>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="Hub 地址">
            <span class="mono">{{ systemInfo?.listen_addr || '未连接' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="版本">
            <span class="mono">{{ systemInfo?.version || '—' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="数据库路径">
            <span class="mono">{{ systemInfo?.database_path || '—' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="迁移版本">
            <span class="mono">{{ systemInfo?.migration_version ?? '—' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="启动时间">
            {{ formatDateTime(systemInfo?.start_time) }}
          </a-descriptions-item>
          <a-descriptions-item label="事件订阅者">
            <span class="mono">
              {{ systemInfo?.event_subscribers ?? 0 }}（丢弃 {{ systemInfo?.event_dropped ?? 0 }}）
            </span>
          </a-descriptions-item>
        </a-descriptions>
      </div>

      <div class="panel section-panel">
        <h2 class="panel-title">OpenCode 可用性</h2>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="状态">
            <a-tag :color="systemInfo?.opencode.available ? 'green' : 'orange'" size="small">
              {{ systemInfo?.opencode.available ? '可用' : '未探测' }}
            </a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="检查时间">
            {{ formatDateTime(systemInfo?.opencode.checked_at) }}
          </a-descriptions-item>
        </a-descriptions>
        <a-alert type="info" class="section-alert">
          OpenCode 探测在第二阶段实现。Worker 启动时会自己执行
          <span class="mono">opencode --version</span> 完成自检并把结果上报给 Hub。
        </a-alert>
      </div>

      <div class="panel section-panel">
        <div class="panel-header">
          <h2 class="panel-title">项目授权目录</h2>
          <a-tag color="orange" size="small">启动级配置</a-tag>
        </div>
        <p class="section-hint">
          只有落在这些目录内的项目路径才允许执行任务。修改需要编辑
          <span class="mono">configs/hub.json</span> 的 <span class="mono">allowed_roots</span> 并重启 Hub。
          Worker 侧还有一份独立配置作为第二道校验。
        </p>
        <div v-if="allowedRoots.length > 0" class="root-list">
          <div v-for="rootPath in allowedRoots" :key="rootPath" class="root-item mono">
            {{ rootPath }}
          </div>
        </div>
        <a-alert v-else-if="systemInfo !== null" type="error">
          还没有配置授权目录。当前无法创建任何项目，任务也无法执行。
        </a-alert>
        <div v-else class="text-secondary section-empty">
          Hub 未连接，无法读取授权目录配置。
        </div>
      </div>

      <div class="panel section-panel">
        <div class="panel-header">
          <h2 class="panel-title">Worker 状态</h2>
          <a-button size="mini" @click="loadAgents">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
        </div>
        <a-table
          v-if="agents.length > 0"
          :data="agents"
          :pagination="false"
          size="small"
          row-key="id"
          :bordered="false"
        >
          <template #columns>
            <a-table-column title="名称" data-index="name" :width="200" />
            <a-table-column title="状态" :width="100">
              <template #cell="{ record }">
                <a-badge :status="record.status === 'online' ? 'success' : 'normal'" :text="agentStatusLabel(record.status)" />
              </template>
            </a-table-column>
            <a-table-column title="最后心跳" :width="140">
              <template #cell="{ record }">{{ formatRelative(record.last_seen) }}</template>
            </a-table-column>
          </template>
        </a-table>
        <div v-else class="text-secondary section-empty">
          还没有 Worker 注册。第三阶段实现 Worker 后，启动它会自动出现在这里。
        </div>
      </div>

      <div class="panel section-panel">
        <div class="panel-header">
          <h2 class="panel-title">执行权限与限额</h2>
          <a-tag color="arcoblue" size="small">运行级设置</a-tag>
        </div>
        <a-alert type="info" class="section-alert">
          这些值存储在 <span class="mono">hub_settings</span> 表，可在第二阶段通过接口修改。当前展示的是设计默认值。
        </a-alert>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="任务租约时长">300 秒</a-descriptions-item>
          <a-descriptions-item label="单任务超时时长">1800 秒</a-descriptions-item>
          <a-descriptions-item label="日志保留天数">30 天</a-descriptions-item>
          <a-descriptions-item label="默认最大尝试次数">3 次</a-descriptions-item>
        </a-descriptions>
      </div>
    </a-spin>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { listAgents } from '@/api/endpoints'
import { fetchSystemInfo } from '@/api/system'
import { ApiError } from '@/api/client'
import { agentStatusLabel, formatDateTime, formatRelative } from '@/utils/display'
import type { Agent, SystemInfo } from '@/types'

const loading = ref(false)
const loadError = ref('')
const systemInfo = ref<SystemInfo | null>(null)
const agents = ref<Agent[]>([])

const allowedRoots = computed(() => systemInfo.value?.allowed_roots ?? [])

async function loadSystemInfo() {
  loading.value = true
  loadError.value = ''
  try {
    systemInfo.value = await fetchSystemInfo()
  } catch (error) {
    systemInfo.value = null
    if (
      error instanceof ApiError &&
      (error.status === 0 || error.code === 'hub_unreachable')
    ) {
      loadError.value = '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
    } else {
      loadError.value = `加载失败：${error instanceof Error ? error.message : String(error)}`
    }
  } finally {
    loading.value = false
  }
}

async function loadAgents() {
  try {
    const response = await listAgents()
    agents.value = response.items
  } catch {
    agents.value = []
  }
}

onMounted(async () => {
  await loadSystemInfo()
  await loadAgents()
})
</script>

<style scoped>
.load-alert {
  margin-bottom: 12px;
}

.section-panel {
  margin-bottom: 12px;
}

.panel-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 10px;
}

.panel-title {
  margin: 0 0 10px;
  font-size: 14px;
  font-weight: 600;
}

.panel-header .panel-title {
  margin-bottom: 0;
}

.section-alert {
  margin-top: 10px;
}

.section-hint {
  margin: 0 0 10px;
  font-size: 12px;
  color: var(--app-text-secondary);
  line-height: 1.7;
}

.root-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.root-item {
  padding: 6px 10px;
  background: #f7f8fa;
  border-radius: 4px;
  word-break: break-all;
}

.section-empty {
  padding: 12px 0;
  font-size: 12px;
}
</style>
