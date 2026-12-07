// 对话页集中调度视频首帧请求，限制并发并缓存地址与元数据。
// 取首帧要那台电脑把整个文件传上中转，所以：只给进入视野的卡取、一次一个、只取 ≤32 MiB 的；本页暂存的 blob: 不向电脑要。
// 卡片本身不发请求：状态与取址都在这里，卡片只画。
import { reactive, type InjectionKey } from 'vue'
import { mediaPreviewUrl, readFileContent } from '../../api/files'
import { filePreviewKindOf } from '../../util/filePreviewKind'
import { MAX_MEDIA_PREVIEW_BYTES } from '../../wire/events'
import type { FileCardState } from './useFileProbe'

/** 自动取首帧的上限：更大的、或大小未知的先显示深色底，点播放后才有首帧。 */
const POSTER_AUTO_MAX_BYTES = 32 << 20
/** 缓存的播放地址在这个时间内复用：取 20 分钟与「GET 签名时效（1 小时）− 5 分钟」中较小的一个。 */
const PLAY_URL_FRESH_MS = 20 * 60 * 1000

export interface VideoView {
  frame: 'none' | 'loading' | 'ready' | 'unsupported' | 'too_large'
  /** 画面里 <video> 的地址；只在挂载窗口（离视口不超过 2 屏）内给。 */
  url?: string
  /** 地址是本页暂存的 blob:。 */
  local?: boolean
  durationMs?: number
}

export interface VideoMeta {
  name: string
  /** 文件字节数；未知（旧电脑端）是 undefined。 */
  size?: number
  state: FileCardState
  /** 取址时发现文件已经没了：由卡片所在组件转成「已删除」。 */
  onMissing?: () => void
}

export type VideoEvent = { type: 'loadeddata'; durationMs?: number; width: number } | { type: 'error'; beforeMeta: boolean }

export interface ChatVideoHub {
  view(path: string): VideoView
  /** 盯住一张卡：进入视野才取首帧；离视口 2 屏才卸 <video>。meta 在每次判断时现读。返回停止函数。 */
  observe(el: Element, path: string, meta: () => VideoMeta): () => void
  /** 卡片里的 <video> 报来的事件。 */
  report(path: string, ev: VideoEvent): void
  /** 点开播放时交给浮层的地址：本页暂存的先给，其次新鲜的缓存地址，都没有是 undefined（浮层自己取）。 */
  playUrl(path: string): string | undefined
  /** 浮层里的播放器拿到了元数据：把地址与时长回报，卡片用它挂画面。 */
  ready(path: string, url: string, obtainedAt: number, durationMs?: number): void
  dispose(): void
}
export type ChatVideoInject = ChatVideoHub & { open(path: string, e: MouseEvent): void }
export const chatVideoKey: InjectionKey<ChatVideoInject> = Symbol('chatVideos')

/** 时长文字：m:ss；满 1 小时是 h:mm:ss；不是有限数时没有。 */
export function videoDurationText(ms?: number): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return ''
  const s = Math.floor(ms / 1000)
  const sec = String(s % 60).padStart(2, '0')
  const m = Math.floor(s / 60)
  return m >= 60 ? `${Math.floor(m / 60)}:${String(m % 60).padStart(2, '0')}:${sec}` : `${m}:${sec}`
}

interface Rec {
  frame: VideoView['frame']
  url?: string
  obtainedAt: number
  durationMs?: number
  /** 离视口不超过 2 屏（挂载窗口）。 */
  near: boolean
  /** 离视口不超过 25%（取首帧的窗口）。 */
  seen: boolean
  /** 本页已经取过且没取到：不再自动取。 */
  tried: boolean
}

