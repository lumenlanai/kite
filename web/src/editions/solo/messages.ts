import type { Locale } from '../../i18n'
import { soloEn, soloZh } from '../../i18n/solo'

declare module '../../i18n/messages' {
  interface PluginMessages extends Record<keyof typeof soloZh, string> {}
}

export const soloMessages: Record<Locale, Record<keyof typeof soloZh, string>> = { zh: soloZh, en: soloEn }
