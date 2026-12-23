// 保险箱的网页接口客户端。值只在保存那一次请求里出现，任何返回都不带值；这里也不记日志。
import { config } from './config'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { locale } from '../i18n'
import type { VaultItem, VaultPage, VaultUse } from '../wire/vault'

export class VaultError extends Error {
  /** usedBy：删除时引用已经变了，带回最新的那几个。 */
  constructor(public readonly code: string, public readonly status = 0, public readonly usedBy?: VaultUse[]) { super(code) }
}
/** 填的那几栏；到期日是本地日期 YYYY-MM-DD，没填就不带。 */
interface VaultValue { fields: Record<string, string>; expiresOn?: string }
export interface VaultCreateInput extends VaultValue { typeKey: string; name: string }
export interface VaultReplaceInput extends VaultValue { generation: number }

const mocked = () => import.meta.env.DEV && config.mock
const mock = async () => (await import('./vaultMock')).mockVault
async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  let res: Response
  try {
    const token = await accessToken()
    res = await fetch(`${config.apiBase}/vault${path}`, { method, cache: 'no-store', headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', 'Accept-Language': locale.value }, body: body === undefined ? undefined : JSON.stringify(body) })
  } catch { throw new VaultError('network') }
  const text = await res.text().catch(() => '')
  let data: unknown
  try { data = text ? JSON.parse(text) : undefined } catch { data = undefined }
  if (!res.ok) {
    const e = data as { code?: string; error?: string; usedBy?: VaultUse[] } | undefined
    throw new VaultError(e?.code || e?.error || 'request_unavailable', res.status, e?.usedBy)
  }
  return data as T
}
const enc = encodeURIComponent
export const vaultApi = {
  async list(cursor = ''): Promise<VaultPage> {
    if (mocked()) return (await mock()).list(cursor)
    return call('GET', `/items${cursor ? `?cursor=${enc(cursor)}` : ''}`)
  },
  /** 连接这个插件时可以选用的那几份：种类相同，属于你本人。份数多时一页一页取完。 */
  async forPlugin(installId: string, methodId: string): Promise<VaultItem[]> {
    if (mocked()) return (await mock()).forPlugin(installId, methodId)
    const out: VaultItem[] = []
    for (let next = '', i = 0; i < 10; i++) {
      const page = await call<VaultPage>('GET', `/items?plugin=${enc(installId)}&method=${enc(methodId)}${next ? `&cursor=${enc(next)}` : ''}`)
      out.push(...page.items)
      if (!page.next) break
      next = page.next
    }
    return out
  },
  /** 这个插件正在用的那一份，一页一页找：连接里写了条目编号就按编号；以前连好的旧密钥没有编号，按谁在用找。 */
  async inUse(installId: string, itemId?: string): Promise<VaultItem | undefined> {
    const has = (x: VaultItem) => x.actions.includes('replace') && x.kind !== 'agent_key' && (itemId ? x.id === itemId : x.usedBy.some((u) => u.installId === installId))
    let page = await vaultApi.list()
    while (!page.items.some(has) && page.next) page = await vaultApi.list(page.next)
    return page.items.find(has)
  },
  async create(input: VaultCreateInput): Promise<VaultItem> {
    if (mocked()) return (await mock()).create(input)
    return call('POST', '/items', input)
  },
  async replace(id: string, input: VaultReplaceInput): Promise<VaultItem> {
    if (mocked()) return (await mock()).replace(id, input)
    return call('PUT', `/items/${enc(id)}/value`, input)
  },
  /** uses：确认时看到的使用个数；期间变了服务端会拒绝，重列后再确认。 */
  async remove(id: string, uses: number): Promise<void> {
    if (mocked()) return (await mock()).remove(id, uses)
    await call('DELETE', `/items/${enc(id)}?uses=${uses}`)
  },
}