export function createChatVideos(
  ctx: () => { machineId: string; root: string } | null,
  localUrl: (path: string) => string | undefined,
  online: () => boolean,
): ChatVideoHub {
  const recs = reactive(new Map<string, Rec>())
  const metas = new Map<string, () => VideoMeta>()
  const watched = new Map<Element, Set<string>>()
  const queue: string[] = []
  let inflight = false
  let disposed = false
  const hasIO = typeof IntersectionObserver !== 'undefined'
  const fresh = (r: Rec) => !!r.url && Date.now() - r.obtainedAt < PLAY_URL_FRESH_MS

  function flip(root: '25% 0px' | '200% 0px', key: 'seen' | 'near') {
    return new IntersectionObserver(
      (entries) => {
        for (const en of entries) {
          for (const p of watched.get(en.target) ?? []) {
            const r = recs.get(p)
            if (!r) continue
            r[key] = en.isIntersecting
            if (key === 'near' && en.isIntersecting && r.url && !localUrl(p) && !fresh(r)) {
              // 回到 2 屏内、缓存地址已过期：丢掉它，首帧重新排队（≤32 MiB 才自动取）。
              r.url = undefined
              if (r.frame === 'ready' || r.frame === 'loading') r.frame = 'none'
            }
            consider(p)
          }
        }
      },
      { rootMargin: root },
    )
  }
  const posterIO = hasIO ? flip('25% 0px', 'seen') : null
  const mountIO = hasIO ? flip('200% 0px', 'near') : null

  /** 这个路径此刻该不该自动取首帧（I2 / I3）。 */
  function wants(path: string, r: Rec, m: VideoMeta): boolean {
    return !disposed && !localUrl(path) && !fresh(r) && !r.tried && m.state === 'ok' && online() && m.size !== undefined && m.size <= POSTER_AUTO_MAX_BYTES
  }
  function consider(path: string) {
    const r = recs.get(path)
    const m = metas.get(path)?.()
    if (!r || !m || r.frame === 'unsupported' || r.frame === 'too_large') return
    if (m.size !== undefined && m.size > MAX_MEDIA_PREVIEW_BYTES) {
      r.frame = 'too_large'
      return
    }
    if (r.seen && wants(path, r, m)) {
      if (!queue.includes(path)) queue.push(path)
      if (r.frame === 'none') r.frame = 'loading'
      void pump()
    } else {
      const i = queue.indexOf(path)
      if (i >= 0) queue.splice(i, 1)
      if (i >= 0 && r.frame === 'loading' && !r.url) r.frame = 'none'
    }
  }

  async function pump() {
    if (inflight || disposed) return
    const path = queue.shift()
    if (path === undefined) return
    inflight = true
    try {
      await fetchOne(path)
    } finally {
      inflight = false
      void pump()
    }
  }

  async function fetchOne(path: string) {
    const r = recs.get(path)
    const m = metas.get(path)?.()
    const c = ctx()
    if (!r || !m || !c || !wants(path, r, m) || !r.seen) {
      if (r && r.frame === 'loading' && !r.url) r.frame = 'none'
      return
    }
    const base = `${c.root.replace(/\/+$/, '')}/`
    if (!path.startsWith(base)) {
      r.tried = true
      r.frame = 'none'
      return
    }
    try {
      const resp = await readFileContent(c.machineId, c.root, path.slice(base.length), { maxBytes: MAX_MEDIA_PREVIEW_BYTES })
      if (disposed) return
      if (resp.status !== 'ok') {
        if (resp.failure === 'tooLarge') r.frame = 'too_large'
        else {
          r.tried = true
          r.frame = 'none'
          if (resp.failure === 'missing') m.onMissing?.()
        }
        return
      }
      const got = await mediaPreviewUrl(resp)
      if (disposed) return
      r.url = got.url
      r.obtainedAt = Date.now()
    } catch {
      r.tried = true
      r.frame = 'none'
    }
  }

  function observe(el: Element, path: string, meta: () => VideoMeta) {
    metas.set(path, meta)
    const m = meta()
    if (!recs.has(path)) {
      const local = localUrl(path)
      const frame: Rec['frame'] =
        filePreviewKindOf(m.name) !== 'video' ? 'unsupported' : m.size !== undefined && m.size > MAX_MEDIA_PREVIEW_BYTES ? 'too_large' : local ? 'loading' : 'none'
      recs.set(path, { frame, obtainedAt: 0, near: !hasIO, seen: !hasIO, tried: false })
    }
    let set = watched.get(el)
    if (!set) watched.set(el, (set = new Set()))
    set.add(path)
    if (hasIO) {
      // 同一个元素再观察一次会立刻报一次是否在视野里，新加的路径、变了的文件状态也就跟着重新判断。
      for (const io of [posterIO!, mountIO!]) {
        io.unobserve(el)
        io.observe(el)
      }
    } else consider(path)
    return () => {
      const s = watched.get(el)
      s?.delete(path)
      if (s && !s.size) {
        watched.delete(el)
        posterIO?.unobserve(el)
        mountIO?.unobserve(el)
      }
    }
  }

  return {
    view(path) {
      if (filePreviewKindOf(path) !== 'video') return { frame: 'unsupported' }
      const r = recs.get(path)
      const local = localUrl(path)
      const frame = r?.frame ?? (local ? 'loading' : 'none')
      return { frame, url: r && !r.near ? undefined : (local ?? r?.url), local: !!local, durationMs: r?.durationMs }
    },
    observe,
    report(path, ev) {
      const r = recs.get(path)
      if (!r) return
      if (ev.type === 'error') {
        if (ev.beforeMeta) r.frame = 'unsupported'
        return
      }
      if (ev.durationMs !== undefined && Number.isFinite(ev.durationMs)) r.durationMs = ev.durationMs
      r.frame = ev.width > 0 ? 'ready' : 'none'
    },
    playUrl(path) {
      const r = recs.get(path)
      return localUrl(path) ?? (r && fresh(r) ? r.url : undefined)
    },
    ready(path, url, obtainedAt, durationMs) {
      const r = recs.get(path)
      if (!r || r.frame === 'unsupported' || r.frame === 'too_large') return
      // 同一个地址只是又播了一遍：取得时刻不刷新，免得把快过期的地址算成新鲜的。
      if (r.url !== url) {
        r.url = url
        r.obtainedAt = obtainedAt
      }
      r.tried = false
      if (durationMs !== undefined && Number.isFinite(durationMs)) r.durationMs = durationMs
      if (r.frame === 'none' || r.frame === 'loading') r.frame = 'ready'
    },
    dispose() {
      disposed = true
      queue.length = 0
      posterIO?.disconnect()
      mountIO?.disconnect()
      watched.clear()
    },
  }
}
