// 授权中心 REST 客户端（「打破孤岛」）。
// 鉴权：携 account access JWT（Authorization: Bearer），与 machine / notify 同一身份。
//
// 门控（对齐 relay）：**设立 ②③④ 走操作密码门**——setDelegation / setFleetUnlock 经 guardedFetch
// （relay 回 401 op_password_required → 弹操作密码层 → 通过后重发）。**撤销 ②③④ 免门**，直发。
// 单条待授权的放行 / 拒绝 / 始终允许在「等你决定」的授权卡上（api/accessDecisions.ts），这里不再有入口。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { guardedFetch } from './opPassword'
import { accessToken } from '@lumenlanai/kite-web/auth'

export interface AuthzRule {
  originMachine: string
  targetMachine: string
  action: string
  command: string
  createdAt: string
}

export interface AuthzDelegation {
  controllerMachine: string
  targetMachine: string
  expiry?: string // 缺省 = 长期
  createdAt: string
  // 来源形态：authz-center=手动设立；attach-approved=接入审批「始终允许」；
  // attach-linked=接管临时放行（临时，随会话终结收回——不进「常设」区块）。缺省空按 authz-center 对待。
  provenance?: string
}

// 会话级临时接入（provenance=attach-linked）：机器→机器经接入/允许一次建立，
// **临时·仅内存·随会话关闭回收**——不进「常设」区块（getAuthzDelegations 已过滤），独立端点 attach-links 列出。
// 形状同 AuthzDelegation（控制方 ▶ 目标 + 到期[若有 backstop TTL] + 来源）。
export interface AuthzAttachLink {
  controllerMachine: string
  targetMachine: string
  expiry?: string // 有 backstop TTL 时才有；缺省 = 随会话关闭回收（非长期）
  createdAt: string
  provenance?: string // 恒为 attach-linked
}

export interface AuthzFleetUnlock {
  unlocked: boolean
  expiry?: string // 缺省 = 长期（直到锁定）
  createdAt?: string
}

// 授权相关审计条目（时间序全量；字段与 relay AuditEntry 子集对齐）。
export interface AuthzAuditEntry {
  at: string
  kind: string
  actor?: string
  machineId?: string
  target?: string
  result?: string
  detail?: string
}

// ── mock 内存态（离线原型 / E2E，同 notifyOutbound/delegations 范式）──
// i18n-allow-block: 样本数据只在 dev 的 mock 分支存在，生产构建会把它摇掉
// 覆盖：命令规则 / 点对点委派（长期+限期各一）/ 全机群解锁 / 审计（含越权拒绝）。
// 门控流（②③④设立走操作密码门）在 mock 下无 relay 回 401 → 直接落态（离线不模拟门，见 checklist B13/B14）。
const seedTime = (offsetSec: number) => new Date(Date.now() - offsetSec * 1000).toISOString()
let mockRules: AuthzRule[] = [
  { originMachine: 'PC-A', targetMachine: 'PC-B', action: 'remote_exec', command: 'du -sh dist/', createdAt: seedTime(86400) },
]
let mockDelegs: AuthzDelegation[] = [
  { controllerMachine: 'PC-A', targetMachine: 'mac-mini', createdAt: seedTime(3600), provenance: 'authz-center' }, // 手动设立·长期
  { controllerMachine: 'PC-A', targetMachine: 'PC-B', expiry: new Date(Date.now() + 2 * 86400_000).toISOString(), createdAt: seedTime(7200), provenance: 'attach-approved' }, // 接入审批·始终允许
]
// 会话级临时接入：机器→机器经接入建立、随会话回收——独立于「常设」委派。
let mockAttachLinks: AuthzAttachLink[] = [
  { controllerMachine: 'ubuntu-01', targetMachine: 'mac-mini', createdAt: seedTime(300), provenance: 'attach-linked' }, // 接入·临时（无 backstop TTL）
]
let mockFleetUnlock: AuthzFleetUnlock = { unlocked: false }
let mockAudit: AuthzAuditEntry[] = [
  { at: seedTime(30), kind: 'remote.exec', actor: 'user', target: 'PC-B', result: 'ok', detail: 'PC-A ▶ PC-B · npm test' },
  { at: seedTime(120), kind: 'remote.agent', actor: 'daemon:PC-X', target: 'PC-B', result: 'denied', detail: 'cross-tenant 越权尝试被拒' },
]

