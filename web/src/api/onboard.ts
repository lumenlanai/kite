// 接入新机的 REST 客户端：调 relay POST /v1/machines 签发 per-machine token + scope，
// 拿回一键安装命令（域名 / 命令由 relay 服务端决定，前端**不再 `<kite relay>` 占位**）。
//
// scope（agent 多选）随请求真生效——relay 据此把 token 限定到这些 agent（红线：不留点了没用的假控件）。
// 工作区前缀已从接入弹窗移除：接入时不知机器 OS、路径示例只能猜；改到接入成功后在「机器设置」
// 按真实 OS 配（PATCH /machines/:id 的 workspaces 维度，见 api/machine.ts updateMachineWorkspaces）。
//
// 鉴权：携 account access JWT（Authorization: Bearer），与 WS / 其它 REST 同一身份。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { useUsageGate } from '@lumenlanai/kite-web/hooks'

export interface OnboardRequest {
  machineId: string
  agents?: string[]
  workspaces?: string[]
}

export interface OnboardResponse {
  machineId: string
  token: string
  install: string // Linux/macOS 一键命令（curl …/install | sh）
  installPs1: string // Windows 一键命令（powershell -NoProfile … -Command "irm …/install.ps1 | iex"）
  baseUrl: string // relay 对外基址
}

// UpgradePrompt 是 relay 在 402 时给出的操作限制。
export interface UpgradePrompt {
  reason: string
  plan?: string
  status?: string
  maxMachines?: number
  currentMachines?: number
  baseMachines?: number
  addonMachines?: number
  catalogPath?: string
}

// OnboardQuotaError 把接入额度闸的 402（{error, upgrade}）结构化抛出，便于上层弹会员升级软提示。
export class OnboardQuotaError extends Error {
  upgrade: UpgradePrompt
  constructor(message: string, upgrade: UpgradePrompt) {
    super(message)
    this.upgrade = upgrade
  }
}

// onboardMachine 调 relay 签发 token + scope，返回三平台安装命令。
// 402（额度 / 到期闸）→ 抛 OnboardQuotaError（带 upgrade），上层据此弹会员升级软提示。
export async function onboardMachine(req: OnboardRequest): Promise<OnboardResponse> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify(req),
  })
  if (!resp.ok) {
    if (resp.status === 402) {
      const data = (await resp.json().catch(() => null)) as { error?: string; upgrade?: UpgradePrompt } | null
      const prompt = data?.upgrade && typeof data.upgrade === 'object' ? data.upgrade : { reason: '' }
      const message = useUsageGate().explainLimit?.(prompt) ?? t('err.onboard.failed', { status: resp.status })
      throw new OnboardQuotaError(message, prompt)
    }
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.onboard.failed', { status: resp.status })))
  }
  return (await resp.json()) as OnboardResponse
}

export type InstallOS = 'linux' | 'macos' | 'windows'

export interface InstallCommand {
  // 这张码本身：查接入进度要带它。
  code: string
  command: string
  commands: Record<InstallOS, string>
  expiresAt: number
  // 服务端算好的剩余秒数；网页只用它、以收到响应的时刻起算，不拿 expiresAt 与浏览器时钟比。
  expiresInSec: number
}

export type EnrollProgressState = 'waiting' | 'installing' | 'connecting' | 'stalled' | 'connected' | 'offline' | 'expired' | 'replaced' | 'revoked' | 'exhausted'

export interface EnrollProgress {
  state: EnrollProgressState
  machineId?: string
  machineName?: string
  expiresInSec?: number
}

// InstallCodeError 是签接入码被拒：code 取响应里的 error（如 database_required），取不到为空串。
export class InstallCodeError extends Error {
  code: string
  constructor(message: string, code: string) {
    super(message)
    this.code = code
  }
}

// issueInstallCommand 签一张一次性接入码，拿回三个系统各自的命令（同一张码）。
// 每次成功都会让同一管理员之前那张未用的码失效，所以调用方要复用，别随手多签。
export async function issueInstallCommand(os: InstallOS): Promise<InstallCommand> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/install-codes`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
    body: JSON.stringify({ os }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    const code = (() => {
      try {
        const data = JSON.parse(text) as { error?: unknown }
        return typeof data.error === 'string' ? data.error : ''
      } catch {
        return ''
      }
    })()
    throw new InstallCodeError(humanizeError(text, t('err.onboard.failed', { status: resp.status })), code)
  }
  return (await resp.json()) as InstallCommand
}

// EnrollProgressError 是查进度被拒：status 为 HTTP 状态码（网络层失败时不是这个类，由调用方当作「暂时查不到」），
// code 取响应里的 error，retryAfterSec 取 Retry-After（没有为 0）。
export class EnrollProgressError extends Error {
  status: number
  code: string
  retryAfterSec: number
  constructor(message: string, status: number, code: string, retryAfterSec: number) {
    super(message)
    this.status = status
    this.code = code
    this.retryAfterSec = retryAfterSec
  }
}

// fetchInstallProgress 查一张接入码的进度。只读，不消耗这张码。
export async function fetchInstallProgress(code: string): Promise<EnrollProgress> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/install-codes/progress`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` },
    body: JSON.stringify({ code }),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    let errCode = ''
    try {
      const data = JSON.parse(text) as { error?: unknown }
      if (typeof data.error === 'string') errCode = data.error
    } catch {
      /* 响应体不是 JSON：只用状态码判断 */
    }
    throw new EnrollProgressError(errCode || String(resp.status), resp.status, errCode, Number(resp.headers?.get?.('Retry-After')) || 0)
  }
  return (await resp.json()) as EnrollProgress
}
