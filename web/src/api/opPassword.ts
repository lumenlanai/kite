// 操作密码（二级密码）REST 客户端 + 全局挑战编排。
// 鉴权：携 account access JWT（Authorization: Bearer），与 machine / share 同一身份。
//
// 「用时才设」：高危动作（删机器 / 发起分享）触发 relay 的 requireOpPassword 门未过 → 401
// {error:"op_password_required", hasPin}。guardedFetch 拦下 → 弹操作密码层（无 PIN 引导设置 / 有 PIN 弹校验）
// → 通过（拿到放行窗口）后**重发一次原请求**。区分普通 unauthorized（那是账号会话失效，另处理）。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { useOpPasswordStore } from '../stores/opPassword'

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

// 失败时说人话；HTTP 状态码只留在控制台，不露到界面上。
function opPwFailure(resp: Response, text: string, fallback: string): Error {
  console.error(`[opPassword] HTTP ${resp.status}`, text)
  return new Error(humanizeError(text, fallback))
}

export interface OpPwStatus {
  hasPin: boolean
  required: boolean
  freshUntil?: string
}

// getOpPwStatus 查操作密码状态（安全设置页 / 门前判是否需设置）。
export async function getOpPwStatus(): Promise<OpPwStatus> {
  const resp = await fetch(`${config.apiBase}/auth/op-password/status`, { headers: await authHeaders() })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw opPwFailure(resp, text, t('err.opPassword.status'))
  }
  return (await resp.json()) as OpPwStatus
}

// setOpPassword 设置（首次，无 oldPin）或修改（带 oldPin）操作密码。已设无 oldPin → relay 回 409。
export async function setOpPassword(pin: string, oldPin?: string): Promise<void> {
  const body: Record<string, string> = { pin }
  if (oldPin) body.oldPin = oldPin
  const resp = await fetch(`${config.apiBase}/auth/op-password/set`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify(body),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw opPwFailure(resp, text, t('err.opPassword.set'))
  }
}

// verifyOpPassword 校验操作密码（成功 relay 授予放行窗口）。错误 → 抛人话消息；锁定 → 423 文案。
export async function verifyOpPassword(pin: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}/auth/op-password/verify`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify({ pin }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw opPwFailure(resp, text, t('err.opPassword.verify'))
  }
}

// sendOpPwReset 发操作密码重置短信码到本人绑定手机。relay 转发 account 敏感操作发码。
export async function sendOpPwReset(): Promise<{ expiresIn: number }> {
  const resp = await fetch(`${config.apiBase}/auth/op-password/reset/send`, {
    method: 'POST',
    headers: await authHeaders(),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.opPassword.sendCode', { status: resp.status })))
  }
  return (await resp.json()) as { expiresIn: number }
}

// verifyOpPwReset 校短信码 + 设新操作密码。成功 relay 授予放行窗口。
export async function verifyOpPwReset(code: string, pin: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}/auth/op-password/reset/verify`, {
    method: 'POST',
    headers: await authHeaders(),
    body: JSON.stringify({ code, pin }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.opPassword.reset', { status: resp.status })))
  }
}

// OpPwCancelledError：用户在操作密码门主动取消（× / Esc / 放弃校验）。**不是失败**——高危动作未执行、
// 原状态（pending / 委派 / 机器 / 归档）完好保留。消费方 catch 到它应**静默 no-op**（不冒红色错误提示），
// 与「校验出错 / 网络失败」等真错误区分（BUG-06：取消原先返回原始 401，被消费方当失败上抛冒红字）。
export class OpPwCancelledError extends Error {
  constructor() {
    super('op_password_cancelled')
    this.name = 'OpPwCancelledError'
  }
}

// isOpPwCancelled：判某错误是否为用户取消操作密码门（消费方 catch 里用来静默跳过、不报错）。
export function isOpPwCancelled(e: unknown): e is OpPwCancelledError {
  return e instanceof OpPwCancelledError
}

// isTokenExpired：relay 对「验签过、只是 exp 到点」的票回 401 {"error":"token_expired"}，
// 与伪造 / 畸形票分开。端上据此静默续期重发，而不是当成凭证错误或动作失败。
function isTokenExpired(body: string): boolean {
  try {
    return (JSON.parse(body) as { error?: string }).error === 'token_expired'
  } catch {
    return false
  }
}

function parseOpPwRequired(body: string): { required: boolean; hasPin: boolean } {
  try {
    const o = JSON.parse(body) as { error?: string; hasPin?: boolean }
    if (o.error === 'op_password_required') return { required: true, hasPin: !!o.hasPin }
  } catch {
    /* 非 JSON */
  }
  return { required: false, hasPin: false }
}

// guardedFetch 跑 doFetch；若 relay 回 401 op_password_required → 弹操作密码层（设置 / 校验）→ 通过后**重发一次**。
// 用户取消 / 放弃校验 → 抛 OpPwCancelledError（**非失败**，消费方静默 no-op，见 BUG-06）；高危动作未执行、
// 原状态完好。doFetch 须可安全重放（relay 侧门在副作用前，401 零副作用）。
export async function guardedFetch(doFetch: () => Promise<Response>): Promise<Response> {
  let resp = await doFetch()
  if (resp.status !== 401) return resp
  let body = await resp
    .clone()
    .text()
    .catch(() => '')
  // 票过期（relay 回 token_expired）：静默续一次再重发，别把它当成动作失败甩给用户。
  // access token 只活 15 分钟，页面停留久一点再操作必然撞上；此前这里一律显示成「加载失败 /
  // 移除失败」，而真正要做的只是换一枚新票。sdk 侧续期是单飞的，并发重发不会打出 401 风暴。
  if (isTokenExpired(body)) {
    resp = await doFetch()
    if (resp.status !== 401) return resp
    body = await resp
      .clone()
      .text()
      .catch(() => '')
  }
  const { required, hasPin } = parseOpPwRequired(body)
  if (!required) return resp // 普通 unauthorized，不拦
  const store = useOpPasswordStore()
  const ok = await store.runChallenge(hasPin)
  if (!ok) throw new OpPwCancelledError() // 用户取消 → 明确「取消」哨兵，消费方不当失败报错
  return await doFetch() // 拿到放行窗口，重发一次
}
