import { botAt } from './botTime'
// 机器人页的示例数据（信息架构预览专用，不接后端、不合入）。
// 字段形状按设计稿 §3 的视图类型写，界面只按字段渲染，不在前端推演状态。
import { locale } from '../../i18n'

export type BotState = 'enabled' | 'paused' | 'paused_limit'
export type TriggerKind = 'daily' | 'weekly' | 'interval' | 'once' | 'event'
export type EventKind = 'group_mention' | 'session_waiting' | 'session_ended' | 'review_requested' | 'ci_failed' | 'session_stalled'
export type RunState = 'queued' | 'running' | 'delivering' | 'done' | 'failed' | 'retrying' | 'missed' | 'skipped'
export type RunSource = 'schedule' | 'event' | 'try' | 'catch_up'

export interface BotTrigger {
  kind: TriggerKind
  time?: string // HH:mm，按用户时区
  days?: number[] // 1=周一 … 7=周日
  everyHours?: number
  date?: string // YYYY-MM-DD
  event?: EventKind
  scope?: string // 事件范围的显示名：群名 / 会话名 / 智能体名
}
export interface BotView {
  id: string
  name: string
  brief: string
  triggers: BotTrigger[]
  machineId: string
  machineName: string
  machineOnline: boolean
  agent: string
  model: string
  folder: string
  onMissed: 'skip' | 'catch_up'
  services: string[]
  deliver: { group?: string; decide: boolean; notify: boolean }
  /** 智能体报不报花费：不报的按次数和时长封顶。 */
  costReported: boolean
  perRunUsd: number
  monthlyUsd: number
  monthUsd: number
  perRunMinutes: number
  monthlyRuns: number
  monthRuns: number
  state: BotState
  running: boolean
  waitingConfirms: number
  nextRunAt?: string
  resumeAt?: string
  lastRun?: { state: RunState; at: string }
}
export interface BotConfirm {
  title: string
  state: 'pending' | 'approved' | 'rejected' | 'expired'
}
export interface BotRunView {
  id: string
  botId: string
  source: RunSource
  sourceDetail?: string
  at: string
  durationSec?: number
  costUsd?: number | null // null：这个智能体不报花费
  state: RunState
  reason?: string
  summary?: string
  file?: string
  attempt: number
  maxAttempts: number
  retryInMin?: number
  confirms?: BotConfirm[]
  notApplied?: string[]
  deliveredTo?: string[]
}

const en = () => locale.value === 'en'
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
const ahead = (min: number) => new Date(Date.now() + min * 60_000).toISOString()
/** 下一次到点：按触发里的「时:分」（与可选的星期）往后找第一个时刻；示例数据用，真实值由服务端算好给出。 */
function nextAt(time: string, days?: number[]): string {
  const [h, m] = time.split(':').map(Number)
  const d = new Date()
  d.setSeconds(0, 0)
  d.setHours(h, m)
  for (let i = 0; i < 8; i++) {
    const wd = ((d.getDay() + 6) % 7) + 1
    if (d.getTime() > Date.now() && (!days || days.includes(wd))) return d.toISOString()
    d.setDate(d.getDate() + 1)
    d.setHours(h, m)
  }
  return d.toISOString()
}

