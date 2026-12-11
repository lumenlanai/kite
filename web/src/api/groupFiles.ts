/**
 * 群文件（纪要、截断发言的全文等）的读取与下载：给文件预览器（FilePreview 的 groupFile 来源）和「下载」用。
 * 群文件按路径 + 版本只增不改，读的永远是带版本的那一份，与 MCP 读群文件是同一份正文、同一套权限。
 *   GET /v1/groups/:id/files/content?path=&version=  → text/markdown
 */
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { FileReadResponse } from '../wire/events'
import { config } from './config'

export interface GroupFileRef {
  groupId: string
  path: string
  version: number
}

function utf8B64(text: string): string {
  const bytes = new TextEncoder().encode(text)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
}

async function fetchGroupFileText(f: GroupFileRef): Promise<string> {
  const q = new URLSearchParams({ path: f.path, version: String(f.version) })
  const resp = await fetch(`${config.apiBase}/groups/${encodeURIComponent(f.groupId)}/files/content?${q}`, {
    headers: { Authorization: `Bearer ${await accessToken()}` },
    cache: 'no-store',
  })
  if (!resp.ok) throw new Error(String(resp.status))
  return resp.text()
}

/** 给 FilePreview 的读取结果：失败时只带一句用户语言的话，不露状态码。 */
export async function readGroupFileContent(f: GroupFileRef, name: string): Promise<FileReadResponse> {
  const base: FileReadResponse = { reqId: '', status: 'ok', name }
  try {
    const text = await fetchGroupFileText(f)
    return { ...base, size: new TextEncoder().encode(text).length, contentB64: utf8B64(text), lang: f.path.toLowerCase().endsWith('.md') ? 'markdown' : '' }
  } catch {
    return { ...base, status: 'error', error: t('groups.file.unavailable' as MessageKey) }
  }
}

/** 下载群文件：按原文件名存（文件名取路径最后一段）；读不到返回 false，由调用方出提示。 */
export async function downloadGroupFile(f: GroupFileRef): Promise<boolean> {
  let text: string
  try {
    text = await fetchGroupFileText(f)
  } catch {
    return false
  }
  const url = URL.createObjectURL(new Blob([text], { type: 'text/markdown;charset=utf-8' }))
  const a = document.createElement('a')
  a.href = url
  a.download = f.path.split('/').pop() || 'file.md'
  a.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
  return true
}
