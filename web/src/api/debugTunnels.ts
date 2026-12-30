import { accountOptions } from '@lumenlanai/kite-web/hooks'
// 调试隧道 REST 客户端。
//
// 一条隧道 = 工作机上一个本机调试端口的公网地址。开出来之后在这里点开，看到的就是那台机器上
// 正在跑的调试页——不用远程回那台机器，也不用等 agent 截图。
//
// 服务端只回码不回文案（它没有账号语言这个概念），本文件负责把码翻成人话，**并且必须有兜底**：
// 漏一个没见过的码到界面上，用户看到的就是 `tunnel.port_blocked` 这种东西。
//
// 🔴 路径不带 `/v1`：`config.apiBase` 本身就是 relay 的 v1 基址（生产是 `/api` → nginx → `/v1`）。
// 在这里多拼了一层 `/v1`，四条接口在生产全部 404、对话框只剩一句「操作没有成功」，
// 而视觉门跑在 mock 上一点都看不出来（2026-09-08 生产实撞）。`apiPaths.test.ts` 从形态上守住它。

import { config } from './config'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { ReviewFocus } from '../wire/events'
import { accessToken } from '@lumenlanai/kite-web/auth'

export interface ListeningPort {
  port: number
  pid?: number
  command?: string
  /** 能不能开成隧道。不能开的也照样列出来并置灰——看得见「它在那儿但不给开」比凭空消失强。 */
  openable: boolean
  /** 不可开时的原因码（查文案用）。 */
  reason?: string
}

export interface ListeningPortsResult {
  /** ok = 探到了（ports 可能为空，那就是「现在没有在跑的调试页」）；unavailable = 探不了。 */
  status: 'ok' | 'unavailable'
  ports: ListeningPort[]
}

export interface DebugTunnel {
  reviewFocus?: ReviewFocus | null
  id: string
  machineId: string
  /** 机器显示名（界面上不出现机器 id）。 */
  machineLabel?: string
  port: number
  label?: string
  /** 谁请你看、看哪一页（从申请点开时登记）。 */
  title?: string
  path?: string
  agent?: string
  /** 隧道的公网地址。 */
  url: string
  /** 地址 + 路径：复制给别人 / 已有 cookie 时直接进。 */
  openUrl?: string
  /** 只在刚开出来 / 刚领票的那一刻给一次：带一次性进入票的地址，用它换 cookie。 */
  enterUrl?: string
  /** 这个地址走 http：只有部署自己的端口池里的页面才会带。 */
  plainHttp?: boolean
  createdAt: string
  expiresAt: string
}

/** agent 请你看、还没处理的一条申请。数据来自「等你决定」的页面类待决项（decisions store）。 */
export interface DebugAsk {
  id: string
  machineId: string
  machineLabel: string
  agent?: string
  port: number
  path?: string
  title?: string
  note?: string
  /** 智能体附的评审重点；没有就不带。 */
  reviewFocus?: ReviewFocus
  sessionId?: string
  createdAt: string
  /** 提醒首次真正出现在用户屏幕上的时刻（服务端记录）；空 = 还没出现过。 */
  surfacedAt?: string
}

/** 已经处理掉、现在没有存活页面的一条申请：打开过（页面已关 / 已到期）/ 你不用看了 / 智能体撤回 / 一直没人看到过期。 */
export interface EndedDebugAsk extends DebugAsk {
  /** 处理时间；服务端没有记下时为空，界面就不显示时间（不拿别的时间顶替）。 */
  handledAt?: string
  outcome: 'opened' | 'ignored' | 'withdrawn' | 'expired' | 'closed'
}

export interface OpenTunnelOptions {
  label?: string
  path?: string
  title?: string
}

