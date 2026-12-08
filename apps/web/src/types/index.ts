// 与 Go 结构体一一对应的类型定义。字段名保持与 API 返回一致（蛇形）。
// 修改这里必须同时改 docs/api-design.md，否则前后端会静默不一致。

export type TaskStatus =
  | 'pending'
  | 'claimed'
  | 'running'
  | 'review'
  | 'completed'
  | 'failed'
  | 'cancelled'
  | 'waiting_approval'

export type AgentStatus = 'online' | 'busy' | 'offline' | 'disabled'

export type ProjectStatus = 'active' | 'paused' | 'archived'

export type ApprovalStatus = 'pending' | 'approved' | 'rejected' | 'expired'

export type RiskLevel = 'low' | 'medium' | 'high'

export type LogLevel = 'debug' | 'info' | 'warn' | 'error'

export type LogSource = 'hub' | 'worker' | 'opencode' | 'git' | 'test'

export type ArtifactType =
  | 'git_diff'
  | 'changed_files'
  | 'test_result'
  | 'final_report'
  | 'git_status'
  | 'head_commit'

export interface SystemInfo {
  version: string
  start_time: string
  listen_addr: string
  database_path: string
  migration_version: number
  allowed_roots: string[]
  path_checker_ready: boolean
  event_subscribers: number
  event_dropped: number
  opencode: {
    available: boolean
    checked_at: string | null
    note: string
  }
}

export interface Project {
  id: string
  name: string
  description: string
  root_path: string
  status: ProjectStatus
  test_command: string
  default_branch: string
  created_at: string
  updated_at: string
}

export interface ProjectGitInfo {
  branch: string
  head_commit: string
  dirty: boolean
  changed_files: number
  collected_at: string
  stale: boolean
}

export interface Agent {
  id: string
  name: string
  agent_type: string
  machine_id: string
  status: AgentStatus
  current_task_id: string | null
  capabilities: Record<string, unknown>
  last_seen: string | null
  created_at: string
  updated_at: string
}

export interface TaskSummary {
  id: string
  project_id: string
  project_name: string
  agent_id: string | null
  title: string
  priority: number
  status: TaskStatus
  attempt_count: number
  max_attempts: number
  cancel_requested: boolean
  claimed_at: string | null
  lease_expires_at: string | null
  started_at: string | null
  finished_at: string | null
  created_at: string
  updated_at: string
  step_count: number
  error_message: string
}

export interface TaskDetail extends TaskSummary {
  description: string
  result_summary: string
  model: string
}

export interface TaskStep {
  id: string
  task_id: string
  step_index: number
  step_name: string
  status: 'pending' | 'running' | 'completed' | 'failed' | 'skipped'
  result: string
  started_at: string | null
  finished_at: string | null
}

export interface TaskLog {
  id: string
  task_id: string
  seq: number
  level: LogLevel
  source: LogSource
  content: string
  created_at: string
}

export interface TaskArtifact {
  id: string
  task_id: string
  artifact_type: ArtifactType
  file_path: string
  content: string
  metadata: Record<string, unknown>
  created_at: string
}

export interface TaskApproval {
  id: string
  task_id: string
  action: string
  description: string
  risk_level: RiskLevel
  status: ApprovalStatus
  requested_by: string
  decided_by: string
  decision_note: string
  approved_at: string | null
  expires_at: string | null
  created_at: string
}

export interface DashboardSummary {
  projects: { total: number; active: number }
  agents: { total: number; online: number; busy: number }
  tasks: {
    total: number
    pending: number
    claimed: number
    running: number
    review: number
    completed: number
    failed: number
    cancelled: number
    waiting_approval: number
  }
  recent_tasks: TaskSummary[]
}

export interface ListResponse<TItem> {
  items: TItem[]
  total: number
}

export interface CreateTaskInput {
  project_id: string
  title: string
  description: string
  priority: number
  model?: string
  max_attempts?: number
}

export interface CreateProjectInput {
  name: string
  description: string
  root_path: string
  test_command: string
}
