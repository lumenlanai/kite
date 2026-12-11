/**
 * 群文件（纪要、截断发言的全文等）的读取与下载：给文件预览器（FilePreview 的 groupFile 来源）和「下载」用。
 * 群文件按路径 + 版本只增不改，读的永远是带版本的那一份，与 MCP 读群文件是同一份正文、同一套权限。
 */
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { FileReadResponse } from '../wire/events'

export interface GroupFileRef {
  groupId: string
  path: string
  version: number
}

/** 离线预览：页面把演示用的群文件正文登记在这里（只在 mock 模式下读）。 */
const mockGroupFiles = new Map<string, string>()
const mockKey = (f: GroupFileRef) => `${f.groupId}\n${f.path}\n${f.version}`
export function registerMockGroupFile(f: GroupFileRef, text: string): void {
  mockGroupFiles.set(mockKey(f), text)
}

function utf8B64(text: string): string {
  const bytes = new TextEncoder().encode(text)
  let bin = ''
  for (const b of bytes) bin += String.fromCharCode(b)
  return btoa(bin)
}

function langOf(path: string): string {
  return path.toLowerCase().endsWith('.md') ? 'markdown' : ''
}

async function fetchGroupFileText(f: GroupFileRef): Promise<string> {
  if (config.mock) {
    const text = mockGroupFiles.get(mockKey(f))
    if (text === undefined) throw new Error('not_found')
    return text
  }
  const q = new URLSearchParams({ path: f.path, version: String(f.version) })
  const resp = await fetch(`${config.apiBase}/groups/${encodeURIComponent(f.groupId)}/files/content?${q}`, {
    headers: { Authorization: `Bearer ${await accessToken()}` },
  })
  if (!resp.ok) throw new Error(String(resp.status))
  return resp.text()
}

export async function readGroupFileContent(f: GroupFileRef, name: string): Promise<FileReadResponse> {
  const base: FileReadResponse = { reqId: '', status: 'ok', name }
  try {
    const text = await fetchGroupFileText(f)
    return { ...base, size: new TextEncoder().encode(text).length, contentB64: utf8B64(text), lang: langOf(f.path) }
  } catch {
    return { ...base, status: 'error', error: t('groups.file.unavailable' as MessageKey) }
  }
}

/** 下载群文件：按原文件名存（文件名取路径最后一段）。 */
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