/** 把服务端的码翻成人话；没见过的码回落到一句通用的，绝不把码本身漏到界面上。 */
export function debugTunnelMessage(code: string): string {
  const known: Record<string, MessageKey> = {
    'tunnel.unconfigured': 'debug.err.unconfigured',
    'tunnel.ports_exhausted': 'debug.err.portsExhausted',
    'tunnel.member_limit': 'debug.err.memberLimit',
    'tunnel.port_privileged': 'debug.err.portPrivileged',
    'tunnel.port_blocked': 'debug.err.portBlocked',
    'tunnel.port_invalid': 'debug.err.portInvalid',
    'tunnel.path_invalid': 'debug.err.pathInvalid',
    'tunnel.not_found': 'debug.err.notFound',
    // 额度闸的三个码此前都没翻，界面只剩一句「操作没有成功」（W11 顺带补上）。
    'tunnel.bad_request': 'debug.err.badRequest',
    'tunnel.create_failed': 'debug.err.createFailed',
    'ask.not_found': 'debug.err.askGone',
    'ask.list_failed': 'debug.err.askListFailed',
    'machine.offline': 'debug.err.machineOffline',
    'machine.upgrade_required': 'debug.err.upgradeRequired',
    'ports.timeout': 'debug.err.portsTimeout',
    'ports.request_failed': 'debug.err.portsFailed',
    port_privileged: 'debug.err.portPrivileged',
    port_blocked: 'debug.err.portBlocked',
    port_invalid: 'debug.err.portInvalid',
  }
  const key = known[code] ?? accountOptions().errorKeys?.[code]
  return key ? t(key) : t('debug.err.unknown')
}

// ── 验收现场的喂数据口──
//
// 经 sessionStorage 中转而不是模块变量：dev 下的热替换会让「喂数据的那份模块」与「界面用的那份」
// 不是同一个实例，只写模块变量会表现成「明明设了却没生效」，而且时有时无最难查。
// prod 构建里 config.mock 是死常量 false，这段会被整个摇掉。
function saveValidationState(key: string, value: unknown) {
  if (typeof sessionStorage !== 'undefined') sessionStorage.setItem(`kite.validation.${key}`, JSON.stringify(value))
}
function loadValidationState<T>(key: string, fallback: T): T {
  if (typeof sessionStorage === 'undefined') return fallback
  const raw = sessionStorage.getItem(`kite.validation.${key}`)
  if (!raw) return fallback
  try {
    return JSON.parse(raw) as T
  } catch {
    return fallback
  }
}

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

/** 把响应里的码翻成人话再抛；连码都没有时也给一句能读的。 */
async function failure(resp: Response): Promise<Error> {
  let code = ''
  try {
    const body = (await resp.json()) as { code?: string }
    code = body?.code || ''
  } catch {
    /* 非 JSON 响应：走通用兜底 */
  }
  return new Error(code ? debugTunnelMessage(code) : t('debug.err.unknown'))
}

/** 列出一台机器上在监听的本机端口。 */
export async function listListeningPorts(machineId: string): Promise<ListeningPortsResult> {
  if (config.mock) {
    return loadValidationState<ListeningPortsResult>('debugPorts', { status: 'ok', ports: [] })
  }
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(machineId)}/listening-ports`, {
    headers: await authHeaders(),
  })
  if (!resp.ok) throw await failure(resp)
  const body = (await resp.json()) as ListeningPortsResult
  return { status: body.status ?? 'unavailable', ports: body.ports ?? [] }
}

function mockTunnel(machineId: string, port: number, opts: OpenTunnelOptions): DebugTunnel {
  const now = Date.now()
  const url = `https://kite-debug-mock${port}.example.test`
  return {
    id: `mock-${port}`,
    machineId,
    machineLabel: machineId,
    port,
    label: opts.label,
    title: opts.title,
    path: opts.path,
    url,
    openUrl: url + (opts.path ?? ''),
    enterUrl: `${url}/__kite/enter?t=mock${opts.path ? `&next=${encodeURIComponent(opts.path)}` : ''}`,
    createdAt: new Date(now).toISOString(),
    expiresAt: new Date(now + 2 * 3600_000).toISOString(),
  }
}

