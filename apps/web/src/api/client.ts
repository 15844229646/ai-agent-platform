// HTTP 客户端统一入口。
//
// 约定：
//   - 所有错误都抛 ApiError，页面只处理一种错误类型
//   - 不在这里做兜底假数据：接口没实现就如实报错（501 会变成 not_implemented）

export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly details: Record<string, unknown>

  constructor(status: number, code: string, message: string, details: Record<string, unknown> = {}) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.details = details
  }
}

const apiBase = '/api/v1'

interface ErrorPayload {
  error?: {
    code?: string
    message?: string
    details?: Record<string, unknown>
  }
}

async function requestAbsolute<TResponse>(url: string, init: RequestInit = {}): Promise<TResponse> {
  const headers = new Headers(init.headers)
  if (init.body !== undefined && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }

  let response: Response
  try {
    response = await fetch(url, { ...init, headers })
  } catch (transportError) {
    throw new ApiError(0, 'network_error', `无法连接 Hub：${String(transportError)}`)
  }

  if (!response.ok) {
    let payload: ErrorPayload = {}
    let parsedAsJSON = false
    try {
      payload = (await response.json()) as ErrorPayload
      parsedAsJSON = true
    } catch {
      // 非 JSON 错误体（如 Chi 的 404 纯文本）按状态码兜底
    }

    // 开发期 Vite 代理在 Hub 未启动时返回 502/504 且无 JSON 体。
    // 这和「Hub 返回了业务错误」是两件事，单独标记，页面才能给出可操作的提示。
    if (!parsedAsJSON && (response.status === 502 || response.status === 503 || response.status === 504)) {
      throw new ApiError(response.status, 'hub_unreachable', '无法连接 Hub，请确认 Hub 已启动')
    }

    throw new ApiError(
      response.status,
      payload.error?.code ?? `http_${response.status}`,
      payload.error?.message ?? `请求失败（HTTP ${response.status}）`,
      payload.error?.details ?? {},
    )
  }

  if (response.status === 204) {
    return undefined as TResponse
  }
  return (await response.json()) as TResponse
}

async function request<TResponse>(path: string, init: RequestInit = {}): Promise<TResponse> {
  return requestAbsolute<TResponse>(`${apiBase}${path}`, init)
}

export const http = {
  get: <TResponse>(path: string) => request<TResponse>(path),
  post: <TResponse>(path: string, body?: unknown) =>
    request<TResponse>(path, {
      method: 'POST',
      body: body === undefined ? undefined : JSON.stringify(body),
    }),
  patch: <TResponse>(path: string, body?: unknown) =>
    request<TResponse>(path, {
      method: 'PATCH',
      body: body === undefined ? undefined : JSON.stringify(body),
    }),
  put: <TResponse>(path: string, body?: unknown) =>
    request<TResponse>(path, {
      method: 'PUT',
      body: body === undefined ? undefined : JSON.stringify(body),
    }),
  delete: <TResponse>(path: string) => request<TResponse>(path, { method: 'DELETE' }),
  // 健康检查不在 /api/v1 下，单独入口
  getRoot: <TResponse>(path: string) => requestAbsolute<TResponse>(path),
}
