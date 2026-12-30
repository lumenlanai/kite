// 插件页的文案拼装：状态、来源、运行位置一律在这里按界面语言查表，组件不写死。
// 一概念一叫法：插件、官方 / 云端自带 / 第三方 / 自建 · 服务 / 自建 · 说明、运行在、会访问、它能做什么。
// wire 字段 → 界面状态的规则只写在这一处（pluginStatus / railMeta）与 pluginMenu.ts（pluginTodo）。
import type { PluginRunTarget } from '../../wire/plugins'
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { lt } from '../../util/opsFormat'
import { pluginErrorText } from '../../api/pluginErrors'
import { isContentUpdate, PluginApiError, type PluginView } from '../../api/plugins'
import type { PluginConnectMethod } from '../../wire/plugins'
import { useWebCapsStore } from '../../stores/webCaps'
import { formatDate } from '../../util/datetime'
import { SOURCE_KEY } from '../mcp/mcpLabels'

export const pt = (key: string, p?: TParams) => t(key as MessageKey, p)

/** 带数量的文案：英文只有一个时用单数那一句。 */
const ONE = { 'plugins.abilities.count': 'plugins.abilities.count.one', 'plugins.form.checkedOk': 'plugins.form.checkedOk.one', 'plugins.row.members': 'plugins.row.members.one' } as const
export const countText = (key: keyof typeof ONE, n: number) => t(n === 1 ? ONE[key] : key, { n })

/** 显示名：wire 的 displayName（LocalText），缺了就用目录名。 */
export const pname = (p: Pick<PluginView, 'displayName' | 'name'>) => lt(p.displayName) || p.name
/** 自建服务还没读到它的能力（wire：kind=custom_tools 且 code=catalog_unread）。 */
export const unreadable = (p: PluginView) => p.kind === 'custom_tools' && p.code === 'catalog_unread' && !['needs_binding', 'expired', 'revoked'].includes(p.credentialState)
/** 运行它的电脑不在线或接入程序太旧：可以换一台电脑。 */
export const machineGone = (p: PluginView) => p.runOn.kind === 'machine' && (p.code === 'machine_offline' || p.code === 'machine_outdated')
/** 从文件夹装的、已经不在原来那台电脑上运行：只能换回那一台。 */
export const awayFromFolder = (p: PluginView) => !!p.fromMachineId && p.runOn.kind !== 'remote' && p.runOn.machineId !== p.fromMachineId
/** 能不能更改运行位置：从文件夹装的，就在原来那台电脑上时没有别处可换。 */
export const canMoveRun = (p: PluginView) => !p.fromMachineId || awayFromFolder(p)

/** 带对方名称的文案：连接的是你在对方网站的账号，不是插件。中文名两侧不留空格。 */
export function siteText(key: string, p: Pick<PluginView, 'displayName' | 'name'> & { permissions: Pick<PluginView['permissions'], 'connectSite'> }, more?: TParams): string {
  return tight(pt(key, { site: p.permissions.connectSite ? lt(p.permissions.connectSite) : pname(p), name: pname(p), ...more }))
}
/** 拼进名称后，两个汉字之间不留空格；对方名称自己就以「账号」结尾时不重复。 */
export const tight = (s: string) => (locale.value === 'en' ? s.replace(/\b(account) account\b/gi, '$1') : s.replace(/([\u4e00-\u9fff]) (?=[\u4e00-\u9fff])/g, '$1').replace(/账号账号/g, '账号')) // i18n-allow: 只用来认出重复的「账号」，不显示

