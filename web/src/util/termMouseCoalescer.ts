// 鼠标移动合并器：一帧（rAF）里到达的多条移动只留最后一条，下一帧发出。
// 只合并移动——按下、松开、滚轮不进这里（调用方先 flush 再原样立即发），键盘更不进；
// 所以「最终位置对」「每次按下都有对应松开」「滚轮按次数到达」都由结构保证，不靠时间碰巧。
//
// 写法照 TermAckThrottle：每会话一个待发项 + 尾随补发，最后一条一定会发出。

type Schedule = (cb: () => void) => unknown
type Cancel = (handle: unknown) => void

export interface MouseCoalescerOptions {
  // 真正发出去。返回值不看：鼠标上报没送到不是用户的输入，不为它重试也不提示。
  send: (sessionId: string, data: string) => void
  // 此刻能不能发。浏览器的发送缓冲堆积（网络卡顿）时返回 false：待发项继续只留最新一条，下一帧再试。
  canSend?: () => boolean
  // 此刻这个会话还要不要发（已结束 / 挂起就丢掉待发项）。
  wanted?: (sessionId: string) => boolean
  schedule?: Schedule
  cancel?: Cancel
}

const defaultSchedule: Schedule = (cb) =>
  typeof requestAnimationFrame === 'function' ? requestAnimationFrame(() => cb()) : setTimeout(cb, 16)
const defaultCancel: Cancel = (h) => {
  if (typeof cancelAnimationFrame === 'function' && typeof requestAnimationFrame === 'function') cancelAnimationFrame(h as number)
  else clearTimeout(h as ReturnType<typeof setTimeout>)
}

export class TermMouseCoalescer {
  private pending = new Map<string, string>()
  private handle: unknown = null
  private readonly schedule: Schedule
  private readonly cancel: Cancel

  constructor(private readonly opts: MouseCoalescerOptions) {
    this.schedule = opts.schedule ?? defaultSchedule
    this.cancel = opts.cancel ?? defaultCancel
  }

  /** 记下该会话最新的一条移动，覆盖还没发出的上一条。 */
  add(sessionId: string, data: string): void {
    this.pending.set(sessionId, data)
    if (this.handle === null) this.handle = this.schedule(() => this.tick())
  }

  /** 把该会话挂着的那条移动立刻发出去（按下 / 松开 / 滚轮之前调，保证位置先到、顺序不乱）。 */
  flush(sessionId: string): void {
    const data = this.pending.get(sessionId)
    if (data === undefined) return
    this.pending.delete(sessionId)
    if (this.opts.wanted && !this.opts.wanted(sessionId)) return
    this.opts.send(sessionId, data)
  }

  /** 丢掉该会话（或全部）挂着的移动，不发。 */
  drop(sessionId?: string): void {
    if (sessionId === undefined) this.pending.clear()
    else this.pending.delete(sessionId)
    if (this.pending.size === 0 && this.handle !== null) {
      this.cancel(this.handle)
      this.handle = null
    }
  }

  private tick(): void {
    this.handle = null
    if (this.opts.canSend && !this.opts.canSend()) {
      // 发送缓冲堆着：不往里再塞，待发项保持「只有最新一条」，下一帧再看。
      if (this.pending.size > 0) this.handle = this.schedule(() => this.tick())
      return
    }
    for (const sessionId of [...this.pending.keys()]) this.flush(sessionId)
  }
}
