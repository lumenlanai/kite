// TerminalView 下行 PTY 字节的 rAF 写入合并。
//
// 背景：codex(ratatui)/opencode(Bubbletea)/trae(Textual) 等**全屏 alt-screen TUI** 每 tick 整屏重绘，
// 海量重绘帧逐帧 `term.write` 与按键 `onData`/回显挤在浏览器唯一主线程 → 按键被饿死、回显延迟数百 ms；
// claude 内联渲染字节量小一个数量级故不卡。修法 = 把一个 requestAnimationFrame 窗口内到达的多段字节**先拼接、
// 每帧一次 write**——拼接对 xterm **无损**（解析拼接流与逐段解析等价），只削掉逐帧调用的主线程抖动，让每帧
// 留出处理 onData/回显的空档。真正减少解析量的「丢中间帧」按字节丢会破坏转义序列，故在 daemon 侧（懂帧边界、
// 有 VT 模拟器）做（alt-screen 分档合批），web 侧只做无损合并 + 积压上界背压（防内存/WriteBuffer 无限涨）。

export interface FrameScheduler {
  request(cb: () => void): number
  cancel(handle: number): void
}

// 默认走 requestAnimationFrame；无 rAF 环境（SSR/测试）回落 setTimeout ~16ms（近似一帧）。
const rafScheduler: FrameScheduler =
  typeof requestAnimationFrame === 'function' && typeof cancelAnimationFrame === 'function'
    ? { request: (cb) => requestAnimationFrame(cb), cancel: (h) => cancelAnimationFrame(h) }
    : { request: (cb) => setTimeout(cb, 16) as unknown as number, cancel: (h) => clearTimeout(h) }

function concatChunks(chunks: Uint8Array[], total: number): Uint8Array {
  if (chunks.length === 1) return chunks[0]
  const out = new Uint8Array(total)
  let off = 0
  for (const c of chunks) {
    out.set(c, off)
    off += c.length
  }
  return out
}

export class TermWriteCoalescer {
  private queue: Uint8Array[] = []
  private queuedBytes = 0
  private handle: number | null = null

  // write：真正写终端（term.write）；onFlush：每次 flush 后回调（如 follow 态贴底）。
  // maxQueuedBytes：积压字节上界——超过即不等 rAF 立即 flush（背压前移，防后台标签页 rAF 暂停时内存无限涨）。
  constructor(
    private readonly write: (data: Uint8Array) => void,
    private readonly onFlush?: () => void,
    private readonly scheduler: FrameScheduler = rafScheduler,
    private readonly maxQueuedBytes = 512 * 1024,
  ) {}

  // push 入队一段下行字节，安排（或已安排）下一帧 flush；积压超上界立即 flush。
  push(bytes: Uint8Array): void {
    if (bytes.length === 0) return
    this.queue.push(bytes)
    this.queuedBytes += bytes.length
    if (this.queuedBytes >= this.maxQueuedBytes) {
      this.flush()
      return
    }
    if (this.handle == null) {
      this.handle = this.scheduler.request(() => {
        this.handle = null
        this.flush()
      })
    }
  }

  // flush 立即拼接并写出当前积压（取消挂起的 rAF）。无积压则空转。
  flush(): void {
    if (this.handle != null) {
      this.scheduler.cancel(this.handle)
      this.handle = null
    }
    if (this.queue.length === 0) return
    const merged = concatChunks(this.queue, this.queuedBytes)
    this.queue = []
    this.queuedBytes = 0
    this.write(merged)
    this.onFlush?.()
  }

  // dispose 丢弃积压 + 取消挂起帧（teardown 用；不 flush，避免写进正被拆的 term）。
  dispose(): void {
    if (this.handle != null) {
      this.scheduler.cancel(this.handle)
      this.handle = null
    }
    this.queue = []
    this.queuedBytes = 0
  }

  // 测试/观测用：当前积压字节数。
  get pendingBytes(): number {
    return this.queuedBytes
  }
}
