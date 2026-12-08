<template>
  <div class="page">
    <h1 class="page-title">Agent 管理</h1>
    <p class="page-description">
      Worker 实例的身份与在线状态。Agent 只能通过 Worker 程序的注册接口创建，不能在网页上伪造。
    </p>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
      <template #action>
        <a-button size="mini" @click="loadAgents">重试</a-button>
      </template>
    </a-alert>

    <div class="panel">
      <div class="panel-header">
        <h2 class="panel-title">Agent 列表</h2>
        <a-button size="small" @click="loadAgents">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
      </div>

      <a-spin :loading="loading" class="table-spin">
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
            <a-table-column title="类型" data-index="agent_type" :width="110" />
            <a-table-column title="状态" :width="100">
              <template #cell="{ record }">
                <a-badge :status="badgeStatus(record.status)" :text="agentStatusLabel(record.status)" />
              </template>
            </a-table-column>
            <a-table-column title="最后心跳" :width="130">
              <template #cell="{ record }">
                <a-tooltip :content="formatDateTime(record.last_seen)">
                  <span>{{ formatRelative(record.last_seen) }}</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="当前任务" :width="180">
              <template #cell="{ record }">
                <a-link v-if="record.current_task_id" @click="goToTask(record.current_task_id)">
                  查看任务
                </a-link>
                <span v-else class="text-secondary">空闲</span>
              </template>
            </a-table-column>
            <a-table-column title="OpenCode 版本" :width="140">
              <template #cell="{ record }">
                <span class="mono">{{ capabilityText(record.capabilities, 'opencode_version') }}</span>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <EmptyState
          v-else
          description="还没有 Agent 注册"
          hint="启动 Worker 程序后会自动注册并出现在这里。第三阶段实现 Worker。"
        />
      </a-spin>
    </div>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { listAgents } from '@/api/endpoints'
import { ApiError } from '@/api/client'
import EmptyState from '@/components/EmptyState.vue'
import {
  agentStatusLabel,
  formatDateTime,
  formatRelative,
} from '@/utils/display'
import type { Agent } from '@/types'

const router = useRouter()

const loading = ref(false)
const loadError = ref('')
const agents = ref<Agent[]>([])

function badgeStatus(status: string) {
  const mapping: Record<string, 'normal' | 'processing' | 'success' | 'warning' | 'danger'> = {
    online: 'success',
    busy: 'processing',
    offline: 'normal',
    disabled: 'danger',
  }
  return mapping[status] ?? 'normal'
}

function capabilityText(capabilities: Record<string, unknown>, key: string) {
  const value = capabilities[key]
  return typeof value === 'string' && value !== '' ? value : '—'
}

async function loadAgents() {
  loading.value = true
  loadError.value = ''
  try {
    const response = await listAgents()
    agents.value = response.items
  } catch (error) {
    agents.value = []
    if (error instanceof ApiError && (error.code === 'hub_unreachable' || error.status === 0)) {
      loadError.value = '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
    } else if (error instanceof ApiError && error.code === 'not_implemented') {
      loadError.value = 'Agent 接口尚未实现（第二阶段）。列表为空不代表没有 Agent。'
    } else {
      loadError.value = `加载失败：${error instanceof Error ? error.message : String(error)}`
    }
  } finally {
    loading.value = false
  }
}

function goToTask(taskID: string) {
  void router.push(`/tasks/${taskID}`)
}

onMounted(() => {
  void loadAgents()
})
</script>

<style scoped>
.load-alert {
  margin-bottom: 12px;
}

.panel-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 12px;
}

.panel-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
}

.table-spin {
  display: block;
}
</style>
