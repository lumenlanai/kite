// 受信任的站点在新标签页打开，其它站点先由 linkGate 确认。
// 生态的域名不写死：取账号服务的地址（运行时配置），去掉第一段，例如 account.<生态域> → <生态域>。
// 没有账号服务的版本（个人版）没有生态站点：所有网址都按外部站点处理。
import { authIssuerIfAny } from '@lumenlanai/kite-web/auth'

const IP = /^\d{1,3}(\.\d{1,3}){3}$|^\[?[0-9a-f:]+\]?$/i

function ecosystemSuffix(): string | null {
  const host = authIssuerIfAny()?.host
  if (!host) return null
  const h = host.replace(/:\d+$/, '').toLowerCase()
  const parts = h.split('.')
  if (IP.test(h) || parts.length < 3) return h
  return parts.slice(1).join('.')
}

/** 只认 http / https；别的协议（javascript:、file:、自定义协议）一律不开。 */
export function parseWebUrl(raw: string): URL | null {
  try {
    const u = new URL(raw)
    return u.protocol === 'https:' || u.protocol === 'http:' ? u : null
  } catch {
    return null
  }
}

export function isEcosystemUrl(u: URL, suffix = ecosystemSuffix()): boolean {
  if (!suffix) return false
  const h = u.hostname.toLowerCase()
  return u.protocol === 'https:' && (h === suffix || h.endsWith(`.${suffix}`))
}

/** 裸网址在正文里显示成「域名」（带路径的加「/…」），完整地址放在悬停提示里。 */
export function shortLinkLabel(u: URL): string {
  const host = u.hostname.replace(/^www\./, '')
  return u.pathname && u.pathname !== '/' ? `${host}/…` : host
}
