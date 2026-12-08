<template>
  <div class="page">
    <a-page-header
      :title="task?.title ?? '任务详情'"
      :subtitle="task === null ? '' : `任务 ID ${task.id}`"
      :show-back="true"
      @back="goBack"
    >
      <template #extra>
        <a-space>
          <a-button v-if="task" size="small" :loading="loading" @click="loadAll">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
          <a-button
            v-if="task && canApprove"
            type="primary"
            size="small"
            @click="handleApprove"
          >
            批准完成
          </a-button>
          <a-button
            v-if="task && canReject"
            status="warning"
            size="small"
            @click="handleReject"
          >
            退回重做
          </a-button>
          <a-button
            v-if="task && canCancel"
            status="danger"
            size="small"
            @click="handleCancel"
          >
            取消任务
          </a-button>
        </a-space>
      </template>
    </a-page-header>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
    </a-alert>

    <a-spin :loading="loading" class="detail-spin">
      <template v-if="task">
        <a-descriptions :column="3" size="small" bordered class="detail-descriptions">
          <a-descriptions-item label="状态">
            <a-tag :color="taskStatusColor(task.status)" size="small">
              {{ taskStatusLabel(task.status) }}
            </a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="项目">{{ task.project_name }}</a-descriptions-item>
          <a-descriptions-item label="优先级">{{ task.priority }}</a-descriptions-item>
          <a-descriptions-item label="尝试次数">
            <span class="mono">{{ task.attempt_count }} / {{ task.max_attempts }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="创建时间">{{ formatDateTime(task.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="开始时间">{{ formatDateTime(task.started_at) }}</a-descriptions-item>
          <a-descriptions-item label="结束时间">{{ formatDateTime(task.finished_at) }}</a-descriptions-item>
          <a-descriptions-item label="租约到期">
            {{ formatDateTime(task.lease_expires_at) }}
          </a-descriptions-item>
          <a-descriptions-item label="模型">
            <span class="mono">{{ task.model === '' ? 'Worker 默认' : task.model }}</span>
          </a-descriptions-item>
        </a-descriptions>

        <a-alert v-if="task.error_message !== ''" type="error" class="detail-alert">
          {{ task.error_message }}
        </a-alert>

        <div class="panel detail-panel">
          <h2 class="panel-title">任务说明</h2>
          <pre class="task-description">{{ task.description }}</pre>
        </div>

        <div class="panel detail-panel">
          <h2 class="panel-title">执行步骤</h2>
          <a-timeline v-if="steps.length > 0">
            <a-timeline-item
              v-for="step in steps"
              :key="step.id"
              :dot-color="stepDotColor(step.status)"
            >
              <div class="step-line">
                <strong>{{ step.step_name }}</strong>
                <span class="text-secondary mono step-meta">
                  {{ step.status }} · {{ formatRelative(step.started_at) }}
                </span>
              </div>
              <div v-if="step.result !== ''" class="step-result">{{ step.result }}</div>
            </a-timeline-item>
          </a-timeline>
          <EmptyState v-else description="还没有执行步骤" hint="Worker 开始执行后，步骤会随 OpenCode 事件流逐步出现。" />
        </div>

        <div class="panel detail-panel">
          <div class="panel-header">
            <h2 class="panel-title">实时日志</h2>
            <a-space size="mini">
              <span class="text-secondary mono">{{ logs.length }} 行</span>
              <a-checkbox v-model="autoScroll">自动滚动</a-checkbox>
            </a-space>
          </div>
          <div ref="logContainer" class="log-panel">
            <div v-for="log in logs" :key="log.id" class="log-line">
              <span class="log-seq mono">{{ log.seq }}</span>
              <a-tag :color="logLevelColor(log.level)" size="small" class="log-level">
                {{ log.level }}
              </a-tag>
              <span class="log-source mono">{{ log.source }}</span>
              <span class="log-content">{{ log.content }}</span>
            </div>
            <div v-if="logs.length === 0" class="log-empty">
              暂无日志。Worker 执行后日志会实时追加。
            </div>
          </div>
        </div>

        <div class="panel detail-panel">
          <h2 class="panel-title">修改文件与 Git Diff</h2>
          <div v-if="artifactByType.size === 0" class="text-secondary artifact-empty">
            还没有产物。执行完成后会出现在这里。
          </div>
          <template v-else>
            <div v-if="changedFilesArtifact" class="artifact-block">
              <h3 class="artifact-title">变更文件</h3>
              <pre class="artifact-content mono">{{ changedFilesArtifact.content }}</pre>
            </div>
            <div v-if="diffArtifact" class="artifact-block">
              <h3 class="artifact-title">
                Git Diff
                <span v-if="diffTruncated" class="text-secondary artifact-note">（已截断）</span>
              </h3>
              <pre class="artifact-content mono diff-content">{{ diffArtifact.content }}</pre>
            </div>
            <div v-if="testArtifact" class="artifact-block">
              <h3 class="artifact-title">
                测试结果
                <a-tag
                  :color="testExitCode === 0 ? 'green' : 'red'"
                  size="small"
                  class="artifact-note"
                >
                  退出码 {{ testExitCode }}
                </a-tag>
              </h3>
              <pre class="artifact-content mono">{{ testArtifact.content }}</pre>
            </div>
          </template>
        </div>

        <div class="panel detail-panel">
          <h2 class="panel-title">审批记录</h2>
          <a-table
            v-if="approvals.length > 0"
            :data="approvals"
            :pagination="false"
            size="small"
            row-key="id"
            :bordered="false"
          >
            <template #columns>
              <a-table-column title="操作" data-index="action" :width="200" />
              <a-table-column title="风险" :width="90">
                <template #cell="{ record }">
                  <a-tag :color="riskColor(record.risk_level)" size="small">{{ record.risk_level }}</a-tag>
                </template>
              </a-table-column>
              <a-table-column title="状态" :width="100">
                <template #cell="{ record }">{{ record.status }}</template>
              </a-table-column>
              <a-table-column title="时间" :width="160">
                <template #cell="{ record }">{{ formatDateTime(record.created_at) }}</template>
              </a-table-column>
            </template>
          </a-table>
          <div v-else class="text-secondary artifact-empty">没有需要审批的操作。</div>
        </div>
      </template>

      <EmptyState
        v-else
        description="任务不存在或接口尚未实现"
        hint="第二阶段实现任务查询接口后，这里会显示真实的执行过程。"
      />
    </a-spin>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import {
  approveTask,
  cancelTask,
  fetchTask,
  fetchTaskApprovals,
  fetchTaskArtifacts,
  fetchTaskLogs,
  fetchTaskSteps,
  rejectTask,
} from '@/api/endpoints'
import { ApiError } from '@/api/client'
import EmptyState from '@/components/EmptyState.vue'
import {
  formatDateTime,
  formatRelative,
  taskStatusColor,
  taskStatusLabel,
} from '@/utils/display'
import type {
  LogLevel,
  TaskApproval,
  TaskArtifact,
  TaskDetail,
  TaskLog,
  TaskStep,
} from '@/types'

const route = useRoute()
const router = useRouter()

const taskID = computed(() => {
  const rawID = route.params.id
  return typeof rawID === 'string' ? rawID : ''
})

const loading = ref(false)
const loadError = ref('')
const task = ref<TaskDetail | null>(null)
const steps = ref<TaskStep[]>([])
const logs = ref<TaskLog[]>([])
const approvals = ref<TaskApproval[]>([])
const artifactList = ref<TaskArtifact[]>([])

const autoScroll = ref(true)
const logContainer = ref<HTMLElement | null>(null)

let refreshTimer: number | undefined

const canApprove = computed(() => task.value?.status === 'review')
const canReject = computed(() => task.value?.status === 'review')
const canCancel = computed(() => {
  const status = task.value?.status
  if (status === undefined) return false
  return status !== 'completed' && status !== 'failed' && status !== 'cancelled'
})

const artifactByType = computed(() => {
  const mapping = new Map<string, TaskArtifact>()
  // 同一类型取最新一条（接口已按 created_at DESC 返回）
  for (const artifact of artifactList.value) {
    if (!mapping.has(artifact.artifact_type)) {
      mapping.set(artifact.artifact_type, artifact)
    }
  }
  return mapping
})

const changedFilesArtifact = computed(() => artifactByType.value.get('changed_files') ?? null)
const diffArtifact = computed(() => artifactByType.value.get('git_diff') ?? null)
const testArtifact = computed(() => artifactByType.value.get('test_result') ?? null)

const diffTruncated = computed(() => {
  const metadata = diffArtifact.value?.metadata
  return metadata !== undefined && metadata['truncated'] === true
})

const testExitCode = computed(() => {
  const metadata = testArtifact.value?.metadata
  const exitCode = metadata?.['exit_code']
  return typeof exitCode === 'number' ? exitCode : -1
})

function logLevelColor(level: LogLevel) {
  const colors: Record<LogLevel, string> = {
    debug: 'gray',
    info: 'arcoblue',
    warn: 'orange',
    error: 'red',
  }
  return colors[level]
}

function stepDotColor(status: string) {
  const colors: Record<string, string> = {
    pending: 'gray',
    running: 'arcoblue',
    completed: 'green',
    failed: 'red',
    skipped: 'gray',
  }
  return colors[status] ?? 'gray'
}

function riskColor(riskLevel: string) {
  const colors: Record<string, string> = { low: 'green', medium: 'orange', high: 'red' }
  return colors[riskLevel] ?? 'gray'
}

async function loadAll() {
  if (taskID.value === '') {
    return
  }
  loading.value = true
  loadError.value = ''
  try {
    const detail = await fetchTask(taskID.value)
    task.value = detail

    const [stepsResponse, logsResponse, artifactsResponse, approvalsResponse] = await Promise.all([
      fetchTaskSteps(taskID.value),
      fetchTaskLogs(taskID.value, 0, 2000),
      fetchTaskArtifacts(taskID.value),
      fetchTaskApprovals(taskID.value),
    ])
    steps.value = stepsResponse.items
    logs.value = logsResponse.items
    artifactList.value = artifactsResponse.items
    approvals.value = approvalsResponse.items
    await scrollLogToBottom()
  } catch (error) {
    task.value = null
    if (error instanceof ApiError && (error.code === 'hub_unreachable' || error.status === 0)) {
      loadError.value = '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
    } else if (error instanceof ApiError && error.code === 'not_implemented') {
      loadError.value = '任务详情接口尚未实现（第二阶段）。当前页面没有可展示的真实数据。'
    } else if (error instanceof ApiError && error.status === 404) {
      loadError.value = '任务不存在。'
    } else {
      loadError.value = `加载失败：${error instanceof Error ? error.message : String(error)}`
    }
  } finally {
    loading.value = false
  }
}

async function scrollLogToBottom() {
  if (!autoScroll.value) {
    return
  }
  await nextTick()
  const container = logContainer.value
  if (container !== null) {
    container.scrollTop = container.scrollHeight
  }
}

function goBack() {
  void router.push('/tasks')
}

function handleApprove() {
  if (!task.value) return
  Modal.confirm({
    title: '批准完成',
    content: '确认这次改动可以接受？任务将进入 completed 状态。',
    okText: '批准',
    cancelText: '再看看',
    onOk: async () => {
      try {
        await approveTask(task.value!.id)
        Message.success('任务已批准')
        await loadAll()
      } catch (error) {
        Message.error(`操作失败：${error instanceof Error ? error.message : String(error)}`)
      }
    },
  })
}

function handleReject() {
  if (!task.value) return
  Modal.confirm({
    title: '退回重做',
    content: '任务将回到 running 状态，尝试次数会 +1。确认退回？',
    okText: '退回',
    cancelText: '取消',
    onOk: async () => {
      try {
        await rejectTask(task.value!.id)
        Message.success('已退回')
        await loadAll()
      } catch (error) {
        Message.error(`操作失败：${error instanceof Error ? error.message : String(error)}`)
      }
    },
  })
}

function handleCancel() {
  if (!task.value) return
  Modal.confirm({
    title: '取消任务',
    content: '确认取消该任务？执行中的任务会在 Worker 下次心跳时终止。',
    okText: '取消任务',
    cancelText: '返回',
    onOk: async () => {
      try {
        await cancelTask(task.value!.id)
        Message.success('已请求取消')
        await loadAll()
      } catch (error) {
        Message.error(`操作失败：${error instanceof Error ? error.message : String(error)}`)
      }
    },
  })
}

// 执行中每 5 秒刷新一次。WebSocket 在第二阶段接入后替换此轮询。
const runningStatuses = new Set(['claimed', 'running', 'waiting_approval'])

function scheduleRefresh() {
  window.clearInterval(refreshTimer)
  refreshTimer = window.setInterval(() => {
    if (task.value !== null && runningStatuses.has(task.value.status)) {
      void loadAll()
    }
  }, 5000)
}

watch(
  () => logs.value.length,
  () => {
    void scrollLogToBottom()
  },
)

onMounted(() => {
  void loadAll()
  scheduleRefresh()
})

onUnmounted(() => {
  window.clearInterval(refreshTimer)
})
</script>

<style scoped>
.load-alert {
  margin-bottom: 12px;
}

.detail-spin {
  display: block;
}

.detail-descriptions {
  margin-bottom: 12px;
  background: #fff;
}

.detail-alert {
  margin-bottom: 12px;
}

.detail-panel {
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

.task-description {
  margin: 0;
  padding: 12px;
  background: #f7f8fa;
  border-radius: 4px;
  font-family: var(--app-mono);
  font-size: 12px;
  line-height: 1.7;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 360px;
  overflow-y: auto;
}

.step-line {
  display: flex;
  align-items: baseline;
  gap: 8px;
}

.step-meta {
  font-size: 11px;
}

.step-result {
  margin-top: 4px;
  font-size: 12px;
  color: var(--app-text-secondary);
  white-space: pre-wrap;
}

.log-panel {
  height: 320px;
  overflow-y: auto;
  padding: 8px 10px;
  background: #1d2129;
  border-radius: 4px;
  font-family: var(--app-mono);
  font-size: 12px;
  line-height: 1.6;
}

.log-line {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  color: #e5e6eb;
}

.log-seq {
  flex: 0 0 48px;
  color: #6b7280;
  text-align: right;
}

.log-level {
  flex: 0 0 auto;
}

.log-source {
  flex: 0 0 72px;
  color: #86909c;
}

.log-content {
  flex: 1;
  white-space: pre-wrap;
  word-break: break-word;
}

.log-empty {
  padding: 24px 0;
  text-align: center;
  color: #86909c;
}

.artifact-empty {
  padding: 12px 0;
  font-size: 12px;
}

.artifact-block {
  margin-bottom: 16px;
}

.artifact-title {
  margin: 0 0 6px;
  font-size: 13px;
  font-weight: 600;
}

.artifact-note {
  margin-left: 6px;
  font-weight: 400;
}

.artifact-content {
  margin: 0;
  padding: 10px 12px;
  background: #f7f8fa;
  border-radius: 4px;
  line-height: 1.6;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 420px;
  overflow-y: auto;
}

.diff-content {
  max-height: 560px;
}
</style>
