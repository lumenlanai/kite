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
  return [
    {
      id: 'bot_daily', name: E ? 'Daily digest' : '每日汇总',
      brief: E ? 'Every morning, read last night\'s CI runs and the state of my sessions, and write a 5-line digest: what broke, what is waiting for me, what finished.' : '每天早上看一遍昨晚的 CI 和我各个会话的状态，写一份五行以内的汇总：哪里坏了、什么在等我、什么做完了。',
      triggers: [{ kind: 'daily', time: '08:30' }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'claude', model: 'Sonnet', folder: '~/work',
      onMissed: 'catch_up', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: true },
      costReported: true, perRunUsd: 1, monthlyUsd: 20, monthUsd: 6.42, perRunMinutes: 30, monthlyRuns: 60, monthRuns: 12,
      state: 'enabled', running: true, waitingConfirms: 0, nextRunAt: nextAt('08:30'), lastRun: { state: 'running', at: ago(2) },
    },
    {
      id: 'bot_branch', name: E ? 'Branch cleanup' : '清理旧分支',
      brief: E ? 'Every Friday, list remote branches merged more than 14 days ago and ask me before deleting them.' : '每周五列出合入超过 14 天的远端分支，删之前先问我。',
      triggers: [{ kind: 'weekly', time: '17:00', days: [5] }],
      machineId: 'PC-B', machineName: 'PC-B', machineOnline: true, agent: 'codex', model: 'GPT-5.5', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { decide: true, notify: true },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 20, monthlyRuns: 10, monthRuns: 2,
      state: 'enabled', running: false, waitingConfirms: 1, nextRunAt: nextAt('17:00', [5]), lastRun: { state: 'done', at: ago(60 * 26) },
    },
    {
      id: 'bot_mention', name: E ? 'Release helper' : '发布助手',
      brief: E ? 'When someone @-mentions it in the group, answer questions about the current release line from the repo and CI.' : '群里有人 @ 它时，按仓库和 CI 的情况回答当前发布线的问题。',
      triggers: [{ kind: 'event', event: 'group_mention', scope: E ? 'Release on-call' : '发布值班' }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'antigravity', model: 'Gemini 3 Pro', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: false },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 15, monthlyRuns: 200, monthRuns: 9,
      state: 'enabled', running: false, waitingConfirms: 0, lastRun: { state: 'done', at: ago(95) },
    },
    {
      id: 'bot_quota', name: E ? 'Stall watch' : '卡住提醒',
      brief: E ? 'When a session stops because quota ran out or sign-in expired, tell me which one and what it was doing.' : '有会话因额度用完或没登录停下时，告诉我是哪个、停在哪一步。',
      triggers: [{ kind: 'event', event: 'session_stalled' }],
      machineId: 'MAC', machineName: 'MacBook', machineOnline: false, agent: 'claude', model: 'Haiku', folder: '~',
      onMissed: 'catch_up', services: ['kite'],
      deliver: { decide: false, notify: true },
      costReported: true, perRunUsd: 0.2, monthlyUsd: 5, monthUsd: 0.3, perRunMinutes: 10, monthlyRuns: 100, monthRuns: 3,
      state: 'enabled', running: false, waitingConfirms: 0, lastRun: { state: 'missed', at: ago(40) },
    },
    {
      id: 'bot_weekly', name: E ? 'Weekly report' : '周报',
      brief: E ? 'Every Monday, write last week\'s report from my finished sessions and group minutes.' : '每周一按上周做完的会话和群聊纪要写周报。',
      triggers: [{ kind: 'weekly', time: '09:00', days: [1] }],
      machineId: 'PC-A', machineName: 'PC-A', machineOnline: true, agent: 'claude', model: 'Opus', folder: '~/work',
      onMissed: 'catch_up', services: ['kite'],
      deliver: { decide: false, notify: true },
      costReported: true, perRunUsd: 3, monthlyUsd: 20, monthUsd: 20.04, perRunMinutes: 40, monthlyRuns: 8, monthRuns: 2,
      state: 'paused_limit', running: false, waitingConfirms: 0, resumeAt: '2027-01-01T00:00:00-08:00', lastRun: { state: 'failed', at: ago(60 * 50) },
    },
    {
      id: 'bot_ci', name: E ? 'CI patrol' : 'CI 巡检',
      brief: E ? 'Every 4 hours, check failed CI runs on release branches and summarize the cause.' : '每 4 小时看一遍发布分支上失败的 CI，写清原因。',
      triggers: [{ kind: 'interval', everyHours: 4 }, { kind: 'event', event: 'ci_failed', scope: E ? 'Kaixiang' : '开箱' }],
      machineId: 'PC-B', machineName: 'PC-B', machineOnline: true, agent: 'codex', model: 'GPT-5.5', folder: '~/work/kite',
      onMissed: 'skip', services: ['kite', 'github'],
      deliver: { group: E ? 'Release on-call' : '发布值班', decide: false, notify: true },
      costReported: false, perRunUsd: 0, monthlyUsd: 0, monthUsd: 0, perRunMinutes: 15, monthlyRuns: 200, monthRuns: 41,
      state: 'paused', running: false, waitingConfirms: 0, nextRunAt: ahead(150), lastRun: { state: 'failed', at: ago(60 * 9) },
    },
  ]
}

