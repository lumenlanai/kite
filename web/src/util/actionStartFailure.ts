import { t, type MessageKey } from '../i18n'

// 行动的主会话「没能启动」：relay 只回码与机器名，界面按码给自己语言的话；码没登记就落到兜底，不露码。
export interface StartFailure {
  machineId: string
  machine?: string
  agent?: string
  code: string
  at?: string
}

function startFailureReason(code: string): string {
  const key = `actionCodename.startFailure.reason.${code}` as MessageKey
  const text = t(key)
  return text === key ? t('actionCodename.startFailure.reason.generic') : text
}

/** 「在 <电脑> 上没能启动：<原因>」；不知道是哪台电脑时去掉前半句。 */
export function startFailureText(f: { machine?: string; code: string }): string {
  const reason = startFailureReason(f.code)
  return f.machine
    ? t('actionCodename.startFailure.where', { machine: f.machine, reason })
    : t('actionCodename.startFailure.whereNoMachine', { reason })
}