// ── 连接账号 ──
type Recipient = PluginConnectMethod['recipients'][number]
type Named = Pick<PluginView, 'displayName' | 'name'> & { permissions: Pick<PluginView['permissions'], 'hosts'> }
const recipientVars = (p: Named, r: Recipient): TParams => ({
  name: pname(p),
  host: (r.hosts.length ? r.hosts : p.permissions.hosts).join(locale.value === 'en' ? ', ' : '、'),
  // 装了密钥保管应用时，密钥和授权都由它保管。
  keeper: t(useWebCapsStore().mcpCredentialVault ? 'ops.vault' : 'vault.keeper.kite'),
})
/** 「谁会拿到」：一个接收方一句，安装确认与连接账号说同一句话。 */
export const recipientLines = (p: Named, m: PluginConnectMethod) => m.recipients.map((r) => ({ kind: r.kind, text: tight(pt(`plugins.connect.who.${r.kind}`, recipientVars(p, r))) }))
/** 账号卡上的短句：由谁保管、谁会用到。 */
export const holderLines = (p: Named, m: PluginConnectMethod) => m.recipients.map((r) => tight(pt(`plugins.conn.holder.${r.kind}`, recipientVars(p, r))))
/** 正在用的那种连接方式；以前连的没有记是哪一种，只有一种方式时就是它。 */
export function connectMethodOf(p: PluginView): PluginConnectMethod | undefined {
  const all = p.permissions.connect ?? []
  return all.find((m) => m.id === p.connection?.methodId) ?? (all.length === 1 ? all[0] : undefined)
}
/** 已经连着（含快到期）。 */
export const linked = (p: PluginView) => p.connection?.status === 'connected' || p.connection?.status === 'expiring'
const expiring = (p: PluginView) => p.connection?.status === 'expiring'
/** 要本人来连一次：没连、已失效。管理员收回的不算，本人连不回来。 */
const needsConnect = (p: PluginView) => !!p.connection && p.connection.status !== 'revoked' && p.credentialState !== 'ready' && p.credentialState !== 'none'
/** 本人用填密钥的方式连着（含已失效）：能直达那一把去更换。 */
export function usesKey(p: PluginView): boolean {
  if (!linked(p) && p.connection?.status !== 'expired') return false
  const m = connectMethodOf(p)
  return m ? m.kind === 'secret' : !!p.connection?.vaultItem
}
/** 换一把新的：快到期、已过期、对方不再接受。插件更新后去处变了的不算：密钥还能用，要的是重新连接。 */
const wantsNewKey = (p: PluginView) => usesKey(p) && (expiring(p) || (p.connection?.status === 'expired' && p.credentialState !== 'needs_binding'))
/** 要先更新那台电脑上的云鸢：正在用的那种方式，或还没连时的每一种方式都要。 */
function needsHostUpdate(p: PluginView): boolean {
  const old = (m?: PluginConnectMethod) => m?.unavailable === 'connect_host_update_required'
  const all = p.permissions.connect ?? []
  return !!all.length && (linked(p) ? old(connectMethodOf(p)) : all.every(old))
}
/** 密钥的到期日是本人选的那一天（存成那天 UTC 的最后一刻），按 UTC 取年月日；授权的到期是对方给的时刻，按本机时区。 */
function expiryDay(c: NonNullable<PluginView['connection']>): string {
  if (!c.expiresAt) return ''
  const d = new Date(c.expiresAt)
  return formatDate(c.vaultItem ? new Date(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate()) : d)
}
/** 连接这件事此刻要你做什么：提示条、列表副行、按钮都从这里取。 */
export function connectTodo(p: PluginView): { need: string; short: string; act: 'signin' | 'updateHost' | 'replaceKey'; label: string } | null {
  if (!p.connection || p.connection.status === 'revoked') return null
  if (needsHostUpdate(p)) { const s = siteText('plugins.need.hostUpdate', p); return { need: s, short: s, act: 'updateHost', label: pt('plugins.act.updateHost') } }
  const day = expiryDay(p.connection)
  const fix = wantsNewKey(p) ? { act: 'replaceKey' as const, label: pt('plugins.act.replaceKey') } : null
  if (needsConnect(p)) {
    const gone = p.connection.status === 'expired'
    return {
      need: siteText(fix ? 'plugins.need.keyExpired' : gone ? 'plugins.need.connExpired' : 'plugins.need.connect', p), short: siteText(gone ? 'plugins.short.connExpired' : 'plugins.short.connect', p),
      ...(fix ?? { act: 'signin', label: pt(gone ? 'plugins.act.reconnect' : 'plugins.act.connect') }),
    }
  }
  if (expiring(p)) return { need: siteText(fix ? 'plugins.need.keyExpiring' : 'plugins.need.connExpiring', p, { day }), short: siteText('plugins.short.connExpiring', p, { day }), ...(fix ?? { act: 'signin', label: pt('plugins.act.reconnect') }) }
  return null
}

