// 模型选择器的数据整理：只按契约字段（relay 给的目录视图里的 group / provider / providerLabel / label / planner）分组与显示，
// 不从取值里拆厂商，也不认识任何具体智能体或模型；新出现、认不出的取值进默认组、原样显示、照常可选。
//   pickSections   —— 清单 → 单列表的小标题与行：`group` → `providerLabel`（没有显示名的来源写「其他来源」）→ 默认组（无标题）；
//                     组与组按首次出现的顺序、组内按上报顺序；只有一个组时不带小标题。
//   shownModelName —— 选中后（芯片、页头）的显示：只写模型名；同一清单里同名模型分属不同厂商时写「厂商 · 模型」。
//   catalogOf      —— 把一行清单（目录视图 + models + 显示名表）整理成选择器要的目录项。
//   rowOfChoices / rowOfReadiness —— 会话自报的 choices、就绪检查换成「机器 × 智能体」那一行（深度与能否换模型的判断用），
//                     只把契约字段（group / provider / providerLabel / label / planner）原样搬进目录项，不自己分组。
import { locale, t } from '../i18n'
import type { ModelOption } from '../api/workflows'
import type { ReadinessCatalog, RuntimeChoices } from '../wire/events'
import type { ModelCatalogOption, ModelGroup } from '../wire/modelKey'
import { modelDisplayName } from './modelLabel'

interface PickRow {
  /** 完整规范键（点选交出去的就是它）。 */
  key: string
  name: string
  /** 「协作模式」这类项里智能体上报的规划模型显示名，没有为空串。 */
  planner: string
}
interface PickSection {
  id: string
  /** 小标题；空串 = 不显示（只有一个组、或默认组）。 */
  title: string
  rows: PickRow[]
}

/** 一个目录项的来源：契约里显式给的 provider，没有就用 providerLabel；都没有 = 没有来源。 */
const sourceOf = (o: ModelCatalogOption): string => o.provider || o.providerLabel || ''
const nameOf = (o: ModelCatalogOption): string => o.label || o.model || o.key

function groupTitle(g: ModelGroup): string {
  const l = g.label
  return locale.value === 'en' ? l.en || l.zh : l.zh || l.en
}

/**
 * 来源的显示名：契约给了 providerLabel 就用它；有来源却没有显示名的写「其他来源」，
 * 清单里有两个以上这样的来源时按首次出现的顺序写成「其他来源 1 / 2」。
 */
function sourceNamer(options: readonly ModelCatalogOption[]): (o: ModelCatalogOption) => string {
  const named = new Map<string, string>()
  for (const o of options) {
    const s = sourceOf(o)
    if (s && o.providerLabel && !named.has(s)) named.set(s, o.providerLabel)
  }
  const unnamed: string[] = []
  for (const o of options) {
    const s = sourceOf(o)
    if (s && !named.has(s) && !unnamed.includes(s)) unnamed.push(s)
  }
  return (o) => {
    const s = sourceOf(o)
    if (!s) return ''
    const n = named.get(s)
    if (n) return n
    return unnamed.length > 1 ? t('model.provider.unknown_n', { n: unnamed.indexOf(s) + 1 }) : t('model.provider.unknown')
  }
}

/** 清单 → 单列表：小标题 + 行。分组只认契约字段。 */
export function pickSections(options: readonly ModelCatalogOption[]): PickSection[] {
  const source = sourceNamer(options)
  const order: PickSection[] = []
  const byId = new Map<string, PickSection>()
  for (const o of options) {
    const s = sourceOf(o)
    const id = o.group ? `g:${o.group.key}` : s ? `p:${s}` : 'default'
    let sec = byId.get(id)
    if (!sec) {
      sec = { id, title: o.group ? groupTitle(o.group) : source(o), rows: [] }
      byId.set(id, sec)
      order.push(sec)
    }
    if (!sec.rows.some((r) => r.key === o.key)) sec.rows.push({ key: o.key, name: nameOf(o), planner: o.planner ?? '' })
  }
  return order.length > 1 ? order : order.map((s) => ({ ...s, title: '' }))
}

