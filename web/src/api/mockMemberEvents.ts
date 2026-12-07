// Explicit dev-only action-page fixtures; dynamically imported behind DEV && config.mock.
import { locale } from '../i18n'
import { memberKinds, type MemberEvent, type MemberEventKind, type MemberPrefs, type MemberQuery } from './memberEvents'
import { TaskApiError } from './tasks'
import { modelStopPresets } from './mockModelStop'
const saved = new Map<string, MemberPrefs>()
// 预览开关：地址里的 ?memberState= / memberCount= / memberDelay=；点进行动后地址会被改写，视觉脚本改用 window.__memberMock 预置。
const knob = (name: string) => (window as unknown as { __memberMock?: Record<string, string> }).__memberMock?.[name] ?? new URLSearchParams(location.search).get(name)
export async function memberEventsPreview<T>(taskId: string, method: 'GET' | 'PUT', query: MemberQuery, prefs?: MemberPrefs): Promise<T> {
 const state = knob('memberState')
 if (method === 'GET') ((window as unknown as { __memberEventCalls?: unknown[] }).__memberEventCalls ??= []).push({ taskId, ...query })
 if (state === 'error') throw new TaskApiError('request_unavailable', 503)
 if (method === 'PUT' && prefs) { saved.set(taskId, structuredClone(prefs)); return structuredClone(prefs) as T }
 const policy = saved.get(taskId) ?? { taskId, events: [...memberKinds], intervalSeconds: 60, stalledSeconds: 600 }
 // i18n-allow-block: bilingual dev-only member event sample content, not product copy.
 const title = locale.value === 'zh' ? '回归验证成员' : 'Regression member'
 const prompt = locale.value === 'zh' ? '这一步需要确认后继续。' : 'This step needs confirmation before continuing.'
 const text = locale.value === 'zh' ? '成员已完成本轮验证，报告等待核对。' : 'The member finished verification; its report is ready to review.'
 // i18n-allow-block-end
 // i18n-allow-block: dev-only samples for the new event kinds.
 const bgDesc = locale.value === 'zh' ? '跑完整测试' : 'Running the full test suite'
 const askSummary = locale.value === 'zh' ? '要删除临时分支，请批准' : 'Needs approval to delete the temporary branch'
 const doneSummary = locale.value === 'zh' ? '登录页报错已修好，测试全过' : 'Login page error fixed; all tests pass'
 // i18n-allow-block-end
 const base = Array.from({ length: 12 }, (_, i) => ({ cursor: String(i + 1), sessionId: `preview-member-${i}`, kind: memberKinds[i % 5] as MemberEventKind, at: '2026-10-04T15:00:00Z', detail: { title, ...(i % 5 === 1 ? { prompt } : {}), ...(i % 5 === 0 ? { text } : {}) } as Record<string, unknown> }))
 const extra = [
  { cursor: '13', sessionId: 'preview-member-12', kind: 'session.background' as MemberEventKind, at: '2026-10-04T15:01:00Z', detail: { title, background: [{ type: 'shell', status: 'running', description: bgDesc }] } as Record<string, unknown> },
  { cursor: '14', sessionId: 'preview-member-12', kind: 'session.status' as MemberEventKind, at: '2026-10-04T15:02:00Z', detail: { title, state: 'needs_approval', summary: askSummary } as Record<string, unknown> },
  { cursor: '15', sessionId: 'preview-member-12', kind: 'session.status' as MemberEventKind, at: '2026-10-04T15:03:00Z', detail: { title, state: 'done', summary: doneSummary } as Record<string, unknown> },
 ]
 // memberCount：预览长列表（视觉门用）；memberDelay：预览慢响应。
 const count = Math.max(0, Number(knob('memberCount') ?? 15))
 const delay = Number(knob('memberDelay') ?? 0)
 if (delay > 0) await new Promise((resolve) => setTimeout(resolve, delay))
 const all: MemberEvent[] = state === 'empty' ? [] : Array.from({ length: count }, (_, i) => {
  const sample = [...base, ...extra][i % 15]
  return { ...sample, cursor: String(i + 1), at: new Date(Date.parse('2026-10-04T15:00:00Z') + i * 60000).toISOString() } as MemberEvent
 })
 // memberStops：先是几条普通动态，最后跟着几条「模型报错停下」（=1 用默认四种，也可以逗号列出预设名）；memberLongTitle=1 让第一条的成员名很长。
 const stopsKnob = knob('memberStops')
 if (stopsKnob && state !== 'empty') {
  const presets = modelStopPresets()
  const names = stopsKnob === '1' ? ['quota', 'transient-unsupported', 'scheduled', 'capacity-breaker'] : stopsKnob.split(',')
  // i18n-allow-block: dev-only sample member names.
  const longTitle = locale.value === 'zh' ? '整理发布说明并核对生产迁移结果，再把回滚预案补进文档' : 'Tidy the release notes, verify the production migration result and add the rollback plan to the docs'
  const shortTitle = locale.value === 'zh' ? '修登录页' : 'Fix login page'
  // i18n-allow-block-end
  const stops = names.map((n, i): MemberEvent => {
   const p = presets[n]
   return { cursor: String(all.length + i + 1), sessionId: `preview-member-stop-${i}`, kind: 'session.stalled_by_model', at: p?.at ?? '2026-10-04T15:30:00Z', detail: { title: i === 0 && knob('memberLongTitle') === '1' ? longTitle : shortTitle, class: p?.class, code: p?.code, autoContinue: p?.autoContinue, breaker: p?.breaker } }
  })
  all.push(...stops)
 }
 const last = all.length ? all[all.length - 1].cursor : '0'
 const pending = state === 'empty' ? [] : [{ sessionId: 'preview-member-1', status: 'draft' }]
 if (query.cursor) {
  const events = all.filter((e) => Number(e.cursor) > Number(query.cursor))
  return { prefs: policy, events, cursor: events.length ? events[events.length - 1].cursor : query.cursor, hasMore: false, pending } as T
 }
 const limit = query.limit ?? 200
 const pool = query.before ? all.filter((e) => Number(e.cursor) < Number(query.before)) : all
 const events = pool.slice(-limit)
 return { prefs: policy, events, cursor: query.before ? '' : last, hasMore: false, hasOlder: pool.length > events.length, final: knob('memberFinal') !== '0', trimmed: knob('memberTrimmed') === '1', mayHaveExpired: knob('memberMayExpire') === '1', pending } as T
}
