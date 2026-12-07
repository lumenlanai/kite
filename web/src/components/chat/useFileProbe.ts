// 对话里的文件卡要显示的状态：Codex 引用的文件、用户上传的附件，进入视野（上下各一屏余量）才成批问那台电脑
// 「这些还在不在」。与正文路径记号同一份缓存、同一个成批计时器（chatPaths.queueProbe），同一时段进入视野的合成一条请求。
// 电脑不在线时一律是「电脑离线」，不发请求；重新上线时忘掉这个会话的判定，看得见的重新问。
// 「没问到」不缓存：下次进入视野再问。组件本身不发请求，状态由这里算好交给 FileCard。
import { computed, inject, onBeforeUnmount, reactive, watch, type ComputedRef, type InjectionKey, type Ref } from 'vue'
import { forgetProbes, queueProbe, rememberProbe, type ChatPathSource, type FileProbe, type ResolvedPath } from './chatPaths'
import { useFileDownload, type DownloadPhase } from './chatDownload'

export type FileCardState = 'unknown' | 'ok' | 'missing' | 'outside' | 'offline'
export interface FileView {
  state: FileCardState
  loc?: ResolvedPath
  /** 文件字节数（file.stat 给的）；旧电脑端不给 = 大小未知。 */
  size?: number
}

export interface FileProbeHub {
  view(path: string): FileView
  /** 盯住一张卡：进入视野才问；返回停止函数。 */
  observe(el: Element, path: string): () => void
  open(path: string, e: MouseEvent): void
  download(path: string): void
  downloadPhase(path: string): DownloadPhase
  /** 预览 / 下载发现文件已经没了：同路径的卡都转「已删除」。 */
  markMissing(path: string): void
  machineName(): string
  /** 已结束的对话（记录视图）：建议下一步只显示、不可点。 */
  readonly(): boolean
  /** 这个路径在那台电脑上的位置：探查过取探查结果，否则按会话目录推算（不问电脑）；不在会话目录下是 null。 */
  locate(path: string): ResolvedPath | null
}
export const fileProbeKey: InjectionKey<FileProbeHub> = Symbol('fileProbe')

export interface FileProbeOptions {
  source: () => ChatPathSource | null
  online: () => boolean
  machineName?: () => string
  readonly?: () => boolean
}

export function useFileProbe(opts: FileProbeOptions): FileProbeHub {
  const results = reactive(new Map<string, FileProbe>())
  const watched = new Map<Element, Set<string>>()
  const pending = new Set<string>()
  let stopped = false
  const dl = useFileDownload()

  function queue(path: string) {
    const src = opts.source()
    if (!src || !opts.online() || pending.has(path)) return
    const known = results.get(path)
    if (known && known.state !== 'unknown') return
    pending.add(path)
    void queueProbe(src, path).then((v) => {
      pending.delete(path)
      if (!stopped && opts.source() === src) results.set(path, v)
    })
  }

  const io =
    typeof IntersectionObserver === 'undefined'
      ? null
      : new IntersectionObserver(
          (entries) => {
            for (const en of entries) {
              if (!en.isIntersecting) continue
              for (const p of watched.get(en.target) ?? []) queue(p)
            }
          },
          { rootMargin: '100% 0px' },
        )

  function observe(el: Element, path: string) {
    let set = watched.get(el)
    if (!set) watched.set(el, (set = new Set()))
    set.add(path)
    if (io) {
      // 同一个元素再观察一次会立刻报一次是否在视野里，新加的路径也就跟着问到。
      io.unobserve(el)
      io.observe(el)
    } else queue(path)
    return () => {
      const s = watched.get(el)
      s?.delete(path)
      if (s && !s.size) {
        watched.delete(el)
        io?.unobserve(el)
      }
    }
  }

  // 离线 → 在线：忘掉这个会话的判定，看得见的卡重新问（重新观察会立刻报一次是否在视野里）。
  watch(opts.online, (now, was) => {
    if (!now || was) return
    const src = opts.source()
    if (src) forgetProbes(src)
    results.clear()
    for (const [el, set] of watched) {
      if (!el.isConnected) continue
      if (io) {
        io.unobserve(el)
        io.observe(el)
      } else for (const p of set) queue(p)
    }
  })
  onBeforeUnmount(() => {
    stopped = true
    io?.disconnect()
  })

  function view(path: string): FileView {
    if (!opts.online()) return { state: 'offline' }
    const v = results.get(path)
    if (!v) return { state: 'unknown' }
    return v.state === 'ok' ? { state: 'ok', loc: v.loc, size: v.size } : { state: v.state }
  }
  function locOf(path: string): ResolvedPath | null {
    const v = results.get(path)
    if (v?.state === 'ok') return v.loc
    return opts.source()?.locate?.(path) ?? null
  }
  function markMissing(path: string) {
    const missing: FileProbe = { state: 'missing' }
    results.set(path, missing)
    const src = opts.source()
    if (src) rememberProbe(src, path, missing)
  }
  // 下载没成：再问一次那台电脑（不靠错误文字判断），确实没了才转「已删除」。
  async function recheck(path: string) {
    const src = opts.source()
    if (!src?.probe || !opts.online()) return
    try {
      const r = await src.probe([path])
      if (r[path]?.state === 'missing') markMissing(path)
    } catch {
      // 问不到：保持原样。
    }
  }
  return {
    view,
    observe,
    open(path, e) {
      const loc = locOf(path)
      if (loc) opts.source()?.open(loc, e)
    },
    download(path) {
      const loc = locOf(path)
      if (loc) dl.download(loc, () => void recheck(path))
    },
    downloadPhase(path) {
      const loc = locOf(path)
      return loc ? dl.phaseOf(loc) : ''
    },
    markMissing,
    machineName: () => opts.machineName?.() ?? '',
    readonly: () => opts.readonly?.() ?? false,
    locate: locOf,
  }
}

/** 一张卡用的那一份：注入文件状态，返回它此刻的状态与动作。没有注入（不在对话页里）时一律「没问到」、不可点。 */
export function useProbedFile(path: () => string | undefined, el: Ref<Element | null>): {
  hub: FileProbeHub | null
  view: ComputedRef<FileView>
} {
  const hub = inject(fileProbeKey, null)
  const view = computed<FileView>(() => {
    const p = path()
    return hub && p ? hub.view(p) : { state: 'unknown' }
  })
  let stop: (() => void) | null = null
  watch(
    [el, path] as const,
    ([node, p]) => {
      stop?.()
      stop = hub && node && p ? hub.observe(node, p) : null
    },
    { immediate: true, flush: 'post' },
  )
  onBeforeUnmount(() => stop?.())
  return { hub, view }
}
