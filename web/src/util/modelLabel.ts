// 模型与思考深度在界面上的叫法。
//   agentModelLabel  —— 「模型 · 深度」一句话：Claude 显示产品名（Opus 5.5），GPT 型号原样（gpt-6.1-sol），深度用档位名（低 / 中 / 高 / 超高 / 最高）。
//   modelDisplayName —— 只取模型那一半（会话回报的取值：claude-sonnet-5-5 / sonnet / opus[1m] / gpt-6.1-sol / deepseek/deepseek-v4.1 /
//                       DeepSeek 的 ["deepseek-official","deepseek-flash"]）。手头有这台电脑的模型清单时，调用方把「取值 → 清单里的名字」传进来优先用。
//   effortLevelName  —— 深度取值的档位名（none 不思考、minimal 极低、low 低、medium 中、high 高、xhigh 超高、max 最高）；
//                       滑块与「模型 · 深度」标签共用这一份，界面上不显示 xhigh 这类原值，表外取值才显示原名。
// 口径变更：10-22 的 #1650 曾按「一律用智能体自己的叫法」把深度改回原样（high / xhigh）并删掉 effortDisplay；
// 2026-10-24、用户评审通过，改用上面这份档位名，以本表为准。
// 深度档位清单只取 daemon 上报的 supportedAgents[].efforts，这里不写死；认不出的取值原样给。
// 原样取值由调用方放进悬停提示，界面上只显示可读名。

import { t, type MessageKey } from '../i18n'
import { effortTierKey, effortTierRank } from '../wire/effortTiers'

const CLAUDE_FAMILY: Record<string, string> = { opus: 'Opus', sonnet: 'Sonnet', haiku: 'Haiku', fable: 'Fable' }

/** DeepSeek（DSH）的取值是 JSON 数组字符串 ["<服务商>","<模型>"]：恰好两段非空字符串才认，返回 [服务商, 模型]；认不了返回 null。 */
function parsePair(raw: string): [string, string] | null {
  if (!raw.startsWith('[')) return null
  try {
    const v: unknown = JSON.parse(raw)
    if (Array.isArray(v) && v.length === 2 && v.every((x) => typeof x === 'string' && x.trim() !== '')) return [(v[0] as string).trim(), (v[1] as string).trim()]
  } catch {
    // 不是 JSON：按原样往下走。
  }
  return null
}

/** DeepSeek 取值里模型那一段；认不了返回空串。 */
function pairModel(raw: string): string {
  return parsePair(raw)?.[1] ?? ''
}

/**
 * labels：取值 → 这台电脑模型清单里的名字（例如 DeepSeek-V4.1-Flash）；命中就直接用，没有清单或没命中走下面的通用写法。
 */
export function modelDisplayName(raw: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  let m = (raw ?? '').trim()
  if (!m) return ''
  const named = labels?.[m]
  if (named) return named
  m = pairModel(m) || m
  // 1M 上下文的写法：opus[1m]、claude-opus-5-5[1m]。
  let suffix = ''
  const ctx = /\[(\d+[km])\]$/i.exec(m)
  if (ctx) {
    suffix = ` ${ctx[1]!.toUpperCase()}`
    m = m.slice(0, ctx.index)
  }
  const lower = m.toLowerCase()
  // claude-opus-5-5 / claude-sonnet-5-5-20261001 / claude-opus-4.8
  const claude = /^(?:claude-)?(opus|sonnet|haiku|fable)(?:-(\d+)(?:[-.](\d+))?)?(?:-\d{8})?$/.exec(lower)
  if (claude) {
    const [, fam, major, minor] = claude
    const ver = major ? ` ${major}${minor ? `.${minor}` : ''}` : ''
    return `${CLAUDE_FAMILY[fam!]}${ver}${suffix}`
  }
  // Codex 自己就叫 gpt-6.1-sol 这样的写法，原样显示。
  if (/^gpt-/.test(lower)) return `${m}${suffix}`
  // 带服务商前缀的（opencode：deepseek/deepseek-v4.1）只留模型那一段。
  const slash = m.lastIndexOf('/')
  return `${slash >= 0 ? m.slice(slash + 1) : m}${suffix}`
}

/**
 * 两级清单的厂商那一段，按厂商聚合的智能体共用：OpenCode 取值 `<厂商>/<模型>` 取第一个斜杠之前，DeepSeek 取值 `["<厂商>","<模型>"]` 取第一项；认不出返回空串。
 * 斜杠只按**第一个**切：模型名本身带斜杠（经聚合平台转接的 `厂商/上游/模型`）时，其余斜杠留在模型里。两级清单的组名、芯片上的「厂商 · 模型」都用它。
 */
