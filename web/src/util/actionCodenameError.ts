import { TaskApiError } from '../api/tasks'
import { t, type MessageKey } from '../i18n'

// 行动代号相关的失败：relay 只回码，这里按码给用户能懂的话；码没登记就落到兜底，不把码原样露出来。
export function actionErrorCode(e: unknown): string {
  return e instanceof TaskApiError ? e.code : ''
}

export function actionErrorText(e: unknown, fallback: MessageKey = 'actionCodename.error.generic'): string {
  const code = actionErrorCode(e)
  if (!code) return t(fallback)
  // 档案放不下分几种情形：到了最大、成员到了上限各有自己的话，其余（大文件超过当前大小）用通用那句。
  const reason = e instanceof TaskApiError && code === 'dossier_full' ? e.extra.reason : undefined
  const key = (reason === 'ceiling' || reason === 'lanes' ? `actionCodename.error.dossier_full.${reason}` : `actionCodename.error.${code}`) as MessageKey
  const text = t(key)
  return text === key ? t(fallback) : text
}