/** 读插件、查更新、更新没办成时能说清原因的那一句；说不清的给空串，由调用处说通用的话。 */
export function failureText(e: unknown): string {
  if (!(e instanceof PluginApiError)) return ''
  if (e.code === 'plugin_protocol_unsupported') return e.needCore ? pt('plugins.fail.needCore', { v: e.needCore.replace(/^v/, '') }) : pt('plugins.fail.needLatest')
  if (e.field !== 'url') return pluginErrorText(e.code)
  if (e.code === 'mcp_upstream_cert_untrusted') return pt('plugins.fail.url.cert')
  if (e.code === 'mcp_upstream_unreachable' || e.code === 'mcp_upstream_timeout') return pt('plugins.fail.url.unreachable')
  if (e.code === 'mcp_upstream_bad_status') return pt('plugins.fail.url.status', { status: e.reason })
  return ''
}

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

/** 选定的电脑都不在线（或还没有电脑）：没在装，是在等。 */
export const waitingForMachine = (p: PluginView) => p.state === 'installing' && p.code === 'waiting_machine'

export function pluginStatus(p: PluginView): PluginStatus {
  if (p.state === 'revoked') return { text: pt('plugins.state.revoked'), cls: 'bad', dot: 'failed', need: pt('plugins.need.revoked') }
  if (p.state === 'broken') return { text: pt('plugins.state.broken'), cls: 'bad', dot: 'failed', need: brokenWord(p) }
  if (p.state === 'failed') return { text: pt('plugins.state.failed'), cls: 'bad', dot: 'failed', need: pt('plugins.need.failed') }
  // 有的插件要先连上账号才装得完：这时说的是「要你连接」，不是「正在安装」。
  const conn = connectTodo(p)
  if (waitingForMachine(p)) return { text: pt('plugins.state.waitingMachine'), cls: '', dot: 'off' }
  if (p.state === 'installing' && !conn) return { text: pt('plugins.state.installing'), cls: 'az', dot: 'running' }
  if (p.state === 'disabled') return { text: pt('plugins.state.disabled'), cls: '', dot: 'off' }
  if (p.kind === 'custom_guide' && (p.code === 'shadowed' || p.code === 'team_off')) {
    return { text: pt('plugins.state.broken'), cls: 'bad', dot: 'failed', need: pt(p.code === 'shadowed' ? 'plugins.short.shadowed' : 'plugins.short.teamOff') }
  }
  if (unreadable(p)) return { text: pt('plugins.state.unreachable'), cls: 'bad', dot: 'failed', need: pt('plugins.need.unreachable') }
  if (conn) return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: conn.need }
  if (p.credentialState === 'needs_binding' || p.credentialState === 'expired') {
    return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: pt(p.credentialState === 'expired' ? 'plugins.need.expired' : 'plugins.need.signin') }
  }
  if (p.credentialState === 'revoked') return { text: pt('plugins.state.needsYou'), cls: 'warn', dot: 'waiting', need: pt('plugins.short.credRevoked') }
  if (p.availableVersion) return { text: pt('plugins.state.update'), cls: 'az', dot: '', need: isContentUpdate(p) ? pt('plugins.need.updateContent') : pt('plugins.need.update', { v: p.availableVersion }) }
  return { text: pt('plugins.state.active'), cls: 'ok', dot: '' }
}

