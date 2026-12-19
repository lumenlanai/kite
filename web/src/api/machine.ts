// 机器 REST 客户端。
// 鉴权：携 account access JWT（Authorization: Bearer），与 onboard / WS 同一身份。

import { config } from './config'
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { humanizeError } from './errors'
import { guardedFetch } from './opPassword'
import { accessToken } from '@lumenlanai/kite-web/auth'

// 视觉门的独立夹具（e2e/restart-plan.html）自己接管网络请求，把 restartMock 设成 'off' 就不走这套 dev 夹具。
const mock = () => import.meta.env.DEV && config.mock && config.restartMock !== 'off'

// patchMachine 调 PATCH /v1/machines/:id（owner 守门在 relay；非 owner 返 403/404）。
// body 各字段可选：只传要改的（displayName / agents / workspaces）。
// plain：兜底文案不带 HTTP 状态码（设备页三项弹框直接给用户看，状态码对用户没有意义）。
async function patchMachine(id: string, body: Record<string, unknown>, failMsg: string, plain = false): Promise<void> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${token}`,
    },
    body: JSON.stringify(body),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, plain ? failMsg : `${failMsg}（HTTP ${resp.status}）`))
  }
}

// renameMachine 改机器显示名。owner 守门在 relay；非 owner 返 403。
export async function renameMachine(id: string, displayName: string): Promise<void> {
  // 仅本地调试页（视觉门用）：示例数据没有真账号，直接成功；?mockRenameFail=1 扮演服务端拒绝。
  if (import.meta.env.DEV && config.mock) {
    if (new URLSearchParams(window.location.search).get('mockRenameFail')) throw new Error(t('err.machine.rename'))
    return
  }
  return patchMachine(id, { displayName }, t('err.machine.rename'), true)
}

// updateMachineAgents 改机器「可驱动 agent」scope（免重装放开 codex/opencode）。
// agents 是允许的 agent 白名单；空数组 = 不限（驱动本机已装的所有 agent）。原接入 token 不变、daemon 无需重 enroll。
// owner 守门：只有机器 owner 能改自己机器的 scope，跨租改 scope 被 relay 拒（403）。
export async function updateMachineAgents(id: string, agents: string[]): Promise<void> {
  return patchMachine(id, { agents }, t('err.machine.scope'))
}

// updateMachineWorkspaces 改机器「允许的工作区前缀」scope（接入后按机器设置工作区）。
// workspaces 是允许的工作区前缀白名单；空数组 = 不限目录（token 可在任意路径起会话）。
// 接入时不再填工作区（OnboardModal 已移除该输入）——接入成功后在「机器设置」按真实 OS 配置，
// 故此处单独 PATCH workspaces 维度，不动 agents（patchMachine 各维度 present 才改）。owner 守门在 relay。
export async function updateMachineWorkspaces(id: string, workspaces: string[]): Promise<void> {
  return patchMachine(id, { workspaces }, t('err.machine.workspaces'))
}

// updateMachineDefaultAgent 改机器「默认 agent」（[B9 真机验反馈]）：委派 / 起会话未指定 agent 时的回落。
// '' = 清空默认（回落 daemon 兜底 claude）。owner 守门在 relay（跨租改被拒 403）。
export async function updateMachineDefaultAgent(id: string, defaultAgent: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) {
    if (new URLSearchParams(window.location.search).get('mockRenameFail')) throw new Error(t('err.machine.defaultAgent'))
    return
  }
  return patchMachine(id, { defaultAgent }, t('err.machine.defaultAgent'), true)
}

// updateMachineDefaultWorkspace 改机器「默认工作目录」。'' = 清空（沿用机器自带的目录）。
// 必须落在该机「可访问的目录」内（可访问目录为空 = 不限）；owner 守门与校验在 relay。
export async function updateMachineDefaultWorkspace(id: string, defaultWorkspace: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) {
    if (new URLSearchParams(window.location.search).get('mockRenameFail')) throw new Error(t('err.machine.defaultWorkspace'))
    return
  }
  return patchMachine(id, { defaultWorkspace }, t('err.machine.defaultWorkspace'), true)
}

// updateMachineAgentOrder 保存该机 agent 展示顺序。仅影响 UI 排列，不改变 scope / 默认 / 执行。
export async function updateMachineAgentOrder(id: string, agentOrder: string[]): Promise<void> {
  return patchMachine(id, { agentOrder }, t('err.machine.agentOrder'))
}

// updateMachineAgentPermissions 改机器「各 agent 默认权限档」（agent 实例名 → vendor 专属档位串）。
// {} = 清空全部定制（全原生默认）。owner 守门在 relay（跨租改被拒 403）；
// web 只提供共享支持表中的档位，relay 入库和 daemon 启动都会对未知档 fail-closed。
export async function updateMachineAgentPermissions(id: string, agentPermissions: Record<string, string>): Promise<void> {
  return patchMachine(id, { agentPermissions }, t('err.machine.permissions'))
}

// ── 自定义智能体（电脑主人本人在设置里增删；POST / DELETE /v1/machines/:id/custom-agents）──
// 保存与删除各带一把幂等键：同一次点击重放只算一次。服务端只回码（403 没放行终端；409 电脑不在线、
// 要先更新、刚被改过或上一次还在处理；503 暂时处理不了；其余 400），按码说人话，认不出的走兜底，不露码。
const CUSTOM_AGENT_ERRORS: Record<string, MessageKey> = {
  custom_agent_invalid: 'agentCustom.err.invalid',
  custom_agent_name_taken: 'agentCustom.err.nameTaken',
  custom_agent_bin_not_found: 'agentCustom.err.binNotFound',
  custom_agent_limit: 'agentCustom.err.limit',
  machine_offline: 'agentCustom.offline',
  scope_denied: 'agentCustom.noShell',
  daemon_upgrade: 'install.reason.daemon_upgrade',
}

const customAgentText = (code: string) => t(CUSTOM_AGENT_ERRORS[code] ?? 'agentCustom.err.fallback')

class CustomAgentError extends Error {
  constructor(readonly code: string) {
    super(customAgentText(code))
  }
}

// 每次请求现取一把新的幂等键：这台电脑的自定义项刚被别处改过（rev_conflict）时，服务端已按最新版本号
// 处理，换一把键自动重试一次即可，用户不用重点。
async function customAgentCall(method: 'POST' | 'DELETE', path: (key: string) => string, body?: (key: string) => Record<string, unknown>): Promise<{ id?: string }> {
  for (let attempt = 0; ; attempt++) {
    try {
      return await customAgentOnce(method, path, body)
    } catch (e) {
      if (attempt === 0 && e instanceof CustomAgentError && e.code === 'rev_conflict') continue
      throw e
    }
  }
}

async function customAgentOnce(method: 'POST' | 'DELETE', path: (key: string) => string, body?: (key: string) => Record<string, unknown>): Promise<{ id?: string }> {
  const key = crypto.randomUUID()
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}/machines/${path(key)}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body ? { 'Content-Type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body(key)) } : {}),
    })
  } catch {
    throw new CustomAgentError('')
  }
  const json = (await resp.json().catch(() => ({}))) as { id?: string; code?: string; error?: string }
  if (resp.ok) return json
  throw new CustomAgentError(json.code ?? json.error ?? '')
}

export interface CustomAgentDraft {
  /** 编辑时带上已存的编号；新增不带。 */
  id?: string
  display: string
  /** 启动命令按参数数组存，不经 shell 执行。 */
  argv: string[]
}

// saveCustomAgent 新增或修改一个自定义智能体；返回它的编号（新增时由电脑生成）。
export async function saveCustomAgent(machineId: string, draft: CustomAgentDraft): Promise<string> {
  // 仅本地调试页（视觉门用）：没有真服务端，直接成功；?mockCustomFail=<码> 扮演服务端拒绝。
  if (import.meta.env.DEV && config.mock) {
    const fail = new URLSearchParams(window.location.search).get('mockCustomFail')
    if (fail) throw new CustomAgentError(fail)
    return draft.id ?? 'cmock0001'
  }
  const out = await customAgentCall('POST', () => `${encodeURIComponent(machineId)}/custom-agents`, (idempotencyKey) => ({
    ...(draft.id ? { id: draft.id } : {}),
    name: draft.display,
    command: draft.argv,
    idempotencyKey,
  }))
  return out.id ?? draft.id ?? ''
}

export async function removeCustomAgent(machineId: string, id: string): Promise<void> {
  if (import.meta.env.DEV && config.mock) return
  await customAgentCall('DELETE', (key) => `${encodeURIComponent(machineId)}/custom-agents/${encodeURIComponent(id)}?idempotencyKey=${encodeURIComponent(key)}`)
}

// removeMachine 永久移除一台机器（DELETE /v1/machines/:id）。
// 与「轮换 token」（revokeMachine）区分：永久移除会标记 removed + 删机器记录——daemon 下次重连被
// 401(removed) 拒后**停服不再自动 re-enroll**（不自己复活）。owner 守门：跨租移除他人机器被 relay 拒（403）。
// 返回响应里的 uninstallHint（本机卸载命令）——relay 卸不了本机服务，web 据此引导用户本机卸载。
// removeMachine 永久移除机器（DELETE /v1/machines/:id）。
// purgeArchives：默认 false = 保留历史归档（用户资产）；确认框勾选「同时清除归档」→ true。
// 经 guardedFetch：relay 操作密码门未过（401 op_password_required）→ 弹操作密码层 → 通过后重发本请求（删机高危）。
/** 删电脑时勾选了清除：本账号这一组清除卡的卡号、条数与有效期（没有要确认的清除时没有这一项）。 */
export interface MachineArchivePurge {
  decisionId: string
  archives: number
  expiresAt: string
}

export interface RemovedMachine {
  uninstallHint: string
  archivePurge?: MachineArchivePurge
  /** 这台电脑上属于其他账号的归档条数，由他们各自确认。 */
  archivesOtherAccounts?: number
}

export async function removeMachine(
  id: string,
  purgeArchives = false,
): Promise<RemovedMachine> {
  // 仅本地调试页（视觉门用）：没有真服务端，勾选清除时回一组示例，弹框按它画「还差一步」。
  if (import.meta.env.DEV && config.mock) {
    return { uninstallHint: 'kite-daemon service uninstall', ...(purgeArchives ? { archivePurge: { decisionId: 'sc_mock', archives: 101, expiresAt: new Date(Date.now() + 86_400_000).toISOString() }, archivesOtherAccounts: 2 } : {}) }
  }
  const qs = purgeArchives ? '?purgeArchives=true' : ''
  const resp = await guardedFetch(async () => {
    const token = await accessToken()
    return fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}${qs}`, {
      method: 'DELETE',
      headers: { Authorization: `Bearer ${token}` },
    })
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.machine.remove', { status: resp.status })))
  }
  const body = (await resp.json().catch(() => ({}))) as { uninstallHint?: string; archivePurge?: MachineArchivePurge; archivesOtherAccounts?: number }
  const purge = body.archivePurge
  return {
    uninstallHint: body.uninstallHint || 'kite-daemon service uninstall',
    ...(purge?.decisionId && purge.archives > 0 ? { archivePurge: purge } : {}),
    ...(body.archivesOtherAccounts ? { archivesOtherAccounts: body.archivesOtherAccounts } : {}),
  }
}

