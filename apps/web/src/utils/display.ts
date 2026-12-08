import type { TaskStatus } from '@/types'

interface StatusStyle {
  label: string
  color: string
}

// 状态 → 中文标签 + Arco 色。固定映射保证全站一致（不要在各页面各写一套）。
export const taskStatusStyles: Record<TaskStatus, StatusStyle> = {
  pending: { label: '等待执行', color: 'gray' },
  claimed: { label: '已领取', color: 'arcoblue' },
  running: { label: '执行中', color: 'blue' },
  review: { label: '待审查', color: 'orange' },
  completed: { label: '已完成', color: 'green' },
  failed: { label: '失败', color: 'red' },
  cancelled: { label: '已取消', color: 'gray' },
  waiting_approval: { label: '等待审批', color: 'purple' },
}

export const taskStatusOrder: TaskStatus[] = [
  'pending',
  'claimed',
  'running',
  'waiting_approval',
  'review',
  'completed',
  'failed',
  'cancelled',
]

export function taskStatusLabel(status: TaskStatus) {
  return taskStatusStyles[status]?.label ?? status
}

export function taskStatusColor(status: TaskStatus) {
  return taskStatusStyles[status]?.color ?? 'gray'
}

export const agentStatusStyles: Record<string, StatusStyle> = {
  online: { label: '在线', color: 'green' },
  busy: { label: '执行中', color: 'blue' },
  offline: { label: '离线', color: 'gray' },
  disabled: { label: '已停用', color: 'red' },
}

export function agentStatusLabel(status: string) {
  return agentStatusStyles[status]?.label ?? status
}

export function agentStatusColor(status: string) {
  return agentStatusStyles[status]?.color ?? 'gray'
}

// 时间统一按本地时区展示；空值显示 —，不编造。
export function formatDateTime(value: string | null | undefined) {
  if (value === null || value === undefined || value === '') {
    return '—'
  }
  const parsed = new Date(value)
  if (Number.isNaN(parsed.getTime())) {
    return value
  }
  return parsed.toLocaleString('zh-CN', { hour12: false })
}

// 相对时间用于「最后心跳」「更新时间」等场景。
export function formatRelative(value: string | null | undefined) {
  if (value === null || value === undefined || value === '') {
    return '—'
  }
  const parsed = new Date(value)
  if (Number.isNaN(parsed.getTime())) {
    return value
  }
  const seconds = Math.round((Date.now() - parsed.getTime()) / 1000)
  if (seconds < 5) return '刚刚'
  if (seconds < 60) return `${seconds} 秒前`
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return `${minutes} 分钟前`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours} 小时前`
  const days = Math.floor(hours / 24)
  return `${days} 天前`
}
