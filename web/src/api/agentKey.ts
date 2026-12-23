// DeepSeek 密钥管理的网页接口客户端。
// 三条：读账号级支持状态、停止使用，以及在云鸢里直接填写（只用于云鸢自己保存密钥的部署；公网的填写在密钥保管应用域里）。
// 错误只往外抛「码」，给人看的话由界面按码查文案、带兜底——relay 只回码不回文案。
// 🔴 路径不带 `/v1`：config.apiBase 本身就是 relay 的 v1 基址（apiPaths.test.ts 守这一条）。
// 公网的填写 / 更换不经过这里：值只在密钥保管应用域里输入，网页拿不到、也不代点（见 editions/cloud/AgentKeyKeytailFill.vue）。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import type { AgentKeyVersion, KeySupport } from '../wire/events'

export type AgentKeyErrorCode =
  | 'unauthorized' | 'execution_denied' | 'invalid_request' | 'not_found' | 'conflict' | 'superseded' | 'expired'
  | 'vault_storage_unconfigured' | 'vault_key_unavailable' | 'request_unavailable' | 'network'

export class AgentKeyError extends Error {
  constructor(
    public readonly code: AgentKeyErrorCode,
    public readonly status = 0,
  ) {
    super(code)
    this.name = 'AgentKeyError'
  }
  /** 暂时性失败（网络没回来 / 服务暂不可用）：停止如实说「暂时没能停止」，不自动重试。 */
  get transient(): boolean {
    return this.code === 'network' || this.code === 'request_unavailable'
  }
}

const KNOWN: readonly string[] = ['unauthorized', 'execution_denied', 'invalid_request', 'not_found', 'conflict', 'superseded', 'expired', 'vault_storage_unconfigured', 'vault_key_unavailable', 'request_unavailable']

async function call<T>(path: string, init?: RequestInit): Promise<T> {
  let res: Response
  try {
    const token = await accessToken()
    res = await fetch(`${config.apiBase}${path}`, {
      ...init,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', ...(init?.headers ?? {}) },
    })
  } catch {
    throw new AgentKeyError('network')
  }
  if (!res.ok) {
    const body = (await res.json().catch(() => null)) as { error?: unknown } | null
    const code = typeof body?.error === 'string' && KNOWN.includes(body.error) ? (body.error as AgentKeyErrorCode) : 'request_unavailable'
    throw new AgentKeyError(code, res.status)
  }
  return (await res.json()) as T
}

/** 这组接口管的是哪一家智能体的密钥。 */
export const KEY_AGENT = 'deepseek'

/** 账号级支持状态（填写 / 更换 / 停止各自能不能做、授权现状、每台电脑能不能注入）。 */
export async function fetchKeySupport(): Promise<KeySupport> {
  if (import.meta.env.DEV && config.mock) return (await import('./agentKeyMock')).mockKeySupport()
  return call<KeySupport>('/agent-keys/deepseek/support')
}

export interface StopTarget {
  bindingId: string
}
export interface StopReceipt {
  state: 'retired'
  keySupport: KeySupport
}

/**
 * 停止使用：点一下就执行，没有确认也没有撤销。停的是请求里这一条授权（bindingId），不是「当前那一条」；
 * 它已经退役就当成功。密钥保管应用不可达时如实失败，不自动补停——operationId 只让 relay 认出同一次点击的重复请求。
 */
export async function stopAgentKey(target: StopTarget, operationId: string): Promise<StopReceipt> {
  if (import.meta.env.DEV && config.mock) return (await import('./agentKeyMock')).mockStop(target)
  return call<StopReceipt>('/agent-keys/deepseek:stop', {
    method: 'POST',
    body: JSON.stringify({ bindingId: target.bindingId, operationId }),
  })
}

export interface FillRequest {
  /** 智能体发来的填写卡；从机器设置等处直接打开时没有。 */
  decisionId?: string
  intent: 'setup' | 'replace'
  /** 打开时看到的那把钥匙；第一次填写是 null（字段照样带上）。服务端发现已经变了就回 conflict。 */
  expected?: AgentKeyVersion | null
  key: string
}
export interface FillReceipt {
  keyVersion?: AgentKeyVersion
}

/**
 * 在云鸢里填写 / 更换密钥：值只在请求体里出现一次，不缓存（no-store），调用方用完即清。
 * 同一次保存不自动重试：网络断在服务端已保存之后，再点一次会因钥匙已变而回 conflict，界面据此读回现状。
 */
export async function fillAgentKey(req: FillRequest): Promise<FillReceipt> {
  if (import.meta.env.DEV && config.mock) return (await import('./agentKeyMock')).mockFill(req)
  return call<FillReceipt>('/agent-keys/deepseek/fill', {
    method: 'POST',
    cache: 'no-store',
    // 带卡号：省略 expected，由 relay 用卡上记的基线做条件更新（发 null 会被当成「打开时没有钥匙」，与卡上的旧钥匙对不上回 409）。
    // 本人直填：expected 一定带上，第一次填写是 null。
    body: JSON.stringify({ decisionId: req.decisionId || undefined, intent: req.intent, expected: req.decisionId ? req.expected : (req.expected ?? null), key: req.key }),
  })
}