export function mockBots(): BotView[] {
  const E = en()
  const bots: BotView[] = [
    {
      id: 'bot_daily', name: E ? 'Daily digest' : '每日汇总',
      brief: E ? 'Every morning, read last night\'s CI runs and the state of my sessions, and write a 5-line digest: what broke, what is waiting for me, what finished.' : '每天早上看一遍昨晚的 CI 和我各个会话的状态，写一份五行以内的汇总：哪里坏了、什么在等我、什么做完了。',
      triggers: [{ kind: 'daily', time: '08:30' }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'claude', model: 'Sonnet', folder: '~/work',
      onMissed: 'catch_up', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: true },
      costReported: true, perRunUsd: 1, monthlyUsd: 20, monthUsd: 6.42, perRunMinutes: 30, monthlyRuns: 60, monthRuns: 12,
      state: 'enabled', running: true, waitingConfirms: 0, nextRunAt: nextAt('08:30'),
    },
    {
      id: 'bot_branch', name: E ? 'Branch cleanup' : '清理旧分支',
      brief: E ? 'Every Friday, list remote branches merged more than 14 days ago and ask me before deleting them.' : '每周五列出合入超过 14 天的远端分支，删之前先问我。',
      triggers: [{ kind: 'weekly', time: '17:00', days: [5] }],
      machineId: 'PC-B', machineName: 'PC-B', machineOnline: true, agent: 'codex', model: 'GPT-5.5', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { decide: true, notify: true },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 20, monthlyRuns: 10, monthRuns: 2,
      state: 'enabled', running: false, waitingConfirms: 1, nextRunAt: nextAt('17:00', [5]),
    },
    {
      id: 'bot_mention', name: E ? 'Release helper' : '发布助手',
      brief: E ? 'When someone @-mentions it in the group, answer questions about the current release line from the repo and CI.' : '群里有人 @ 它时，按仓库和 CI 的情况回答当前发布线的问题。',
      triggers: [{ kind: 'event', event: 'group_mention', scope: E ? 'Release on-call' : '发布值班' }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'antigravity', model: 'Gemini 3 Pro', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: false },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 15, monthlyRuns: 200, monthRuns: 9,
      state: 'enabled', running: false, waitingConfirms: 0,
    },
    {
      id: 'bot_quota', name: E ? 'Stall watch' : '卡住提醒',
      brief: E ? 'When a session stops because quota ran out or sign-in expired, tell me which one and what it was doing.' : '有会话因额度用完或没登录停下时，告诉我是哪个、停在哪一步。',
      triggers: [{ kind: 'event', event: 'session_stalled' }],
      machineId: 'MAC', machineName: 'MacBook', machineOnline: false, agent: 'claude', model: 'Haiku', folder: '~',
      onMissed: 'catch_up', services: ['kite'],
      deliver: { decide: false, notify: true },
      costReported: true, perRunUsd: 0.2, monthlyUsd: 5, monthUsd: 0.3, perRunMinutes: 10, monthlyRuns: 100, monthRuns: 3,
      state: 'enabled', running: false, waitingConfirms: 0,
    },
    {
      id: 'bot_weekly', name: E ? 'Weekly report' : '周报',
      brief: E ? 'Every Monday, write last week\'s report from my finished sessions and group minutes.' : '每周一按上周做完的会话和群聊纪要写周报。',
      triggers: [{ kind: 'weekly', time: '09:00', days: [1] }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'claude', model: 'Opus', folder: '~/work',
      onMissed: 'catch_up', services: ['kite'],
      deliver: { decide: false, notify: true },
      costReported: true, perRunUsd: 3, monthlyUsd: 20, monthUsd: 20.04, perRunMinutes: 40, monthlyRuns: 8, monthRuns: 2,
      state: 'paused_limit', running: false, waitingConfirms: 0, resumeAt: '2027-01-01T00:00:00-08:00',
    },
    {
      id: 'bot_ci', name: E ? 'CI patrol' : 'CI 巡检',
      brief: E ? 'Every 4 hours, check failed CI runs on release branches and summarize the cause.' : '每 4 小时看一遍发布分支上失败的 CI，写清原因。',
      triggers: [{ kind: 'interval', everyHours: 4 }, { kind: 'event', event: 'ci_failed', scope: E ? 'Kaixiang' : '开箱' }],
      machineId: 'PC-B', machineName: 'PC-B', machineOnline: true, agent: 'codex', model: 'GPT-5.5', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: true },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 15, monthlyRuns: 200, monthRuns: 41,
      state: 'paused', running: false, waitingConfirms: 0, nextRunAt: ahead(150),
    },
  ]
  // 「上次」一列取自它自己的运行记录，与运行记录对得上。
  return bots.map((b) => {
    const last = mockRuns(b)[0]
    return last ? { ...b, lastRun: { state: last.state, at: last.at } } : b
  })
}

/** daysAgo 天前那天的 hh:mm（示例数据：到点的那几次落在触发时间上）。 */
function dayAt(daysAgo: number, time = '08:30', plusMin = 0): string {
  const [h, m] = time.split(':').map(Number)
  const d = new Date()
  d.setDate(d.getDate() - daysAgo)
  d.setHours(h, m + plusMin, 0, 0)
  return d.toISOString()
}