/** 把这台机器的这个端口开成一条调试隧道。 */
export async function openDebugTunnel(machineId: string, port: number, opts: OpenTunnelOptions = {}): Promise<DebugTunnel> {
  if (config.mock) return mockTunnel(machineId, port, opts)
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(machineId)}/debug-tunnels`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify({ port, label: opts.label ?? '', path: opts.path ?? '', title: opts.title ?? '' }),
  })
  if (!resp.ok) throw await failure(resp)
  return (await resp.json()) as DebugTunnel
}

/** 列出自己名下仍然有效的隧道。 */
export async function listDebugTunnels(): Promise<{ tunnels: DebugTunnel[]; enabled: boolean }> {
  if (config.mock) {
    return { tunnels: loadValidationState<DebugTunnel[]>('debugTunnels', mockTunnels()), enabled: true }
  }
  const resp = await fetch(`${config.apiBase}/debug-tunnels`, { headers: await authHeaders() })
  if (!resp.ok) throw await failure(resp)
  const body = (await resp.json()) as { tunnels?: DebugTunnel[]; enabled?: boolean }
  return { tunnels: body.tunnels ?? [], enabled: body.enabled ?? false }
}

/**
 * 给一条已经开着的隧道再领一张一次性进入票。
 *
 * cookie 是 host-only 的、只在兑过票的那个浏览器里——换台设备、换个浏览器，裸地址就是「已失效」。
 * 所以列表里的「打开」永远从这里领票再进。
 */
export async function reenterDebugTunnel(tunnelId: string): Promise<DebugTunnel> {
  if (config.mock) {
    const list = loadValidationState<DebugTunnel[]>('debugTunnels', mockTunnels())
    const x = list.find((it) => it.id === tunnelId)
    if (!x) throw new Error(t('debug.err.notFound'))
    return { ...x, enterUrl: `${x.url}/__kite/enter?t=mock${x.path ? `&next=${encodeURIComponent(x.path)}` : ''}` }
  }
  const resp = await fetch(`${config.apiBase}/debug-tunnels/${encodeURIComponent(tunnelId)}/ticket`, {
    method: 'POST',
    headers: await authHeaders(),
    signal: AbortSignal.timeout(35000),
  })
  if (!resp.ok) throw await failure(resp)
  return (await resp.json()) as DebugTunnel
}

export type DebugProbeStatus = 'ok' | 'unknown' | 'connecting' | 'ended'
export function isDebugConnectionError(e: unknown): boolean {
  return !!e && typeof e === 'object' && 'name' in e && ['TimeoutError', 'AbortError', 'TypeError'].includes(String(e.name))
}

/**
 * 给一条开着的隧道续期：有效期从此刻重新算满一整段，浏览器里已有的进入凭证跟着延长。
 *
 * 验证要做很久时，用户自己点一下就够了——不必再花一轮对话让 agent 替他续。
 */
export async function renewDebugTunnel(tunnelId: string): Promise<DebugTunnel> {
  if (config.mock) {
    const list = loadValidationState<DebugTunnel[]>('debugTunnels', mockTunnels())
    const x = list.find((it) => it.id === tunnelId)
    if (!x) throw new Error(t('debug.err.notFound'))
    const fresh = { ...x, expiresAt: new Date(Date.now() + 2 * 3600_000).toISOString() }
    saveValidationState('debugTunnels', list.map((it) => (it.id === tunnelId ? fresh : it)))
    return fresh
  }
  const resp = await fetch(`${config.apiBase}/debug-tunnels/${encodeURIComponent(tunnelId)}/renew`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  if (!resp.ok) throw await failure(resp)
  return (await resp.json()) as DebugTunnel
}

/** 关掉一条隧道。关掉之后那个地址立刻失效，不会复活。 */
export async function closeDebugTunnel(tunnelId: string): Promise<void> {
  if (config.mock) {
    saveValidationState('debugTunnels', loadValidationState<DebugTunnel[]>('debugTunnels', mockTunnels()).filter((it) => it.id !== tunnelId))
    return
  }
  const resp = await fetch(`${config.apiBase}/debug-tunnels/${encodeURIComponent(tunnelId)}`, {
    method: 'DELETE',
    headers: await authHeaders(),
  })
  if (!resp.ok) throw await failure(resp)
}

// mock 模式的默认数据（验收现场可用 sessionStorage 覆盖）。
// i18n-allow-block: 只在 mock 分支使用的示例请求，生产构建会摇掉
const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
function mockTunnels(): DebugTunnel[] {
  return [{
    id: 'mock-tunnel-1', machineId: 'ubuntu', machineLabel: 'ubuntu', agent: 'claude', port: 3000, title: '登录页改版', path: '/login',
    url: 'https://debug-tunnel.example.com', openUrl: 'https://debug-tunnel.example.com/login',
    createdAt: ago(12 * 60e3), expiresAt: new Date(Date.now() + 108 * 60e3).toISOString(),
  }]
}
// i18n-allow-block-end
