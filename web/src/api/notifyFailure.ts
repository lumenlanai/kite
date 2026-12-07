import { humanizeError } from './errors'
import { t } from '../i18n'
export interface NotifyFailureOptions { status?: number; retryAfter?: string | null }
export class NotifyFailure extends Error {
 readonly code: string
 readonly status?: number
 readonly retryAfterMs: number
 constructor(code: unknown, options: NotifyFailureOptions = {}) {
  const safe = typeof code === 'string' && /^notify\.[a-z_]+$/.test(code) ? code : 'notify.unavailable'
  super(humanizeError(safe,t('err.notify.unavailable')))
  this.code=safe
  this.status=options.status
  const raw=options.retryAfter?.trim() ?? ''
  const seconds=raw ? Number(raw) : NaN
  const delay=Number.isFinite(seconds) ? seconds*1000 : Date.parse(raw)-Date.now()
  this.retryAfterMs=Number.isFinite(delay) ? Math.max(0,delay) : 0
 }
}

/** 程序自己的异常（不是服务端明确的失败）：交给浏览器的全局错误通道，照常上报；不当成「通知不可用」。 */
export function reportProgramError(e: unknown): void {
 const report = (globalThis as { reportError?: (err: unknown) => void }).reportError
 if (typeof report === 'function') report.call(globalThis, e)
 else console.error(e)
}