/**
 * 选中后的显示：只写模型名；同一清单里有同名模型分属不同厂商时写「厂商 · 模型」（厂商没有显示名时写「其他来源」/「其他来源 1 / 2」）。
 * 清单里没有这个取值（例如会话里的当前模型已不在清单）时，用 labels（取值 → 名字）或取值本身的通用写法。
 */
export function shownModelName(options: readonly ModelCatalogOption[], key: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  if (!key) return ''
  const o = options.find((x) => x.key === key)
  if (!o) return modelDisplayName(key, labels)
  const name = nameOf(o)
  const clash = options.some((x) => x.key !== o.key && nameOf(x) === name && sourceOf(x) !== sourceOf(o))
  const vendor = clash ? sourceNamer(options)(o) : ''
  return vendor ? `${vendor} · ${name}` : name
}

/**
 * 一行清单的目录项：relay 给了目录视图就用它（缺的显示名用 labels 补），再把 models 里目录视图没有的取值补成最朴素的一项（不分组）；
 * 没有目录视图时整张清单都是最朴素的项，显示名取 labels，没有就用取值的通用写法。
 */
export function catalogOf(models: readonly string[], options: readonly ModelCatalogOption[] | undefined, labels?: Readonly<Record<string, string>> | null): ModelCatalogOption[] {
  const out: ModelCatalogOption[] = (options ?? []).map((o) => {
    const named = labels?.[o.key]
    return o.label || !named ? o : { ...o, label: named }
  })
  const seen = new Set(out.map((o) => o.key))
  for (const m of models) {
    if (!m || seen.has(m)) continue
    seen.add(m)
    out.push({ key: m, model: m, label: modelDisplayName(m, labels) })
  }
  return out
}

/** 会话自报的 choices → 目录项：分组、厂商、显示名、规划模型都取它上报的字段。 */
function choicesCatalog(choices: RuntimeChoices | undefined): ModelCatalogOption[] {
  const out: ModelCatalogOption[] = []
  const seen = new Set<string>()
  for (const m of choices?.models ?? []) {
    if (seen.has(m.value)) continue
    seen.add(m.value)
    out.push({
      key: m.value,
      model: m.value,
      ...(m.label ? { label: m.label } : {}),
      ...(m.provider ? { provider: m.provider } : {}),
      ...(m.providerLabel ? { providerLabel: m.providerLabel } : {}),
      ...(m.group ? { group: m.group } : {}),
      ...(m.planner ? { planner: m.planner } : {}),
    })
  }
  return out
}

/** 就绪检查的清单 → 目录项（同样只搬契约字段）。 */
function readinessCatalog(c: ReadinessCatalog): ModelCatalogOption[] {
  const out: ModelCatalogOption[] = []
  const seen = new Set<string>()
  for (const m of c.models) {
    if (seen.has(m.id)) continue
    seen.add(m.id)
    out.push({
      key: m.id,
      model: m.model || m.id,
      ...(m.label ? { label: m.label } : {}),
      ...(m.provider ? { provider: m.provider } : {}),
      ...(m.providerLabel ? { providerLabel: m.providerLabel } : {}),
      ...(m.group ? { group: m.group } : {}),
    })
  }
  return out
}

/** 会话自报的 choices 换成「机器 × 智能体」那一行：只搬字段（深度只知道当前模型的档位，别的模型的档位换过去才知道）。 */
export function rowOfChoices(machineId: string, agent: string, choices: RuntimeChoices, currentModel: string): ModelOption {
  const options = choicesCatalog(choices)
  const models = options.map((o) => o.key)
  return {
    machineId,
    agent,
    online: true,
    upgradeRequired: false,
    supported: true,
    readState: 'ok',
    models,
    modelOptions: options,
    ...(currentModel && models.includes(currentModel) ? { modelEfforts: { [currentModel]: (choices.efforts ?? []).map((e) => e.value) } } : {}),
  }
}

/** 就绪检查的清单换成「机器 × 智能体」那一行：只搬字段（取值、默认模型、各模型的深度、目录项）。 */
export function rowOfReadiness(machineId: string, agent: string, c: ReadinessCatalog): ModelOption {
  const options = readinessCatalog(c)
  const seen = new Set(options.map((o) => o.key))
  const models = c.models.filter((m) => seen.delete(m.id))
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
    ...(options.length ? { modelOptions: options } : {}),
  }
}
