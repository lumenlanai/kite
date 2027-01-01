// 网页与移动应用 WebView 之间的通信桥。
// 契约纪律（原型 ①）：**H5 侧全部壳交互收敛在本单文件**——壳身份判定、postMessage 收发、
// 深链落地、appReady 握手、token 取用、回壳首页。其余模块只 import 本文件，不各自摸 postMessage。
//
// 传输契约（壳侧已验，bridge.ts）：
//   H5 → 壳 请求：parent.postMessage({__lumenlanBridge:true, id, method, params})
//   壳 → H5 响应：{__lumenlanBridge:true, id, result|error}；事件：{__lumenlanBridge:true, event, result}
//   壳对未实现 method 明确回 error → 本文件把 error 当「无壳能力」走回退，不静默坏掉。
//
// 时序（关键）：壳在 iframe load 后 0ms 即可能帧入 onDeepLink，而 app mount 要等 bootstrap（网络）——
// 故分两相：initShellBridge()（main.ts 顶层同步调，装监听 + 缓存事件）→ connectShellBridge(deps)
// （mount 后调，注入 router/store 依赖 + 回放缓存事件 + appReady 握手）。
import { ref, watch } from 'vue'
import { shellsHook } from '@lumenlanai/kite-web/hooks'
import { notifyTargetPath } from '../lib/notifyTarget'
import { sessionPath } from '../util/sessionRoute'

/** 深链会话等待的硬超时（弱网下 WS 一直连不上 → 判失效回落，原型 ⑥⑧）。 */
const SESSION_WAIT_TIMEOUT_MS = 15000
/** 已连上 relay 后，给「通知先到、快照后到」竞态留的宽限——宽限内快照没有目标不判死。 */
const AUTHORITATIVE_MISS_GRACE_MS = 3000
/** 失效提示自动消隐时长。 */
const STALE_NOTICE_MS = 5000

interface BridgeMsg {
  __lumenlanBridge: true
  id?: number
  event?: string
  result?: unknown
  error?: string
}

/** 壳交互所需的应用依赖（注入而非 import，避免 lib/sdk ↔ stores 循环依赖）。 */
export interface ShellBridgeDeps {
  router: {
    push(to: string): unknown
    replace(to: string): unknown
    /** vue-router currentRoute（判壳内起步路径是否匹配到路由）。 */
    currentRoute?: { value?: { matched?: unknown[] } }
  }
  fleet: {
    sessions: { id: string }[]
    hasSession(id: string | null | undefined): boolean
    selectSession(id: string): void
    /** 不在已加载列表里时按编号补取（较早已结束的会话不在机群快照里）；查不到返回 null。 */
    resolveSession(id: string): Promise<{ id: string } | null>
  }
  conn: { connected: boolean }
}

/** 壳内深链通知条状态（ShellDeepLinkNotice.vue 渲染）：wait=正在等目标机器，stale=目标已失效。 */
export const shellNotice = ref<{ kind: 'wait' | 'stale'; since: number } | null>(null)

let seq = 0
const pendingCalls = new Map<
  number,
  { resolve: (v: unknown) => void; reject: (e: Error) => void; timer: number }
>()
let queuedEvents: { event: string; result: unknown }[] = []
let listenerInstalled = false
let deps: ShellBridgeDeps | null = null
let sessionWait: { sid: string; stop: () => void; timer: number } | null = null
let staleTimer = 0

/** 壳身份强判定：壳在同 origin 同步注入 window.__LUMENLAN_APP__（ua.ts isInLumenlanApp 同源）。 */
export function isInShell(): boolean {
  return typeof window !== 'undefined' && !!window.__LUMENLAN_APP__
}

/** 相一：装 postMessage 监听（壳内才装）。main.ts 顶层同步调，保证早于壳的首个事件帧。幂等。 */
export function initShellBridge(): void {
  if (listenerInstalled || !isInShell()) return
  listenerInstalled = true
  window.addEventListener('message', onMessage)
}