/** daysAgo 天前那天的 hh:mm（示例数据：到点的那几次落在触发时间上）。 */
function dayAt(daysAgo: number, time = '08:30', plusMin = 0): string {
  const [h, m] = time.split(':').map(Number)
  const d = new Date()
  d.setDate(d.getDate() - daysAgo)
  d.setHours(h, m + plusMin, 0, 0)
  return d.toISOString()
}


export function mockRuns(botId: string, costReported = true, running = true): BotRunView[] {
  const E = en()
  const g = E ? 'Release on-call' : '发布值班'
  const base: BotRunView[] = [
    { id: 'r1', botId, source: 'schedule', at: ago(2), state: 'running', attempt: 1, maxAttempts: 3 },
    { id: 'r2', botId, source: 'try', at: dayAt(1, '15:12'), durationSec: 142, costUsd: 0.21, state: 'done', attempt: 1, maxAttempts: 3,
      summary: E ? '2 CI failures overnight (both flaky e2e), 1 session waiting for you, 3 finished.' : '昨晚 CI 失败 2 次（都是不稳定的端到端用例），1 个会话在等你，3 个做完了。',
      file: E ? 'Daily digest 12-12.md' : '每日汇总 12-12.md', deliveredTo: [E ? `Group chat "${g}"` : `群聊「${g}」`, E ? 'Notification' : '通知'] },
    { id: 'r3', botId, source: 'schedule', at: dayAt(1), durationSec: 188, costUsd: 0.34, state: 'done', attempt: 2, maxAttempts: 3,
      summary: E ? 'All green overnight. 2 sessions waiting for you.' : '昨晚全绿。2 个会话在等你。', deliveredTo: [E ? `Group chat "${g}"` : `群聊「${g}」`] },
    { id: 'r4', botId, source: 'catch_up', sourceDetail: E ? `the missed ${botAt(dayAt(2), 'en')} run` : `${botAt(dayAt(2), 'zh')} 那次`, at: dayAt(2, '10:41'), durationSec: 205, costUsd: 0.29, state: 'done', attempt: 1, maxAttempts: 3,
      summary: E ? 'One release job failed: signing key not found.' : '发布作业失败一次：找不到签名私钥。', deliveredTo: [E ? `Group chat "${g}"` : `群聊「${g}」`],
      notApplied: [E ? 'The model you picked wasn\'t available on PC-A, so it used the default model.' : '你选的模型在 PC-A 上用不了，这次用的是默认模型。'] },
    { id: 'r5', botId, source: 'schedule', at: dayAt(2), state: 'missed', attempt: 0, maxAttempts: 3, reason: E ? 'PC-A was offline' : 'PC-A 当时不在线' },
    { id: 'r6', botId, source: 'try', at: dayAt(3, '08:40'), state: 'skipped', attempt: 0, maxAttempts: 3, reason: E ? 'The previous run was still going' : '上一次还没跑完' },
    { id: 'r7', botId, source: 'schedule', at: dayAt(3), durationSec: 61, costUsd: 0.05, state: 'retrying', attempt: 1, maxAttempts: 3, retryInMin: 4,
      reason: E ? 'The agent stopped with an error' : '智能体中途出错' },
    { id: 'r8', botId, source: 'schedule', at: dayAt(4), durationSec: 1800, costUsd: 0.62, state: 'failed', attempt: 1, maxAttempts: 3,
      reason: E ? 'Ran the full 30 minutes allowed per run and was stopped' : '跑满每次 30 分钟的上限，被停下' },
    { id: 'r9', botId, ...(botId === 'bot_branch' ? { source: 'schedule' as const } : { source: 'event' as const, sourceDetail: E ? `@-mentioned in "${g}"` : `在「${g}」里被 @` }), at: dayAt(5, '17:00'), durationSec: 96, costUsd: 0.11, state: 'done', attempt: 1, maxAttempts: 3,
      summary: E ? 'Wants to delete 3 merged remote branches.' : '想删 3 个已合入的远端分支。',
      confirms: [{ title: E ? 'Delete 3 merged remote branches' : '删除 3 个已合入的远端分支', state: 'pending' }], deliveredTo: [E ? 'Waiting for you' : '等你决定'] },
    { id: 'r10', botId, source: 'schedule', at: dayAt(6), durationSec: 132, costUsd: 0.18, state: 'done', attempt: 1, maxAttempts: 3,
      summary: E ? 'All green.' : '全绿。', confirms: [{ title: E ? 'Rerun the failed release job' : '重跑失败的发布作业', state: 'approved' }], deliveredTo: [E ? 'Notification' : '通知'] },
  ]
  // 更早的记录：分页懒加载用。
  const more: BotRunView[] = Array.from({ length: 26 }, (_, i) => ({
    id: `rx${i}`, botId, source: 'schedule' as const, at: dayAt(7 + i), durationSec: 120 + (i % 5) * 17, costUsd: 0.12 + (i % 4) * 0.05,
    state: 'done' as const, attempt: 1, maxAttempts: 3, summary: E ? 'All green.' : '全绿。', deliveredTo: [E ? 'Notification' : '通知'],
  }))
  // 不报花费的智能体：每次都记「按次计」；不在跑的机器人没有正在跑的那一行。
  return [...base, ...more].filter((r) => running || r.state !== 'running').map((r) => (costReported || r.costUsd === undefined ? r : { ...r, costUsd: null }))
}

