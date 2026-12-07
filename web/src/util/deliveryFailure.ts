import { t } from '../i18n'
export function deliveryFailureMessage(reason?: string): string {
  if (reason === 'session_closed') return t('delivery.err.closed')
  if (reason === 'timeout') return t('delivery.err.timeout')
  return t('delivery.err.unconfirmed')
}
