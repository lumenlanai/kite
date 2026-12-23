// 插件页的文案拼装：状态、来源、运行位置一律在这里按界面语言查表，组件不写死。
// 一概念一叫法：插件、官方 / 云端自带 / 第三方 / 自建 · 服务 / 自建 · 说明、运行在、会访问、它能做什么。
// wire 字段 → 界面状态的规则只写在这一处（pluginStatus / railMeta）与 pluginMenu.ts（pluginTodo）。
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { lt } from '../../util/opsFormat'
import type { PluginView } from '../../api/plugins'
import { SOURCE_KEY } from '../mcp/mcpLabels'

export const pt = (key: string, p?: TParams) => t(key as MessageKey, p)

/** 显示名：wire 的 displayName（LocalText），缺了就用目录名。 */
export const pname = (p: Pick<PluginView, 'displayName' | 'name'>) => lt(p.displayName) || p.name
/** 自建服务还没读到它的能力（wire：kind=custom_tools 且 code=catalog_unread）。 */
export const unreadable = (p: PluginView) => p.kind === 'custom_tools' && p.code === 'catalog_unread'
/** 运行它的电脑不在线或接入程序太旧：可以换一台电脑。 */
export const machineGone = (p: PluginView) => p.runOn.kind === 'machine' && (p.code === 'machine_offline' || p.code === 'machine_outdated')

/** 带对方名称的文案：连接的是你在对方网站的账号，不是插件。中文名两侧不留空格。 */
export function siteText(key: string, p: Pick<PluginView, 'displayName' | 'name'> & { permissions: Pick<PluginView['permissions'], 'connectSite'> }, more?: TParams): string {
  return tight(pt(key, { site: p.permissions.connectSite ? lt(p.permissions.connectSite) : pname(p), name: pname(p), ...more }))
}
/** 拼进名称后，两个汉字之间不留空格。 */
export const tight = (s: string) => (locale.value === 'en' ? s : s.replace(/([\u4e00-\u9fff]) (?=[\u4e00-\u9fff])/g, '$1'))

export interface PluginStatus {
  /** 状态胶囊文字 */
  text: string
  /** wb-tag 的色：ok / warn / bad / az / ''（灰） */
  cls: string
  /** wb-dot 的状态 */
  dot: '' | 'waiting' | 'off' | 'failed' | 'running'
  /** 需要你处理的那一件事（副行、提示条用） */
  need?: string
}

/** 说不出口的内部码不显示：失败 / 用不了一律按「可不可以重试」说人话。 */
function brokenWord(p: PluginView): string {
  if (p.retryable === true) return pt('plugins.short.retryable')
  if (p.retryable === false) return pt('plugins.short.cannotRetry')
  return pt('plugins.need.broken')
}

export function pluginStatus(p: PluginView): PluginStatus {
  if (p.state === 'revoked') return { text: pt('plugins.state.revoked'), cls: 'bad', dot: 'failed', need: pt('plugins.need.revoked') }
  if (p.state === 'broken' || p.state === 'failed') return { text: pt('plugins.state.broken'), cls: 'bad', dot: 'failed', need: brokenWord(p) }
  if (p.state === 'installing') return { text: pt('plugins.state.installing'), cls: 'az', dot: 'running' }
  if (p.state === 'disabled') return { text: pt('plugins.state.disabled'), cls: '', dot: 'off' }
  if (p.kind === 'custom_guide' && (p.code === 'shadowed' || p.code === 'team_off')) {
    return { text: pt('plugins.state.broken'), cls: 'bad', dot: 'failed', need: pt(p.code === 'shadowed' ? 'plugins.short.shadowed' : 'plugins.short.teamOff') }
  }
  if (unreadable(p)) return { text: pt('plugins.state.unreachable'), cls: 'bad', dot: 'failed', need: pt('plugins.need.unreachable') }
  if (p.credentialState === 'needs_binding' || p.credentialState === 'expired') {
    return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: pt(p.credentialState === 'expired' ? 'plugins.need.expired' : 'plugins.need.signin') }
  }
  if (p.credentialState === 'revoked') return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: pt('plugins.short.credRevoked') }
  if (p.availableVersion) return { text: pt('plugins.state.update'), cls: 'az', dot: '', need: pt('plugins.need.update', { v: p.availableVersion }) }
  return { text: pt('plugins.state.active'), cls: 'ok', dot: '' }
}

export function sourceText(p: Pick<PluginView, 'kind' | 'source'>): string {
  if (p.kind === 'custom_tools') return pt('plugins.source.customTools')
  if (p.kind === 'custom_guide') return pt('plugins.source.customGuide')
  return pt(`plugins.source.${p.source}`)
}

export function runOnText(p: PluginView): string {
  if (p.kind === 'custom_guide') return ''
  if (p.kind === 'custom_tools') return p.runOn.kind === 'machine' ? pt('plugins.egress.machine', { name: p.runOn.machineName ?? '' }) : pt('plugins.egress.cloud')
  if (p.runOn.kind === 'machine') return pt('plugins.runOn.machine', { name: p.runOn.machineName ?? '' })
  return pt('plugins.runOn.cloud')
}

export function audienceText(p: PluginView): string {
  const a = p.custom?.audience
  if (!a || a.scope === 'user') return pt('plugins.audience.me')
  return pt('plugins.audience.team', { name: a.name || t(SOURCE_KEY.team) })
}

/** 列表项副行：有事要处理时写那件事（短句，与状态胶囊不重复），否则写一句说明。 */
export function railMeta(p: PluginView): string {
  if (p.state === 'revoked') return pt('plugins.short.revoked')
  if (p.state === 'broken' || p.state === 'failed') return p.retryable === true ? pt('plugins.short.retryable') : p.retryable === false ? pt('plugins.short.cannotRetry') : pt('plugins.short.broken')
  if (p.state !== 'disabled') {
    if (p.kind === 'custom_guide' && (p.code === 'shadowed' || p.code === 'team_off')) return pt(p.code === 'shadowed' ? 'plugins.short.shadowed' : 'plugins.short.teamOff')
    if (unreadable(p)) return pt('plugins.short.unreachable')
    if (p.credentialState === 'needs_binding') return pt('plugins.short.signin')
    if (p.credentialState === 'expired') return pt('plugins.short.expired')
    if (p.credentialState === 'revoked') return pt('plugins.short.credRevoked')
    if (p.availableVersion) return pt('plugins.short.update', { v: p.availableVersion })
  }
  if (p.kind === 'custom_guide') return p.custom?.when ?? lt(p.description)
  if (p.kind === 'custom_tools') return p.custom?.endpointHost ?? ''
  return lt(p.description)
}

export const authText = (k?: string) => pt(`plugins.auth.${k ?? 'none'}`)
