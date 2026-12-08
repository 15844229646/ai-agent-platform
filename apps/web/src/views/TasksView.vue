<template>
  <div class="page">
    <h1 class="page-title">任务管理</h1>
    <p class="page-description">
      开发任务的提交与跟踪。任务创建后进入 pending 队列，由 Worker 领取执行。
    </p>

    <a-alert v-if="loadError !== ''" type="warning" class="load-alert">
      {{ loadError }}
      <template #action>
        <a-button size="mini" @click="loadTasks">重试</a-button>
      </template>
    </a-alert>

    <div class="panel filter-panel">
      <a-space wrap>
        <a-select
          v-model="filterStatus"
          placeholder="全部状态"
          allow-clear
          size="small"
          style="width: 140px"
          @change="loadTasks"
        >
          <a-option v-for="status in taskStatusOrder" :key="status" :value="status">
            {{ taskStatusLabel(status) }}
          </a-option>
        </a-select>
        <a-select
          v-model="filterProjectID"
          placeholder="全部项目"
          allow-clear
          size="small"
          style="width: 200px"
          :loading="projectsLoading"
          @change="loadTasks"
        >
          <a-option v-for="project in projects" :key="project.id" :value="project.id">
            {{ project.name }}
          </a-option>
        </a-select>
        <a-button size="small" @click="loadTasks">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
        <a-button type="primary" size="small" @click="openCreateDialog">
          <template #icon><icon-plus /></template>
          新建任务
        </a-button>
      </a-space>
    </div>

    <div class="panel">
      <a-spin :loading="loading" class="table-spin">
        <a-table
          v-if="tasks.length > 0"
          :data="tasks"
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
            <a-table-column title="优先级" :width="80">
              <template #cell="{ record }">{{ record.priority }}</template>
            </a-table-column>
            <a-table-column title="尝试" :width="80">
              <template #cell="{ record }">
                <span class="mono">{{ record.attempt_count }}/{{ record.max_attempts }}</span>
              </template>
            </a-table-column>
            <a-table-column title="更新时间" :width="130">
              <template #cell="{ record }">{{ formatRelative(record.updated_at) }}</template>
            </a-table-column>
            <a-table-column title="" :width="140" align="right">
              <template #cell="{ record }">
                <a-space size="mini">
                  <a-link @click="goToDetail(record.id)">详情</a-link>
                  <a-link
                    v-if="!isTerminal(record.status)"
                    status="danger"
                    @click="handleCancel(record)"
                  >
                    取消
                  </a-link>
                </a-space>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <EmptyState
          v-else
          description="还没有任务"
          hint="点击「新建任务」提交第一个开发任务。任务需要选一个已登记的项目。"
        >
          <a-button type="primary" size="small" @click="openCreateDialog">新建任务</a-button>
        </EmptyState>
      </a-spin>
    </div>

    <a-modal
      v-model:visible="createDialogVisible"
      title="新建任务"
      :width="720"
      :on-before-ok="submitCreate"
      ok-text="发送任务"
      cancel-text="取消"
      unmount-on-close
    >
      <a-form :model="createForm" layout="vertical">
        <a-form-item label="项目" required>
          <a-select v-model="createForm.project_id" placeholder="选择项目" :loading="projectsLoading">
            <a-option v-for="project in activeProjects" :key="project.id" :value="project.id">
              {{ project.name }}
            </a-option>
          </a-select>
          <template v-if="activeProjects.length === 0" #extra>
            <span class="text-secondary">
              没有可用项目。先到「项目管理」添加一个 active 状态的项目。
            </span>
          </template>
        </a-form-item>

        <a-form-item label="任务标题" required>
          <a-input v-model="createForm.title" placeholder="一句话说明要做什么" allow-clear />
        </a-form-item>

        <a-form-item label="任务说明" required>
          <a-textarea
            v-model="createForm.description"
            :rows="10"
            placeholder="粘贴 ChatGPT 产出的任务说明：目标、约束、验收标准、涉及文件"
          />
          <template #extra>
            <a-link @click="fillTemplate">填入任务说明模板</a-link>
          </template>
        </a-form-item>

        <a-row :gutter="12">
          <a-col :span="8">
            <a-form-item label="优先级">
              <a-input-number v-model="createForm.priority" :min="0" :max="100" :step="10" />
            </a-form-item>
          </a-col>
          <a-col :span="8">
            <a-form-item label="最大尝试次数">
              <a-input-number v-model="createForm.max_attempts" :min="1" :max="10" />
            </a-form-item>
          </a-col>
          <a-col :span="8">
            <a-form-item label="模型（可选）">
              <a-input v-model="createForm.model" placeholder="留空使用 Worker 默认" allow-clear />
            </a-form-item>
          </a-col>
        </a-row>
      </a-form>
    </a-modal>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import { cancelTask, createTask, listProjects, listTasks } from '@/api/endpoints'
