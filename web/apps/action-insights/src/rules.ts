// 守则：读写的形状与显示用的说法。场景只存编码，错误只给编码，显示一律查文案。
import { errorCode, readTool, ToolError } from './api'
import { locale, t, type MessageKey } from './i18n'
import type { KiteApp } from '../../../packages/kite-app-ui/src'

export const SCENES = ['host', 'dispatch', 'merge_ci', 'ui_copy', 'release', 'design', 'member']
export const LINE_MAX = 60
export const DETAIL_MAX = 600
export const SCENES_MAX = 3
export const MERGE_MAX = 5

export interface RuleSource { kind: string; id: string; label?: string; at?: string }
export interface Rule {
  id: string
  seq: number
  oneLine: string
  detail?: string
  scenes: string[]
  sources?: RuleSource[]
  status?: string
  mergedInto?: string
  version: number
  lastInjected?: { codename: string; at: string }
  flags?: { flag: string; idleStreak?: number }[]
}
export interface RuleList { rules?: Rule[]; inUse?: number; retired?: number; limit?: number }
export type Candidate = Pick<Rule, 'id' | 'seq' | 'oneLine'>

export const listRules = (app: KiteApp, args: Record<string, unknown>) => readTool<RuleList>(app, 'kite_list_rules', args)
export const readRule = async (app: KiteApp, ruleId: string) => (await listRules(app, { ruleId })).rules?.[0]

export const sceneName = (scene: string): string => (SCENES.includes(scene) ? t(`rules.scene.${scene}` as MessageKey) : scene)
export const lineLength = (text: string): number => [...text.trim()].length

const ERRORS: Record<string, MessageKey> = {
  rule_limit_reached: 'rules.err.limit',
  rule_conflict: 'rules.conflict.title',
  rule_version_conflict: 'rules.err.changed',
  rule_line_required: 'rules.field.lineRequired',
  rule_line_too_long: 'rules.field.lineTooLong',
  rule_detail_too_long: 'rules.field.detailTooLong',
  rule_scene_required: 'rules.field.sceneRequired',
  rule_scene_invalid: 'rules.field.sceneTooMany',
  rule_source_required: 'rules.field.sourceRequired',
  rule_source_invalid: 'rules.field.sourceInvalid',
  rule_source_not_found: 'rules.field.sourceInvalid',
  secret_like_content: 'rules.field.forbidden',
  rule_content_forbidden: 'rules.field.forbidden',
  app_permission_required: 'rules.permission',
}
export const ruleError = (error: unknown, fallback: MessageKey): string => t(ERRORS[errorCode(error)] ?? fallback)

/** 与服务端同一口径：长度 2 以上的英文数字词，加上相邻两字。 */
function tokens(text: string): Set<string> {
  const low = text.toLowerCase()
  const out = new Set(low.match(/[a-z0-9]{2,}/g) ?? [])
  for (const run of low.match(/\p{Script=Han}+/gu) ?? []) {
    const chars = [...run]
    for (let i = 0; i + 1 < chars.length; i++) out.add(chars[i] + chars[i + 1])
  }
  return out
}
function similarity(a: string, b: string): number {
  const [x, y] = [tokens(a), tokens(b)]
  return [...x].filter((word) => y.has(word)).length / Math.max(1, Math.min(x.size, y.size))
}

/** 撞上的是哪几条：服务端给了就用它的；没给就重读在用的，按同一口径找。 */
export async function conflictsOf(app: KiteApp, error: unknown, draft: { oneLine: string; scenes: string[] }, skip: string[]): Promise<Candidate[]> {
  const given = error instanceof ToolError ? error.data?.candidates : undefined
  if (Array.isArray(given) && given.length) return given as Candidate[]
  const score = (rule: Rule) => similarity(draft.oneLine, rule.oneLine)
  return ((await listRules(app, { state: 'in_use' })).rules ?? [])
    .filter((rule) => !skip.includes(rule.id) && rule.scenes.some((s) => draft.scenes.includes(s)) && score(rule) >= 0.3)
    .sort((a, b) => score(b) - score(a) || a.seq - b.seq)
}

export function sourceText(rule: Rule): string {
  const [first, ...rest] = rule.sources ?? []
  if (!first) return ''
  const name = first.label || t('rules.source.unnamed')
  return t('rules.source', { name: rest.length ? `${name} ${t('rules.source.more', { n: rest.length })}` : name })
}

export function lastUsed(rule: Rule): string {
  const at = new Date(rule.lastInjected?.at ?? '')
  if (!rule.lastInjected || Number.isNaN(at.getTime())) return t('rules.neverUsed')
  return t('rules.lastUsed', { name: rule.lastInjected.codename, date: at.toLocaleDateString(locale.value === 'en' ? 'en-US' : 'zh-CN', { month: 'numeric', day: 'numeric' }) })
}
