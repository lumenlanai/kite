// 密钥保管应用 iframe 的 postMessage 协议（v1），由父页面使用。
//
// 红线：
//   · 消息里永远没有值；协议里也没有「提交 / 删除」一类写操作消息，写入只由框内真实点击触发；
//   · 收消息同时核对 origin === 密钥保管应用域、source === 框的 contentWindow、ch === 本框通道号、v === 1，
//     并逐字段白名单——多一个字段整条丢弃；
//   · 发消息只发给密钥保管应用域，绝不用 '*'。

export const FRAME_PROTOCOL_VERSION = 1
export const FRAME_MIN_HEIGHT = 120
const FRAME_MAX_HEIGHT = 640

export type FrameOutcome = 'delivered' | 'saved' | 'saved_unused' | 'declined' | 'updated' | 'deleted' | 'bound'
/** 旧调用方能收到的结果集合；'bound' 只给运维绑定阶段（KeytailFrame 的 accept 显式放行），其它调用方即使收到合法的 bound 也丢弃。 */
export const LEGACY_OUTCOMES: readonly FrameOutcome[] = ['delivered', 'saved', 'saved_unused', 'declined', 'updated', 'deleted']
/** 能力标记：写在嵌入页地址的 # 片段里（cap=…），密钥保管应用的框见到它才进入运维选择流程；旧父页没有它，在框内就被拦住。 */
export const FRAME_CAP_OPS_CHOOSE = 'ops-choose.1'
export type FrameErrorCode = 'login_required' | 'gone' | 'forbidden' | 'conflict' | 'network'

export type FrameMessage =
  | { type: 'ready' }
  | { type: 'size'; height: number }
  | { type: 'busy'; busy: boolean }
  // bindingId / publicKey：服务器登录信息保存成功时密钥保管应用多带回的两项；页面只拿它们判断「保存成功」，不上传、不落存储。
  // host / port / username：同一条消息里的三项公开信息（不含口令和私钥），页面原样交给 connect。
  // outcome 为 'bound'（运维选好凭据并已在密钥保管应用里允许）时只带 bindingId（mb_…，必填）与 credentialId（可选），不带其它任何键。
  | { type: 'result'; outcome: FrameOutcome; requestId?: string; credentialId?: string; bindingId?: string; publicKey?: string; host?: string; port?: number; username?: string }
  | { type: 'error'; code: FrameErrorCode }
  | { type: 'close' }

const OUTCOMES: readonly string[] = [...LEGACY_OUTCOMES]
const ERRORS: readonly string[] = ['login_required', 'gone', 'forbidden', 'conflict', 'network']
const REQUEST_ID_RE = /^sr_[A-Za-z0-9]{8,64}$/
const CREDENTIAL_ID_RE = /^[A-Za-z0-9._-]{1,64}$/
const BINDING_ID_RE = /^[A-Za-z0-9._:-]{1,128}$/
// 运维绑定编号（密钥保管应用的 mb_ 绑定）：比通用的 BINDING_ID_RE 严，bound 只认它。
const MCP_BINDING_ID_RE = /^mb_[A-Za-z0-9_-]{12,64}$/
// OpenSSH 公钥一行（类型 + 公钥本体 + 可选备注），不含控制字符。
const HOST_RE = /^[A-Za-z0-9._:\-\[\]%]{1,255}$/
const USERNAME_RE = /^[^\x00-\x1f\x7f\s]{1,64}$/
const PUBLIC_KEY_RE = /^[A-Za-z0-9@._-]+ [A-Za-z0-9+/=]+( [^\x00-\x1f\x7f]{0,128})?$/

