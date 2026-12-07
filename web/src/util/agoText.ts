import { t } from '../i18n'

// 给人看的相对时间（「3 分钟前」）。取不到时间就返回空串，调用方据此不渲染，不显示「NaN」之类。
export function agoText(iso: string | undefined | null, now = Date.now()): string {
  if (!iso) return ''
  const ms = Date.parse(iso)
  if (Number.isNaN(ms) || ms <= 0) return ''
  const sec = Math.max(0, Math.floor((now - ms) / 1000))
  if (sec < 60) return t('agentLoop.ago.now')
  const min = Math.floor(sec / 60)
  if (min < 60) return t('agentLoop.ago.min', { n: min })
  const h = Math.floor(min / 60)
  if (h < 24) return t('agentLoop.ago.hour', { n: h })
  return t('agentLoop.ago.day', { n: Math.floor(h / 24) })
}
