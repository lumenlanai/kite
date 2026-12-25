// 自动化页、运行详情共用的文案拼装：relay 只给稳定码与 id，给人看的话在这里按界面语言查表、拼好。
// 时间一律经 botTime.ts；电脑名、群名、智能体名从 store 里读到的选项取。
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import type { BotRunState, BotRunView, BotTrigger, BotView } from '../../wire/events'
import { useBotsStore } from '../../stores/bots'
import { useGroupsStore } from '../../stores/groups'
import { botAt } from './botTime'

export const b = (key: string, p?: TParams) => t(key as MessageKey, p)
type Store = ReturnType<typeof useBotsStore>

const sep = () => (locale.value === 'zh' ? '、' : ', ')
const has = (key: string, text: string) => text !== key

function trigText(x: BotTrigger, st: Store): string {
  switch (x.kind) {
    case 'daily': return b('automations.trig.daily', { time: x.time ?? '' })
    case 'weekly': return b('automations.trig.weekly', { days: (x.weekdays ?? []).map((d) => b(`automations.weekday.${d}`)).join(b('automations.weekday.sep')), time: x.time ?? '' })
    case 'interval': return b('automations.trig.interval', { n: (x.everyMinutes ?? 60) / 60 })
    case 'once': return b('automations.trig.once', { date: (x.at ?? '').slice(0, 10), time: (x.at ?? '').slice(11, 16) })
    default: {
      const scope = x.event === 'group_mention' ? st.groupName(x.groupId) || useGroupsStore().byId[x.groupId ?? '']?.name || '…' : x.taskId && st.sessionName(x.taskId) ? b('automations.trig.scope.session', { name: st.sessionName(x.taskId) }) : b('automations.trig.scope.anySession')
      return b(`automations.trig.ev.${x.event}`, { scope })
    }
  }
}
export const trigsText = (bot: Pick<BotView, 'triggers'>, st: Store) => bot.triggers.map((x) => trigText(x, st)).join(locale.value === 'zh' ? '；' : '; ')

/** 原因码 → 一句话；认不得的码不显示（界面上不出现码本身）。 */
export function reasonText(code: string | undefined, bot: BotView | undefined, st: Store): string {
  if (!code) return ''
  const key = `automations.reason.${code}`
  const text = b(key, { machine: bot ? st.machineName(bot.machineId) : '', n: bot?.limits.runMinutes ?? 0 })
  return has(key, text) ? text : ''
}
export const runStateText = (s: BotRunState) => b(`automations.run.state.${s}`)

export function sourceText(r: BotRunView, bot: BotView | undefined, st: Store): string {
  const head = b(`automations.run.source.${r.source}`)
  if (r.source === 'event' && r.event) {
    const tr = bot?.triggers.find((x) => x.kind === 'event' && x.event === r.event)
    return tr ? `${head} · ${trigText(tr, st)}` : head
  }
  if (r.source === 'catch_up' && r.slotAt) return `${head} · ${b('automations.run.source.catchUpOf', { time: botAt(r.slotAt, locale.value) })}`
  return head
}
export function costText(r: BotRunView, bot?: BotView): string {
  if (r.costUsdMicros === undefined) return bot && !bot.costReported ? b('automations.run.costNone') : '—'
  return `$${(r.costUsdMicros / 1e6).toFixed(2)}`
}
export function durText(ms?: number): string {
  if (ms === undefined) return '—'
  const s = Math.round(ms / 1000)
  return s >= 60 ? `${Math.floor(s / 60)}′${String(s % 60).padStart(2, '0')}″` : `${s}″`
}
export function monthText(bot: BotView): string {
  return bot.costReported
    ? b('automations.month.usd', { used: (bot.monthUsdMicros / 1e6).toFixed(2), limit: (bot.limits.monthUsdMicros / 1e6).toFixed(2) })
    : b('automations.month.runs', { used: bot.monthRuns, limit: bot.limits.monthRuns })
}
/** 运行记录「说明」列。 */
export function noteText(r: BotRunView, bot: BotView | undefined, st: Store): string {
  const reason = reasonText(r.reason, bot, st)
  if (r.state === 'retrying') return `${reason} · ${b('automations.run.retryIn', { min: r.retryAt ? Math.max(1, Math.round((Date.parse(r.retryAt) - Date.now()) / 60_000)) : 1, n: r.attempt + 1, max: r.maxAttempts })}`
  const pending = r.confirms?.filter((c) => c.state === 'pending').length ?? 0
  if (pending) return b('automations.run.confirms', { n: pending })
  if (r.mergedCount) return b('automations.run.merged', { n: r.mergedCount })
  if (r.quiet) return b('automations.run.quiet')
  return reason || r.summaryText || r.summary || ''
}
const BLOCKED_KEYS: Record<string, string> = {
  write: 'automations.run.blockedWrite', ask: 'automations.run.blockedAsk', other: 'automations.run.blockedOther',
  ops_limit: 'automations.run.blockedOpsLimit', attended: 'automations.run.blockedAttended',
}
/** 「被拦下的事」一行：服务端存「码:对象」，按码查文案；认不得的码原样显示对象部分。 */
export function blockedText(line: string): string {
  const i = line.indexOf(':')
  const key = i > 0 ? BLOCKED_KEYS[line.slice(0, i)] : undefined
  return key ? b(key, { tool: line.slice(i + 1) }) : line
}
/** 交给了哪里（运行详情「交给了」）：只写已送达的。 */
export function deliveredText(r: BotRunView, bot: BotView | undefined, st: Store): string {
  const parts = (r.delivered ?? []).filter((d) => !d.error).map((d) => {
    if (d.target === 'group') return locale.value === 'zh' ? `${b('automations.form.deliver.group')}「${st.groupName(bot?.deliver.groupId)}」` : `${b('automations.form.deliver.group')} "${st.groupName(bot?.deliver.groupId)}"`
    return b(`automations.form.deliver.${d.target === 'decide' ? 'decide' : 'notify'}`)
  })
  return parts.join(sep())
}
/** 这次运行能不能动电脑上的文件；旧记录没有标记，不写。 */
export function filesText(r: BotRunView): string {
  if (!r.files) return ''
  return b(r.files === 'write' ? 'automations.run.filesWrite' : 'automations.run.filesView')
}
/** 这次没按设置来的地方，和没投递成功的去向，逐条写成话。 */
export function notAppliedLines(r: BotRunView, bot: BotView | undefined, st: Store): string[] {
  const machine = bot ? st.machineName(bot.machineId) : ''
  const names = (bot?.services ?? []).map((id) => st.options?.services.find((s) => s.id === id)?.name ?? id).join(sep())
  const out: string[] = []
  for (const u of r.unapplied ?? []) {
    const key = `automations.unapplied.${u}`
    const text = b(key, { machine, names })
    if (has(key, text)) out.push(text)
  }
  for (const d of r.delivered ?? []) if (d.error) out.push(reasonText(d.error, bot, st))
  return out.filter(Boolean)
}
