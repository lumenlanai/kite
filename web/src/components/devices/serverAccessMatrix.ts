// 智能体访问权限三张卡的矩阵：三档权限 × 四个维度，单一来源（向导与服务器详情页共用）。
// ✓ = 是，— = 否；fitFor 是纯说明行（不带图标）。
import { t } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import type { ChoiceOption, ChoiceRow } from '../common/choiceCards'

export type AccessMode = 'full' | 'ask' | 'forbidden'
export type AccessDim = 'direct' | 'askFirst' | 'terminal' | 'fitFor'

export const ACCESS_MODES: readonly AccessMode[] = ['full', 'ask', 'forbidden']
/** 默认「每次问我」。 */
export const DEFAULT_ACCESS_MODE: AccessMode = 'ask'

export const ACCESS_NAME_KEY: Record<AccessMode, MessageKey> = {
  full: 'srv.access.full',
  ask: 'srv.access.ask',
  forbidden: 'srv.access.forbidden',
}

export const ACCESS_DIMENSIONS: readonly { key: AccessDim; labelKey: MessageKey }[] = [
  { key: 'direct', labelKey: 'srv.access.cap.direct' },
  { key: 'askFirst', labelKey: 'srv.access.cap.askFirst' },
  { key: 'terminal', labelKey: 'srv.access.cap.terminal' },
  { key: 'fitFor', labelKey: 'srv.access.cap.fitFor' },
]

export interface AccessCell { mark: 'yes' | 'no' | 'none'; noteKey?: MessageKey; fitKey?: MessageKey }

export const ACCESS_MATRIX: Record<AccessMode, Record<AccessDim, AccessCell>> = {
  full: {
    direct: { mark: 'yes' },
    askFirst: { mark: 'no' },
    terminal: { mark: 'yes' },
    fitFor: { mark: 'none', fitKey: 'srv.access.fit.full' },
  },
  ask: {
    direct: { mark: 'no', noteKey: 'srv.access.cap.direct.ask' },
    askFirst: { mark: 'yes', noteKey: 'srv.access.cap.askFirst.ask' },
    terminal: { mark: 'yes' },
    fitFor: { mark: 'none', fitKey: 'srv.access.fit.ask' },
  },
  forbidden: {
    direct: { mark: 'no' },
    askFirst: { mark: 'no', noteKey: 'srv.access.cap.askFirst.forbidden' },
    terminal: { mark: 'yes' },
    fitFor: { mark: 'none', fitKey: 'srv.access.fit.forbidden' },
  },
}

/** 矩阵引用的全部键（文案测试逐个核对中英都在）。 */
export function serverAccessMatrixKeys(): MessageKey[] {
  const keys = new Set<MessageKey>(['srv.access.title', 'choice.pick', 'choice.selected'])
  for (const d of ACCESS_DIMENSIONS) keys.add(d.labelKey)
  for (const mode of ACCESS_MODES) {
    keys.add(ACCESS_NAME_KEY[mode])
    for (const cell of Object.values(ACCESS_MATRIX[mode])) {
      if (cell.noteKey) keys.add(cell.noteKey)
      if (cell.fitKey) keys.add(cell.fitKey)
    }
  }
  return [...keys]
}

/** 铺成 ChoiceCards（mode=select）要的选项；已选的那张按钮写「已选」。 */
export function serverAccessOptions(selected: AccessMode): ChoiceOption[] {
  return ACCESS_MODES.map((mode) => {
    const rows: ChoiceRow[] = ACCESS_DIMENSIONS.map((d) => {
      const cell = ACCESS_MATRIX[mode][d.key]
      const label = cell.fitKey ? t(d.labelKey, { text: t(cell.fitKey) }) : t(d.labelKey)
      return { key: d.key, mark: cell.mark, label, note: cell.noteKey ? t(cell.noteKey) : undefined }
    })
    return { id: mode, name: t(ACCESS_NAME_KEY[mode]), rows, cta: t('choice.pick'), selected: mode === selected }
  })
}
