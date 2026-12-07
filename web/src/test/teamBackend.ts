// 团队版用例的假后端：把 teamCall 真正发出的 HTTP 请求接住，按「方法 + 路径」回夹具，并记下每一次调用。
// 走的是生产的请求路径（不是 dev mock），所以断言得到「发了几次、带了什么」。
import { vi } from 'vitest'
import { config } from '../api/config'

export interface BackendCall {
  method: string
  path: string
  query: URLSearchParams
  body: any
}
export type Handler = (call: BackendCall) => unknown
export interface Failure {
  status: number
  body: Record<string, unknown>
}

/** routes 的键是 `GET /team/memory/entries/:id`；`:id` 匹配一段路径。处理器返回 Failure 实例则按该状态回错。 */
export function fakeTeamBackend(routes: Record<string, Handler>) {
  config.mock = false
  const calls: BackendCall[] = []
  const table = Object.entries(routes).map(([key, fn]) => {
    const [method, pattern] = key.split(' ')
    return { method, re: new RegExp(`^${pattern.replace(/:[^/]+/g, '[^/]+')}$`), fn }
  })
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: string, init: RequestInit = {}) => {
      const url = new URL(String(input).replace(config.apiBase, '') || '/', 'http://x.test')
      const call: BackendCall = { method: init.method ?? 'GET', path: url.pathname, query: url.searchParams, body: typeof init.body === 'string' ? JSON.parse(init.body) : undefined }
      calls.push(call)
      const hit = table.find((r) => r.method === call.method && r.re.test(call.path))
      const out = hit ? hit.fn(call) : { status: 404, body: { code: 'not_found' } }
      const failed = typeof out === 'object' && out !== null && 'status' in out && 'body' in out
      const status = failed ? (out as Failure).status : 200
      const text = JSON.stringify(failed ? (out as Failure).body : out ?? {})
      return { ok: status < 400, status, headers: { get: () => null }, text: async () => text, json: async () => JSON.parse(text) }
    }),
  )
  return {
    calls,
    /** 某个方法 + 路径一共被调了几次。 */
    count: (method: string, path: string) => calls.filter((c) => c.method === method && c.path === path).length,
    last: (method: string, path: string) => [...calls].reverse().find((c) => c.method === method && c.path === path),
  }
}