/** 示例数据里每个自动化自己的结果摘要（按配置写，不同自动化不共用）。 */
function summariesOf(id: string, E: boolean): string[] {
  const zh: Record<string, string[]> = {
    bot_daily: ['昨晚 CI 失败 2 次（都是不稳定的端到端用例），1 个会话在等你，3 个做完了。', '昨晚全绿。2 个会话在等你。', '发布作业失败一次：找不到签名私钥。'],
    bot_branch: ['想删 3 个已合入的远端分支。', '没有合入超过 14 天的分支。'],
    bot_mention: ['release/v0.48.0 现在有 3 个 PR 待合，CI 全绿。', 'rc.2 卡在签名那一步，发布路在修。', 'v0.47.4 的变更在发布线最后 6 个提交里。'],
    bot_quota: ['「开箱补验」因额度用完停在第 3 步。', '「巡枝」登录过期，停在等你重新登录。'],
    bot_weekly: ['上周做完 6 个会话、2 场群聊，周报已存成文件。', '上周做完 4 个会话，周报已存成文件。'],
    bot_ci: ['release/v0.48.0 上 go-test 失败：TestGroupSchedule 超时，像是不稳定用例。', '开箱分支检查没通过：lint 报 2 处未使用的变量。', '发布分支全绿。'],
  }
  const en: Record<string, string[]> = {
    bot_daily: ['2 CI failures overnight (both flaky e2e), 1 session waiting for you, 3 finished.', 'All green overnight. 2 sessions waiting for you.', 'One release job failed: signing key not found.'],
    bot_branch: ['Wants to delete 3 merged remote branches.', 'No branches merged more than 14 days ago.'],
    bot_mention: ['release/v0.48.0 has 3 PRs waiting to merge; CI is green.', 'rc.2 is stuck at signing; the release lane is fixing it.', 'The v0.47.4 changes are the last 6 commits on the release line.'],
    bot_quota: ['"Kaixiang recheck" stopped at step 3: quota ran out.', '"Patrol" sign-in expired; waiting for you to sign in again.'],
    bot_weekly: ['Last week: 6 sessions and 2 group chats finished. The report is saved as a file.', 'Last week: 4 sessions finished. The report is saved as a file.'],
    bot_ci: ['go-test failed on release/v0.48.0: TestGroupSchedule timed out, looks flaky.', 'Kaixiang branch check failed: lint found 2 unused variables.', 'Release branches are all green.'],
  }
  return (E ? en : zh)[id] ?? [E ? 'Done.' : '做完了。']
}

/** 事件触发的「因为」说明，按事件种类写。 */
function eventDetail(tr: BotTrigger, E: boolean): string {
  const scope = tr.scope ?? ''
  switch (tr.event) {
    case 'group_mention': return E ? `@-mentioned in "${scope}"` : `在「${scope}」里被 @`
    case 'session_stalled': return E ? 'A session stopped: quota ran out or sign-in expired' : '有会话因额度或登录停下'
    case 'ci_failed': return E ? `A branch check failed in "${scope}"` : `「${scope}」有分支检查没通过`
    case 'session_waiting': return E ? 'A session is waiting for you' : '有会话在等你'
    case 'session_ended': return E ? 'A session ended' : '有会话结束了'
    default: return E ? 'Someone asked for a review' : '有人交审'
  }
}

