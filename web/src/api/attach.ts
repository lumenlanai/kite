// 接管其他机 REST 客户端。
// 鉴权：携 account access JWT（Authorization: Bearer），与 authz / machine 同一身份。
//
// 网页只保留已有接入的接手 / 交还 / 断开 / 列表（免操作密码门）；新建接入的入口已去掉。
//
// 信任 = kite 执行授权（接入即授权、自动放行、全程审计、可随时收回），非 vendor「trust this folder」信任门。

import { config } from './config'
import { t } from '../i18n'
import { humanizeError } from './errors'
import { accessToken } from '@lumenlanai/kite-web/auth'

export type AttachMode = 'tool' | 'observe'
export type AttachKind = 'shell' | 'agent'

// 接入会话展示态（对齐 relay attachDTO）。
export interface AttachSessionDTO {
  id: string
  originMachine?: string
  originSessionId?: string // 发起会话：其真终结时 relay 联动收回本接入（大小屏一起关）
  targetMachine: string
  mode: AttachMode
  kind: AttachKind
  root?: string
  agent?: string
  grant: boolean
  mirrorSessionId?: string
  inputOwner?: 'agent' | 'user'
  createdAt: string
  expiresAt?: string // 缺省 = 长期（直到锁定）
  // web 侧补充字段（relay 不回，仅 addActive 时本地填）：观察路初始任务（PiP 空闲态判据）。
  initialTask?: string
}

// ── mock 内存态（离线原型 / E2E）──
// i18n-allow-block: 样本数据只在 dev 的 mock 分支存在，生产构建会把它摇掉
let mockAttaches: AttachSessionDTO[] = []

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

async function postPlain<T>(path: string, failMsg: string, body?: unknown): Promise<T> {
  const resp = await fetch(`${config.apiBase}${path}`, {
    method: 'POST',
    headers: await authHeaders(),
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${failMsg}（HTTP ${resp.status}）`))
  }
  return (await resp.json().catch(() => ({}))) as T
}

async function deletePlain(path: string, failMsg: string): Promise<void> {
  const resp = await fetch(`${config.apiBase}${path}`, { method: 'DELETE', headers: await authHeaders() })
  if (!resp.ok) {
    const text = await resp.text().catch(() => '')
    throw new Error(humanizeError(text, `${failMsg}（HTTP ${resp.status}）`))
  }
}

// i18n-allow-block-end
// 接手 / 交还（控制权转移）。
export async function controlAttach(id: string, action: 'takeover' | 'handback'): Promise<AttachSessionDTO> {
  if (config.mock) {
    const att = mockAttaches.find((a) => a.id === id)
    if (att) att.inputOwner = action === 'takeover' ? 'user' : 'agent'
    return att ?? ({} as AttachSessionDTO)
  }
  const r = await postPlain<{ attach: AttachSessionDTO }>(`/attach/${encodeURIComponent(id)}/control`, t('err.attach.control'), { action })
  return r.attach
}

// 断开收回（撤 grant + 杀镜像）。
export async function closeAttach(id: string): Promise<void> {
  if (config.mock) {
    mockAttaches = mockAttaches.filter((a) => a.id !== id)
    return
  }
  return deletePlain(`/attach/${encodeURIComponent(id)}`, t('err.attach.close'))
}

export async function listAttaches(): Promise<AttachSessionDTO[]> {
  if (config.mock) return mockAttaches.slice()
  const r = await getJSON<{ attaches: AttachSessionDTO[] }>('/attach', t('err.attach.list'))
  return r.attaches ?? []
}
