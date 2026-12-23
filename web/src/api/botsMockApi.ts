// 自动化接口的示例实现（只在开发环境 ?mock=1 下用，生产包里这个文件不会被引入）：
// 把 components/bots/botsMock.ts 的示例数据换成与 /bots* 同形的回包，并在内存里照接口的规则改状态。
// i18n-allow-block: 示例数据里的中文名称，不会出现在生产界面
import { mockAgents, mockBots as seedBots, mockGroups, mockMachines, mockRuns, mockServices, type BotRunView as MockRun, type BotTrigger as MockTrigger, type BotView as MockBot } from '../components/bots/botsMock'
import { clientTimeZone } from '../util/timezone'
import type { BotRunView, BotTrigger, BotView } from '../wire/events'
import { BotApiError, type BotInput, type BotOptionsWire } from './bots'

const groups = () => mockGroups().map((name, i) => ({ groupId: `g${i + 1}`, name }))
const groupIdOf = (name?: string) => groups().find((g) => g.name === name)?.groupId
const micros = (usd: number) => Math.round(usd * 1e6)

function wireTrigger(x: MockTrigger): BotTrigger {
  switch (x.kind) {
    case 'daily': return { kind: 'daily', time: x.time }
    case 'weekly': return { kind: 'weekly', time: x.time, weekdays: x.days }
    case 'interval': return { kind: 'interval', everyMinutes: (x.everyHours ?? 1) * 60 }
    case 'once': return { kind: 'once', at: `${x.date}T${x.time}` }
    default: return x.event === 'group_mention' ? { kind: 'event', event: x.event, groupId: groupIdOf(x.scope) } : { kind: 'event', event: x.event, ...(x.scope ? { taskId: `s_${x.scope}` } : {}) }
  }
}
function wireBot(b: MockBot): BotView {
  const row = mockAgents.find((a) => a.value === b.agent) ?? mockAgents[0]
  const now = new Date().toISOString()
  return {
    botId: b.id, name: b.name, brief: b.brief, triggers: b.triggers.map(wireTrigger), machineId: b.machineId, agent: b.agent, model: row.models ? b.model : undefined, workdir: b.folder,
    offline: b.onMissed, services: b.services, deliver: { groupId: groupIdOf(b.deliver.group), decide: b.deliver.decide, notify: b.deliver.notify },
    limits: { runUsdMicros: micros(b.perRunUsd), monthUsdMicros: micros(b.monthlyUsd), runMinutes: b.perRunMinutes, monthRuns: b.monthlyRuns },
    state: b.state, pauseKind: b.state === 'paused_limit' ? 'month' : undefined, resumeAt: b.resumeAt, nextAt: b.nextRunAt, running: b.running,
    lastRun: b.lastRun ? { runId: '', state: b.lastRun.state, at: b.lastRun.at } : undefined, monthUsdMicros: micros(b.monthUsd), monthRuns: b.monthRuns, costReported: b.costReported,
    agentCap: { carrier: row.session ? 'acp' : 'oneshot', files: row.files, tools: row.tools, cost: row.cost, model: !!row.models, effort: false, resume: row.session },
    waitingConfirms: b.waitingConfirms, machineOnline: b.machineOnline, rev: 1, createdAt: now, updatedAt: now,
  }
}
function wireRun(r: MockRun, bot: MockBot, i: number): BotRunView {
  const acp = !!mockAgents.find((a) => a.value === bot.agent)?.session
  const delivered = r.state === 'done' && r.summary
    ? [...(bot.deliver.group ? [{ target: 'group' as const }] : []), ...(bot.deliver.decide ? [{ target: 'decide' as const }] : []), ...(bot.deliver.notify ? [{ target: 'notify' as const }] : [])]
    : undefined
  return {
    runId: r.id, botId: bot.id, source: r.source, event: r.event, slotAt: r.source === 'schedule' ? r.at : r.slotAt, state: r.state, reason: r.reason, attempt: r.attempt, maxAttempts: r.maxAttempts,
    createdAt: r.at, startedAt: r.state === 'missed' || r.state === 'skipped' ? undefined : r.at, durationMs: r.durationSec === undefined ? undefined : r.durationSec * 1000,
    costUsdMicros: r.costUsd == null ? undefined : micros(r.costUsd), summary: r.summary, resultRef: r.file ? `file:${r.file}` : undefined, delivered,
    carrier: acp ? 'acp' : 'oneshot', sessionId: acp && r.state === 'done' ? `s_${bot.id}_${r.id}` : undefined,
    blocked: acp && r.state === 'done' && i % 3 === 0 ? ['write:release.md'] : undefined, mergedCount: r.source === 'event' && i % 4 === 1 ? 2 : undefined,
    quiet: bot.id === 'bot_ci' && r.state === 'done' && i % 5 === 3 ? true : undefined,
    confirms: r.confirms?.map((c) => ({ confirmId: 'mx_mock_auto_1', risk: 'delete' as const, summary: c.title, state: c.state === 'approved' ? ('done' as const) : c.state })),
  }
}

