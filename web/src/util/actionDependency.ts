import type { ActionDependency } from '../api/actionDossier'
import { t, type MessageKey } from '../i18n'

// 启动依赖在界面上怎么说：一条依赖 = 「行动「X」结束」「里程碑「X」关闭」「判据「X」达成」；没满足时再补一句原因。
// 页头横幅与依赖弹框共用，免得两处说法漂移。

export function dependencyPhrase(d: Pick<ActionDependency, 'kind' | 'label'>): string {
  return t(`actionCodename.dep.kind.${d.kind}` as MessageKey, { name: d.label })
}

export function dependencyStatus(d: Pick<ActionDependency, 'satisfied' | 'reason'>): string {
  if (d.satisfied) return t('actionCodename.dep.status.satisfied')
  const key = `actionCodename.dep.status.${d.reason ?? 'waiting'}` as MessageKey
  const text = t(key)
  return text === key ? t('actionCodename.dep.status.waiting') : text
}

/** 横幅里的「还在等：…」：最多列两项，其余折成「等，共 N 项」。 */
export function waitingSummary(unmet: ActionDependency[]): string {
  const shown = unmet.slice(0, 2).map(dependencyPhrase).join(t('actionCodename.dep.joiner'))
  const rest = unmet.length > 2 ? t('actionCodename.dep.bannerMore', { n: unmet.length }) : ''
  return t('actionCodename.dep.bannerWaiting', { items: shown + rest })
}