/** 128 位随机通道号，base64url（22 个字符，落在密钥保管应用 [A-Za-z0-9_-]{16,64} 的口径里）。 */
export function newChannel(): string {
  const b = new Uint8Array(16)
  crypto.getRandomValues(b)
  let s = ''
  for (const x of b) s += String.fromCharCode(x)
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

function keysAre(o: Record<string, unknown>, required: string[], optional: string[] = []): boolean {
  const got = Object.keys(o)
  if (!required.every((k) => Object.prototype.hasOwnProperty.call(o, k))) return false
  return got.every((k) => required.includes(k) || optional.includes(k))
}

/** 解析一条框发来的消息；来源、source、通道号、版本、字段任何一项不对都返回 null。 */
export function parseFrameMessage(
  ev: { data: unknown; origin: string; source: unknown },
  opts: { origin: string; source: unknown; ch: string },
): FrameMessage | null {
  if (ev.source == null || ev.source !== opts.source || ev.origin !== opts.origin) return null
  const d = ev.data
  if (!d || typeof d !== 'object' || Array.isArray(d)) return null
  const o = d as Record<string, unknown>
  if (o.v !== FRAME_PROTOCOL_VERSION || o.ch !== opts.ch) return null
  const base = ['type', 'v', 'ch']
  switch (o.type) {
    case 'ready':
    case 'close':
      return keysAre(o, base) ? { type: o.type } : null
    case 'size':
      if (!keysAre(o, [...base, 'height']) || typeof o.height !== 'number' || !Number.isFinite(o.height)) return null
      return { type: 'size', height: o.height }
    case 'busy':
      if (!keysAre(o, [...base, 'busy']) || typeof o.busy !== 'boolean') return null
      return { type: 'busy', busy: o.busy }
    case 'result': {
      // bound：键集合恰好是 base + outcome + bindingId（+ credentialId）；多一个键（含 requestId、publicKey 等）整条丢弃。
      if (o.outcome === 'bound') {
        if (!keysAre(o, [...base, 'outcome', 'bindingId'], ['credentialId'])) return null
        if (typeof o.bindingId !== 'string' || !MCP_BINDING_ID_RE.test(o.bindingId)) return null
        if (o.credentialId !== undefined && (typeof o.credentialId !== 'string' || !CREDENTIAL_ID_RE.test(o.credentialId))) return null
        const b: FrameMessage = { type: 'result', outcome: 'bound', bindingId: o.bindingId }
        if (o.credentialId) b.credentialId = o.credentialId as string
        return b
      }
      if (!keysAre(o, [...base, 'outcome'], ['requestId', 'credentialId', 'bindingId', 'publicKey', 'host', 'port', 'username'])) return null
      if (typeof o.outcome !== 'string' || !OUTCOMES.includes(o.outcome)) return null // 'bound' 已在上面单独处理，不在这个集合里
      if (o.requestId !== undefined && (typeof o.requestId !== 'string' || !REQUEST_ID_RE.test(o.requestId))) return null
      if (o.credentialId !== undefined && (typeof o.credentialId !== 'string' || !CREDENTIAL_ID_RE.test(o.credentialId))) return null
      if (o.bindingId !== undefined && (typeof o.bindingId !== 'string' || !BINDING_ID_RE.test(o.bindingId))) return null
      if (o.publicKey !== undefined && (typeof o.publicKey !== 'string' || o.publicKey.length > 2048 || !PUBLIC_KEY_RE.test(o.publicKey))) return null
      if (o.host !== undefined && (typeof o.host !== 'string' || !HOST_RE.test(o.host))) return null
      if (o.port !== undefined && (typeof o.port !== 'number' || !Number.isInteger(o.port) || o.port < 1 || o.port > 65535)) return null
      if (o.username !== undefined && (typeof o.username !== 'string' || !USERNAME_RE.test(o.username))) return null
      const m: FrameMessage = { type: 'result', outcome: o.outcome as FrameOutcome }
      if (o.host) m.host = o.host as string
      if (o.port) m.port = o.port as number
      if (o.username) m.username = o.username as string
      if (o.bindingId) m.bindingId = o.bindingId as string
      if (o.publicKey) m.publicKey = o.publicKey as string
      if (o.requestId) m.requestId = o.requestId as string
      if (o.credentialId) m.credentialId = o.credentialId as string
      return m
    }
    case 'error':
      if (!keysAre(o, [...base, 'code']) || typeof o.code !== 'string' || !ERRORS.includes(o.code)) return null
      return { type: 'error', code: o.code as FrameErrorCode }
  }
  return null
}

export function clampHeight(h: number): number {
  return Math.min(FRAME_MAX_HEIGHT, Math.max(FRAME_MIN_HEIGHT, Math.round(h)))
}

/**
 * 密钥保管应用域：生态地址配置里的密钥保管应用网页地址取 origin（运行时注入 > 构建期 env > 稳定入口，不硬编码）。
 * 正式构建只认 https；本机 http://localhost / 127.0.0.1 只在开发构建里放行（CSP 的 frame-src 之外再收一层）。
 */
export function keytailOrigin(base: string, dev: boolean = import.meta.env.DEV): string {
  try {
    const u = new URL(base)
    if (u.protocol === 'https:') return u.origin
    return dev && u.protocol === 'http:' && (u.hostname === 'localhost' || u.hostname === '127.0.0.1') ? u.origin : ''
  } catch {
    return ''
  }
}

/**
 * 框带回的结果是不是本框要的那一条：嵌进决策卡后框里可能跳到别的请求，别的请求的结果不能当成本卡的完成态。
 *   · expectId 是 sr_…（请求）：带回的 requestId 必须就是它（请求页的结果总带 requestId）；
 *   · 否则是一把密钥：不能带回任何 requestId（那是框跳去了某个请求），带回的 credentialId 也得是它；
 *   · 没给 expectId（如新建，id 还不存在）不比。
 */
export function resultMatches(m: { requestId?: string; credentialId?: string }, expectId?: string): boolean {
  if (!expectId) return true
  if (REQUEST_ID_RE.test(expectId)) return m.requestId === expectId
  return m.requestId === undefined && (m.credentialId === undefined || m.credentialId === expectId)
}
