// Explicit dev-only fixtures for the "stopped by a model error" read-back (session.modelStop); imported by the mock member events and e2e pages.
// 只有码，没有文案；文案由页面按码查表。时刻相对 now，免得截图随跑的时间漂。
import type { ModelStopView } from '../wire/view'

export function modelStopPresets(now = Date.now()): Record<string, ModelStopView> {
  const iso = (ms: number) => new Date(now + ms).toISOString()
  const at = iso(-30_000)
  const ac = (state: 'parked' | 'scheduled', suppressed?: string, count = 0) => ({ state, count, max: 1, ...(suppressed ? { suppressed } : {}) })
  const presets = {
    capacity: { at, vendor: 'codex', class: 'general', code: 'capacity', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'capacity-breaker': { at, vendor: 'codex', class: 'general', code: 'capacity', autoContinue: ac('parked', 'class'), breaker: { open: true, until: iso(25 * 60_000) } },
    quota: { at, vendor: 'claude-code', class: 'general', code: 'quota', autoContinue: ac('parked', 'vendor'), breaker: { open: false } },
    'quota-later': { at, vendor: 'claude-code', class: 'general', code: 'quota', autoContinue: ac('parked', 'vendor'), breaker: { open: false } },
    login: { at, vendor: 'claude-code', class: 'general', code: 'login', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'login-codex': { at, vendor: 'codex', class: 'general', code: 'login', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'login-recovered': { at, vendor: 'claude-code', class: 'general', code: 'login', recoveredAt: iso(-5_000), autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'quota-usage': { at, vendor: 'claude-code', class: 'general', code: 'quota', limit: 'usage', resumeAt: iso(3 * 3_600_000), autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'quota-past': { at, vendor: 'claude-code', class: 'general', code: 'quota', limit: 'usage', resumeAt: iso(-60_000), autoContinue: ac('parked', 'class'), breaker: { open: false } },
    'quota-rate': { at, vendor: 'claude-code', class: 'general', code: 'quota', limit: 'rate', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    account: { at, vendor: 'codex', class: 'general', code: 'account', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    scheduled: { at, vendor: 'codex', class: 'transient', code: 'stream', autoContinue: { state: 'scheduled', count: 0, max: 1, nextAt: iso(60_000) }, breaker: { open: false } },
    'transient-watched': { at, vendor: 'codex', class: 'transient', code: 'stream', autoContinue: ac('parked', 'watched'), breaker: { open: false } },
    'transient-breaker': { at, vendor: 'codex', class: 'transient', code: 'stream', autoContinue: ac('parked', 'breaker'), breaker: { open: true, until: iso(25 * 60_000) } },
    'transient-limit': { at, vendor: 'codex', class: 'transient', code: 'stream', autoContinue: ac('parked', 'limit', 1), breaker: { open: false } },
    'transient-unsupported': { at, vendor: 'codex', class: 'transient', code: 'stream', autoContinue: ac('parked', 'unsupported'), breaker: { open: false } },
    'transient-claude': { at, vendor: 'claude-code', class: 'transient', code: 'stream', autoContinue: ac('parked', 'vendor'), breaker: { open: false } },
    context: { at, vendor: 'codex', class: 'needs_action', code: 'context', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    request: { at, vendor: 'claude-code', class: 'needs_action', code: 'request', autoContinue: ac('parked', 'vendor'), breaker: { open: false } },
    unknown: { at, vendor: 'codex', class: 'unknown', code: 'unknown', autoContinue: ac('parked', 'class'), breaker: { open: false } },
    // 没见过的码：走「未识别」兜底，页面上不许出现这些原词。
    'future-code': { at, vendor: 'codex', class: 'future_class', code: 'future_code', autoContinue: ac('parked', 'future_reason'), breaker: { open: false } },
  }
  // 没见过的码也要能画：夹具里故意放进类型之外的取值，用来验兜底。
  return presets as unknown as Record<string, ModelStopView>
}
