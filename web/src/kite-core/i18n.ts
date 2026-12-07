export type { Locale as MessagesLocale } from '../i18n/messages'
export type { Locale } from '../i18n/index'
export type { MessageKey as MessagesMessageKey } from '../i18n/messages'
export type { MessageKey } from '../i18n/index'
export type { TParams } from '../i18n/index'
export { agentKeyWords } from '../i18n/agentKey'
export { locale } from '../i18n/index'
export { localeOptions } from '../i18n/index'
export { messages } from '../i18n/messages'
export { registerMessages } from '../i18n/index'
export { tableText, tableTextKeys } from '../i18n/tableText'
export type { TextTable, TableTextKey } from '../i18n/tableText'
export { setLocale } from '../i18n/index'
export { t } from '../i18n/index'
export { tn } from '../i18n/index'

/** 版本插件带来的词条由各版扩展，随插件注册。 */
export interface PluginMessages {}