/** 按触发配置往回排出到点 / 事件的时刻（示例数据；真实时刻由服务端按账号时区算）。 */
function slotsOf(bot: BotView, E: boolean): { at: string; source: RunSource; sourceDetail?: string }[] {
  const now = Date.now()
  const out: { at: string; source: RunSource; sourceDetail?: string }[] = []
  for (const tr of bot.triggers) {
    for (let d = 0; d < 60; d++) {
      if (tr.kind === 'daily' && tr.time) out.push({ at: dayAt(d, tr.time), source: 'schedule' })
      if (tr.kind === 'weekly' && tr.time) {
        const day = new Date(dayAt(d, tr.time))
        if (tr.days?.includes(((day.getDay() + 6) % 7) + 1)) out.push({ at: day.toISOString(), source: 'schedule' })
      }
      if (tr.kind === 'interval' && tr.everyHours) {
        for (let h = 0; h < 24; h += tr.everyHours) out.push({ at: dayAt(d, `${String(h).padStart(2, '0')}:00`), source: 'schedule' })
      }
      if (tr.kind === 'event' && d % 2 === 0) {
        const hh = 9 + ((d * 7) % 9)
        const mm = (d * 17 + 13) % 60
        out.push({ at: dayAt(d, `${String(hh).padStart(2, '0')}:${String(mm).padStart(2, '0')}`), source: 'event', sourceDetail: eventDetail(tr, E) })
      }
    }
  }
  // 暂停中的自动化：暂停之后到点的不落行（示例按最近 8 小时算作暂停期）。
  const cutoff = bot.state === 'enabled' ? now : now - 8 * 3600_000
  return out.filter((x) => Date.parse(x.at) <= cutoff).sort((a, b) => Date.parse(b.at) - Date.parse(a.at))
}

/** 一个自动化的运行记录：按它自己的触发、电脑、交付、上限生成，前后一致（信息架构预览用）。 */
export function mockRuns(bot: BotView): BotRunView[] {
  const E = en()
  const sums = summariesOf(bot.id, E)
  const delivered = [
    ...(bot.deliver.group ? [E ? `Group chat "${bot.deliver.group}"` : `群聊「${bot.deliver.group}」`] : []),
    ...(bot.deliver.decide ? [E ? 'Waiting for you' : '等你决定'] : []),
    ...(bot.deliver.notify ? [E ? 'Notification' : '通知'] : []),
  ]
  const cost = (i: number) => (bot.costReported ? Math.round((bot.perRunUsd * (0.15 + (i % 5) * 0.08)) * 100) / 100 : null)
  const dur = (i: number) => Math.min(bot.perRunMinutes * 60 - 30, 60 + (i % 6) * 37)
  const fileOf = (at: string) => {
    const d = new Date(at)
    return `${bot.name} ${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}.md`
  }
  const done = (i: number, slot: { at: string; source: RunSource; sourceDetail?: string }, extra: Partial<BotRunView> = {}): BotRunView => ({
    id: '', botId: bot.id, ...slot, durationSec: dur(i), costUsd: cost(i), state: 'done', attempt: 1, maxAttempts: 3,
    // 交给「等你决定」的自动化：第一条摘要只给带着确认项的那一次，其余次数用后面的摘要。
    summary: bot.waitingConfirms > 0 && sums.length > 1 && !extra.confirms ? sums[1 + (i % (sums.length - 1))] : sums[i % sums.length], deliveredTo: delivered,
    ...(bot.id === 'bot_weekly' || (bot.id === 'bot_daily' && i % 3 === 0) ? { file: fileOf(slot.at) } : {}),
    ...extra,
  })
  const slots = slotsOf(bot, E).slice(0, 36)
  const runs: BotRunView[] = []
  // 正在跑的那一行：刚开始的一次试跑。
  if (bot.running) runs.push({ id: '', botId: bot.id, source: 'try', at: ago(2), state: 'running', attempt: 1, maxAttempts: 3, costUsd: bot.costReported ? undefined : null })
  slots.forEach((slot, i) => {
    // 电脑现在不在线：最近一次没跑成，等上线后补跑。
    if (i === 0 && !bot.machineOnline) {
      runs.push({ id: '', botId: bot.id, ...slot, state: 'missed', attempt: 0, maxAttempts: 3, reason: E ? `${bot.machineName} was offline` : `${bot.machineName} 当时不在线` })
      return
    }
    // 手动暂停的那个：暂停前最后一次试了 3 次都没成（通知里那条「没跑成」说的就是它）。
    if (i === 0 && bot.state === 'paused') {
      runs.push({ id: '', botId: bot.id, ...slot, durationSec: 74, costUsd: cost(i), state: 'failed', attempt: 3, maxAttempts: 3, reason: E ? 'The agent stopped with an error' : '智能体出错停下' })
      return
    }
    // 最近一次带着等你确认的事（只有交给「等你决定」的自动化）。
    if (i === 0 && bot.deliver.decide && bot.waitingConfirms > 0) {
      runs.push(done(i, slot, { confirms: [{ title: E ? 'Delete 3 merged remote branches' : '删除 3 个已合入的远端分支', state: 'pending' }] }))
      return
    }
    if (i === 1) { runs.push(done(i, slot, { attempt: 2 })); return } // 第一次出错、重试后做完
    if (i === 2 && slot.source === 'schedule') {
      runs.push({ id: '', botId: bot.id, ...slot, state: 'missed', attempt: 0, maxAttempts: 3, reason: E ? `${bot.machineName} was offline` : `${bot.machineName} 当时不在线` })
      if (bot.onMissed === 'catch_up') {
        const later = new Date(Date.parse(slot.at) + 133 * 60_000).toISOString()
        runs.push(done(i, { at: later, source: 'catch_up', sourceDetail: E ? `the missed ${botAt(slot.at, 'en')} run` : `${botAt(slot.at, 'zh')} 那次` }))
      }
      return
    }
    if (i === 4) {
      runs.push({ id: '', botId: bot.id, ...slot, durationSec: bot.perRunMinutes * 60, costUsd: cost(i), state: 'failed', attempt: 1, maxAttempts: 3,
        reason: E ? `Ran the full ${bot.perRunMinutes} minutes allowed per run and was stopped` : `跑满每次 ${bot.perRunMinutes} 分钟的上限，被停下` })
      return
    }
    if (i === 6 && slot.source === 'schedule') {
      // 到点前几分钟有人试跑，还没跑完：这次到点记「跳过」。
      const tryAt = new Date(Date.parse(slot.at) - 6 * 60_000).toISOString()
      runs.push({ id: '', botId: bot.id, ...slot, state: 'skipped', attempt: 0, maxAttempts: 3, reason: E ? 'The previous run was still going' : '上一次还没跑完' })
      runs.push(done(i, { at: tryAt, source: 'try' }, { durationSec: 9 * 60 }))
      return
    }
    runs.push(done(i, slot))
  })
  runs.sort((a, b) => Date.parse(b.at) - Date.parse(a.at))
  return runs.map((r, i) => ({ ...r, id: `r${i + 1}` }))
}