function onMessage(e: MessageEvent): void {
  // 安全：只认来自宿主（parent）的 bridge 帧；同 origin 内嵌，e.source 恒等校验足够。
  if (e.source !== window.parent) return
  const d = e.data as BridgeMsg | undefined
  if (!d || d.__lumenlanBridge !== true) return
  if (typeof d.id === 'number') {
    const p = pendingCalls.get(d.id)
    if (!p) return
    pendingCalls.delete(d.id)
    window.clearTimeout(p.timer)
    if (d.error !== undefined) p.reject(new Error(d.error))
    else p.resolve(d.result)
    return
  }
  if (typeof d.event === 'string') {
    if (!deps) {
      queuedEvents.push({ event: d.event, result: d.result }) // mount 前先缓存，connect 后回放
      return
    }
    dispatchShellEvent(d.event, d.result)
  }
}

function dispatchShellEvent(event: string, result: unknown): void {
  if (event === 'onDeepLink') onDeepLinkEvent(result)
  // 未知事件静默忽略：壳新增事件不应打挂旧 H5（B15 前向兼容）。
}

/** 调壳能力。壳回 error（未实现 / 失败）→ reject，调用方走无壳回退。默认 10s 超时。 */
function call<T>(method: string, params?: unknown, timeoutMs = 10000): Promise<T> {
  if (!isInShell()) return Promise.reject(new Error('not in lumenlan shell'))
  initShellBridge()
  const id = ++seq
  return new Promise<T>((resolve, reject) => {
    const timer = window.setTimeout(() => {
      pendingCalls.delete(id)
      reject(new Error(`bridge call timeout: ${method}`))
    }, timeoutMs)
    pendingCalls.set(id, { resolve: resolve as (v: unknown) => void, reject, timer })
    window.parent.postMessage({ __lumenlanBridge: true, id, method, params }, '*')
  })
}

/** B8：向壳取 access token（壳原生 tokenMachine 持有并负责刷新）。失败一律回 null，不抛。 */
export async function getShellAccessToken(): Promise<string | null> {
  try {
    const r = await call<{ token: string | null }>('getAccessToken')
    return r?.token ?? null
  } catch {
    return null
  }
}

/** B8：401 续签仍失败 → 通知壳会话失效（壳未实现该 method 时回 error，静默——壳自会经 token 面收敛）。 */
export function notifySessionExpired(): void {
  void call('onSessionExpired').catch(() => {})
}

/** B14：mount 完成握手（壳 6s 未收到进兜底页）。 */
function notifyAppReady(): void {
  void call('appReady').catch(() => {})
}

// ── 深链（B7）──────────────────────────────────────────────────────────────

export interface KiteDeepLinkTarget {
  kind: 'session' | 'invite' | 'machine' | 'path'
  sid?: string
  token?: string
  machineId?: string
  path?: string
}

/**
 * 解析移动应用发来的 Kite 深链。无效链接或其它命名空间返回 null，未知路径落到首页。
 * 与通知中心共用 lib/notifyTarget.ts 的通知目的地映射。
 */
