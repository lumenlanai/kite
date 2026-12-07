// 账号「派活分档」（牵线 H-2）：把任务类型对应到智能体、模型与思考深度，派会话 / 新建行动时按档位预填。
//
// 档位里存的是各家 CLI 的原名；一档在某台机器上能不能用由服务端按那台机器自报的清单判（机器随时在变），
// 这里只负责读写与展示。relay 只回码不回文案：错误按码查文案，认不出的码落到兜底句。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale, t, type MessageKey } from '../i18n'
import { dsrUIErrors } from '../i18n/dsrUIErrors'
import { agentModelLabel } from '../util/modelLabel'
import { mockDispatchPolicy } from './dispatchPolicyMock'

export type TierKey = string

function isTierKey(v: unknown): v is TierKey {
  return typeof v === 'string' && /^[a-z0-9_-]{1,64}$/.test(v)
}

/** 这一档在某台机器上缺什么（key = 保存的密钥当前用不了，具体原因看 keyReason）。 */
export type TierMissing = 'agent' | 'model' | 'effort' | 'key'

export interface TierMachine {
  machineId: string
  machineName: string
  online: boolean
  available: boolean
  missing: TierMissing[]
  /** missing 含 key 时的就绪码（key_sync_pending / key_not_allowed …）；界面按它查原因，没有就说通用一句。 */
  keyReason?: string
}

/** 存下来的一档；agent 空串表示未配置、不可派发，model / effort 空串沿用已选智能体的默认。 */
export interface TierValues {
  key: TierKey
  label: string
  agent: string
  model: string
  effort: string
  /** 用户的一句话用途说明；旧服务端可能省略。 */
  description?: string
}

export interface DispatchTier extends TierValues {
  machines: TierMachine[]
}

export interface MachineAgentOptions {
  agent: string
  models: string[]
  efforts: string[]
  /** 只在 DeepSeek 的保存密钥当前用不了时有。 */
  keyReason?: string
}

export interface MachineOptions {
  machineId: string
  machineName: string
  online: boolean
  agents: MachineAgentOptions[]
}

export interface DispatchPolicyState {
  revision: number
  defaultTier: TierKey | ''
  tiers: DispatchTier[]
  tierKeys: { key: TierKey }[]
  machines: MachineOptions[]
  maxTiers?: number
  /** 推荐模板只提供名称和用途，不替用户选择厂商或模型。 */
  recommendedTiers?: Pick<TierValues, 'key' | 'label' | 'description'>[]
}

export interface DispatchPolicyDraft {
  tiers: TierValues[]
  defaultTier: TierKey | ''
}

/** 删除被拦下时，占着这一档的地方（行动、行动授权）。 */
export interface TierReference {
  kind: 'action' | 'action_grant' | string
  id: string
  name: string
  tierKey: TierKey
}

export class DispatchPolicyError extends Error {
  readonly code: string
  /** 冲突时服务端给的最新状态（别处刚改过）。 */
  readonly current?: DispatchPolicyState
  /** tier_in_use 时谁还在用。 */
  readonly references: TierReference[]
  constructor(code: string, current?: DispatchPolicyState, references: TierReference[] = []) {
    super(code)
    this.code = code
    this.current = current
    this.references = references
  }
}

function parseTierReferences(raw: unknown): TierReference[] {
  return (Array.isArray(raw) ? raw : []).map((item) => {
    const r = rec(item)
    return { kind: str(r.kind), id: str(r.id), name: str(r.name), tierKey: str(r.tierKey), ...(str(r.role) ? { role: str(r.role) } : {}) }
  }).filter((r) => r.kind)
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '')
const strs = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x !== '') : [])
const rec = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' ? (v as Record<string, unknown>) : {})