export const mockMachines = [
  { value: 'PC-A', label: 'PC-A', online: true },
  { value: 'PC-B', label: 'PC-B', online: true },
  { value: 'MAC', label: 'MacBook', online: false },
]
// 可选智能体 = 那台电脑上装了、云鸢能派无人值守调用的家（与发起会话同一份清单）；能力按家不同，做不到就如实写。
// files（与设计稿 §1.5 的 AgentAutomationCap.files 同名）：readOnly 只看不改 / bestEffort 尽量 / workspace 可能改工作目录、能跑命令 / full 不受限制
// tools：能不能用云鸢与外部服务；session：每次运行是一条会话（可打开看、可接着这条会话问）；models：null = 只能用这家的默认模型
export type FilesCap = 'readOnly' | 'bestEffort' | 'workspace' | 'full'
export const mockAgents: { value: string; label: string; cost: boolean; files: FilesCap; tools: boolean; session: boolean; models: string[] | null }[] = [
  { value: 'claude', label: 'Claude Code', cost: true, files: 'bestEffort', tools: true, session: false, models: ['Opus', 'Sonnet', 'Haiku'] },
  { value: 'codex', label: 'Codex', cost: false, files: 'readOnly', tools: true, session: false, models: ['GPT-5.5', 'GPT-5.5 mini'] },
  { value: 'antigravity', label: 'Antigravity', cost: false, files: 'bestEffort', tools: true, session: true, models: ['Gemini 3 Pro', 'Gemini 3 Flash'] },
  { value: 'deepseek', label: 'DeepSeek', cost: false, files: 'bestEffort', tools: true, session: true, models: ['deepseek-chat', 'deepseek-reasoner'] },
  { value: 'qwen', label: 'Qwen Code', cost: false, files: 'readOnly', tools: false, session: false, models: null },
  { value: 'opencode', label: 'OpenCode', cost: false, files: 'workspace', tools: false, session: false, models: ['claude-sonnet', 'gpt-5.5'] },
  { value: 'vibe', label: 'Mistral Vibe', cost: false, files: 'full', tools: false, session: false, models: null },
]
export const mockGroups = () => (en() ? ['Release on-call', 'Product review'] : ['发布值班', '产品评审'])
export const mockServices = () => [
  { value: 'kite', label: en() ? 'Kite (sessions, group chats, memory)' : '云鸢（会话、群聊、记忆）', fixed: true },
  { value: 'github', label: 'GitHub' },
  { value: 'aliyun', label: en() ? 'Alibaba Cloud' : '阿里云' },
  { value: 'cloudflare', label: 'Cloudflare' },
]
