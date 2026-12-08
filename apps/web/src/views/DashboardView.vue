<template>
  <div class="page">
    <h1 class="page-title">概览</h1>
    <p class="page-description">
      Agent 在线情况、项目与任务统计。数据来自 Hub 真实查询，无数据时显示 0。
    </p>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
      <template #action>
        <a-button size="mini" @click="loadSummary">重试</a-button>
      </template>
    </a-alert>

    <a-spin :loading="loading" class="summary-spin">
      <a-grid :cols="24" :col-gap="12" :row-gap="12">
        <a-grid-item :span="{ xs: 12, sm: 12, md: 6 }">
          <div class="panel stat-card">
            <span class="stat-label">在线 Agent</span>
            <span class="stat-value">{{ summary.agents.online }}</span>
            <span class="stat-foot">共 {{ summary.agents.total }} 个，执行中 {{ summary.agents.busy }}</span>
          </div>
        </a-grid-item>
        <a-grid-item :span="{ xs: 12, sm: 12, md: 6 }">
          <div class="panel stat-card">
            <span class="stat-label">活跃项目</span>
            <span class="stat-value">{{ summary.projects.active }}</span>
            <span class="stat-foot">共 {{ summary.projects.total }} 个</span>
          </div>
        </a-grid-item>
        <a-grid-item :span="{ xs: 12, sm: 12, md: 6 }">
          <div class="panel stat-card">
            <span class="stat-label">正在执行</span>
            <span class="stat-value">{{ summary.tasks.running + summary.tasks.claimed }}</span>
            <span class="stat-foot">待执行 {{ summary.tasks.pending }}</span>
          </div>
        </a-grid-item>
        <a-grid-item :span="{ xs: 12, sm: 12, md: 6 }">
          <div class="panel stat-card">
            <span class="stat-label">任务总数</span>
            <span class="stat-value">{{ summary.tasks.total }}</span>
            <span class="stat-foot">
              已完成 {{ summary.tasks.completed }} · 失败 {{ summary.tasks.failed }}
            </span>
          </div>
        </a-grid-item>
      </a-grid>

      <div class="panel status-panel">
        <div class="panel-header">
          <h2 class="panel-title">任务状态分布</h2>
          <a-button size="mini" @click="loadSummary">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
        </div>
        <div class="status-bars">
          <div v-for="status in taskStatusOrder" :key="status" class="status-row">
            <a-tag :color="taskStatusColor(status)" size="small">{{ taskStatusLabel(status) }}</a-tag>
            <a-progress
              :percent="statusPercent(status)"
              :color="progressColor(status)"
              :show-text="false"
              size="small"
              class="status-progress"
            />
            <span class="mono status-count">{{ summary.tasks[status] }}</span>
          </div>
        </div>
      </div>

      <div class="panel">
        <div class="panel-header">
          <h2 class="panel-title">最近任务</h2>
          <a-button size="mini" @click="goToTasks">查看全部</a-button>
        </div>

        <a-table
          v-if="summary.recent_tasks.length > 0"
          :data="summary.recent_tasks"
          :pagination="false"
          size="small"
          row-key="id"
          :bordered="false"
        >
          <template #columns>
            <a-table-column title="任务" data-index="title" :ellipsis="true" tooltip />
            <a-table-column title="项目" data-index="project_name" :width="160" />
            <a-table-column title="状态" :width="110">
              <template #cell="{ record }">
                <a-tag :color="taskStatusColor(record.status)" size="small">
                  {{ taskStatusLabel(record.status) }}
                </a-tag>
              </template>
            </a-table-column>
            <a-table-column title="更新时间" :width="170">
              <template #cell="{ record }">
                {{ formatRelative(record.updated_at) }}
              </template>
            </a-table-column>
            <a-table-column title="" :width="80" align="right">
              <template #cell="{ record }">
                <a-link @click="goToTaskDetail(record.id)">详情</a-link>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <EmptyState v-else description="还没有任务" hint="任务管理页创建第一个任务后，这里会显示最近记录。" />
      </div>
    </a-spin>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { fetchDashboardSummary } from '@/api/endpoints'
import { ApiError } from '@/api/client'
import EmptyState from '@/components/EmptyState.vue'
import {
  formatRelative,
  taskStatusColor,
  taskStatusLabel,
  taskStatusOrder,
} from '@/utils/display'
import type { DashboardSummary, TaskStatus } from '@/types'

const router = useRouter()

const loading = ref(false)
const loadError = ref('')

// 初值全 0：接口未实现时页面显示 0 而不是编造数字。
const summary = ref<DashboardSummary>({
  projects: { total: 0, active: 0 },
  agents: { total: 0, online: 0, busy: 0 },
  tasks: {
    total: 0,
    pending: 0,
    claimed: 0,
    running: 0,
    review: 0,
    completed: 0,
    failed: 0,
    cancelled: 0,
    waiting_approval: 0,
  },
  recent_tasks: [],
})

async function loadSummary() {
  loading.value = true
  loadError.value = ''
  try {
    summary.value = await fetchDashboardSummary()
  } catch (error) {
    loadError.value =
      error instanceof ApiError && error.code === 'not_implemented'
        ? 'Dashboard 汇总接口尚未实现（第二阶段）。当前显示的是空数据，不代表真实统计。'
        : error instanceof ApiError && (error.code === 'hub_unreachable' || error.status === 0)
          ? '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
          : `加载失败：${error instanceof Error ? error.message : String(error)}`
  } finally {
    loading.value = false
  }
}

function statusPercent(status: TaskStatus) {
  const total = summary.value.tasks.total
  if (total === 0) {
    return 0
  }
  return Math.round((summary.value.tasks[status] / total) * 100)
}

function progressColor(status: TaskStatus) {
  const colorByStatus: Record<TaskStatus, string> = {
    pending: '#c9cdd4',
    claimed: '#165dff',
    running: '#165dff',
    review: '#ff7d00',
    completed: '#00b42a',
    failed: '#f53f3f',
    cancelled: '#c9cdd4',
    waiting_approval: '#722ed1',
  }
  return colorByStatus[status]
}

function goToTasks() {
  void router.push('/tasks')
}

function goToTaskDetail(taskID: string) {
  void router.push(`/tasks/${taskID}`)
}

onMounted(() => {
  void loadSummary()
})
</script>

<style scoped>
.load-alert {
  margin-bottom: 12px;
}

.summary-spin {
  display: block;
}

.stat-card {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-height: 104px;
}

.stat-label {
  font-size: 12px;
  color: var(--app-text-secondary);
}

.stat-value {
  font-size: 28px;
  font-weight: 600;
  line-height: 1.2;
}

.stat-foot {
  font-size: 12px;
  color: var(--app-text-secondary);
}

.status-panel {
  margin: 12px 0;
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

.status-bars {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(280px, 1fr));
  gap: 8px 24px;
}

.status-row {
  display: flex;
  align-items: center;
  gap: 10px;
}

.status-progress {
  flex: 1;
}

.status-count {
  width: 44px;
  text-align: right;
  color: var(--app-text-secondary);
}
</style>
