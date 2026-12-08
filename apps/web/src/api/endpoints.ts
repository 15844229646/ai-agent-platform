import { http } from './client'
import type {
  Agent,
  CreateProjectInput,
  CreateTaskInput,
  DashboardSummary,
  ListResponse,
  Project,
  ProjectGitInfo,
  TaskArtifact,
  TaskApproval,
  TaskDetail,
  TaskLog,
  TaskStep,
  TaskSummary,
} from '@/types'

// ---- 项目 ----

export function listProjects(status?: string) {
  const query = status === undefined ? '' : `?status=${encodeURIComponent(status)}`
  return http.get<ListResponse<Project>>(`/projects${query}`)
}

export function createProject(input: CreateProjectInput) {
  return http.post<Project>('/projects', input)
}

export function updateProject(projectID: string, input: Partial<CreateProjectInput> & { status?: string }) {
  return http.patch<Project>(`/projects/${projectID}`, input)
}

export function archiveProject(projectID: string) {
  return http.delete<Project>(`/projects/${projectID}`)
}

export function fetchProjectGit(projectID: string) {
  return http.get<ProjectGitInfo>(`/projects/${projectID}/git`)
}

// ---- Agent ----

export function listAgents() {
  return http.get<ListResponse<Agent>>('/agents')
}

// ---- 任务 ----

export interface TaskListQuery {
  status?: string
  project_id?: string
  agent_id?: string
  limit?: number
  offset?: number
}

export function listTasks(query: TaskListQuery = {}) {
  const search = new URLSearchParams()
  if (query.status !== undefined && query.status !== '') search.set('status', query.status)
  if (query.project_id !== undefined && query.project_id !== '') search.set('project_id', query.project_id)
  if (query.agent_id !== undefined && query.agent_id !== '') search.set('agent_id', query.agent_id)
  if (query.limit !== undefined) search.set('limit', String(query.limit))
  if (query.offset !== undefined) search.set('offset', String(query.offset))
  const suffix = search.toString() === '' ? '' : `?${search.toString()}`
  return http.get<ListResponse<TaskSummary>>(`/tasks${suffix}`)
}

export function createTask(input: CreateTaskInput) {
  return http.post<TaskDetail>('/tasks', input)
}

export function fetchTask(taskID: string) {
  return http.get<TaskDetail>(`/tasks/${taskID}`)
}

export function cancelTask(taskID: string) {
  return http.post<TaskDetail>(`/tasks/${taskID}/cancel`)
}

export function approveTask(taskID: string) {
  return http.post<TaskDetail>(`/tasks/${taskID}/approve`)
}

export function rejectTask(taskID: string, note = '') {
  return http.post<TaskDetail>(`/tasks/${taskID}/reject`, { note })
}

export function retryTask(taskID: string) {
  return http.post<TaskDetail>(`/tasks/${taskID}/retry`)
}

export function fetchTaskLogs(taskID: string, afterSequence = 0, limit = 1000) {
  return http.get<ListResponse<TaskLog>>(
    `/tasks/${taskID}/logs?after_seq=${afterSequence}&limit=${limit}`,
  )
}

export function fetchTaskArtifacts(taskID: string) {
  return http.get<ListResponse<TaskArtifact>>(`/tasks/${taskID}/artifacts`)
}

export function fetchTaskSteps(taskID: string) {
  return http.get<ListResponse<TaskStep>>(`/tasks/${taskID}/steps`)
}

export function fetchTaskApprovals(taskID: string) {
  return http.get<ListResponse<TaskApproval>>(`/tasks/${taskID}/approvals`)
}

export function decideApproval(taskID: string, approvalID: string, decision: 'approved' | 'rejected', note = '') {
  return http.post<TaskApproval>(`/tasks/${taskID}/approvals/${approvalID}/decide`, {
    decision,
    note,
  })
}

// ---- Dashboard ----

export function fetchDashboardSummary() {
  return http.get<DashboardSummary>('/dashboard/summary')
}
