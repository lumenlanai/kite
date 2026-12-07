import { t } from '../i18n'
import { formatDate } from './datetime'

/** 归档与删除提醒：归档时一条，删除前 7 天 / 1 天各一条。 */
export function containerNoticeText(kind: 'archived' | 'deleteSoon', c: { name: string }, deadlineMs: number): string {
  return t(kind === 'archived' ? 'ctr.notice.archived' : 'ctr.notice.deleteSoon', { name: c.name, date: formatDate(deadlineMs) })
}

/** 通知中心里容器提醒的标题与正文（type = container.archived / container.delete_soon，载荷 {containerId, name, deleteAtMs}）；不是这两类、或缺名字 / 日期返回 null，由调用方用服务端给的文字兜底。 */
export function containerNotice(type: string, payload: Record<string, unknown> | undefined): { title: string; body: string } | null {
  if (type !== 'container.archived' && type !== 'container.delete_soon') return null
  const name = typeof payload?.name === 'string' ? payload.name.trim() : ''
  const at = Number(payload?.deleteAtMs)
  if (!name || !Number.isFinite(at) || at <= 0) return null
  const archived = type === 'container.archived'
  return { title: t(archived ? 'ctr.notice.archived.title' : 'ctr.notice.deleteSoon.title'), body: containerNoticeText(archived ? 'archived' : 'deleteSoon', { name }, at) }
}