export function parseKiteDeepLink(url: string): KiteDeepLinkTarget | null {
  if (!url.startsWith('lumenlan://')) return null
  let u: URL
  try {
    u = new URL(url.replace(/^lumenlan:\/\//, 'https://'))
  } catch {
    return null
  }
  if (u.hostname !== 'kite') return null
  const p = u.pathname.replace(/\/+$/, '') || '/'
  const q = (k: string) => u.searchParams.get(k)?.trim() || undefined
  if (p === '/session') {
    return { kind: 'session', sid: q('sid') || q('session') }
  }
  // relay 的通知深链与网页路径同形，
  // 这里只认合同里的参数、经 notifyTargetPath 重新拼，不把 App 带来的整串 query 原样塞进路由。
  if (p === '/devices') {
    const machineId = q('machine')
    if (machineId && q('upgrade') === '1') return { kind: 'path', path: notifyTargetPath({ kind: 'machine.upgrade', machineId }) }
    return machineId ? { kind: 'machine', machineId } : { kind: 'path', path: '/devices' }
  }
  if (p === '/debug' || p === '/apps/debug-pages') {
    return { kind: 'path', path: notifyTargetPath({ kind: 'debugAsk', askId: q('ask') }) }
  }
  if (p === '/trust') {
    return { kind: 'path', path: notifyTargetPath({ kind: 'security', section: q('section') }) }
  }
  if (p === '/create') {
    return { kind: 'path', path: notifyTargetPath({ kind: 'create', seriesId: q('series'), workId: q('work') }) }
  }
  if (p === '/release') {
    return { kind: 'path', path: notifyTargetPath({ kind: 'release', runId: q('run') || undefined }) }
  }
  if (p === '/keys') {
    return { kind: 'path', path: notifyTargetPath({ kind: 'secret', secretRequestId: q('request') }) }
  }
  if (p === '/') {
    const notificationId = q('notification')
    if (notificationId) return { kind: 'path', path: notifyTargetPath({ kind: 'announcement', notificationId }) }
    const tab = q('settings')
    if (tab) return { kind: 'path', path: notifyTargetPath({ kind: 'settings', tab }) }
    const dialog = q('dialog')
    if (dialog === 'shares') return { kind: 'path', path: notifyTargetPath({ kind: 'share' }) }
    if (dialog && shellsHook().dialogLinks?.some(link => link.name === dialog)) return { kind: 'path', path: notifyTargetPath({ kind: dialog }) }
    if (dialog === 'waiting') {
      const [k, ...rest] = (q('dialogFocus') || '').split(':')
      const id = rest.join(':') || undefined
      return {
        kind: 'path',
        path: notifyTargetPath({ kind: 'decision', decisionId: k === 'decision' ? id : undefined, sessionId: k === 'session' ? id : undefined, viewId: k === 'view' ? id : undefined }),
      }
    }
    return { kind: 'path', path: '/' }
  }
  if (p === '/invite' || p.startsWith('/invite/')) {
    const token = u.searchParams.get('token') || (p.startsWith('/invite/') ? p.slice('/invite/'.length) : '')
    // 无 token 的分享深链回落分享列表（仍可见「谁分享了什么」，不落死路）。
    return token ? { kind: 'invite', token } : { kind: 'path', path: notifyTargetPath({ kind: 'share' }) }
  }
  // retired-path-allow-block: 旧机器深链改写到设备页（兼容表）
  if (p === '/machines' || p.startsWith('/machines/')) {
    const id = u.searchParams.get('id') || (p.startsWith('/machines/') ? p.slice('/machines/'.length) : '')
    return id ? { kind: 'machine', machineId: id } : { kind: 'path', path: '/devices' }
  }
  // retired-path-allow-block-end
  // 行动待决策（锁屏推送点开的那一条）：必须落到**那一个**行动上。
  // 🔴 此前这个深链没有登记，命中的是最后一行的未知兜底、落到机群页——
  // 「从锁屏直接带到那条在等你的决策」这件事在手机上等于没做。
  if (p === '/action' || p === '/actions' || p.startsWith('/action/')) {
    const pid = (u.searchParams.get('pid') || u.searchParams.get('project') || (p.startsWith('/action/') ? p.slice('/action/'.length) : '')).trim()
    return { kind: 'path', path: notifyTargetPath({ kind: 'action', actionProjectId: pid || undefined }) }
  }
  if (p === '/shares') return { kind: 'path', path: notifyTargetPath({ kind: 'share' }) }
  const link = shellsHook().dialogLinks?.find(entry => entry.legacyPath === p)
  if (link) return { kind: 'path', path: notifyTargetPath({ kind: link.name }) }
  // 发布页未开放（D6）、旧机群页已删、未知深链：不静默丢，落首页（安全处）。
  return { kind: 'path', path: '/' }
}

function onDeepLinkEvent(result: unknown): void {
  const url = (result as { url?: string } | undefined)?.url
  if (typeof url !== 'string' || !deps) return
  const t = parseKiteDeepLink(url)
  if (!t) return
  cancelSessionWait()
  clearStaleNotice()
  switch (t.kind) {
    case 'session':
      if (!t.sid) {
        void deps.router.push(sessionPath())
        return
      }
      if (deps.fleet.hasSession(t.sid)) {
        deps.fleet.selectSession(t.sid)
        void deps.router.push(sessionPath(t.sid))
        return
      }
      beginSessionWait(t.sid)
      return
    case 'invite':
      void deps.router.push(`/invite/${encodeURIComponent(t.token!)}`)
      return
    case 'machine':
      void deps.router.push(notifyTargetPath({ kind: 'machine', machineId: t.machineId }))
      return
    default:
      void deps.router.push(t.path!)
  }
}

// 深链目标会话还不在快照里（冷启动 / WS 未连 / 快照未到）：进会话页挂等待条，等 fleet.snapshot。
// 三条出路（原型 ⑥⑧）：① 快照带来目标 → 选中收敛；② 已连上且宽限后权威快照仍无目标 →
// 判失效（会话已亡 / 分享已失效 / 机器已不在）toast 回落首页；③ 硬超时（一直连不上）同 ②。
function beginSessionWait(sid: string): void {
  const d = deps!
  const since = Date.now()
  let resolving = false
  shellNotice.value = { kind: 'wait', since }
  void d.router.push(sessionPath(sid))
  const stop = watch(
    () => d.fleet.sessions,
    () => {
      if (d.fleet.hasSession(sid)) {
        cancelSessionWait()
        clearStaleNotice()
        shellNotice.value = null
        d.fleet.selectSession(sid)
        return
      }
      // 权威快照已到（连接在线）且过了竞态宽限 → 快照里没有它：先按编号补取一次（快照只带最近几条已结束的会话，
      // 很久以前结束的会话不在里面但仍然存在）；补取不到才是真的不在，诚实判失效。
      if (d.conn.connected && Date.now() - since >= AUTHORITATIVE_MISS_GRACE_MS && !resolving) {
        resolving = true
        void d.fleet.resolveSession(sid).then(
          (found) => {
            if (sessionWait?.sid !== sid) return
            if (found) {
              cancelSessionWait()
              clearStaleNotice()
              shellNotice.value = null
              d.fleet.selectSession(sid)
            } else declareStale()
          },
          () => { resolving = false }, // 取失败（网络）：留给下一次快照或硬超时处理
        )
      }
    },
  )
  const timer = window.setTimeout(() => declareStale(), SESSION_WAIT_TIMEOUT_MS)
  sessionWait = { sid, stop, timer }
}

function declareStale(): void {
  const d = deps
  cancelSessionWait()
  shellNotice.value = { kind: 'stale', since: Date.now() }
  if (d) void d.router.replace('/')
  window.clearTimeout(staleTimer)
  staleTimer = window.setTimeout(() => {
    if (shellNotice.value?.kind === 'stale') shellNotice.value = null
  }, STALE_NOTICE_MS)
}

function cancelSessionWait(): void {
  if (!sessionWait) return
  sessionWait.stop()
  window.clearTimeout(sessionWait.timer)
  sessionWait = null
  if (shellNotice.value?.kind === 'wait') shellNotice.value = null
}

function clearStaleNotice(): void {
  window.clearTimeout(staleTimer)
  if (shellNotice.value?.kind === 'stale') shellNotice.value = null
}

/** 相二：mount 后注入依赖 + 回放缓存事件 + appReady 握手。非壳内 no-op。 */
export function connectShellBridge(d: ShellBridgeDeps): void {
  if (!isInShell()) return
  initShellBridge()
  deps = d
  const q = queuedEvents
  queuedEvents = []
  for (const ev of q) dispatchShellEvent(ev.event, ev.result)
  // 壳内以打包路径起步（如 /modules/kite/index.html）不匹配任何路由 → 主区空白（登录守卫只管未登录，
  // 已登录/mock 形态没人兜）。无深链要回放时归位首页；有深链由上面的回放导航接管。
  const hadDeepLink = q.some((ev) => ev.event === 'onDeepLink')
  const cur = d.router.currentRoute?.value
  if (!hadDeepLink && cur?.matched && cur.matched.length === 0) void d.router.replace('/')
  notifyAppReady()
}
