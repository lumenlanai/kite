// 账号「派活分档」（牵线 H-2）：把任务类型对应到智能体、模型与思考深度，派会话 / 新建行动时按档位预填。
//
// 档位里存的是各家 CLI 的原名；一档在某台机器上能不能用由服务端按那台机器自报的清单判（机器随时在变），
// 这里只负责读取与展示；改分档在行动应用里。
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
  machines: MachineOptions[]
}

export class DispatchPolicyError extends Error {
  readonly code: string
  constructor(code: string) {
    super(code)
    this.code = code
  }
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
    machines,
  }
}

async function request(): Promise<unknown> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/dispatch-policy`, {
    cache: 'no-store',
    headers: { Authorization: `Bearer ${token}` },
  })
  let body: Record<string, unknown> = {}
  try {
    body = (await resp.json()) as Record<string, unknown>
  } catch {
    body = {}
  }
  if (!resp.ok) {
    const code = typeof body.error === 'string' && body.error ? body.error : `http_${resp.status}`
    throw new DispatchPolicyError(code)
  }
  return body
}

export async function fetchDispatchPolicy(): Promise<DispatchPolicyState> {
  if (import.meta.env.DEV && config.mock) return mockDispatchPolicy.get()
  return parseDispatchPolicy(await request())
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

/** 这一档当前显示名：用户改过显示名用用户的，没改按任务类型取当前界面语言的默认名（服务端只回码，不回某一种语言的文案）。 */
export function tierName(key: TierKey, label: string): string {
  const messageKey = TIER_NAME_KEY[key]
  return label || (messageKey ? t(messageKey) : key)
}