let bots: MockBot[] | null = null
const seed = () => (bots ??= seedBots())
const find = (id: string) => {
  const b = seed().find((x) => x.id === id)
  if (!b) throw new BotApiError('bot_not_found', 404)
  return b
}
const runsOf = (b: MockBot) => mockRuns(b).map((r, i) => wireRun(r, b, i))
const view = (b: MockBot) => ({ ...wireBot(b), lastRun: runsOf(b)[0] ? { runId: runsOf(b)[0].runId, state: runsOf(b)[0].state, at: runsOf(b)[0].createdAt } : undefined })

// 账号时区：默认和这台设备一样；预览场景另给一个不一样的看提示与更改，many = 影响 12 个、其中 1 个已过期。
let accountZone = ''
let many = false
export function configureMockTimezone(preview: { zone: string; many?: boolean }): void {
  accountZone = preview.zone
  many = !!preview.many
}
const zone = () => (accountZone ||= clientTimeZone())
const zoneAffected = () => seed().filter((x) => x.state === 'enabled' && x.triggers.some((tr) => tr.kind !== 'event'))
function timezone(method: string, q: URLSearchParams, body: unknown) {
  const hit = zoneAffected()
  const rescheduled = many ? 11 : hit.length
  const expired = many ? 1 : 0
  if (method === 'POST') {
    accountZone = (body as { tz: string }).tz
    return { tz: accountZone, source: 'user', rescheduled, expired }
  }
  return { tz: zone(), source: 'user', set: true, ...(q.get('preview') ? { affected: [...(many ? [{ id: 'bot_once', name: 'Launch reminder', nextAt: null }] : []), ...hit.map((x) => ({ id: x.id, name: x.name, nextAt: x.triggers.every((tr) => tr.kind === 'once') ? null : (x.nextRunAt ?? null) }))].slice(0, 3), affectedTotal: rescheduled + expired } : {}) }
}

function options(): BotOptionsWire {
  return {
    machines: mockMachines.map((m) => ({
      machineId: m.value, name: m.label, online: m.online,
      agents: mockAgents.map((a) => ({
        agent: a.value, vendor: a.value,
        agentCap: { carrier: a.session ? 'acp' : 'oneshot', files: a.files, tools: a.tools, cost: a.cost, model: !!a.models, effort: false, resume: a.session },
      })),
    })),
    modelOptions: mockMachines.flatMap((m) => mockAgents.map((a) => ({ machineId: m.value, agent: a.value, models: a.models ?? [], supported: !!a.models }))),
    groups: { groups: groups() }, services: mockServices().filter((s) => !s.fixed).map((s) => ({ id: s.value, name: s.label })),
    events: ['group_mention', 'session_waiting', 'session_ended', 'review_requested', 'ci_failed', 'session_stalled'], timezone: zone(), timezoneSet: true,
  }
}
function applyInput(b: MockBot, x: BotInput) {
  const m = mockMachines.find((y) => y.value === x.machineId)
  const g = groups().find((y) => y.groupId === x.deliver.groupId)
  const days = (t: BotTrigger) => t.weekdays ?? [1]
  Object.assign(b, {
    name: x.name, brief: x.brief, machineId: x.machineId, machineName: m?.label ?? x.machineId, machineOnline: m?.online ?? true, agent: x.agent, model: x.model ?? '', folder: x.workdir,
    onMissed: x.offline, services: x.services, deliver: { group: g?.name, decide: x.deliver.decide, notify: x.deliver.notify },
    costReported: !!mockAgents.find((a) => a.value === x.agent)?.cost, perRunUsd: x.limits.runUsdMicros / 1e6, monthlyUsd: x.limits.monthUsdMicros / 1e6, perRunMinutes: x.limits.runMinutes, monthlyRuns: x.limits.monthRuns,
    triggers: x.triggers.map((t): MockTrigger => (t.kind === 'weekly' ? { kind: 'weekly', time: t.time, days: days(t) } : t.kind === 'interval' ? { kind: 'interval', everyHours: (t.everyMinutes ?? 60) / 60 } : t.kind === 'once' ? { kind: 'once', date: t.at?.slice(0, 10), time: t.at?.slice(11, 16) } : t.kind === 'event' ? { kind: 'event', event: t.event, scope: t.groupId ? groups().find((y) => y.groupId === t.groupId)?.name : t.taskId } : { kind: t.kind, time: t.time })),
  })
  b.nextRunAt = b.triggers.some((t) => t.kind !== 'event') ? new Date(Date.now() + 15 * 3600_000).toISOString() : undefined
}