async function authHeaders(): Promise<Record<string, string>> {
  const token = await accessToken()
  return { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }
}

async function getJSON<T>(path: string, failMsg: string): Promise<T> {
  const resp = await fetch(`${config.apiBase}${path}`, { headers: await authHeaders() })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${failMsg}（HTTP ${resp.status}）`))
  }
  return (await resp.json()) as T
}

// 免门写：直发（撤销 ②③④）。
async function deletePlain(path: string, failMsg: string, body?: unknown): Promise<void> {
  const resp = await fetch(`${config.apiBase}${path}`, {
    method: 'DELETE',
    headers: await authHeaders(),
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${failMsg}（HTTP ${resp.status}）`))
  }
}

// 过门写：经 guardedFetch（设 ②③④，relay 401 op_password_required → 弹层 → 重发）。
async function postGuarded(path: string, failMsg: string, body?: unknown): Promise<void> {
  const resp = await guardedFetch(async () => {
    return fetch(`${config.apiBase}${path}`, {
      method: 'POST',
      headers: await authHeaders(),
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${failMsg}（HTTP ${resp.status}）`))
  }
}

// i18n-allow-block-end
// ── 列表分页/查询（契约对齐 relay ?q&limit&offset + total）──
export interface AuthzListParams {
  q?: string
  limit?: number
  offset?: number
}
export const AUTHZ_PAGE_SIZE = 20

function pageQS(p: AuthzListParams): string {
  const usp = new URLSearchParams()
  if (p.q) usp.set('q', p.q)
  if (p.limit != null) usp.set('limit', String(p.limit))
  if (p.offset != null) usp.set('offset', String(p.offset))
  const qs = usp.toString()
  return qs ? '?' + qs : ''
}

// mock 分页（复刻 relay 语义：字段拼接子串过滤 + offset/limit 切片）。
function mockSlice<T>(rows: T[], p: AuthzListParams, fields: (r: T) => string[]): { page: T[]; total: number } {
  const q = (p.q ?? '').trim().toLowerCase()
  const hit = rows.filter((r) => !q || fields(r).join('\n').toLowerCase().includes(q))
  const offset = Math.max(p.offset ?? 0, 0)
  return { page: hit.slice(offset, offset + (p.limit ?? AUTHZ_PAGE_SIZE)), total: hit.length }
}

// ── ② 命令规则 ──
export function listRules(p: AuthzListParams = {}): Promise<{ rules: AuthzRule[]; total?: number }> {
  if (config.mock) {
    const { page, total } = mockSlice(mockRules, p, (r) => [r.originMachine, r.targetMachine, r.action, r.command])
    return Promise.resolve({ rules: page, total })
  }
  return getJSON(`/authz/rules${pageQS(p)}`, t('err.authz.listRules'))
}
export function revokeRule(rule: Pick<AuthzRule, 'originMachine' | 'targetMachine' | 'action' | 'command'>): Promise<void> {
  if (config.mock) {
    mockRules = mockRules.filter((r) => !(r.originMachine === rule.originMachine && r.targetMachine === rule.targetMachine && r.action === rule.action && r.command === rule.command))
    return Promise.resolve()
  }
  return deletePlain('/authz/rules', t('err.authz.revokeRule'), rule)
}

// ── ③ 点对点委派 ──
export function listDelegations(p: AuthzListParams = {}): Promise<{ delegations: AuthzDelegation[]; total?: number }> {
  if (config.mock) {
    const { page, total } = mockSlice(mockDelegs, p, (d) => [d.controllerMachine, d.targetMachine])
    return Promise.resolve({ delegations: page, total })
  }
  return getJSON(`/authz/delegations${pageQS(p)}`, t('err.authz.listDelegations'))
}
// 设委派（过操作密码门）。ttlSeconds<=0 = 长期。
export function setDelegation(controllerMachine: string, targetMachine: string, ttlSeconds: number): Promise<void> {
  if (config.mock) {
    mockDelegs = mockDelegs.filter((d) => !(d.controllerMachine === controllerMachine && d.targetMachine === targetMachine))
    mockDelegs.unshift({ controllerMachine, targetMachine, expiry: ttlSeconds > 0 ? new Date(Date.now() + ttlSeconds * 1000).toISOString() : undefined, createdAt: new Date().toISOString() })
    return Promise.resolve()
  }
  return postGuarded('/authz/delegations', t('err.authz.setDelegation'), { controllerMachine, targetMachine, ttlSeconds })
}
export function revokeDelegation(controllerMachine: string, targetMachine: string): Promise<void> {
  if (config.mock) {
    mockDelegs = mockDelegs.filter((d) => !(d.controllerMachine === controllerMachine && d.targetMachine === targetMachine))
    return Promise.resolve()
  }
  return deletePlain('/authz/delegations', t('err.authz.revokeDelegation'), { controllerMachine, targetMachine })
}

// ── ③′ 会话级临时接入：与「常设」委派互补——一个列持久、一个列临时。免门读。 ──
export function listAttachLinks(p: AuthzListParams = {}): Promise<{ attachLinks: AuthzAttachLink[]; total?: number }> {
  if (config.mock) {
    const { page, total } = mockSlice(mockAttachLinks, p, (a) => [a.controllerMachine, a.targetMachine])
    return Promise.resolve({ attachLinks: page, total })
  }
  return getJSON(`/authz/attach-links${pageQS(p)}`, t('err.authz.listAttachLinks'))
}
// 转为常设（过操作密码门）：把一条 attach-linked 临时接入升级为 attach-approved 持久委派（提权动作，同 setDelegation 门）。
export function promoteDelegation(controllerMachine: string, targetMachine: string): Promise<void> {
  if (config.mock) {
    const idx = mockAttachLinks.findIndex((a) => a.controllerMachine === controllerMachine && a.targetMachine === targetMachine)
    if (idx >= 0) {
      const [a] = mockAttachLinks.splice(idx, 1)
      // 覆盖同 (controller,target) 行、标 attach-approved 持久（升级不降级；脱离会话回收）。
      mockDelegs = mockDelegs.filter((d) => !(d.controllerMachine === controllerMachine && d.targetMachine === targetMachine))
      mockDelegs.unshift({ controllerMachine, targetMachine, expiry: a.expiry, createdAt: new Date().toISOString(), provenance: 'attach-approved' })
    }
    return Promise.resolve()
  }
  return postGuarded('/authz/delegations/promote', t('err.authz.promote'), { controllerMachine, targetMachine })
}

// ── ④ 全机群解锁 ──
export function getFleetUnlock(): Promise<AuthzFleetUnlock> {
  if (config.mock) return Promise.resolve({ ...mockFleetUnlock })
  return getJSON('/authz/fleet-unlock', t('err.authz.getFleetUnlock'))
}
// 设全机群解锁（过操作密码门，门内无命令）。ttlSeconds<=0 = 直到锁定。
export function setFleetUnlock(ttlSeconds: number): Promise<void> {
  if (config.mock) {
    mockFleetUnlock = { unlocked: true, expiry: ttlSeconds > 0 ? new Date(Date.now() + ttlSeconds * 1000).toISOString() : undefined, createdAt: new Date().toISOString() }
    return Promise.resolve()
  }
  return postGuarded('/authz/fleet-unlock', t('err.authz.setFleetUnlock'), { ttlSeconds })
}
export function clearFleetUnlock(): Promise<void> {
  if (config.mock) {
    mockFleetUnlock = { unlocked: false }
    return Promise.resolve()
  }
  return deletePlain('/authz/fleet-unlock', t('err.authz.lockFleet'))
}

// ── 审计 ──
export function listAuthzAudit(p: AuthzListParams = {}): Promise<{ entries: AuthzAuditEntry[]; total?: number }> {
  if (config.mock) {
    const { page, total } = mockSlice(mockAudit, p, (e) => [e.kind, e.machineId ?? '', e.detail ?? '', e.actor ?? ''])
    return Promise.resolve({ entries: page, total })
  }
  // The authorization history explicitly requests 30 days, rather than silently
  // inheriting the API's seven-day default. Minute rounding keeps pagination stable.
  const since = new Date(Math.floor(Date.now() / 60_000) * 60_000 - 30 * 86400_000).toISOString()
  const params = new URLSearchParams(pageQS(p).replace(/^\?/, ''))
  params.set('since', since)
  return getJSON(`/authz/audit?${params}`, t('err.authz.audit'))
}