/** 保留账号自定义档位、用途与数组排序；仅丢掉残缺行。 */
function parseDispatchPolicy(raw: unknown): DispatchPolicyState {
  const o = rec(raw)
  const tiers: DispatchTier[] = []
  for (const item of Array.isArray(o.tiers) ? o.tiers : []) {
    const t = rec(item)
    if (!isTierKey(t.key) || typeof t.agent !== 'string') continue
    tiers.push({
      key: t.key,
      label: str(t.label),
      description: str(t.description),
      agent: str(t.agent),
      model: str(t.model),
      effort: str(t.effort),
      machines: (Array.isArray(t.machines) ? t.machines : []).map((m) => {
        const r = rec(m)
        return {
          machineId: str(r.machineId),
          machineName: str(r.machineName) || str(r.machineId),
          online: r.online === true,
          available: r.available === true,
          missing: strs(r.missing).filter((x): x is TierMissing => x === 'agent' || x === 'model' || x === 'effort' || x === 'key'),
          ...(str(r.keyReason) ? { keyReason: str(r.keyReason) } : {}),
        }
      }),
    })
  }
  const tierKeys = (Array.isArray(o.tierKeys) ? o.tierKeys : [])
    .map((k) => rec(k))
    .filter((k): k is { key: TierKey } => isTierKey(k.key))
    .map((k) => ({ key: k.key }))
  const machines = (Array.isArray(o.machines) ? o.machines : []).map((m) => {
    const r = rec(m)
    return {
      machineId: str(r.machineId),
      machineName: str(r.machineName) || str(r.machineId),
      online: r.online === true,
      agents: (Array.isArray(r.agents) ? r.agents : []).map((a) => {
        const x = rec(a)
        return { agent: str(x.agent), models: [...new Set(strs(x.models))], efforts: [...new Set(strs(x.efforts))], ...(str(x.keyReason) ? { keyReason: str(x.keyReason) } : {}) }
      }),
    }
  })
  return {
    revision: typeof o.revision === 'number' ? o.revision : 0,
    defaultTier: isTierKey(o.defaultTier) && tiers.some((row) => row.key === o.defaultTier) ? o.defaultTier : '',
    tiers,
    tierKeys: [...new Set([...Object.keys(TIER_NAME_KEY), ...tierKeys.map(({ key }) => key), ...tiers.map(({ key }) => key)])].map((key) => ({ key })),
    machines,
    maxTiers: typeof o.maxTiers === 'number' ? o.maxTiers : 20,
    recommendedTiers: (Array.isArray(o.recommendedTiers) ? o.recommendedTiers : []).map((row) => {
      const item = rec(row)
      return { key: str(item.key), label: str(item.label), description: str(item.description) }
    }).filter((row) => row.label && row.description),
  }
}

