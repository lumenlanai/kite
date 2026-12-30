import type { MessageKey } from './i18n'

/** 应用用到的字段，与云鸢的 ContainerState 同名；没有值的不显示。 */
export interface Computer {
  containerId: string
  name: string
  agent: string
  channel: string
  purpose?: string
  state: string
  idleDeadline?: number
  archiveDeadline?: number
  savedAt?: number
  disk?: { limitGB: number; usedGB: number }
}

export type Op = 'start' | 'stop' | 'restart' | 'rename' | 'export' | 'restore' | 'remove' | 'refresh'
interface Look { label: MessageKey; tone: 'ok' | 'info' | 'neutral'; ops: Op[] }

const ON: Look = { label: 'state.on', tone: 'ok', ops: ['stop', 'restart', 'rename'] }
const LOOKS = new Map<string, Look>([
  ['starting', { label: 'state.starting', tone: 'info', ops: ['rename'] }],
  ['running', ON],
  ['idle', ON],
  ['saving', { label: 'state.saving', tone: 'info', ops: ['rename'] }],
  ['stopped', { label: 'state.off', tone: 'neutral', ops: ['start', 'rename', 'export', 'remove'] }],
  ['archived', { label: 'state.archived', tone: 'neutral', ops: ['restore', 'export', 'remove'] }],
])
/** 认不出的状态按已关机显示，只给「刷新」。 */
export const lookOf = (state: string): Look => LOOKS.get(state) ?? { label: 'state.off', tone: 'neutral', ops: ['refresh'] }

const AGENTS: Record<string, string> = { 'claude-code': 'Claude Code', codex: 'Codex', opencode: 'OpenCode', 'deepseek-harness': 'DeepSeek Harness' }
export const agentName = (agent: string) => AGENTS[agent] ?? agent

const ERRORS: Record<string, MessageKey> = {
  container_phone_required: 'err.phone', container_busy: 'err.busy', container_name_taken: 'err.taken', container_not_stopped: 'err.notStopped',
  container_quota_exceeded: 'err.quota', not_found: 'err.missing', container_not_found: 'err.missing', ops_call_expired: 'err.expired',
  app_call_unknown: 'err.unknown', app_busy: 'err.card', app_rate_limited: 'err.rate',
}
export function errorKey(code: string, op?: Op): MessageKey {
  if (op === 'export' && code === 'not_found') return 'err.noSave'
  return ERRORS[code] ?? 'err.generic'
}
/** 工具自己的错误码放在 toolCode 里，没有才看宿主给的那一层。 */
export function codeOf(error: unknown): string {
  const e = error as { code?: unknown; data?: { toolCode?: unknown; code?: unknown } } | null
  return String(e?.data?.toolCode ?? e?.data?.code ?? e?.code ?? '')
}
