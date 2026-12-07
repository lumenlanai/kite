// 账号「守则」REST 客户端：与 MCP 的六件守则工具同一份服务端状态、同一套校验（relay 的 applyRuleOp）。
// 这里只搬参数与解码；校验在服务端。relay 只回码不回文案，错误按码查文案、认不出的码落兜底句——任何位置不露码。
// apiBase 已是 /v1 基址，路径不再拼 /v1（apiPaths.test.ts 守这一条）。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { t, type MessageKey } from '../i18n'
import { mockRules } from './rulesMock'

/** 场景编码，顺序即界面上的顺序；文案按码查（rules.scene.<码>）。 */
export const RULE_SCENES = ['host', 'dispatch', 'merge_ci', 'ui_copy', 'release', 'design', 'member'] as const
export type RuleScene = (typeof RULE_SCENES)[number]

export const RULE_IN_USE_LIMIT = 20
export const RULE_LINE_MAX = 60
export const RULE_DETAIL_MAX = 600
export const RULE_SCENES_MAX = 3
export const RULE_MERGE_MAX = 5

export function isRuleScene(v: string): v is RuleScene {
  return (RULE_SCENES as readonly string[]).includes(v)
}

export type RuleStatus = 'in_use' | 'retired'

export interface RuleSource {
  kind: 'action' | 'session'
  id: string
  label?: string
  at?: string
}

export interface RuleFlag {
  flag: 'retire_candidate'
  idleStreak?: number
}

export interface RuleView {
  id: string
  seq: number
  oneLine: string
  detail?: string
  scenes: string[]
  sources: RuleSource[]
  state: 'active' | 'retired'
  status: RuleStatus
  mergedInto?: string
  retiredReason?: string
  version: number
  createdAt: string
  updatedAt: string
  lastInjected?: { actionId: string; codename: string; at: string }
  flags?: RuleFlag[]
}

export interface RuleList {
  rules: RuleView[]
  inUse: number
  retired: number
  limit: number
  revision: number
}

export interface RuleCandidate {
  id: string
  seq: number
  oneLine: string
  scenes: string[]
  similarity: number
}

export interface RuleSourceChoice {
  id: string
  codename: string
  endedAt?: string
}

export interface RuleFields {
  oneLine?: string
  detail?: string
  scenes?: string[]
  sources?: { kind: 'action' | 'session'; id: string; label?: string }[]
  distinctFrom?: { ruleId: string; reason: string }[]
}

export class RulesError extends Error {
  readonly code: string
  /** 哪个字段不合要求（relay 回的字段名）。 */
  readonly field: string
  /** 版本冲突时服务端当前的版本。 */
  readonly currentVersion?: number
  /** 撞上相近守则时的候选。 */
  readonly candidates: RuleCandidate[]
  constructor(code: string, field = '', currentVersion?: number, candidates: RuleCandidate[] = []) {
    super(code)
    this.code = code
    this.field = field
    this.currentVersion = currentVersion
    this.candidates = candidates
  }
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '')
const num = (v: unknown): number => (typeof v === 'number' ? v : 0)
const rec = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' ? (v as Record<string, unknown>) : {})
const arr = (v: unknown): unknown[] => (Array.isArray(v) ? v : [])

function parseRule(raw: unknown): RuleView {
  const r = rec(raw)
  const last = r.lastInjected ? rec(r.lastInjected) : null
  return {
    id: str(r.id),
    seq: num(r.seq),
    oneLine: str(r.oneLine),
    detail: str(r.detail) || undefined,
    scenes: arr(r.scenes).filter((s): s is string => typeof s === 'string'),
    sources: arr(r.sources).map((s) => {
      const x = rec(s)
      return { kind: x.kind === 'session' ? 'session' : 'action', id: str(x.id), label: str(x.label) || undefined, at: str(x.at) || undefined } as RuleSource
    }),
    state: r.state === 'retired' ? 'retired' : 'active',
    status: r.status === 'retired' ? 'retired' : 'in_use',
    mergedInto: str(r.mergedInto) || undefined,
    retiredReason: str(r.retiredReason) || undefined,
    version: num(r.version),
    createdAt: str(r.createdAt),
    updatedAt: str(r.updatedAt),
    lastInjected: last ? { actionId: str(last.actionId), codename: str(last.codename), at: str(last.at) } : undefined,
    flags: arr(r.flags)
      .map((f) => rec(f))
      .filter((f) => f.flag === 'retire_candidate')
      .map((f) => ({ flag: 'retire_candidate' as const, idleStreak: typeof f.idleStreak === 'number' ? f.idleStreak : undefined })),
  }
}

function parseList(raw: unknown): RuleList {
  const o = rec(raw)
  return {
    rules: arr(o.rules).map(parseRule),
    inUse: num(o.inUse),
    retired: num(o.retired),
    limit: num(o.limit) || RULE_IN_USE_LIMIT,
    revision: num(o.revision),
  }
}

