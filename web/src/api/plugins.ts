// 插件（/v1/plugins）的 REST 客户端：智能体能力的唯一管理入口。
// 三种形态：插件包（官方 / 云端自带 / 第三方）、自建 · 服务（原「MCP 服务」）、自建 · 说明（原「Skills」）。
// 类型就是 wire/plugins.ts 的 Plugin*；自建插件的保存、检查、登录转调原服务与说明接口（mcpApi），界面上不出现内部工具名与名称前缀。
// relay 只回码不回文案：这里往外抛 PluginApiError(code, …)，给人看的话由界面按码查表。
// 开发示例环境（?mock=1）由 pluginsMock.ts 给同形数据。
import { accessToken } from '@lumenlanai/kite-web/auth'
import { config } from './config'
import { locale, t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { LocalText, OpsPolicy } from '../wire/events'
import type {
  PluginCard, PluginCardData, PluginDependency, PluginInstallPreview, PluginInstallResult, PluginKind, PluginListing,
  PluginPermissionChoices, PluginRemoved, PluginRunOn, PluginSource, PluginTool, PluginView,
} from '../wire/plugins'
import { mcpApi } from './mcpServicesApi'
import type { MCPServiceInput, MCPToolInput } from './mcpServices'
import { opsApi, type OpsCallResult } from './ops'

export type { PluginCard, PluginCardData, PluginInstallPreview, PluginKind, PluginListing, PluginRunOn, PluginSource, PluginTool, PluginView }
export interface PluginCatalogPage { items: PluginListing[]; nextCursor?: string; unconfigured?: boolean }
export type PluginState = PluginView['state']
export type PluginCredentialState = PluginView['credentialState']
export type PluginCategory = 'ops' | 'product' | 'other'

export interface PluginCatalogQuery { q?: string; category?: 'all' | PluginCategory; cursor?: string; kind?: 'app' | 'plugin'; ext?: string; /** 先重新读一次目录，再列。 */ refresh?: boolean }
export interface PluginListQuery { kind?: 'app' | 'plugin' | 'package' | 'custom_tools' | 'custom_guide' }
/** 从目录里的一条（name / version）或从地址（url）读取安装前的预览。 */
export type PluginInspectInput = { name: string; version?: string } | { url: string }
export interface PluginInstallInput {
  inspectId: string
  previewHash: string
  runOn: PluginRunOn
  policy: OpsPolicy
  /** 进入确认视图时生成，重试复用（同一个键只安装一次）。 */
  idempotencyKey: string
  /** 应用申请看的内容，逐项「允许 / 不允许」。 */
  choices?: PluginPermissionChoices['choices']
}

/** 「接入我自己的服务」表单。服务名由服务端按地址生成，不让人填。 */
export interface PluginServiceInput {
  displayName: string
  endpoint: string
  authKind: 'auto' | 'none' | 'token' | 'oauth'
  token?: string
  /** '' = 经云鸢访问，否则是电脑的编号。 */
  egressMachineId: string
  audience: 'user' | 'team'
  /** 团队的编号（audience 为 team 时）。 */
  scopeId?: string
  /** 逐项「可用 / 需单独授权 / 禁用」（带原来的读写标注）；没给 = 沿用检查读到的。 */
  tools?: MCPToolInput[]
}
/** 自建服务的一项能力：显示名取自服务自己的标题，可用情况取自原服务接口。 */
export interface PluginServiceTool extends MCPToolInput { label: string }
/** 可选的团队（团队版才有；个人版没有，表单里就只给自己用）。 */
export interface PluginTeam { id: string; name: string }
/** 检查服务后读到的：它能做的事（逐项，带原来的读写标注）与实际的登录方式。 */
export interface PluginServiceCheck { tools: MCPToolInput[]; authKind: 'none' | 'token' | 'oauth' }

/** 「写一份说明」表单。会用到的能力按「插件 · 能力」选，ref 原样来自 toolRefs[].ref。 */
export interface PluginGuideInput { title: string; when: string; body: string; refs: string[]; audience: 'user' | 'team'; scopeId?: string }
export interface PluginAbilityRef { ref: string; plugin: LocalText; tool: LocalText }

/** 可选的电脑（运行位置 / 访问来源）：编号给接口，名字给人看。 */
export interface PluginMachine { id: string; name: string; online: boolean }

/** 更新前后能做的事的差异（来自 availableDiff）。 */
export interface PluginDiffLine { change: 'added' | 'removed' | 'stricter' | 'changed'; label: LocalText; note?: LocalText }

/** 新版本在确认前又变了：带回最新内容，界面刷新后请用户再看一遍。 */
export class PluginUpdateChangedError extends Error {
  constructor(public plugin: PluginView) {
    super('plugin_update_changed')
    this.name = 'PluginUpdateChangedError'
  }
}

/** 连接时用哪一份密钥，三选一。 */
export type ConnectSecretUse = { itemId: string } | { credentialRef: string } | { name: string; fields: Record<string, string>; expiresOn?: string }
export interface ConnectAppInput { methodId: string; clientId: string; clientSecret: string; installUrl?: string; confirm?: boolean }
/** 由密钥保管应用保管的那一把：只有编号和名称。needsAllow：换过值，要本人再允许一次插件才能用。 */
export interface PluginKeyRef { credentialId: string; name: string; needsAllow: boolean }
export interface PluginDisconnected { plugin?: PluginView; remoteRevoked: 'done' | 'failed' | 'unsupported' | 'kept' }

export class PluginApiError extends Error {
  constructor(
    public code: string,
    public status = 0,
    public field = '',
    /** mcp_upstream_denied 的原因：private（内网没放行）/ plaintext（公网用了 http）；没有就是不带原因。 */
    public reason = '',
    public retryable?: boolean,
    public retryAfterSec = 0,
    /** connect_app_in_use：换掉登记的应用会影响几个人。 */
    public affected = 0,
    /** plugin_protocol_unsupported：这个插件版本要求的云鸢版本；清单本身读不懂时没有。 */
    public needCore = '',
  ) {
    super(code)
    this.name = 'PluginApiError'
  }
}

const mocked = () => import.meta.env.DEV && config.mock
async function mock() {
  return (await import('./pluginsMock')).mockPlugins
}
const enc = encodeURIComponent

async function authHeaders(): Promise<Record<string, string>> {
  return { Authorization: `Bearer ${await accessToken()}`, 'Content-Type': 'application/json', 'Accept-Language': locale.value }
}

async function call<T>(method: 'GET' | 'POST' | 'PUT' | 'DELETE', path: string, body?: unknown): Promise<T> {
  let resp: Response
  try {
    resp = await fetch(`${config.apiBase}${path}`, { method, headers: await authHeaders(), body: body === undefined ? undefined : JSON.stringify(body), cache: 'no-store' })
  } catch {
    throw new PluginApiError('network')
  }
  if (!resp.ok) {
    const data = (await resp.json().catch(() => ({}))) as { code?: unknown; error?: unknown; field?: unknown; reason?: unknown; retryable?: unknown; retryAfterSec?: unknown; affected?: unknown; needCore?: unknown }
    const code = typeof data.code === 'string' ? data.code : typeof data.error === 'string' ? data.error : ''
    throw new PluginApiError(
      code || `http_${resp.status}`, resp.status, typeof data.field === 'string' ? data.field : '', typeof data.reason === 'string' ? data.reason : '',
      typeof data.retryable === 'boolean' ? data.retryable : undefined, typeof data.retryAfterSec === 'number' ? data.retryAfterSec : 0,
      typeof data.affected === 'number' ? data.affected : 0, typeof data.needCore === 'string' ? data.needCore : '',
    )
  }
  if (resp.status === 204) return undefined as T
  return (await resp.json().catch(() => ({}))) as T
}

// ── 图标：同源、要登录，只经 <img> 显示（blob: 地址）。同一个摘要在一次页面会话里只取一次，最多缓存 200 个 ──
const ICON_CACHE_MAX = 200
const iconCache = new Map<string, string>()
const iconPending = new Map<string, Promise<string>>()
/** 按摘要取的图是不变的：服务端说没有（404）就记下，不再反复去取。 */
const iconMissing = new Set<string>()
export async function fetchPluginIconURL(sha: string): Promise<string> {
  const hit = iconCache.get(sha)
  if (hit) return hit
  if (iconMissing.has(sha)) throw new PluginApiError('http_404', 404)
  const running = iconPending.get(sha)
  if (running) return running
  const job = (async () => {
    if (mocked()) return (await mock()).iconURL(sha)
    const resp = await fetch(`${config.apiBase}/plugins/icons/${enc(sha)}`, { headers: await authHeaders() })
    const type = (resp.headers.get('Content-Type') ?? '').split(';')[0].trim()
    if (resp.status === 404) iconMissing.add(sha)
    if (!resp.ok || (type !== 'image/svg+xml' && type !== 'image/png')) throw new PluginApiError(`http_${resp.status}`, resp.status)
    return URL.createObjectURL(await resp.blob())
  })()
  iconPending.set(sha, job)
  try {
    const url = await job
    iconCache.set(sha, url)
    while (iconCache.size > ICON_CACHE_MAX) {
      const oldest = iconCache.keys().next().value as string
      const old = iconCache.get(oldest)
      iconCache.delete(oldest)
      if (old?.startsWith('blob:')) URL.revokeObjectURL(old)
    }
    return url
  } finally {
    iconPending.delete(sha)
  }
}

const randomTail = (n: number) => Array.from({ length: n }, () => 'abcdefghijklmnopqrstuvwxyz0123456789'[Math.floor(Math.random() * 36)]).join('')

const same = (s: string): LocalText => ({ zh: s, en: s })
const message = (key: string): LocalText => same(t(key as MessageKey))
/**
 * 更新前后的差异。凡是要本人确认的变化都列得出原因：能做的事、权限、依赖、去处、确认卡的说明来源；
 * 服务端说要确认、又没有逐项给出的，写一句总的。
 */
export function upgradeDiffLines(p: PluginView): PluginDiffLine[] {
  const d = p.availableDiff
  if (!d) return []
  const order = ['read', 'write', 'cost', 'delete', 'unrated']
  const label = (name: string): LocalText => p.permissions.tools.find((x) => x.name === name)?.label ?? message('plugins.diff.someAbility')
  const row = (change: PluginDiffLine['change'], x: LocalText, note?: LocalText): PluginDiffLine => ({ change, label: x, ...(note ? { note } : {}) })
  const dep = (x: PluginDependency) => row('added', x.name, message(x.optional ? 'plugins.diff.dep.optional' : 'plugins.diff.dep.required'))
  const lines = [
    ...d.added.map((x) => row('added', x.label)),
    ...d.removed.map((x) => row('removed', x.label)),
    ...d.changed.map((c) => (c.field === 'risk' && order.indexOf(c.to) > order.indexOf(c.from) ? row('stricter', label(c.tool)) : row('changed', label(c.tool), message(`plugins.diff.field.${c.field}`)))),
    ...(d.permissionsAdded ?? []).map((x) => row('added', x, message('plugins.diff.perm.added'))),
    ...(d.permissionsRemoved ?? []).map((x) => row('removed', x, message('plugins.diff.perm.removed'))),
    ...(d.dependenciesAdded ?? []).map(dep),
    ...(d.dependenciesChanged ?? []).map((x) => row('changed', x.name, message('plugins.diff.dep.changed'))),
    ...(d.dependenciesRemoved ?? []).map((x) => row('removed', x, message('plugins.diff.dep.removed'))),
    ...(d.forwardsChanged ?? []).map((x) => row('changed', x, message('plugins.diff.forwards'))),
    ...(d.createsChanged ?? []).map((x) => row('changed', x, message('plugins.diff.creates'))),
    ...(d.fileHandlersAdded ?? []).map((h) => row('added', same(h.extensions.join(', ')), message('plugins.diff.fileHandler.added'))),
    ...(d.fileHandlersRemoved ?? []).map((h) => row('removed', same(h.extensions.join(', ')), message('plugins.diff.fileHandler.removed'))),
    ...(d.hostsChanged.length ? [row('changed', message('plugins.row.hosts'), same(d.hostsChanged.join(', ')))] : []),
    ...(d.credentialsChanged ? [row('changed', message('plugins.diff.credentials'))] : []),
    ...(d.serversChanged ? [row('changed', message('plugins.diff.servers'))] : []),
  ]
  return !lines.length && d.widens && !d.connectChanged ? [row('changed', message('plugins.diff.other'))] : lines
}

/**
 * 刚核对过的更新被退回：那一份又换了、别处（另一个标签页、智能体）正在更新它，或那次更新刚没办成，回的是同一个码。
 * 再检查一次，照服务端给的现状分辨。
 */
async function settleStale(p: PluginView, sent: PluginView, e: PluginApiError): Promise<PluginView> {
  const now = await pluginsApi.checkUpdate(p)
  // 版本号不变的更新换好了的话，提交时回的是「已经装着」而不是退回；走到这里又没有可更新的，是文件夹改回了原内容。
  if (now.upgrading || (!isContentUpdate(sent) && now.version === sent.availableVersion)) return now
  if (now.availableVersion !== sent.availableVersion || now.availablePreviewHash !== sent.availablePreviewHash) throw new PluginUpdateChangedError(now)
  throw now.code ? new PluginApiError(now.code) : e
}

/** 文件夹装的插件：版本号没变、内容变了，给出的新版本号就是现在这个。 */
export const isContentUpdate = (p: PluginView) => !!p.availableVersion && p.availableVersion === p.version

/** 提交过的那次更新现在怎样了。before 是提交前用户看到的样子。 */
export function upgradeOutcome(before: PluginView, now: PluginView): 'underway' | 'done' | 'failed' | 'changed' {
  if (now.upgrading) return 'underway'
  // 版本号不变的更新换好后不再给出可更新；需要重连账号时也算换好了。
  if (isContentUpdate(before) ? !now.availableVersion : now.version === before.availableVersion) return 'done'
  return now.code ? 'failed' : 'changed'
}

/** 看得见的那一份与刚检查到的是不是同一份；刷新过页面手里没有确认哈希时，比权限差异。 */
const sameOffer = (seen: PluginView, fresh: PluginView) => seen.availablePreviewHash
  ? fresh.availablePreviewHash === seen.availablePreviewHash
  : JSON.stringify(fresh.availableDiff ?? null) === JSON.stringify(seen.availableDiff ?? null)

/** 更新提交后最多看这么多次，约一分半钟。 */
const UPGRADE_LOOKS = 45

export const pluginsApi = {
  async list(q: PluginListQuery = {}): Promise<PluginView[]> {
    if (mocked()) return (await mock()).list(q)
    const p = new URLSearchParams()
    if (q.kind) p.set('kind', q.kind)
    const s = p.toString()
    return call('GET', `/plugins${s ? `?${s}` : ''}`)
  },
  async get(id: string): Promise<PluginView> {
    if (mocked()) return (await mock()).get(id)
    return call('GET', `/plugins/${enc(id)}`)
  },
  async catalog(q: PluginCatalogQuery = {}): Promise<PluginCatalogPage> {
    if (mocked()) return (await mock()).catalog(q)
    const p = new URLSearchParams()
    if (q.q) p.set('q', q.q)
    if (q.category && q.category !== 'all') p.set('category', q.category)
    if (q.cursor) p.set('cursor', q.cursor)
    if (q.kind) p.set('kind', q.kind)
    if (q.ext) p.set('ext', q.ext)
    if (q.refresh) p.set('refresh', 'true')
    const s = p.toString()
    return call('GET', `/plugins/catalog${s ? `?${s}` : ''}`)
  },
  async inspect(input: PluginInspectInput): Promise<PluginInstallPreview> {
    if (mocked()) return (await mock()).inspect(input)
    return call('POST', '/plugins/inspect', input)
  },
  /** 装好了给 plugin；应用用到的插件没装上时是 incomplete，steps 说明停在哪一项，用同一个键再装一次会接着来。 */
  async install(input: PluginInstallInput): Promise<PluginInstallResult> {
    if (mocked()) return (await mock()).install(input)
    const r = await call<PluginInstallResult>('POST', '/plugins', { ...input, scope: 'user' })
    if (!r.plugin && r.status !== 'incomplete') throw new PluginApiError('plugin_unavailable')
    return r
  },
  /** 应用的权限：保存后立即生效。 */
  async setPermissions(id: string, choices: PluginPermissionChoices['choices']): Promise<PluginView> {
    if (mocked()) return (await mock()).setPermissions(id, choices)
    return call('POST', `/plugins/${enc(id)}:set-permissions`, { choices })
  },
  async setState(id: string, state: 'active' | 'disabled', runOn?: PluginRunOn): Promise<PluginView> {
    if (mocked()) return (await mock()).setState(id, state, runOn)
    return call('POST', `/plugins/${enc(id)}:set-state`, { state, ...(runOn ? { runOn } : {}) })
  },
  /** 各扩展名选定的处理器。 */
  async fileHandlerPreferences(): Promise<{ extension: string; installId: string }[]> {
    if (mocked()) return []
    return (await call<{ preferences: { extension: string; installId: string }[] }>('GET', '/plugins/file-handler-preferences')).preferences
  },
  /** 选定 / 取消这个安装实例作为某扩展名的处理器。 */
  async setFileHandlerPreference(id: string, extension: string, selected: boolean): Promise<{ ok: boolean }> {
    if (mocked()) return { ok: true }
    return call('POST', `/plugins/${enc(id)}:set-file-handler`, { extension, selected })
  },
  /**
   * 更新到新版本：先检查一次更新取得确认哈希，再提交。检查到的与用户眼前看到的不是同一份（来源那边又换了），
   * 就不提交，抛 PluginUpdateChangedError 带回最新内容。
   */
  async upgrade(p: PluginView): Promise<PluginView> {
    if (mocked()) return (await mock()).upgrade(p.installId)
    const to = p.availableVersion
    const fresh = await pluginsApi.checkUpdate(p)
    if (!fresh.availableVersion || fresh.availableVersion !== to || !fresh.availablePreviewHash || !sameOffer(p, fresh)) throw new PluginUpdateChangedError(fresh)
    let r: { plugin?: PluginView }
    try {
      r = await call('POST', `/plugins/${enc(p.installId)}:upgrade`, { version: to, previewHash: fresh.availablePreviewHash })
    } catch (e) {
      if (!(e instanceof PluginApiError) || e.code !== 'plugin_preview_stale') throw e
      return settleStale(p, fresh, e)
    }
    // 提交后服务端还要准备新版本。等久了还没结果的，交回眼前的样子（仍在更新），由页面接着看。
    let now: PluginView | undefined = r.plugin
    for (let i = 0; !now || now.upgrading; i++) {
      if (now && i >= UPGRADE_LOOKS) return now
      await new Promise((go) => setTimeout(go, i < 3 ? 400 : 2000))
      now = await call<PluginView>('GET', `/plugins/${enc(p.installId)}`)
    }
    const outcome = upgradeOutcome(p, now)
    if (outcome === 'failed') throw new PluginApiError(now.code!)
    if (outcome === 'changed') throw new PluginUpdateChangedError(now)
    return now
  },
  /** 检查更新：服务端到来源去看一次，官方的看官方目录，第三方的看它的地址。 */
  async checkUpdate(p: PluginView): Promise<PluginView> {
    if (mocked()) return (await mock()).get(p.installId)
    return call('POST', `/plugins/${enc(p.installId)}:check-update`, {})
  },
  /** 返回仍然装着的、它用到过的插件的名称。 */
  async uninstall(id: string): Promise<LocalText[]> {
    if (mocked()) {
      await (await import('./vaultMock')).mockVault.disconnect(id)
      return (await mock()).uninstall(id)
    }
    return (await call<PluginRemoved>('DELETE', `/plugins/${enc(id)}`)).keptPlugins ?? []
  },
  /** 改「它能做什么」的档位：走运维连接原有的接口，按服务号。 */
  async setPolicy(p: PluginView, policy: OpsPolicy): Promise<PluginView> {
    if (mocked()) return (await mock()).setPolicy(p.installId, policy)
    if (!p.serviceId) throw new PluginApiError('mcp_input_invalid', 0, 'serviceId')
    await opsApi.setPolicy(p.serviceId, policy)
    return call('GET', `/plugins/${enc(p.installId)}`)
  },
  async machines(): Promise<PluginMachine[]> {
    if (mocked()) return (await mock()).machines()
    return (await mcpApi.egressMachines()).map((m) => ({ id: m.id, name: m.name, online: m.state === 'online' }))
  },
  /** 插件自带的卡片数据（详情的「概览」用 plugin_detail，运维页用 ops_connection）。 */
  async cards(id: string, position: PluginCard['position']): Promise<PluginCardData[]> {
    if (mocked()) return (await mock()).cards(id, position)
    return call('GET', `/plugins/${enc(id)}/cards?position=${position}`)
  },
  /** 卡片上的按钮：走与智能体同一道闸门（POST /v1/ops/calls），按返回显示待确认、失败或完成。 */
  async callCard(serviceId: string, tool: string, args: Record<string, unknown>): Promise<OpsCallResult> {
    if (mocked()) return (await mock()).callCard(serviceId, tool, args)
    return opsApi.callTool({ serviceId, tool, arguments: args, idempotencyKey: `card-${Date.now().toString(36)}-${randomTail(6)}` })
  },

  // ── 自建 · 服务 ──
  async checkService(input: PluginServiceInput): Promise<PluginServiceCheck> {
    if (mocked()) return (await mock()).checkService(input)
    const { check } = await mcpApi.check(serviceBody(input))
    return { tools: check.tools, authKind: check.authKind === 'none' || check.authKind === 'token' ? check.authKind : 'oauth' }
  },
  /** 自建服务现在的逐项能力与可用情况（编辑表单逐项改它）；认不出这个服务时是空的。 */
  async serviceTools(p: PluginView): Promise<PluginServiceTool[]> {
    if (mocked()) return (await mock()).serviceTools(p.installId)
    const s = (await mcpApi.effective()).services.find((x) => x.id === p.installId)
    return (s?.tools ?? []).map((x) => ({ name: x.name, access: x.access, readOnly: x.readOnly, ...(x.risk ? { risk: x.risk } : {}), label: x.title || x.name }))
  },
  async teams(): Promise<PluginTeam[]> {
    if (mocked()) return (await mock()).teams()
    return []
  },
  async saveService(input: PluginServiceInput, current?: PluginView): Promise<PluginView> {
    if (mocked()) return (await mock()).saveService(input, current?.installId)
    if (current) {
      // 改已有的服务：名字、各项可用情况、访问来源；换令牌走登录。
      await mcpApi.patch(current.installId, {
        displayName: input.displayName,
        ...(input.tools ? { tools: input.tools } : {}),
        egressMachineId: input.egressMachineId,
      })
      if (input.token) await mcpApi.bindToken(current.installId, input.token)
      return call('GET', `/plugins/${enc(current.installId)}`)
    }
    // 名字留空，由服务端按地址起名并避开已有的。
    const saved = await mcpApi.add({ ...serviceBody(input), ...(input.tools ? { tools: input.tools } : {}) })
    if (input.token) await mcpApi.bindToken(saved.id, input.token)
    return call('GET', `/plugins/${enc(saved.id)}`)
  },
  /** 登录：每人用自己账号的服务返回登录页地址（新窗口打开）；填令牌的服务直接存好。 */
  async signIn(p: PluginView, token?: string): Promise<{ authorizeUrl?: string; plugin?: PluginView }> {
    if (mocked()) return (await mock()).signIn(p.installId, token)
    if (p.custom?.authKind === 'oauth') return { authorizeUrl: (await mcpApi.bindStart(p.installId)).authorizeUrl }
    await mcpApi.bindToken(p.installId, token ?? '')
    return { plugin: await call<PluginView>('GET', `/plugins/${enc(p.installId)}`) }
  },
  // ── 连接账号（插件包）──
  /** 去授权：拿到授权页地址；还在等的时候再次调用回同一个地址。 */
  async connectStart(p: PluginView, methodId: string): Promise<{ authorizeUrl: string; plugin: PluginView }> {
    if (mocked()) return (await import('./connectMock')).mockConnect.start(p.installId, methodId)
    return call('POST', `/plugins/${enc(p.installId)}/connection/start`, { methodId })
  },
  /** 先不授权：带上这一次的编号，已经换成另一次时不会误取消。 */
  async connectCancel(p: PluginView): Promise<PluginView> {
    if (mocked()) return (await import('./connectMock')).mockConnect.finish(p.installId, 'canceled')
    return call('POST', `/plugins/${enc(p.installId)}/connection/cancel`, { flowId: p.connection?.flowId ?? '' })
  },
  /** 登记自己的应用；换掉正有人用着的那个时，先报影响几个人（connect_app_in_use），确认后带 confirm 再来。 */
  async saveConnectApp(p: PluginView, input: ConnectAppInput): Promise<PluginView> {
    if (mocked()) return (await import('./connectMock')).mockConnect.saveApp(p.installId, input)
    return call('PUT', `/plugins/${enc(p.installId)}/connection/app`, input)
  },
  /** 选保险箱里的一份（itemId）、密钥保管应用给的引用（credentialRef），或新填一份（会存进保险箱）。 */
  async connectSecret(p: PluginView, methodId: string, use: ConnectSecretUse): Promise<PluginView> {
    if (mocked()) return (await import('./connectMock')).mockConnect.secret(p, methodId, use)
    return call('POST', `/plugins/${enc(p.installId)}/connection/secret`, { methodId, ...use })
  },
  /** remoteRevoked：对方网站那边的授权有没有一并取消。 */
  /** 本人这个连接用的是保管应用里的哪一把。 */
  async connectionKey(installId: string): Promise<PluginKeyRef> {
    if (mocked()) return (await import('./connectMock')).mockConnect.key(installId)
    return call('GET', `/plugins/${enc(installId)}/connection/credential`)
  },
  async disconnect(installId: string): Promise<PluginDisconnected> {
    if (mocked()) {
      await (await import('./vaultMock')).mockVault.disconnect(installId)
      return (await import('./connectMock')).mockConnect.disconnect(installId)
    }
    return call('DELETE', `/plugins/${enc(installId)}/connection`)
  },
  async refreshService(id: string): Promise<PluginView> {
    if (mocked()) return (await mock()).get(id)
    await mcpApi.refresh(id)
    return call('GET', `/plugins/${enc(id)}`)
  },

  // ── 自建 · 说明 ──
  /** 可选的「会用到的能力」：已装插件包与自建服务的全部能力。 */
  async abilityRefs(): Promise<PluginAbilityRef[]> {
    if (mocked()) return (await mock()).abilityRefs()
    return (await call<PluginView[]>('GET', '/plugins'))
      .filter((x) => x.kind !== 'custom_guide' && x.state === 'active')
      .flatMap((x) => x.permissions.tools.map((tl) => ({ ref: tl.name, plugin: x.displayName, tool: tl.label })))
  },
  async saveGuide(input: PluginGuideInput, current?: PluginView): Promise<PluginView> {
    if (mocked()) return (await mock()).saveGuide(input, current?.installId)
    if (current) {
      await mcpApi.patchSkill(current.installId, { title: input.title, summary: input.when, body: input.body, toolRefs: input.refs })
      return call('GET', `/plugins/${enc(current.installId)}`)
    }
    const scope = input.audience === 'team' ? 'team' : 'user'
    // 名字留空，由服务端按标题起名并避开已有的。
    const saved = await mcpApi.addSkill({ scope, ...(scope === 'team' && input.scopeId ? { scopeId: input.scopeId } : {}), name: '', title: input.title, summary: input.when, body: input.body, toolRefs: input.refs })
    return call('GET', `/plugins/${enc(saved.id)}`)
  },
}

// 预览位按扩展名有界续查目录（60s 缓存、零预取）：只有点开未装处理器的文件才查。
const previewCatalogCache = new Map<string, { at: number; listing: PluginListing | null }>()
const previewCatalogErrors = new Set<string>()
const PREVIEW_CATALOG_TTL = 60_000
const PREVIEW_CATALOG_MAX_PAGES = 8

/** 测试或切换账号后清掉预览目录缓存。 */
export function clearPreviewCatalogCache(): void {
  previewCatalogCache.clear()
  previewCatalogErrors.clear()
}

/** 上一次目录查询是否因失败/未完成而无法下结论（失败不缓存，下一次会重查）。 */
export function previewCatalogFailed(ext: string): boolean {
  const clean = ext.trim().toLowerCase()
  return previewCatalogErrors.has(clean.startsWith('.') ? clean : `.${clean}`)
}

/** 按扩展名找可以打开它的应用；没有就回 null。失败（超时/网络/未扫完）不写缓存。 */
export async function previewAppForExt(ext: string): Promise<PluginListing | null> {
  const clean = ext.trim().toLowerCase()
  if (!clean) return null
  const wanted = clean.startsWith('.') ? clean : `.${clean}`
  const now = Date.now()
  const hit = previewCatalogCache.get(wanted)
  if (hit && now - hit.at < PREVIEW_CATALOG_TTL) {
    previewCatalogErrors.delete(wanted)
    return hit.listing
  }
  let listing: PluginListing | null = null
  let cursor = ''
  let failed = false
  for (let pageNo = 0; pageNo < PREVIEW_CATALOG_MAX_PAGES; pageNo++) {
    let page
    try {
      page = await pluginsApi.catalog({ kind: 'app', ext: wanted, ...(cursor ? { cursor } : {}) })
    } catch {
      failed = true
      break
    }
    listing = page.items.find((item) => {
      if (item.app === false) return false
      if (item.source && item.source !== 'official' && item.source !== 'builtin') return false
      const exts = item.fileExtensions
      return !exts || exts.length === 0 || exts.some((value) => value.toLowerCase() === wanted)
    }) ?? null
    if (listing || !page.nextCursor) break
    cursor = page.nextCursor
    if (pageNo === PREVIEW_CATALOG_MAX_PAGES - 1) failed = true
  }
  if (failed) {
    previewCatalogErrors.add(wanted)
    return null
  }
  previewCatalogErrors.delete(wanted)
  previewCatalogCache.set(wanted, { at: Date.now(), listing })
  return listing
}

function serviceBody(input: PluginServiceInput): MCPServiceInput {
  return {
    scope: input.audience === 'team' ? 'team' : 'user',
    ...(input.audience === 'team' && input.scopeId ? { scopeId: input.scopeId } : {}),
    name: '',
    displayName: input.displayName,
    endpoint: input.endpoint.trim(),
    auth: { kind: input.authKind },
    ...(input.egressMachineId ? { egressMachineId: input.egressMachineId } : {}),
  }
}