export function mockBots(method: string, path: string, body: unknown): unknown {
  const [pathname, query = ''] = path.split('?')
  const seg = pathname.split('/').filter(Boolean) // bots :id ...
  const q = new URLSearchParams(query)
  if (pathname === '/account/timezone') return timezone(method, q, body)
  if (pathname === '/bots/options') return options()
  if (pathname === '/bots' && method === 'GET') return { items: new URLSearchParams(location.search).get('automationsEmpty') === '1' ? [] : seed().map(view) }
  if (pathname === '/bots') {
    const b: MockBot = { ...seedBots()[0], id: `bot_${Math.random().toString(36).slice(2, 8)}`, running: false, waitingConfirms: 0, monthUsd: 0, monthRuns: 0, state: 'enabled', lastRun: undefined, resumeAt: undefined }
    applyInput(b, body as BotInput)
    seed().unshift(b)
    return view(b)
  }
  const b = find(seg[1])
  const act = seg[2]
  if (!act) {
    if (method === 'GET') return view(b)
    applyInput(b, body as BotInput)
    return { ...view(b), rev: ((body as { rev: number }).rev ?? 0) + 1 }
  }
  if (act === 'pause') { b.state = 'paused'; return { changed: true, bot: view(b) } }
  if (act === 'resume') {
    if (b.state === 'paused_limit' && b.costReported && b.monthUsd >= b.monthlyUsd) throw new BotApiError('bot_over_limit', 409)
    b.state = 'enabled'
    return { changed: true, bot: view(b) }
  }
  if (act === 'try') {
    if (b.running) throw new BotApiError('bot_busy', 409)
    if (!b.machineOnline) throw new BotApiError('bot_machine_offline', 409)
    b.running = true
    b.lastRun = { state: 'running', at: new Date().toISOString() }
    return { run: runsOf(b)[0], limits: view(b).limits }
  }
  if (act === 'delete') {
    const token = (body as { confirmationToken?: string } | undefined)?.confirmationToken
    if (!token) return { name: b.name, runs: runsOf(b).length, pendingConfirms: b.waitingConfirms, confirmationToken: `tok_${b.id}` }
    if (token !== `tok_${b.id}`) throw new BotApiError('invalid_confirmation', 409)
    bots = seed().filter((x) => x.id !== b.id)
    return { changed: true, botId: b.id }
  }
  if (act === 'runs' && seg[3] && seg[4] === 'follow-up') return { sessionId: mockAgents.find((a) => a.value === b.agent)?.session ? `s_${b.id}_${seg[3]}` : `s_follow_${seg[3]}` }
  if (act === 'runs' && seg[3] && seg[4] === 'result') return { text: runsOf(b).find((r) => r.runId === seg[3])?.summary ?? '' }
  if (act === 'runs' && seg[3]) return runsOf(b).find((r) => r.runId === seg[3])
  const all = runsOf(b)
  const from = Number(q.get('before') ?? 0)
  const limit = Number(q.get('limit') ?? 12)
  const page = all.slice(from, from + limit)
  return { items: page, nextBefore: from + limit < all.length ? String(from + limit) : '' }
}