async function request(method: string, path: string, body?: unknown): Promise<unknown> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}${path}`, {
    method,
    cache: 'no-store',
    headers: { Authorization: `Bearer ${token}`, ...(body !== undefined ? { 'Content-Type': 'application/json' } : {}) },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  })
  let raw: unknown = {}
  try {
    raw = await resp.json()
  } catch {
    raw = {}
  }
  if (!resp.ok) {
    const out = rec(raw)
    const code = str(out.error) || `http_${resp.status}`
    const candidates = arr(out.candidates).map((c) => {
      const x = rec(c)
      return { id: str(x.id), seq: num(x.seq), oneLine: str(x.oneLine), scenes: arr(x.scenes).filter((s): s is string => typeof s === 'string'), similarity: num(x.similarity) }
    })
    throw new RulesError(code, str(out.field), typeof out.currentVersion === 'number' ? out.currentVersion : undefined, candidates)
  }
  return raw
}

const useMock = () => import.meta.env.DEV && config.mock

/** 守则全表（含已退役的）。 */
export async function fetchRules(): Promise<RuleList> {
  if (useMock()) return mockRules.list()
  return parseList(await request('GET', '/rules?state=all&includeDetail=1'))
}

/** 新建一条。撞上相近的守则时抛 rule_conflict（带候选）。 */
export async function createRule(fields: RuleFields): Promise<void> {
  if (useMock()) return mockRules.create(fields)
  await request('POST', '/rules', { ...fields, idempotencyKey: idemKey() })
}

export async function updateRule(id: string, expectedVersion: number, fields: RuleFields): Promise<void> {
  if (useMock()) return mockRules.update(id, expectedVersion, fields)
  await request('PATCH', `/rules/${encodeURIComponent(id)}`, { ruleId: id, expectedVersion, ...fields, idempotencyKey: idemKey() })
}

export async function mergeRules(ruleIds: string[], expectedVersions: Record<string, number>, fields: RuleFields): Promise<void> {
  if (useMock()) return mockRules.merge(ruleIds, expectedVersions, fields)
  await request('POST', '/rules/merge', { ruleIds, expectedVersions, ...fields, idempotencyKey: idemKey() })
}

export async function retireRule(id: string, expectedVersion: number): Promise<void> {
  if (useMock()) return mockRules.retire(id, expectedVersion)
  await request('POST', `/rules/${encodeURIComponent(id)}/retire`, { ruleId: id, expectedVersion, idempotencyKey: idemKey() })
}

export async function restoreRule(id: string, expectedVersion: number): Promise<void> {
  if (useMock()) return mockRules.restore(id, expectedVersion)
  await request('POST', `/rules/${encodeURIComponent(id)}/restore`, { ruleId: id, expectedVersion, idempotencyKey: idemKey() })
}

/** 「选一个会话」可选的最近会话。 */
export async function fetchRuleSources(): Promise<RuleSourceChoice[]> {
  if (useMock()) return mockRules.sources()
  const o = await request('GET', '/rules/sources')
  return (Array.isArray(o) ? o : arr(rec(o).sources ?? rec(o).items)).map((s) => {
    const x = rec(s)
    return { id: str(x.id), codename: str(x.codename), endedAt: str(x.endedAt) || undefined }
  })
}

function idemKey(): string {
  return typeof crypto !== 'undefined' && 'randomUUID' in crypto ? crypto.randomUUID() : `rule-${Date.now()}-${Math.random().toString(36).slice(2)}`
}

const CODE_TEXT: Record<string, MessageKey> = {
  rule_version_conflict: 'rules.err.stale',
  rule_limit_reached: 'rules.err.limit',
}

/** 字段码（rule_line_* 等）：就地标在字段下面的话。 */
const FIELD_TEXT: Record<string, MessageKey> = {
  rule_line_required: 'rules.field.lineRequired',
  rule_line_too_long: 'rules.field.lineTooLong',
  rule_detail_too_long: 'rules.field.detailTooLong',
  rule_scene_required: 'rules.field.sceneRequired',
  rule_scene_invalid: 'rules.field.sceneTooMany',
  rule_source_required: 'rules.field.sourceRequired',
  rule_source_invalid: 'rules.field.sourceRequired',
  rule_source_not_found: 'rules.field.sourceRequired',
  secret_like_content: 'rules.field.forbidden',
  rule_content_forbidden: 'rules.field.forbidden',
}

/** 这个错误是不是挂在某个字段上的（挂了就在字段下标，不进顶部横幅）。 */
export function ruleFieldText(e: unknown): { field: 'oneLine' | 'detail' | 'scenes' | 'sources'; text: string } | null {
  if (!(e instanceof RulesError)) return null
  const key = FIELD_TEXT[e.code]
  if (!key) return null
  const field = e.code.startsWith('rule_line') || e.code === 'secret_like_content' || e.code === 'rule_content_forbidden' ? 'oneLine' : e.code.startsWith('rule_detail') ? 'detail' : e.code.startsWith('rule_scene') ? 'scenes' : 'sources'
  return { field, text: t(key) }
}

/** 任何错误一律给一句人话：认得的按码，其余兜底；绝不把码露出来。fallback 是这一步自己的失败句。 */
export function ruleErrorText(e: unknown, fallback: MessageKey = 'rules.err.fallback'): string {
  if (e instanceof RulesError) {
    const key = CODE_TEXT[e.code] ?? FIELD_TEXT[e.code]
    if (key) return t(key)
  }
  return t(fallback)
}
