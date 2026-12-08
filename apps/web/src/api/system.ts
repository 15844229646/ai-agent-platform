import { http } from './client'
import type { SystemInfo } from '@/types'

export function fetchSystemInfo() {
  return http.get<SystemInfo>('/system/info')
}

export interface HealthResponse {
  status: string
  version: string
  uptime_seconds: number
}

// /healthz 与 /readyz 不在 /api/v1 前缀下，用 getRoot。
export function fetchHealth() {
  return http.getRoot<HealthResponse>('/healthz')
}

export interface ReadyResponse {
  status: string
  migration_version: number
}

export function fetchReady() {
  return http.getRoot<ReadyResponse>('/readyz')
}
