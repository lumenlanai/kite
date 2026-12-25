// 限制这个页面里的框架能打开的地址：只有应用界面和密钥保管页面。直接写在框架里的内容（文件预览）没有地址，不受影响。
// 多条限制同时生效时只会更严，所以地址一次写全，整个页面只加一条；部署方自己设的限制照旧。
import { config, ecoProductUrl } from '../api/config'
import { keytailOrigin } from '../components/keytail/frameProtocol'

let meta: HTMLMetaElement | undefined
let limited: Promise<boolean> | undefined

/** 第一个应用框架创建之前调用。返回 false 是没能确认限制已经生效，这时不能打开应用；下次调用会再确认一次。 */
export function limitFrames(): Promise<boolean> {
  limited ??= apply().catch(() => false).then((ok) => { if (!ok) limited = undefined; return ok })
  return limited
}

async function apply(): Promise<boolean> {
  if (document) return true
  const views = new URL(`${config.apiBase}/apps/views/`, location.href).href
  if (!meta) {
    meta = document.createElement('meta')
    meta.httpEquiv = 'Content-Security-Policy'
    meta.content = ['frame-src', views, keytailOrigin(ecoProductUrl('keytail'))].filter(Boolean).join(' ')
    document.head.append(meta)
  }
  return inForce(views)
}

/** 让一个看不见的框架去打开不在名单里的地址，浏览器说是这一条拦下的才算数。 */
function inForce(views: string): Promise<boolean> {
  return new Promise((resolve) => {
    const probe = document.createElement('iframe')
    const done = (ok: boolean) => {
      clearTimeout(timer)
      document.removeEventListener('securitypolicyviolation', onBlocked)
      probe.remove()
      resolve(ok)
    }
    const onBlocked = (e: SecurityPolicyViolationEvent) => {
      if (e.effectiveDirective === 'frame-src' && e.disposition === 'enforce' && e.originalPolicy.includes(views)) done(true)
    }
    const timer = setTimeout(() => done(false), 3000)
    document.addEventListener('securitypolicyviolation', onBlocked)
    probe.hidden = true
    probe.setAttribute('sandbox', '')
    probe.src = 'https://not-listed.invalid/'
    document.body.append(probe)
  })
}
