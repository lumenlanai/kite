import { t } from '../i18n'
import type { DecisionView } from '../wire/events'
import { sessionTreeLabel } from './format'

/**
 * 一张等你决定的卡是谁发起的：卡头「谁问你」与答复后的提示共用这一个叫法。
 * 会话发问时 relay 可能拿会话标题当名字（形如「claude · repo」）：与机群树同样去掉冗余的工具名前缀。
 * 没有发起人名字、但卡来自某个应用时，用应用的名称；应用也没有名称时说「应用」，不说成智能体。
 */
export function decisionAskerName(d: Pick<DecisionView, 'asker' | 'approval'> | undefined): string {
  const raw = d?.asker?.name?.trim()
  if (raw) return d?.asker.kind === 'session' ? sessionTreeLabel({ id: '', title: raw }) : raw
  const app = d?.approval?.app
  if (app) return app.title?.trim() || t('decision.fallbackApp')
  return t('decision.fallbackAsker')
}
