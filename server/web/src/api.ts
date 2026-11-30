import type { ApiResponse, AuthStatus } from './types'

export class UnauthorizedError extends Error {
  constructor(message = '需要验证管理员访问令牌') {
    super(message)
    this.name = 'UnauthorizedError'
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const headers = new Headers(init?.headers)
  if (init?.body !== undefined && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }
  const res = await fetch(path, {
    credentials: 'same-origin',
    ...init,
    headers
  })
  const raw = await res.text()
  let body: ApiResponse<T> | null = null
  if (raw) {
    try {
      body = JSON.parse(raw) as ApiResponse<T>
    } catch {
      body = null
    }
  }

  if (res.status === 401) {
    if (!path.startsWith('/api/auth/login')) {
      window.dispatchEvent(new CustomEvent('smshub:unauthorized'))
    }
    throw new UnauthorizedError(body?.error || '需要验证管理员访问令牌')
  }

  if (!res.ok || !body?.success) {
    const fallback = raw ? raw.slice(0, 180) : `请求失败 (${res.status})`
    throw new Error(body?.error || fallback)
  }
  return body.data as T
}

export const api = {
  get: <T>(path: string, signal?: AbortSignal) => request<T>(path, signal ? { signal } : undefined),
  post: <T>(path: string, data: unknown, signal?: AbortSignal) =>
    request<T>(path, { method: 'POST', body: JSON.stringify(data), ...(signal ? { signal } : {}) }),
  put: <T>(path: string, data: unknown, signal?: AbortSignal) =>
    request<T>(path, { method: 'PUT', body: JSON.stringify(data), ...(signal ? { signal } : {}) }),
  delete: <T>(path: string, signal?: AbortSignal) =>
    request<T>(path, { method: 'DELETE', ...(signal ? { signal } : {}) }),
  authStatus: () => request<AuthStatus>('/api/auth/status'),
  login: (token: string) => request<{ authenticated: boolean }>('/api/auth/login', { method: 'POST', body: JSON.stringify({ token }) }),
  logout: () => request<{ authenticated: boolean }>('/api/auth/logout', { method: 'POST', body: JSON.stringify({}) })
}