async function request(init: RequestInit = {}): Promise<unknown> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/dispatch-policy`, {
    ...init,
    cache: 'no-store',
    headers: { Authorization: `Bearer ${token}`, ...(init.body ? { 'Content-Type': 'application/json' } : {}) },
  })
  let body: Record<string, unknown> = {}
  try {
    body = (await resp.json()) as Record<string, unknown>
  } catch {
    body = {}
  }
  if (!resp.ok) {
    const code = typeof body.error === 'string' && body.error ? body.error : `http_${resp.status}`
    throw new DispatchPolicyError(code, body.current ? parseDispatchPolicy(body.current) : undefined, parseTierReferences(body.references))
  }
  return body
}

export async function fetchDispatchPolicy(): Promise<DispatchPolicyState> {
  if (import.meta.env.DEV && config.mock) return mockDispatchPolicy.get()
  return parseDispatchPolicy(await request())
}

/** 整份替换。expectedRevision 是读到的版本号；别处改过会抛 conflict（带最新状态）。 */
export async function saveDispatchPolicy(expectedRevision: number, draft: DispatchPolicyDraft): Promise<DispatchPolicyState> {
  const policy = {
    tiers: draft.tiers.map((t) => ({ key: t.key, label: t.label, agent: t.agent, model: t.model, effort: t.effort, ...(t.description !== undefined ? { description: t.description } : {}) })),
    defaultTier: draft.defaultTier,
  }
  if (import.meta.env.DEV && config.mock) return mockDispatchPolicy.put(expectedRevision, policy)
  return parseDispatchPolicy(await request({ method: 'PUT', body: JSON.stringify({ expectedRevision, policy }) }))
}

/** 一档在每台机器上能不能用——与服务端同一口径（智能体已装；model / effort 为空即默认，否则必须在那台机器自报的清单里）。 */
export function tierAvailability(values: Pick<TierValues, 'agent' | 'model' | 'effort'>, machines: readonly MachineOptions[]): TierMachine[] {
  return machines.map((m) => {
    const row = m.agents.find((a) => a.agent === values.agent)
    const missing: TierMissing[] = []
    if (!row) missing.push('agent')
    else if (row.keyReason) missing.push('key')
    else {
      if (values.model && !row.models.includes(values.model)) missing.push('model')
      if (values.effort && !row.efforts.includes(values.effort)) missing.push('effort')
    }
    return { machineId: m.machineId, machineName: m.machineName, online: m.online, available: missing.length === 0, missing, ...(row?.keyReason && missing[0] === 'key' ? { keyReason: row.keyReason } : {}) }
  })
}

const MISSING_KEY = {
  agent: 'dispatchPolicy.missing.agent',
  model: 'dispatchPolicy.missing.model',
  effort: 'dispatchPolicy.missing.effort',
  key: 'dispatchPolicy.missing.key',
} as const

/** 一台机器上这一档缺什么，一句话；密钥问题有具体原因时说原因，没有就说通用一句。 */
export function tierMissingReason(m: Pick<TierMachine, 'missing' | 'keyReason'>): string {
  return m.missing
    .map((x) => (x === 'key' && m.keyReason ? dsrUIErrors[m.keyReason as keyof typeof dsrUIErrors]?.[locale.value] : undefined) ?? t(MISSING_KEY[x]))
    .join('、')
}

/** 一档的一句话摘要：智能体 · 模型 · 深度（模型与深度用智能体自己的叫法）。 */
export function tierSummary(values: Pick<TierValues, 'agent' | 'model' | 'effort'>, labels?: Readonly<Record<string, string>> | null): string {
  return [values.agent, agentModelLabel(values.model, values.effort, labels)].filter(Boolean).join(' · ')
}

const TIER_NAME_KEY: Record<TierKey, MessageKey> = {
  implement: 'dispatchPolicy.tier.implement',
  design: 'dispatchPolicy.tier.design',
  review: 'dispatchPolicy.tier.review',
  chore: 'dispatchPolicy.tier.chore',
  copy: 'dispatchPolicy.tier.copy',
}

const TIER_DESC_KEY: Record<TierKey, MessageKey> = {
  implement: 'dispatchPolicy.tierDesc.implement',
  design: 'dispatchPolicy.tierDesc.design',
  review: 'dispatchPolicy.tierDesc.review',
  chore: 'dispatchPolicy.tierDesc.chore',
  copy: 'dispatchPolicy.tierDesc.copy',
}

/** 推荐的五档之一（没存进账号时也作为可添加的推荐项出现）。 */
export function isRecommendedTierKey(key: TierKey): boolean {
  return key in TIER_NAME_KEY
}

/** 服务端给推荐五档补的默认用途（中文原句）；用户没改过时网页按界面语言显示。 */
// i18n-allow-block: 服务端存进账号的原句，只用来比对「没改过」，界面显示走 t('dispatchPolicy.tierDesc.*')
const SERVER_DEFAULT_DESC: Record<TierKey, string> = {
  implement: '实现功能、修复缺陷与维护服务端代码',
  design: '设计方案、界面与排查复杂问题',
  review: '评审代码、安全边界与技术决策',
  chore: '整理文件、配置与例行维护',
  copy: '撰写与修改文案、说明和内容',
}
// i18n-allow-block-end

/** 这一档的用途说明（显示用）。 */
export function tierDescription(key: TierKey, description: string | undefined): string {
  const messageKey = TIER_DESC_KEY[key]
  if (messageKey && (!description || description === SERVER_DEFAULT_DESC[key])) return t(messageKey)
  return description ?? ''
}

/** 推荐档的用途没改过就原样存回服务端的默认句，不把界面语言的译文固化进账号。 */
export function storedTierDescription(key: TierKey, shown: string, previous: string | undefined): string {
  const text = shown.trim()
  if (TIER_DESC_KEY[key] && text === t(TIER_DESC_KEY[key])) return previous || SERVER_DEFAULT_DESC[key]
  return text
}

/** 名称比较口径与服务端一致：去首尾空白、全半角统一、不分大小写。 */
export function tierNameKey(name: string): string {
  return name.trim().normalize('NFKC').toLowerCase()
}

/** 这一档当前显示名：用户改过显示名用用户的，没改按任务类型取当前界面语言的默认名（服务端只回码，不回某一种语言的文案）。 */
export function tierName(key: TierKey, label: string): string {
  const messageKey = TIER_NAME_KEY[key]
  return label || (messageKey ? t(messageKey) : key)
}
