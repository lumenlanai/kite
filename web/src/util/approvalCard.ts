// 统一发卡（D-UNI）的卡面怎么说：纯函数。relay 只给种类、对象名、事实码与结局码，文案一律在这里按界面语言查。
// 认不出的种类 / 事实码 / 结局码都不显示码本身：种类认不出用服务端的问题原文兜底，事实认不出就不画那一行，
// 结局认不出落「执行时出了问题」。
import type { DecisionApproval, DecisionView } from '../wire/events'
import type { ApprovalFact, ApprovalKind } from '../wire/decisionCard'
import { messages, type MessageKey } from '../i18n/messages'
import { locale, t } from '../i18n'

/** 种类 → 对象类型：卡上「对谁」的说法（有名字 / 取不到名字）按类型取。 */
const SUBJECT: Partial<Record<ApprovalKind, string>> = {
  action_launch: 'action', action_resume: 'action', action_handoff: 'action', action_end: 'action', action_adopt: 'action',
  dossier_change: 'action', companion_start: 'action', dispatch_grant: 'action', start_member: 'action', raise_concurrency: 'action',
  group_add_member: 'group',
  session_close: 'session', session_remove: 'session',
  session_start: 'machine', agent_install: 'machine', machine_update: 'machine', machine_restart: 'machine', machine_settings: 'machine',
  bot_delete: 'bot', bot_write: 'bot', machine_purpose: 'purpose', ssh_server: 'server', authz_revoke: 'grant',
}

const has = (key: string): key is MessageKey => key in messages[locale.value]

function askKey(a: DecisionApproval): string {
  return a.variant ? `approval.ask.${a.kind}.${a.variant}` : `approval.ask.${a.kind}`
}

/** 应用发起的写操作按做法取对象类型；派活分档与守则没有对象。 */
function appSubject(variant = ''): string {
  if (variant.startsWith('container_')) return 'container'
  if (variant.startsWith('debug_')) return 'debug_page'
  return /^(action|todo|dependency|file)_/.test(variant) ? 'action' : ''
}

function subjectText(a: DecisionApproval): string {
  const type = a.kind === 'app_action' ? appSubject(a.variant) : SUBJECT[a.kind]
  if (!type) return ''
  const name = a.subject?.trim()
  return name ? t(`approval.subject.${type}` as MessageKey, { name }) : t(`approval.subject.${type}.anon` as MessageKey)
}

/** 卡面的问题；认不出种类或做法时回空，调用方用服务端的问题原文（裁定 #24：不套用别的种类的说法）。 */
export function approvalAsk(a: DecisionApproval): string {
  const key = askKey(a)
  return has(key) ? t(key, { subject: subjectText(a) }) : ''
}

/** bot_write：同一句警告、在哪跑、什么时候跑（调用方按界面语言写好）、任务全文。 */
export function botWriteLines(a: DecisionApproval, agent: string, when: string): { text: string; warn: boolean }[] {
  return [
    { text: t('automations.form.files.risk'), warn: true },
    { text: t('approval.botWrite.runs', { machine: a.machine ?? '', agent, when }), warn: false },
    { text: t('approval.botWrite.brief', { text: a.brief ?? '' }), warn: false },
  ]
}

/** 事实逐条出话；认不出的码不画。审批方式这类取值本身也是码，先换成本语言再填空。 */
export function approvalFactLines(facts: ApprovalFact[] | undefined): { text: string; warn: boolean }[] {
  const out: { text: string; warn: boolean }[] = []
  for (const f of facts ?? []) {
    const key = `approval.fact.${f.code}`
    if (!has(key)) continue
    const params: Record<string, string | number> = { ...(f.params ?? {}) }
    if (typeof params.mode === 'string' && has(`approval.fact.mode.${params.mode}`)) params.mode = t(`approval.fact.mode.${params.mode}` as MessageKey)
    if (f.code === 'defaultMode') for (const side of ['from', 'to']) {
      if (has(`approval.fact.mode.${params[side]}`)) params[side] = t(`approval.fact.mode.${params[side]}` as MessageKey)
    }
    out.push({ text: t(key, params), warn: f.tone === 'warn' })
  }
  return out
}

export type ApprovalState = 'pending' | 'applying' | 'done' | 'unknown' | 'failed' | 'stale' | 'declined' | 'expired' | 'withdrawn'

/** 这张卡此刻处在哪个结局：只看服务端给的状态与结局码，不猜。 */
export function approvalState(d: Pick<DecisionView, 'status' | 'approval' | 'withdrawnBy'>): ApprovalState {
  const o = d.approval?.outcome
  if (d.status === 'pending') return 'pending'
  if (d.status === 'expired') return 'expired'
  if (d.status === 'withdrawn') return 'withdrawn'
  if (!o || o.status === 'applying') return 'applying'
  if (o.status === 'declined') return 'declined'
  if (o.status === 'unknown') return 'unknown'
  if (o.status === 'failed') return o.code === 'preview_stale' ? 'stale' : 'failed'
  return 'done'
}

/** 结局那一句；pending 与 failed（由原有的失败句负责）回空。 */
export function approvalStateText(d: Pick<DecisionView, 'status' | 'approval' | 'withdrawnBy'>): string {
  const a = d.approval
  switch (approvalState(d)) {
    case 'applying': return t('approval.state.applying')
    case 'declined': return t('approval.state.declined')
    case 'expired': return t('approval.state.expired')
    case 'withdrawn': return t(d.withdrawnBy === 'user' ? 'approval.state.withdrawnByUser' : 'approval.state.withdrawnByAsker')
    case 'stale': return t('approval.state.stale')
    case 'unknown': return t('approval.state.unknown', { place: t('approval.place.generic') })
    case 'done': {
      const keys = a ? [a.variant ? `approval.done.${a.kind}.${a.variant}` : '', `approval.done.${a.kind}`] : []
      const key = keys.find((k) => k && has(k))
      return key ? t(key as MessageKey) : t('approval.applied')
    }
    default: return ''
  }
}