// rescanAgents 远程触发该机 daemon 重新探测本机 agent（
// POST /v1/machines/:id/rescan-agents）。用户在客户机装完新 agent 后，不必去客户机重启 daemon——
// 点此让 daemon 运行中重探 + 上报，机群视图随即刷新为「已装」。
// owner 守门（跨租 403）；机器离线 relay 返 409「机器离线」，前端如实提示。
export async function rescanAgents(id: string): Promise<void> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/rescan-agents`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.machine.rescan', { status: resp.status })))
  }
}

// requestAgentInstall 请云鸢在这台电脑上装一家编码工具（安装表里的任意一家；POST /v1/machines/:id/agents/:agent/install）。
// 下发成功、已经在装、已经装好都算成功：进度随机群快照回来（正在安装 / 没装成 / 已装），这里不自己下结论。
// relay 只回码：电脑离线、这台电脑上的云鸢太旧、不是这台电脑的主人，各按码说一句人话，认不出的码走兜底。
// 取登录凭据或请求本身就没发成（断网、被浏览器拦下）：浏览器给的那句英文不给用户看，一律说「没能发出安装请求」。
export async function requestAgentInstall(id: string, agent: string): Promise<void> {
  // 仅本地调试页（视觉门用）：没有真服务端，点下去算请求已发出，界面停在「正在安装」的乐观态。
  if (import.meta.env.DEV && config.mock) return
  let resp: Response
  try {
    const token = await accessToken()
    resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/agents/${encodeURIComponent(agent)}/install`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${token}` },
    })
  } catch {
    throw new Error(t('fleet.scope.installRequestFailed'))
  }
  if (resp.ok) return
  const code = ((await resp.json().catch(() => ({}))) as { code?: string }).code ?? ''
  const byCode: Record<string, string> = {
    machine_offline: t('fleet.scope.installOffline'),
    daemon_upgrade: t('fleet.scope.installOld'),
    platform_unsupported: t('install.reason.platform_unsupported'),
    // 安装表里没有这一家、或不是这台电脑的主人：界面不暴露缘由，统一说没能装。
    not_installable: t('install.reason.fallback'),
    not_owner: t('fleet.scope.installRequestFailed'),
  }
  throw new Error(byCode[code] ?? t('fleet.scope.installRequestFailed'))
}

// Ticketed restart: the caller displays this exact plan before confirmation.
export interface MachineRestartPlan {
  mode: 'now' | 'drain' | 'cancel'
  remoteCommandsDisconnect: true
  activeRemoteCommands: Array<{ id: string; summary: string; startedAt: string }>
  pendingRestartId?: string
  machineId: string
  method: 'daemon' | 'manual'
  reason?: string
  sessions: Array<{ id: string; title: string; agent: string; resumable: boolean; action?: { id: string; codename: string } }>
  hostedActions: Array<{ id: string; codename: string }>
  idleSessionsDisconnect: true
  manualSteps: Array<{ os: string; label: string; cmd: string }>
  planToken?: string
  expiresAt?: string
}
export interface MachineRestartConfirmation {
  planToken: string
  mode: 'now' | 'drain' | 'cancel'
  idempotencyKey: string
}
class MachineRestartError extends Error {
  constructor(readonly code: string, readonly status: number, message: string) { super(message); this.name = 'MachineRestartError' }
}
async function machineRestartError(response: Response): Promise<MachineRestartError> {
  const raw = await response.text()
  let code = ''
  try { const value = JSON.parse(raw).error; if (typeof value === 'string') code = value } catch { /* preserve the plain-text fallback */ }
  return new MachineRestartError(code, response.status, restartErrorMessage(code, response.status, raw))
}
// 确认 / 预览失败的用户话：只按错误码分三类（电脑离线 / 操作太频繁 / 情况有变），其余走通用兜底，不露内部码。
function restartErrorMessage(code: string, status: number, raw: string): string {
  if (code === 'preview_stale' || code === 'invalid_confirmation') return t('fleet.restart.planChanged')
  if (code === 'request_unavailable') return t('restart.err.unavailable')
  if (code === 'machine_offline') return t('restart.err.offline')
  if (code === 'rate_limited' || status === 429) return t('restart.err.busy')
  return humanizeError(raw, t('err.machine.restart', { status }))
}
export async function previewMachineRestart(id: string, mode: MachineRestartConfirmation['mode'] = 'now'): Promise<MachineRestartPlan> {
  if (mock()) return (await import('./restartMock')).mockPreviewRestart(id, mode)
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/restart-plan?mode=${mode}`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) throw await machineRestartError(resp)
  return resp.json()
}
export interface MachineRestartDispatch { machineId: string; requestId: string; mode: 'now' | 'drain' | 'cancel'; status: 'dispatched' | 'dispatch_unconfirmed'; dispatched?: boolean }
export async function confirmMachineRestart(id: string, confirmation: MachineRestartConfirmation): Promise<MachineRestartDispatch> {
  if (mock()) return (await import('./restartMock')).mockConfirmRestart(id, confirmation)
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/restart`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify(confirmation),
  })
  if (!resp.ok) throw await machineRestartError(resp)
  return resp.json()
}

// revokeMachine 吊销机器接入 token（轮换 / 临时禁用语义，POST /v1/machines/:id/revoke）。
// 与 removeMachine 区分：revoke 后 daemon 下次重连被 401 → 清凭证 + 重走设备授权 **re-enroll 自愈**（恢复在线）。
// 用于换 token / 临时踢线，**不**删机器、不停 daemon 服务。owner 守门：跨租吊销被 relay 拒（403）。
export async function revokeMachine(id: string): Promise<void> {
  const token = await accessToken()
  const resp = await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/revoke`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${token}` },
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, t('err.machine.revokeToken', { status: resp.status })))
  }
}

export async function getMachineRestartResult(id: string, requestId: string): Promise<{machineId:string;requestId:string;status:string;events:Array<{status:string;at:string;code:string;startedAt:string}>}> {
 if (mock()) return (await import('./restartMock')).mockRestartResult(id, requestId)
 const token=await accessToken()
 const response=await fetch(`${config.apiBase}/machines/${encodeURIComponent(id)}/restarts/${encodeURIComponent(requestId)}`,{headers:{Authorization:`Bearer ${token}`}})
 if(!response.ok)throw await machineRestartError(response)
 return response.json()
}
