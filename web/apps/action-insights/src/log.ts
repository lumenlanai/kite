// 行动动态的展示文案：类别码与运维记录的 JSON 都不直接露给用户。
import { t, type MessageKey } from './i18n'

const kinds = ['decision', 'dispatch', 'review', 'merge', 'handoff', 'state', 'note', 'ops_call']

export function logKindText(kind: string): string {
  return t(`actionInsights.kind.${kinds.includes(kind) ? kind : 'note'}` as MessageKey)
}

const opsOutcome: Record<string, MessageKey> = {
  succeeded: 'actionInsights.ops.succeeded',
  failed: 'actionInsights.ops.failed',
  denied: 'actionInsights.ops.denied',
  rejected: 'actionInsights.ops.denied',
  expired: 'actionInsights.ops.expired',
  awaiting_confirmation: 'actionInsights.ops.waiting',
  needs_confirmation: 'actionInsights.ops.waiting',
  confirmed: 'actionInsights.ops.running',
  running: 'actionInsights.ops.running',
  unknown: 'actionInsights.ops.unknown',
}

export function logBodyText(kind: string, body: string): string {
  if (kind !== 'ops_call') return body
  let status = ''
  try {
    status = String((JSON.parse(body) as { status?: unknown } | null)?.status ?? '')
  } catch {
    // Unreadable record: use the generic text, never the raw body.
  }
  return t(Object.prototype.hasOwnProperty.call(opsOutcome, status) ? opsOutcome[status] : 'actionInsights.ops.generic')
}
