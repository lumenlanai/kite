// DeepSeek 就绪检查的纯投影：relay 给的 AgentReadiness → 面板要画哪几行、「开始」能不能点、模型与深度下拉的清单。
// 这里没有任何自己的名单：模型清单、显示名、能否看图都只认检查结果里的 catalog。
import type { AgentReadiness, ReadinessCatalog, ReadinessItem, ReadinessItemID, ReadinessModel } from '../wire/events'

/** 团队版的模型多带供应商与厂商的显示名（三层下拉）。个人版没有这两项。 */
export type TeamReadinessModel = ReadinessModel & { provider?: string; family?: string }
import type { ModelGroup, ModelOption } from '../api/workflows'
import type { DSRErrorCode } from '../wire/dsrRegistry'
import { knownCode } from './dsrFailure'

/** 一项缺了什么：用来查文案和下一步按钮的云鸢码（就绪检查码，不是本轮失败码）。 */
export interface ReadinessGap {
  id: ReadinessItemID
  state: 'failed' | 'unknown'
  code: DSRErrorCode
  detail?: ReadinessItem['detail']
}

const ITEM_ORDER: readonly ReadinessItemID[] = ['runtime', 'key_bound', 'key_exchange', 'key_valid', 'balance', 'catalog']

/** 某项没带码时按项给一个默认码，保证不会有「失败了却不知道说什么」的一行。 */
const DEFAULT_CODE: Record<ReadinessItemID, DSRErrorCode> = {
  runtime: 'runtime_missing',
  key_bound: 'key_missing',
  key_exchange: 'key_presence_required',
  key_valid: 'key_invalid',
  balance: 'quota_exhausted',
  catalog: 'catalog_unavailable',
}

export type ReadinessState = 'none' | 'ready' | 'blocked' | 'unknown'

export interface ReadinessView {
  /** none = 还没有结果（检查中或没查过）；ready = 六项全 ok；blocked = 至少一项 failed；unknown = 没有 failed 但有查不了的。 */
  state: ReadinessState
  gaps: ReadinessGap[]
  /** 「开始」能不能点：ready 与 unknown 可以（unknown 带提示），blocked 不行，none 由调用方按「检查中」处理。 */
  canStart: boolean
}

export function readinessView(r: AgentReadiness | null | undefined): ReadinessView {
  if (!r) return { state: 'none', gaps: [], canStart: false }
  const byId = new Map(r.items.map((i) => [i.id, i] as const))
  const gaps: ReadinessGap[] = []
  for (const id of ITEM_ORDER) {
    const item = byId.get(id)
    // 契约：完整结果含全部六项；缺项不能被当成 ok。
    if (!item) {
      gaps.push({ id, state: 'unknown', code: 'check_unavailable' })
      continue
    }
    // 团队版的「余额」一项是不适用（团队密钥由管理员管），按通过算、不画这一行。
    if (item.state === 'ok' || (item.state as string) === 'not_applicable') continue
    gaps.push({
      id,
      state: item.state === 'failed' ? 'failed' : 'unknown',
      code: item.code ? knownCode(item.code) : DEFAULT_CODE[id],
      ...(item.detail ? { detail: item.detail } : {}),
    })
  }
  if (gaps.length === 0) return { state: r.ready ? 'ready' : 'unknown', gaps, canStart: true }
  const failed = gaps.some((g) => g.state === 'failed')
  return { state: failed ? 'blocked' : 'unknown', gaps, canStart: !failed }
}

/** 结果有没有过期（过期后开对话前要重查一次）。 */
export function readinessExpired(r: AgentReadiness | null | undefined, now: number): boolean {
  return !r || now >= r.expiresAt
}

/**
 * groups：relay 在模型清单里按厂商分好的组（modelOptions 那一行的 modelGroups）。就绪检查的 catalog 不带分组，换成它之后分组会丢，
 * 所以把分组按 catalog 里确有的模型筛一遍再带上；一个都对不上就当没有（界面平铺）。
 */
export function catalogToModelOption(machineId: string, agent: string, c: ReadinessCatalog, groups?: readonly ModelGroup[]): ModelOption {
  const seen = new Set<string>()
  const models = c.models.filter((m) => (seen.has(m.id) ? false : (seen.add(m.id), true)))
  // 团队版：模型自带供应商与厂商，三层分组直接由清单算出（供应商 → 厂商 → 模型），不依赖别处读到的分组。
  const teamGroups = teamGroupsOf(models as TeamReadinessModel[])
  const kept = teamGroups ?? (groups ?? []).map((g) => ({ provider: g.provider, models: g.models.filter((id) => seen.has(id)) })).filter((g) => g.models.length > 0)
  return {
    machineId,
    agent,
    online: true,
    upgradeRequired: false,
    supported: true,
    readState: models.length ? 'ok' : 'never',
    models: models.map((m) => m.id),
    defaultModel: c.default.model,
    modelEfforts: Object.fromEntries(models.map((m) => [m.id, [...m.efforts]])),
    ...(kept.length ? { modelGroups: kept } : {}),
  }
}

function teamGroupsOf(models: readonly TeamReadinessModel[]): ModelGroup[] | null {
  if (!models.some((m) => m.provider)) return null
  const byProvider = new Map<string, Map<string, string[]>>()
  for (const m of models) {
    const provider = m.provider || m.id
    const fams = byProvider.get(provider) ?? new Map<string, string[]>()
    const family = m.family || ''
    fams.set(family, [...(fams.get(family) ?? []), m.id])
    byProvider.set(provider, fams)
  }
  return [...byProvider.entries()].map(([provider, fams]) => {
    const families = [...fams.entries()].filter(([f]) => f).map(([family, ids]) => ({ family, models: ids }))
    const all = [...fams.values()].flat()
    return families.length > 1 ? { provider, models: all, families } : { provider, models: all }
  })
}

/** 下拉里一个模型的显示名：只用检查结果给的 label；没有就退到原值（不替它起名）。 */
export function catalogLabel(c: ReadinessCatalog | null | undefined, id: string): string {
  return c?.models.find((m) => m.id === id)?.label || id
}

function catalogModel(c: ReadinessCatalog | null | undefined, id: string | null | undefined): ReadinessModel | null {
  return (id && c?.models.find((m) => m.id === id)) || null
}

/** 所选模型能不能看图：只认 catalog 的 image，没选模型按默认模型。 */
export function imageSupportOf(c: ReadinessCatalog | null | undefined, id: string | null | undefined): 'yes' | 'no' | 'unknown' {
  return catalogModel(c, id || c?.default.model)?.image ?? 'unknown'
}

/** 默认的深度：检查结果里的默认选择，仅当它对应的模型就是当前模型。 */
export function catalogDefaultEffort(c: ReadinessCatalog | null | undefined, id: string | null | undefined): string {
  if (!c) return ''
  return (id || c.default.model) === c.default.model ? c.default.effort : ''
}
