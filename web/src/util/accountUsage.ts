// 账号并发用量的文字：账号并发不限时服务端标 accountUnlimited（accountConcurrent 为 0），
// 说「running / 不限」，不把 0 当上限显示；有限档照旧 `running / 上限`。
import type { t as translate } from '../i18n'

export function formatAccountUsage(
  t: typeof translate,
  running: number,
  limit: number,
  unlimited?: boolean,
): string {
  return unlimited === true ? t('accountUsage.concurrentUnlimited', { n: running }) : `${running} / ${limit}`
}