export function modelGroupLabel(raw: string | null | undefined): string {
  const m = (raw ?? '').trim()
  const pair = parsePair(m)
  if (pair) return pair[0]
  const slash = m.indexOf('/')
  return slash > 0 ? m.slice(0, slash) : ''
}

/**
 * 与 modelGroupLabel 配对：组内模型行 / 芯片上的模型那一段。手头有这台电脑的模型清单（取值 → 名字，DeepSeek 的显示名）时优先用它；
 * 否则 DeepSeek 取第二项、OpenCode 取第一个斜杠之后（带斜杠的原样留着）；没有厂商前缀就是整段。界面上不出现 JSON 原文。
 */
export function modelNameInGroup(raw: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  const m = (raw ?? '').trim()
  const named = labels?.[m]
  if (named) return named
  const pair = parsePair(m)
  if (pair) return pair[1]
  return modelGroupLabel(m) ? m.slice(m.indexOf('/') + 1) : m
}

/** 浮卡分两层的判据：有两个以上厂商。只有一个厂商（或没有分组）时平铺、芯片只写模型。 */
export function isLayeredGroups(groups: readonly unknown[] | null | undefined): boolean {
  return (groups?.length ?? 0) > 1
}

/** 芯片、浮卡头一行上的写法：「厂商 · 模型」（zai-coding-plan · glm-5.3、deepseek-official · DeepSeek V4.1 Flash）；取值里没有厂商时就是模型本身。 */
export function groupedModelLabel(raw: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  const provider = modelGroupLabel(raw)
  const name = modelNameInGroup(raw, labels)
  return provider ? `${provider} · ${name}` : name
}

const LEVEL_KEYS: Record<string, MessageKey> = {
  none: 'newSession.effort.level.none',
  minimal: 'newSession.effort.level.minimal',
  low: 'newSession.effort.level.low',
  medium: 'newSession.effort.level.medium',
  high: 'newSession.effort.level.high',
  xhigh: 'newSession.effort.level.xhigh',
  max: 'newSession.effort.level.max',
}

/** 深度取值的档位名；表外取值（某家日后新出的档位）显示原名，不编造。 */
export function effortLevelName(value: string | null | undefined): string {
  const raw = (value ?? '').trim()
  // off 与 none 是同一档（各家对最低一档的叫法不同），经 wire/effortTiers 的别名折成规范名再查文案。
  const tier = effortTierKey(raw)
  return tier ? t(LEVEL_KEYS[tier]!) : raw
}

/**
 * 把智能体报上来的深度档位按高低排好（低在前）：认得的按档位次序，认不出的保持原来的先后接在后面。
 * 只调整顺序，不增不减、不改写取值——画滑块用，提交给服务端的仍是原样档位。
 */
export function sortEffortChoices(choices: readonly string[]): string[] {
  const rank = (e: string) => {
    const i = effortTierRank(e)
    return i < 0 ? Number.MAX_SAFE_INTEGER : i
  }
  return choices
    .map((value, order) => ({ value, order, rank: rank(value) }))
    .sort((a, b) => a.rank - b.rank || a.order - b.order)
    .map((x) => x.value)
}

/**
 * 换模型后原来的档位不在新清单里：落到新清单里「不高于原档」的最高一档（新建会话与对话中途换模型同一条规则）。
 * 原档还在就原样返回；新清单为空（这个模型不能调深度）或没有任何一档不高于原档时返回空串，由调用方按「默认 / 不改」处理。
 * 认不出的档位（表外）不参与比高低，原档是表外取值而新清单没有它时同样返回空串。
 */
export function fitEffort(old: string | null | undefined, choices: readonly string[]): string {
  const cur = (old ?? '').trim()
  if (!cur || choices.length === 0) return ''
  if (choices.includes(cur)) return cur
  const rank = effortTierRank
  const curRank = rank(cur)
  if (curRank < 0) return ''
  const below = choices.filter((c) => rank(c) >= 0 && rank(c) <= curRank).sort((a, b) => rank(b) - rank(a))
  return below[0] ?? ''
}

/**
 * 「模型 · 深度」：页头、成员行、会话行、新建、陪同、启动弹框、默认档与派活分档等一切展示处都走这里。
 * 缺哪一半就只写另一半；两样都缺返回空串。只用于显示：提交给服务端的仍是原样取值。
 */
export function agentModelLabel(model: string | null | undefined, effort: string | null | undefined, labels?: Readonly<Record<string, string>> | null): string {
  return [modelDisplayName(model, labels), effortLevelName(effort)].filter(Boolean).join(' · ')
}
