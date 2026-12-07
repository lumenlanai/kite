// 云鸢自拟的五类封闭决策卡（同意才执行 / 强制结束 / 放弃一条达成条件 / 这次不做 / 修改达成条件）的选项按码出话：
// relay 在卡上给 optionCodes（与 options 同长同序），界面按码查本语言的文案、点选时回码；
// 库里与旧版网页看到的仍是中文原文。智能体自己发的卡不带码，选项照原文显示、回原文。
// 加大卡的两个码在通用码表里只显示「先清理 / 加大」，不带「加大到 X」（那个要用到卡上的数字，只在专用卡里出）。
// 🔴 认不出的码不显示：码是内部字段，漏到界面上就是缺陷，所以回落原文。
import { t, type MessageKey } from '../i18n'
import type { DecisionView } from '../wire/events'

interface DecisionOptionItem {
  /** 按钮上显示的话。 */
  label: string
  /** 点下去回给服务端的值：有码回码，没码回原文。 */
  value: string
}

// 「同意 / 不同意」「同意修改 / 不同意」与既有的文案共用同一条，不另建重复键。
const CHOICE_LABEL_KEYS: Record<string, MessageKey> = {
  'approval.approve': 'decision.approval.approve',
  'approval.decline': 'decision.approval.decline',
  'force_end.keep_open': 'decision.choice.force_end.keep_open',
  'force_end.force': 'decision.choice.force_end.force',
  'criterion_drop.keep': 'decision.choice.criterion_drop.keep',
  'criterion_drop.drop': 'decision.choice.criterion_drop.drop',
  'intake.decline': 'decision.choice.intake.decline',
  'intake.continue': 'decision.choice.intake.continue',
  'criteria_change.agree': 'decision.criteria.agree',
  'criteria_change.reject': 'decision.criteria.disagree',
  'dossier_expand.cleanup': 'decision.choice.dossier_expand.cleanup',
  'dossier_expand.approve': 'decision.choice.dossier_expand.approve',
}

/** 码 → 文案键；这一版认不得的码给 null。 */
export function choiceLabel(code: string): MessageKey | null {
  return CHOICE_LABEL_KEYS[code] ?? null
}

/** 一张卡的选项：有 optionCodes 且与 options 等长时按码出文案、回码；否则原文显示、回原文。 */
export function decisionOptionItems(d: Pick<DecisionView, 'options' | 'optionCodes'>): DecisionOptionItem[] {
  const options = d.options ?? []
  const codes = d.optionCodes ?? []
  if (!codes.length || codes.length !== options.length) return options.map((o) => ({ label: o, value: o }))
  return codes.map((code, i) => {
    const key = choiceLabel(code)
    return { label: key ? t(key) : options[i], value: code }
  })
}
