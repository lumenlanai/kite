import { locale, t } from './i18n'
import type { ActionSummary, UnpricedModel } from './types'

export function formatUsd(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return t('actionInsights.usage.unknownValue')
  if (value > 0 && value < 0.01) return '<$0.01'
  return `$${value.toFixed(2)}`
}

export function formatBytes(bytes: number | undefined): string {
  if (!bytes) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export function formatDay(iso: string | undefined): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return locale.value === 'en' ? `${d.getMonth() + 1}/${d.getDate()}` : `${d.getMonth() + 1}月${d.getDate()}日`
}

export function formatTime(iso: string | undefined): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const mm = String(d.getMonth() + 1).padStart(2, '0')
  const dd = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const min = String(d.getMinutes()).padStart(2, '0')
  return `${mm}-${dd} ${hh}:${min}`
}

export function friendlyState(state: string): string {
  switch (state) {
    case 'ended': return t('actionInsights.state.ended')
    case 'open':
    case 'active': return t('actionInsights.state.active')
    case 'draft': return t('actionInsights.state.draft')
    case 'unhosted': return t('actionInsights.state.unhosted')
    default: return t('actionInsights.state.open')
  }
}

export function friendlyModel(label: string | undefined): string {
  const text = (label ?? '').trim()
  return text || t('actionInsights.usage.unknownModel')
}

export function unpricedNames(items: UnpricedModel[] | undefined): string[] {
  return (items ?? []).map((item) => friendlyModel(item.modelLabel))
}

export function actionSubtitle(action: ActionSummary): string {
  const at = formatDay(action.endedAt || action.createdAt)
  const members = t('actionInsights.retro.member', { n: action.memberCount })
  const parts = [at, members]
  if (action.reworkCount > 0) parts.push(t('actionInsights.retro.rework', { n: action.reworkCount }))
  return parts.filter(Boolean).join(' · ')
}

export function safeGroupText(value: string | undefined, field: string, row: { modelLabel?: string }): string {
  const text = (value ?? '').trim()
  if (field === 'model') return friendlyModel(row.modelLabel || text)
  if (field === 'action') return text.replace(/\s+tk_[A-Za-z0-9_-]+/g, '').replace(/\btk_[A-Za-z0-9_-]+/g, '').trim()
  if (field === 'role') {
    if (text === 'host') return locale.value === 'en' ? 'Host' : '主持'
    if (text === 'member') return locale.value === 'en' ? 'Member' : '成员'
  }
  return text
}