export function sourceText(p: Pick<PluginView, 'kind' | 'source'>): string {
  if (p.kind === 'custom_tools') return pt('plugins.source.customTools')
  if (p.kind === 'custom_guide') return pt('plugins.source.customGuide')
  return pt(`plugins.source.${p.source}`)
}

/** 某台电脑上的状态。 */
export function targetText(x: PluginRunTarget): string {
  if (x.code === 'machine_outdated') return pt('plugins.target.outdated')
  if (x.state === 'failed' || x.state === 'broken') {
    const code = x.code ?? ''
    const why = code === 'prepare_timeout' ? pt('plugins.target.why.timeout') : code === 'plugin_start_failed' ? pt('plugins.target.why.start') : pluginErrorText(code)
    return why ? pt('plugins.target.failedWhy', { why }) : pt('plugins.target.failed')
  }
  if (x.pendingVersion && x.state !== 'disabled') return pt(x.state === 'waiting' ? 'plugins.target.updateLater' : 'plugins.target.updating', { v: x.pendingVersion })
  if (x.state === 'active' && x.code) return pt('plugins.target.updateFailed')
  return pt(`plugins.target.${x.state}`)
}

export function runOnText(p: PluginView): string {
  if (p.kind === 'custom_guide') return ''
  if (p.kind === 'custom_tools') return p.runOn.kind === 'machine' ? pt('plugins.egress.machine', { name: p.runOn.machineName ?? '' }) : pt('plugins.egress.cloud')
  if (p.runOn.allMachines) return pt('plugins.runOn.all')
  if (p.runOn.targets?.length) return p.runOn.targets.map((x) => x.machineName).filter(Boolean).join(pt('plugins.runOn.sep'))
  if (p.runOn.kind === 'machine') return pt('plugins.runOn.machine', { name: p.runOn.machineName ?? '' })
  return pt('plugins.runOn.cloud')
}

export function audienceText(p: PluginView): string {
  const a = p.custom?.audience
  if (!a || a.scope === 'user') return pt('plugins.audience.me')
  return pt('plugins.audience.team', { name: a.name || t(SOURCE_KEY.team) })
}

/** 「有什么可更新」的短句。 */
export const updateShort = (p: PluginView) => (isContentUpdate(p) ? pt('plugins.short.updateContent') : pt('plugins.short.update', { v: p.availableVersion ?? '' }))

/** 列表项副行：有事要处理时写那件事（短句，与状态胶囊不重复），否则写一句说明。 */
export function railMeta(p: PluginView): string {
  if (p.state === 'revoked') return pt('plugins.short.revoked')
  if (p.state === 'broken') return p.retryable === true ? pt('plugins.short.retryable') : p.retryable === false ? pt('plugins.short.cannotRetry') : pt('plugins.short.broken')
  if (p.state === 'failed') {
    if (p.retryable === true) return `${pt('plugins.state.failed')} · ${pt('plugins.short.retryable')}`
    if (p.retryable === false) return `${pt('plugins.state.failed')} · ${pt('plugins.short.cannotRetry')}`
    return pt('plugins.state.failed')
  }
  if (p.state !== 'disabled') {
    if (p.kind === 'custom_guide' && (p.code === 'shadowed' || p.code === 'team_off')) return pt(p.code === 'shadowed' ? 'plugins.short.shadowed' : 'plugins.short.teamOff')
    if (unreadable(p)) return pt('plugins.short.unreachable')
    const conn = connectTodo(p)
    if (conn) return conn.short
    if (p.credentialState === 'needs_binding') return pt('plugins.short.signin')
    if (p.credentialState === 'expired') return pt('plugins.short.expired')
    if (p.credentialState === 'revoked') return pt('plugins.short.credRevoked')
    if (p.availableVersion) return updateShort(p)
  }
  if (p.kind === 'custom_guide') return p.custom?.when ?? lt(p.description)
  if (p.kind === 'custom_tools') return p.custom?.endpointHost ?? ''
  return lt(p.description)
}

export const authText = (k?: string) => pt(`plugins.auth.${k ?? 'none'}`)