export const mockMachines = [
  { value: 'PC-A', label: 'PC-A', online: true },
  { value: 'PC-B', label: 'PC-B', online: true },
  { value: 'MAC', label: 'MacBook', online: false },
]
// 可选智能体 = 那台电脑上装了、能在你不在时只看不改地跑的家（与发起会话同一份清单，只滤掉做不到只看不改的家）。
// files（与设计稿 §3.1 的 AgentAutomationCap.files 同名）：首期只有 readOnly，做不到只看不改的家不进清单
// tools：能不能用云鸢与外部服务；session：每次运行是一条会话（可打开看、可接着这条会话问）；models：null = 只能用这家的默认模型
export type FilesCap = 'readOnly'
export const mockAgents: { value: string; label: string; cost: boolean; files: FilesCap; tools: boolean; session: boolean; models: string[] | null }[] = [
  { value: 'claude', label: 'Claude Code', cost: true, files: 'readOnly', tools: true, session: false, models: ['Opus', 'Sonnet', 'Haiku'] },
  { value: 'codex', label: 'Codex', cost: false, files: 'readOnly', tools: true, session: false, models: ['GPT-5.5', 'GPT-5.5 mini'] },
  { value: 'antigravity', label: 'Antigravity', cost: false, files: 'readOnly', tools: true, session: true, models: ['Gemini 3 Pro', 'Gemini 3 Flash'] },
  { value: 'deepseek', label: 'DeepSeek', cost: false, files: 'readOnly', tools: false, session: false, models: null },
  { value: 'qwen', label: 'Qwen Code', cost: false, files: 'readOnly', tools: false, session: false, models: null },
]
export const mockGroups = () => (en() ? ['Release on-call', 'Product review'] : ['发布值班', '产品评审'])
export const mockServices = () => [
  { value: 'kite', label: en() ? 'Kite (sessions, group chats, memory)' : '云鸢（会话、群聊、记忆）', fixed: true },
  { value: 'github', label: 'GitHub' },
  { value: 'aliyun', label: en() ? 'Alibaba Cloud' : '阿里云' },
  { value: 'cloudflare', label: 'Cloudflare' },
]
