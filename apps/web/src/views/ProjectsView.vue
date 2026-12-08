<template>
  <div class="page">
    <h1 class="page-title">项目管理</h1>
    <p class="page-description">
      授权给 Agent 操作的本地代码仓库。只有这里登记且落在授权根目录内的路径才允许执行任务。
    </p>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
      <template #action>
        <a-button size="mini" @click="loadProjects">重试</a-button>
      </template>
    </a-alert>

    <div class="panel">
      <div class="panel-header">
        <h2 class="panel-title">项目列表</h2>
        <a-space>
          <a-button size="small" @click="loadProjects">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
          <a-button type="primary" size="small" @click="openCreateDialog">
            <template #icon><icon-plus /></template>
            添加项目
          </a-button>
        </a-space>
      </div>

      <a-spin :loading="loading" class="table-spin">
        <a-table
          v-if="projects.length > 0"
          :data="projects"
          :pagination="false"
          size="small"
          row-key="id"
          :bordered="false"
        >
          <template #columns>
            <a-table-column title="名称" data-index="name" :width="180" />
            <a-table-column title="本地路径" :width="320">
              <template #cell="{ record }">
                <span class="mono path-cell">{{ record.root_path }}</span>
              </template>
            </a-table-column>
            <a-table-column title="测试命令" :width="220" :ellipsis="true" tooltip>
              <template #cell="{ record }">
                <span v-if="record.test_command !== ''" class="mono">{{ record.test_command }}</span>
                <span v-else class="text-secondary">未配置</span>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="90">
              <template #cell="{ record }">
                <a-tag :color="projectStatusColor(record.status)" size="small">
                  {{ projectStatusLabel(record.status) }}
                </a-tag>
              </template>
            </a-table-column>
            <a-table-column title="更新时间" :width="140">
              <template #cell="{ record }">{{ formatRelative(record.updated_at) }}</template>
            </a-table-column>
          </template>
        </a-table>

        <EmptyState
          v-else
          description="还没有登记项目"
          hint="点击「添加项目」登记一个本地 Git 仓库。路径必须在 configs/hub.json 的 allowed_roots 内。"
        >
          <a-button type="primary" size="small" @click="openCreateDialog">添加项目</a-button>
        </EmptyState>
      </a-spin>
    </div>

    <a-modal
      v-model:visible="createDialogVisible"
      title="添加项目"
      :width="560"
      :on-before-ok="submitCreate"
      ok-text="保存"
      cancel-text="取消"
      unmount-on-close
    >
      <a-form :model="createForm" layout="vertical">
        <a-form-item label="项目名称" required>
          <a-input v-model="createForm.name" placeholder="例如 ai-agent-platform" allow-clear />
        </a-form-item>
        <a-form-item label="本地路径" required>
          <a-input
            v-model="createForm.root_path"
            placeholder="例如 D:\.AcmpJob\ai-agent-platform"
            allow-clear
          />
          <template #extra>
            必须是绝对路径、已存在的 Git 仓库，且在 Hub 的 allowed_roots 内。
          </template>
        </a-form-item>
        <a-form-item label="项目说明">
          <a-textarea v-model="createForm.description" :rows="2" placeholder="这个仓库是做什么的" />
        </a-form-item>
        <a-form-item label="测试命令">
          <a-input v-model="createForm.test_command" placeholder="例如 go test ./..." allow-clear />
          <template #extra>留空表示该项目不允许自动运行测试。</template>
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { createProject, listProjects } from '@/api/endpoints'
import { ApiError } from '@/api/client'
import EmptyState from '@/components/EmptyState.vue'
import { formatRelative } from '@/utils/display'
import type { CreateProjectInput, Project } from '@/types'

const loading = ref(false)
const loadError = ref('')
const projects = ref<Project[]>([])

const createDialogVisible = ref(false)
const createForm = reactive<CreateProjectInput>({
  name: '',
  description: '',
  root_path: '',
  test_command: '',
})

function projectStatusLabel(status: string) {
  const labels: Record<string, string> = { active: '启用', paused: '暂停', archived: '归档' }
  return labels[status] ?? status
}

function projectStatusColor(status: string) {
  const colors: Record<string, string> = { active: 'green', paused: 'orange', archived: 'gray' }
  return colors[status] ?? 'gray'
}

async function loadProjects() {
  loading.value = true
  loadError.value = ''
  try {
    const response = await listProjects()
    projects.value = response.items
  } catch (error) {
    projects.value = []
    loadError.value = describeError(error, '项目')
  } finally {
    loading.value = false
  }
}

function describeError(error: unknown, feature: string) {
  if (error instanceof ApiError) {
    if (error.code === 'hub_unreachable' || error.status === 0) {
      return '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
    }
    if (error.code === 'not_implemented') {
      return `${feature}接口尚未实现（第二阶段）。列表为空不代表没有数据。`
    }
    return `加载失败：${error.message}`
  }
  return `加载失败：${error instanceof Error ? error.message : String(error)}`
}

function openCreateDialog() {
  createForm.name = ''
  createForm.description = ''
  createForm.root_path = ''
  createForm.test_command = ''
  createDialogVisible.value = true
}

async function submitCreate(): Promise<boolean> {
  if (createForm.name.trim() === '' || createForm.root_path.trim() === '') {
    Message.warning('项目名称与本地路径必填')
    return false
  }
  try {
    await createProject({ ...createForm })
    Message.success('项目已创建')
    createDialogVisible.value = false
    await loadProjects()
    return true
  } catch (error) {
    Message.error(describeError(error, '创建项目'))
    return false
  }
}

onMounted(() => {
  void loadProjects()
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

.path-cell {
  word-break: break-all;
}
</style>
