// 起会话可选的模型（派发会话可选模型）。
//
// 选项**只**来自服务端给的「这台机器上这一家能选哪些」（它按那个 CLI 自报的清单算，模型名保留原名，
// 并且只对真机核实过的智能体开放）。空清单 = 只能用智能体默认：下拉里只有「智能体默认」、不可选别的，也不编一个出来。
// 请求失败交给共享仓区分；保留已经读到的清单。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { parseEffortOptions, parseModelOptions, type EffortOption, type ModelOption } from './workflows'
import { buildMockEffortOptions, buildMockModelOptions } from './modelOptionsMock'
import type { AgentCaps } from '../wire/events'
import type { AgentInfo } from '../wire/view'

export type { ModelOption, EffortOption }

/** 在清单里找 机器 × 智能体 那一行；没有就是没有清单。 */
export function modelOptionFor(options: readonly ModelOption[], machineId: string | null | undefined, agent: string | null | undefined): ModelOption | null {
  if (!machineId || !agent) return null
  return options.find((o) => o.machineId === machineId && o.agent === agent) ?? null
}

/** 起会话弹框要的两份下拉：模型与思考深度（陪同 / 交互会话可选的那一份），同一次请求拿齐。 */
export async function fetchRunOptions(): Promise<{ models: ModelOption[]; efforts: EffortOption[] }> {
  if (import.meta.env.DEV && config.mock) {
    const { useFleetStore } = await import('../stores/fleet')
    const machines = useFleetStore().activeMachines
    return withModelEfforts({ models: buildMockModelOptions(machines), efforts: buildMockEffortOptions(machines) })
  }
  {
    const token = await accessToken()
    const resp = await fetch(`${config.apiBase}/model-options`, {
      headers: { Authorization: `Bearer ${token}` },
      cache: 'no-store',
    })
    if (!resp.ok) throw new Error('model_options_unavailable')
    const body = (await resp.json()) as { modelOptions?: unknown; effortOptions?: unknown }
    return withModelEfforts({ models: parseModelOptions(body.modelOptions), efforts: parseEffortOptions(body.effortOptions) })
  }
}

/** DeepSeek 此刻不能换模型的原因：没配密钥（读过没读成，原因码 dsh_key_missing）/ 这台电脑上的云鸢要更新（upgradeRequired）。别的家、能用时 = null。 */
export type DshBlock = 'dsh_key_missing' | 'dsh_update_required'
export function dshBlockOf(row: ModelOption | null | undefined): DshBlock | null {
  if (!row) return null
  if (row.upgradeRequired) return 'dsh_update_required'
  if (row.readState === 'failed' && row.reason === 'dsh_key_missing') return 'dsh_key_missing'
  return null
}

/** 成因码 → 说给用户听的话的 i18n key。认不出的码一律用笼统的那句，不把码本身显示出来。 */
export function modelReadNoticeKey(
  reason: string | undefined,
): 'modelRead.needsLogin' | 'modelRead.customModel' | 'modelRead.policy' | 'modelRead.failed' {
  switch (reason) {
    case 'needs_login':
      return 'modelRead.needsLogin'
    case 'custom_model_only':
      return 'modelRead.customModel'
    case 'models_unavailable_policy':
      return 'modelRead.policy'
    default:
      return 'modelRead.failed'
  }
}

/** 某台电脑上某个智能体那一行的能力（电脑没报 / 没这个智能体 = undefined）。 */
export function agentCapsOf(machines: readonly { id: string; agents?: readonly Pick<AgentInfo, 'name' | 'caps'>[] }[], machineId: string | null | undefined, agent: string | null | undefined): AgentCaps | undefined {
  if (!machineId || !agent) return undefined
  return machines.find((m) => m.id === machineId)?.agents?.find((a) => a.name === agent)?.caps
}

/**
 * 按模型取档位的家（OpenCode、通用 ACP 智能体）：同一台电脑上它的深度因模型而异，没有「这个智能体能选哪些」的扁平清单。
 * 判的是这台电脑上报的该智能体能力（caps.perModelEfforts），不是服务端这一刻给没给表——旧版本 / 判不出的电脑也不能拿扁平清单去充数。
 */
export function effortByModel(caps: Pick<AgentCaps, 'perModelEfforts'> | null | undefined): boolean {
  return !!caps?.perModelEfforts
}

/**
 * 这一家在这个模型上的深度档位：核实过该模型自己的清单就用它（空 = 不能调），否则用这一家的整张清单 base。
 * base 是这台电脑 × 这一家的整张清单（effortChoicesFor 的结果）；row 只要带 modelEfforts 就行（行动启动预览也用）。
 * 按模型取档位的家（OpenCode）base 恒为空：没选模型、模型不在表里，都是「不提供深度选择」，不拿别的模型的档位充数。
 */
export function effortChoicesForModel(
  row: Pick<ModelOption, 'modelEfforts'> | null | undefined,
  base: readonly string[],
  model: string | null | undefined,
): string[] {
  const own = model ? row?.modelEfforts?.[model] : undefined
  return own ? [...own] : [...base]
}

/**
 * 在清单里找 机器 × 智能体 那一行的陪同可选深度（这一家整张清单）；没有就是没有清单。
 * 按模型取档位的家没有整张清单，恒为空——它的档位只从所选模型的 modelEfforts 里来。
 */
export function effortChoicesFor(options: readonly EffortOption[], machineId: string | null | undefined, agent: string | null | undefined, caps?: Pick<AgentCaps, 'perModelEfforts'> | null): string[] {
  if (!machineId || !agent || effortByModel(caps)) return []
  return [...(options.find((o) => o.machineId === machineId && o.agent === agent)?.companion ?? [])]
}

/**
 * 按模型取档位的家的各模型档位服务端放在深度清单那一行（effortOptions[].modelEfforts），其它家放在模型清单的行上。
 * 读回来时把前者并到同一台电脑同一家的模型行上：之后全站只认模型行的 modelEfforts，一种取法。
 */
function withModelEfforts(rows: { models: ModelOption[]; efforts: EffortOption[] }): { models: ModelOption[]; efforts: EffortOption[] } {
  const tables = new Map<string, Record<string, string[]>>()
  for (const e of rows.efforts) if (e.modelEfforts) tables.set(`${e.machineId}\n${e.agent}`, e.modelEfforts)
  if (tables.size === 0) return rows
  return {
    efforts: rows.efforts,
    models: rows.models.map((m) => {
      const table = tables.get(`${m.machineId}\n${m.agent}`)
      return table ? { ...m, modelEfforts: table } : m
    }),
  }
}

/** 这台电脑上这一家的深度选择为什么不能用：需要先更新云鸢，还是这家这台电脑本来就不开放。能用 / 不是按模型取档位的家 = null。 */
export type EffortBlock = 'upgrade' | 'unsupported'

export function effortBlockFor(row: ModelOption | null | undefined, caps: Pick<AgentCaps, 'perModelEfforts'> | null | undefined): EffortBlock | null {
  if (!effortByModel(caps) || !row) return null
  if (row.upgradeRequired) return 'upgrade'
  return row.supported ? null : 'unsupported'
}

/** 这个模型不支持权限档「自动」（只认真机核实过的）。 */
export function modelLacksAutoPermission(row: ModelOption | null | undefined, model: string | null | undefined): boolean {
  return !!model && row?.modelNotes?.[model]?.autoPermission === false
}
