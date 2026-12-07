import { t } from '../i18n'
import { messages, type MessageKey } from '../i18n/messages'
/** Unknown protocol values never become visible UI text. */
export function agentText(suffix: string): string {
 const key = `agentAuth.${suffix}`
 return key in messages.zh ? t(key as MessageKey) : t('agentAuth.error')
}
