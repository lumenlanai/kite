// 插件页的文案拼装：状态、来源、运行位置一律在这里按界面语言查表，组件不写死。
// 一概念一叫法：插件、官方 / 云端自带 / 第三方 / 自建 · 服务 / 自建 · 说明、运行在、会访问、它能做什么。
import { t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { lt } from '../../util/opsFormat'
import type { PluginView } from '../../api/plugins'

export const pt = (key: string, p?: TParams) => t(key as MessageKey, p)

export interface PluginStatus {
  /** 状态胶囊文字 */
  text: string
  /** wb-tag 的色：ok / warn / bad / az / ''（灰） */
  cls: string
  /** 左栏 wb-dot 的状态 */
  dot: '' | 'waiting' | 'off' | 'failed' | 'running'
  /** 需要你处理的那一件事（左栏副行、详情摘要下的说明行用） */
  need?: string
}

export function pluginStatus(p: PluginView): PluginStatus {
  if (p.state === 'revoked') return { text: pt('plugins.state.revoked'), cls: 'bad', dot: 'failed', need: pt('plugins.need.revoked') }
  if (p.state === 'broken' || p.state === 'failed') return { text: pt('plugins.state.broken'), cls: 'bad', dot: 'failed', need: pt('plugins.need.broken') }
  if (p.state === 'installing') return { text: pt('plugins.state.installing'), cls: 'az', dot: 'running' }
  if (p.state === 'disabled') return { text: pt('plugins.state.disabled'), cls: '', dot: 'off' }
  if (p.unreachable) return { text: pt('plugins.state.unreachable'), cls: 'bad', dot: 'failed', need: pt('plugins.need.unreachable') }
  if (p.credentialState === 'needs_binding' || p.credentialState === 'expired') {
    return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: pt(p.credentialState === 'expired' ? 'plugins.need.expired' : 'plugins.need.signin') }
  }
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
  if (p.kind === 'custom_tools') return p.custom?.egress ? pt('plugins.egress.machine', { name: p.custom.egress.machineName }) : pt('plugins.egress.cloud')
  if (p.runOn.kind === 'machine') return pt('plugins.runOn.machine', { name: p.runOn.machineName ?? '' })
  return pt('plugins.runOn.cloud')
}

export function audienceText(p: PluginView): string {
  const a = p.custom?.audience
  if (!a || a.scope === 'user') return pt('plugins.audience.me')
  return pt('plugins.audience.team', { name: a.name ?? '' })
}

/** 左栏副行：有事要处理时写那件事（短句，与状态胶囊不重复），否则写一句说明。 */
export function railMeta(p: PluginView): string {
  if (p.state === 'revoked') return pt('plugins.short.revoked')
  if (p.state === 'broken' || p.state === 'failed') return pt('plugins.short.broken')
  if (p.state !== 'disabled' && p.unreachable) return pt('plugins.short.unreachable')
  if (p.state !== 'disabled' && p.credentialState === 'needs_binding') return pt('plugins.short.signin')
  if (p.state !== 'disabled' && p.credentialState === 'expired') return pt('plugins.short.expired')
  if (p.state !== 'disabled' && p.availableVersion) return pt('plugins.short.update', { v: p.availableVersion })
  if (p.kind === 'custom_guide') return p.custom?.when ?? lt(p.description)
  if (p.kind === 'custom_tools') return p.custom?.endpointHost ?? ''
  return lt(p.description)
}

export const authText = (k?: string) => pt(`plugins.auth.${k ?? 'none'}`)
