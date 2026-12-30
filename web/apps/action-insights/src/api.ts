import type { KiteApp, ToolResult } from '../../../packages/kite-app-ui/src'

export class ToolError extends Error {
  constructor(readonly code: string, message?: string, readonly data?: Record<string, unknown>) {
    super(message || code)
    this.name = 'ToolError'
  }
}

export function errorCode(error: unknown): string {
  if (error instanceof ToolError) return error.code
  const value = error as { code?: unknown; data?: { toolCode?: unknown; code?: unknown } } | null
  if (value && typeof value === 'object') {
    const toolCode = value.data?.toolCode
    if (typeof toolCode === 'string' && toolCode) return toolCode
    const dataCode = value.data?.code
    if (typeof dataCode === 'string' && dataCode) return dataCode
    if (typeof value.code === 'string' && value.code) return value.code
  }
  return ''
}

function parseCodeData(data: unknown, text = ''): string {
  if (data && typeof data === 'object') {
    const d = data as { code?: unknown; error?: unknown }
    if (typeof d.code === 'string' && d.code) return d.code
    if (typeof d.error === 'string' && d.error) return d.error
  }
  const clean = text.trim()
  if (/^[a-z][a-z0-9_]+$/.test(clean)) return clean
  if (/^\s*[{[]/.test(clean)) {
    try {
      const parsed = JSON.parse(clean) as { code?: unknown; error?: unknown }
      if (typeof parsed.code === 'string' && parsed.code) return parsed.code
      if (typeof parsed.error === 'string' && parsed.error) return parsed.error
    } catch {
      // Not JSON; fall through to the generic code.
    }
  }
  return ''
}

function contentOf<T>(result: ToolResult): T {
  if (result.structuredContent !== undefined) return result.structuredContent as T
  for (const part of result.content ?? []) {
    const text = part.text ?? ''
    if (!/^\s*[{[]/.test(text)) continue
    try {
      return JSON.parse(text) as T
    } catch {
      // Try the next part.
    }
  }
  const first = result.content?.find((part) => part.type === 'text')?.text
  if (first) {
    try {
      return JSON.parse(first) as T
    } catch {
      // Empty or non-JSON text.
    }
  }
  return {} as T
}

export async function readTool<T>(app: Pick<KiteApp, 'callTool'>, name: string, args: Record<string, unknown>): Promise<T> {
  let result: ToolResult
  try {
    // 参数要跨窗口传，界面里的响应式列表传不过去，先转成纯数据。
    result = await app.callTool(name, JSON.parse(JSON.stringify(args)))
  } catch (error) {
    throw new ToolError(errorCode(error) || 'mcp_tool_failed', error instanceof Error ? error.message : '', (error as { data?: Record<string, unknown> } | null)?.data)
  }
  if (!result) throw new ToolError('mcp_tool_failed')
  if (result.isError) {
    const text = result.content?.find((part) => part.type === 'text')?.text ?? ''
    throw new ToolError(parseCodeData(result.structuredContent, text) || 'mcp_tool_failed', text, result.structuredContent as Record<string, unknown> | undefined)
  }
  return contentOf<T>(result)
}
