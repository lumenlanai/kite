import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { attachFileRef } from './files'
import { t } from '../i18n'

export const MAX_ATTACHMENT_BYTES = 50 * 1024 * 1024
export const MAX_ATTACHMENT_COUNT = 10
export interface UploadedAttachment { root: string; path: string; name: string }
interface SessionAttachment { attachmentId: string; path: string; name: string }
interface StagedAttachment { stagedId: string; name: string; expiresAt: number }

async function upload<T>(url: string, files: File[]): Promise<T[]> {
  const body = new FormData()
  for (const file of files) {
    if (file.size > MAX_ATTACHMENT_BYTES) throw new Error(t('files.uploadTooBig', { name: file.name, limit: '50' }))
    body.append('files', file)
  }
  const token = await accessToken()
  const response = await fetch(`${config.apiBase}${url}`, { method: 'POST', headers: { Authorization: `Bearer ${token}` }, body })
  if (!response.ok) {
    const { error } = await response.json().catch(() => ({})) as { error?: string }
    throw new Error(t(error === 'file_storage_not_configured' ? 'err.file.storageNotConfigured' : 'err.file.transferUnavailable'))
  }
  const result = await response.json() as { attachments: T[] }
  return result.attachments
}

export async function stageAttachments(files: File[]): Promise<StagedAttachment[]> {
  return upload<StagedAttachment>('/attachments/staged', files)
}

export async function uploadSessionAttachment(sessionId: string, file: File): Promise<UploadedAttachment> {
  const [item] = await upload<SessionAttachment>(`/sessions/${encodeURIComponent(sessionId)}/attachments`, [file])
  if (!item) throw new Error(t('err.file.transferUnavailable'))
  const normalized = item.path.replace(/\\/g, '/')
  const marker = '/.kite-uploads/'
  const i = normalized.lastIndexOf(marker)
  if (i < 0) throw new Error(t('err.file.transferUnavailable'))
  return { root: item.path.slice(0, i) || '/', path: item.path.slice(i + 1), name: item.name }
}

/**
 * 已经传到会话里的附件：由送达记录里的绝对路径还原出上传结果（与 uploadSessionAttachment 的拆法相反，
 * 再用 inRoot(root, path) 拼回的就是原来的绝对路径）。撤回放回输入框时用，不重新上传。
 */
export function uploadedOfPath(absPath: string, name: string): UploadedAttachment {
  const normalized = absPath.replace(/\\/g, '/')
  const marker = '/.kite-uploads/'
  const i = normalized.lastIndexOf(marker)
  if (i >= 0) return { root: absPath.slice(0, i) || '/', path: absPath.slice(i + 1), name }
  const j = absPath.lastIndexOf('/')
  return { root: absPath.slice(0, j) || '/', path: absPath.slice(j + 1), name }
}

/** 上传结果在会话所在电脑上的绝对路径（与对话气泡里同一个附件的 path 相同）。 */
export function absolutePathOf(up: UploadedAttachment): string {
  if (up.path.startsWith('/') || up.path.startsWith('~')) return up.path
  return `${up.root.replace(/\/+$/, '')}/${up.path}`
}

export async function attachSessionFile(sessionId: string, file: File): Promise<void> {
  const up = await uploadSessionAttachment(sessionId, file)
  attachFileRef(sessionId, up.root, up.path)
}
