import type { MessageKey } from './i18n'

export type Group = 'waiting' | 'open' | 'ended'

/** 列表里的一条，字段与 kite_list_debug_pages 的返回同名。 */
export interface Page {
  id: string
  /** 已打开的页由哪条「等你看」打开而来；自己新开的没有。 */
  requestId?: string
  machine?: string
  machineId?: string
  agent?: string
  port: number
  path?: string
  title?: string
  note?: string
  requestedAt?: string
  openedAt?: string
  handledAt?: string
  expiresAt?: string
  outcome?: string
  reviewFocus?: { items?: { text: string; path?: string }[] } | null
}
export interface PageList { waiting?: Page[]; open?: Page[]; ended?: Page[]; nextAfter?: string }

const OUTCOMES: Record<string, MessageKey> = { opened: 'end.opened', ignored: 'end.ignored', expired: 'end.expired', withdrawn: 'end.withdrawn' }
export const outcomeKey = (outcome = ''): MessageKey => OUTCOMES[outcome] ?? 'end.closed'

const ERRORS: Record<string, MessageKey> = {
  'machine.offline': 'err.offline', 'machine.upgrade_required': 'err.upgrade', 'tunnel.unconfigured': 'err.unconfigured', 'tunnel.member_limit': 'err.limit',
  'tunnel.not_found': 'err.closed', not_found: 'err.closed', 'ports.timeout': 'err.timeout', 'view.busy_opening': 'err.opening',
}
export const errorKey = (code: string): MessageKey => ERRORS[code] ?? 'err.generic'
/** 工具自己的错误码放在 toolCode 里，没有才看宿主给的那一层。 */
export function codeOf(error: unknown): string {
  const e = error as { code?: unknown; data?: { toolCode?: unknown; code?: unknown } } | null
  return String(e?.data?.toolCode ?? e?.data?.code ?? e?.code ?? '')
}
