// 对话的「模型 · 深度」快照在界面上怎么说。
// 快照是对话创建时由 relay 写死的具体取值（只有真实切换成功才改），网页只读它：
//   · 页头、输入框按钮、成员列表读的都是 session.runtimeOptions，不再拿 session.model / session.effort 兜底，
//     更不拿账号默认、档位或机器配置去推——读不到就是「未知」，并带原因码（relay 只回码，文案在 modelSnap.*）。
//   · 模型读不到时一律写「模型未知」，页头与按钮不留空白；深度只在 relay 明说读不到时才写「深度未知」
//     （有的智能体本来就没有深度这一项，不该冒出一句「深度未知」）。
import { t, type MessageKey } from '../i18n'
import type { ModelUnknownReason, RuntimeOptions } from '../wire/events'
import { effortLevelName, modelDisplayName } from './modelLabel'

const REASONS: readonly ModelUnknownReason[] = ['evidence_pending', 'evidence_unavailable', 'managed_settings', 'alias_unresolved', 'alias_pending', 'env_override']

function reasonOf(code: string | undefined): ModelUnknownReason | '' {
  return REASONS.find((r) => r === code) ?? ''
}

export interface SnapshotText {
  /** 「Opus 5.5 · 高」；模型读不到时是「模型未知 · 高」，不会是空串。 */
  label: string
  /** 悬停文字：已知值附原样取值，未知值附原因。 */
  title: string
  modelUnknown: boolean
  effortUnknown: boolean
}

type SnapshotSource = { runtimeOptions?: Pick<RuntimeOptions, 'model' | 'modelLabel' | 'effort' | 'modelUnknown' | 'effortUnknown' | 'modelState' | 'effortState' | 'modelReason' | 'effortReason'> | null }

/** 页头 / 输入框按钮 / 成员列表共用：只读 runtimeOptions 这一份快照。 */
export function snapshotText(s: SnapshotSource, labels?: Readonly<Record<string, string>> | null): SnapshotText {
  const ro = s.runtimeOptions ?? undefined
  const model = (ro?.model ?? '').trim()
  const effort = (ro?.effort ?? '').trim()
  // 按项读 relay 给的 modelState / effortState 与原因；旧 relay 没有这几项时退回看取值与 modelUnknown / effortUnknown。
  const modelUnknown = !model // 页头从不留白：没有具体取值就一定写「模型未知」
  const modelWhy = reasonOf(ro?.modelReason) || reasonOf(ro?.modelUnknown)
  const effortWhy = reasonOf(ro?.effortReason) || reasonOf(ro?.effortUnknown)
  const effortReason = !effort ? effortWhy : ''
  const effortUnknown = !effort && (ro?.effortState ? ro.effortState === 'unknown' : effortReason !== '')
  // 会话自己带的显示名（创建时后台写下的）优先；没有再按清单查；都没有就是原样取值。
  const modelPart = model ? ro?.modelLabel?.trim() || modelDisplayName(model, labels) : t('modelSnap.modelUnknown')
  const effortPart = effort ? effortLevelName(effort) : effortUnknown ? t('modelSnap.effortUnknown') : ''
  const lines: string[] = []
  if (model) lines.push(model === modelPart ? modelPart : `${modelPart}（${model}）`)
  else lines.push(`${t('modelSnap.modelUnknown')}：${t(`modelSnap.reason.${modelWhy || 'generic'}` as MessageKey)}`)
  if (effort) {
    const name = effortLevelName(effort)
    lines.push(name === effort ? name : `${name}（${effort}）`)
    // 取值有、但来自这台电脑上的环境设置：照实说一句，不当成用户在云鸢里选的。
    if (ro?.effortReason === 'env_override') lines.push(t('modelSnap.effortKnownNote.env_override'))
  } else if (effortUnknown) {
    lines.push(`${t('modelSnap.effortUnknown')}：${t(`modelSnap.effortReason.${effortReason || 'generic'}` as MessageKey)}`)
  }
  return { label: [modelPart, effortPart].filter(Boolean).join(' · '), title: lines.join('\n'), modelUnknown, effortUnknown }
}