import { ApiError } from '@/api/client'
import EmptyState from '@/components/EmptyState.vue'
import {
  formatRelative,
  taskStatusColor,
  taskStatusLabel,
  taskStatusOrder,
} from '@/utils/display'
import type { CreateTaskInput, Project, TaskStatus, TaskSummary } from '@/types'

const router = useRouter()

const loading = ref(false)
const loadError = ref('')
const tasks = ref<TaskSummary[]>([])

const projects = ref<Project[]>([])
const projectsLoading = ref(false)

const filterStatus = ref<string | undefined>(undefined)
const filterProjectID = ref<string | undefined>(undefined)

const createDialogVisible = ref(false)
const createForm = reactive<CreateTaskInput>({
  project_id: '',
  title: '',
  description: '',
  priority: 50,
  max_attempts: 3,
  model: '',
})

const activeProjects = computed(() => projects.value.filter((project) => project.status === 'active'))

function isTerminal(status: TaskStatus) {
  return status === 'completed' || status === 'failed' || status === 'cancelled'
}

async function loadTasks() {
  loading.value = true
  loadError.value = ''
  try {
    const response = await listTasks({
      status: filterStatus.value,
      project_id: filterProjectID.value,
      limit: 100,
    })
    tasks.value = response.items
  } catch (error) {
    tasks.value = []
    if (error instanceof ApiError && (error.code === 'hub_unreachable' || error.status === 0)) {
      loadError.value = '无法连接 Hub。确认 services/hub 已启动（默认 127.0.0.1:8765）。'
    } else if (error instanceof ApiError && error.code === 'not_implemented') {
      loadError.value = '任务接口尚未实现（第二阶段）。列表为空不代表没有任务。'
    } else {
      loadError.value = `加载失败：${error instanceof Error ? error.message : String(error)}`
    }
  } finally {
    loading.value = false
  }
}

async function loadProjects() {
  projectsLoading.value = true
  try {
    const response = await listProjects()
    projects.value = response.items
  } catch {
    // 项目接口未实现时保持空列表，任务表单会提示「没有可用项目」。
    projects.value = []
  } finally {
    projectsLoading.value = false
  }
}

function openCreateDialog() {
  createForm.project_id = activeProjects.value[0]?.id ?? ''
  createForm.title = ''
  createForm.description = ''
  createForm.priority = 50
  createForm.max_attempts = 3
  createForm.model = ''
  createDialogVisible.value = true
}

function fillTemplate() {
  createForm.description = [
    '## 目标',
    '（要达成什么，一到两句话）',
    '',
    '## 约束',
    '- 只修改与任务相关的文件',
    '- 不改动已确认的技术选型',
    '',
    '## 涉及文件',
    '- （可留空，由 Agent 自行定位）',
    '',
    '## 验收标准',
    '- （怎么判断做完了，例如 go build ./... 通过）',
  ].join('\n')
}

async function submitCreate(): Promise<boolean> {
  if (createForm.project_id === '') {
    Message.warning('请选择项目')
    return false
  }
  if (createForm.title.trim() === '' || createForm.description.trim() === '') {
    Message.warning('任务标题与说明必填')
    return false
  }

  try {
    const payload: CreateTaskInput = {
      project_id: createForm.project_id,
      title: createForm.title.trim(),
      description: createForm.description,
      priority: createForm.priority,
      max_attempts: createForm.max_attempts,
    }
    if (createForm.model !== undefined && createForm.model.trim() !== '') {
      payload.model = createForm.model.trim()
    }
    const created = await createTask(payload)
    Message.success('任务已创建')
    createDialogVisible.value = false
    await loadTasks()
    void router.push(`/tasks/${created.id}`)
    return true
  } catch (error) {
    if (error instanceof ApiError && error.code === 'not_implemented') {
      Message.warning('任务接口尚未实现（第二阶段），当前无法真正提交。')
    } else {
      Message.error(`创建失败：${error instanceof Error ? error.message : String(error)}`)
    }
    return false
  }
}

function handleCancel(task: TaskSummary) {
  Modal.confirm({
    title: '取消任务',
    content: `确认取消「${task.title}」？执行中的任务会在 Worker 下次心跳时被终止。`,
    okText: '取消任务',
    cancelText: '返回',
    onOk: async () => {
      try {
        await cancelTask(task.id)
        Message.success('已请求取消')
        await loadTasks()
      } catch (error) {
        Message.error(`取消失败：${error instanceof Error ? error.message : String(error)}`)
      }
    },
  })
}

function goToDetail(taskID: string) {
  void router.push(`/tasks/${taskID}`)
}

onMounted(async () => {
  await loadProjects()
  await loadTasks()
})
</script>

<style scoped>
.load-alert {
  margin-bottom: 12px;
}

.filter-panel {
  margin-bottom: 12px;
  padding: 12px 16px;
}

.table-spin {
  display: block;
}
</style>
