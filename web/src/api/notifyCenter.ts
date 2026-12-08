// 通知面板用的统一通知中心入口：一层很薄的适配。
//
// 能力信号、一方换票、请求、状态流（快照 + 续流、按版本 / 账号序号去乱序）都在路 KN 合入的数据层里
// （notifyAuthority / notifyNative / notifyLive）；这里只把它们收成面板要的几个动作，外加 dev mock 的同形替身。

import { extraNotifyCategory } from '@lumenlanai/kite-web/surface'
import { config } from './config'
import { buildProfile } from './profile'
import { keepsKitePanel, markNotifyConfirmed, notifyConfirmed, refreshNotifyCapabilities, type NotifyCapabilities } from './notifyAuthority'
import { authIssuer } from '@lumenlanai/kite-web/auth'
import { NotifyFailure, reportProgramError } from './notifyFailure'
import { startNotifyStream, type NotifyLiveSink } from './notifyLive'
import {
  notifyCounts,
  notifyGet,
  notifyHandle,
  notifyList,
  notifyRead,
  notifyReadAll,
  type NativeCounts,
  type NativeList,
  type NativeMutation,
  type NativeNotification,
} from './notifyNative'

/** 统一分类词表（加法扩展；前端对未知分类显示「其他」，不丢弃）。 */
export function centerCategories(): string[] {
  const extra = extraNotifyCategory()
  return ['session', 'system', 'share', ...(extra && !extra.hidden ? [extra.id] : []), 'security', 'mail']
}

export type CenterNotification = NativeNotification
export type CenterCounts = NativeCounts
export type NotifyAction = NonNullable<NativeNotification['actions']>[number]
export { NotifyFailure }
export type { NotifyLiveSink }

/** 面板该用哪套：legacy = 现有云鸢面板；notify = 统一通知中心；fence = 维护中（读不到也不许写）。 */
export type PanelAuthority = 'legacy' | 'notify' | 'fence'

export interface ListQuery {
  category?: string
  /** 通知面板不再按产品筛；运营确认（账号产品的系统类）仍按产品读。 */
  product?: string
  unread?: boolean
  cursor?: string
  limit?: number
}
export interface ReadAllBody {
  category?: string
  cutoffAt: string
  snapshotCursor: string
}

export interface NotifyBackend {
  /** 出错（含能力信号不可用、未知状态）抛 NotifyFailure。 */
  authority(force?: boolean): Promise<PanelAuthority>
  /** 本账号曾确认 notify 为权威（每账号持久化）：确认过的出错不降级，没确认过的出错照旧用现有面板。 */
  confirmed(): boolean
  confirm(): void
  list(q: ListQuery): Promise<NativeList>
  counts(): Promise<NativeCounts>
  get(id: string): Promise<NativeNotification>
  read(id: string): Promise<NativeMutation>
  handle(id: string): Promise<NativeMutation>
  readAll(body: ReadAllBody, idempotencyKey: string): Promise<NativeMutation>
  /** 状态流：先快照再续流，返回关闭函数。 */
  live(sink: NotifyLiveSink): () => void
}

function panelAuthority(c: NotifyCapabilities): PanelAuthority {
  // 与 notifyTransport / acceptsKiteNotificationFrames 同一口径：legacy / shadow 不看 enabled。
  if (keepsKitePanel(c)) return 'legacy'
  if (!c.enabled || c.mode === 'fence') return 'fence'
  if (!c.directEnabled) throw new NotifyFailure('notify.unavailable')
  return 'notify'
}

const realBackend: NotifyBackend = {
  authority: async (force) => panelAuthority(await refreshNotifyCapabilities(force)),
  confirmed: notifyConfirmed,
  confirm: markNotifyConfirmed,
  list: (q) => notifyList(q),
  counts: notifyCounts,
  get: notifyGet,
  read: notifyRead,
  handle: notifyHandle,
  readAll: notifyReadAll,
  live: startNotifyStream,
}

let override: NotifyBackend | null = null
export async function notifyBackend(): Promise<NotifyBackend> {
  if (override) return override
  if (import.meta.env.DEV && config.mock) return (await import('./mockNotifyCenter')).mockNotifyBackend()
  return realBackend
}

/** 版本 / 序号是十进制字符串，按整数比。 */
export function seqGreater(a: string, b: string): boolean {
  try {
    return BigInt(a) > BigInt(b)
  } catch {
    return false
  }
}
/**
 * 只有服务端明确的失败（NotifyFailure：HTTP 错误体、能力 / 票据校验不过、网络层失败）才映射成它自己的码，
 * 界面按「通知不可用」讲；其它异常（TypeError 之类的程序错误）照常上报，界面显示它自己的状态，不冒充成服务端不可用。
 */
export function failureCode(e: unknown): string {
  if (e instanceof NotifyFailure) return e.code
  reportProgramError(e)
  return 'notify.client_error'
}

/**
 * 其它产品的外链只开登记域名（评审）：运行时 notifyLinkDomains / 部署参数 / 构建期 VITE_NOTIFY_LINK_DOMAINS（逗号分隔）。
 * 都没配时只放行与 Account 完全相同的域名，不做「去掉首段」之类的推导（那会在公共后缀上放宽到不该放的站点）。
 * 生产要打开各产品的外链，必须显式配置。只认 HTTPS，域名本身或其子域。
 */
function notifyLinkDomains(): string[] {
  const fromRuntime = window.__KITE_RUNTIME__?.notifyLinkDomains
  const fromProfile = buildProfile().notifyLinkDomains
  const fromEnv = (import.meta.env.VITE_NOTIFY_LINK_DOMAINS as string | undefined)?.split(',')
  const list = (fromRuntime?.length ? fromRuntime : fromProfile?.length ? fromProfile : fromEnv ?? []).map((d) => d.trim().toLowerCase()).filter(Boolean)
  if (list.length) return list
  try {
    return [new URL(authIssuer().baseURL).hostname.toLowerCase()]
  } catch {
    return []
  }
}
export function allowedNotifyLink(raw: string): string {
  let u: URL
  try {
    u = new URL(raw.trim())
  } catch {
    return ''
  }
  if (u.protocol !== 'https:') return ''
  const host = u.hostname.toLowerCase()
  return notifyLinkDomains().some((d) => host === d || host.endsWith('.' + d)) ? u.toString() : ''
}
