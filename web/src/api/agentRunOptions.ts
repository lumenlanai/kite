// 机器接口：请某台机器现在去问某一家 CLI 要可选的模型与思考深度清单。

import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}` }
}

/**
 * 一次「问这台机器上的这一家 CLI 要可选清单」的结果。
 *
 * 🔴 三种结局界面上要说不同的话，**不能都渲染成一个空下拉**：
 * `ok` 问到了（清单仍可能是空的 = 这家给不出可列的清单）；`unsupported` 云鸢还没有已核实的
 * 读法能问这一家；`unavailable` 这一次没问成（离线、超时、起不来）——那时**绝不显示上一次的清单**。
 */
export interface AgentRunOptions {
  status: 'ok' | 'unsupported' | 'unavailable'
  models: string[]
  efforts: string[]
  /** 失败成因的语义码（内部判据），界面按码查自己的话，不直接显示它。 */
  code?: string
}

/**
 * 请那台机器现在就去问那一家 CLI 要一份清单（用户在设置里点「刷新」时走这里）。
 *
 * 目标机要为此起一个真的 CLI 进程、约十几秒（不发 prompt、零推理、零计费），
 * 所以粒度是「这台机器 × 这一家」，不是整机重探。
 */
export async function refreshAgentRunOptions(
  machineId: string,
  agent: string,
): Promise<AgentRunOptions> {
  const stringArray = (value: unknown): string[] =>
    Array.isArray(value) ? value.filter((item): item is string => typeof item === 'string') : []
  if (config.mock) {
    // mock 下按 agent 名给两种形态，好让验收把「有清单」与「要手填」两条路都走到。
    return agent === 'claude'
      ? { status: 'ok', models: ['opus[1m]', 'fable', 'sonnet', 'haiku'], efforts: ['low', 'medium', 'high', 'xhigh', 'max'] }
      : { status: 'unsupported', models: [], efforts: [], code: 'no_verified_reader' }
  }
  const resp = await fetch(
    `${config.apiBase}/machines/${encodeURIComponent(machineId)}/agents/${encodeURIComponent(agent)}/run-options`,
    { method: 'POST', headers: await authHeaders() },
  )
  const raw = (await resp.json().catch(() => ({}))) as Record<string, unknown>
  if (!resp.ok) {
    // 服务端只回码不回文案：这里把码原样带回去，界面按码查它自己的话。
    return {
      status: 'unavailable',
      models: [],
      efforts: [],
      code: typeof raw.code === 'string' ? raw.code : 'probe_failed',
    }
  }
  const status = raw.status
  return {
    status: status === 'ok' || status === 'unsupported' ? status : 'unavailable',
    models: stringArray(raw.models),
    efforts: stringArray(raw.efforts),
    code: typeof raw.code === 'string' ? raw.code : undefined,
  }
}
