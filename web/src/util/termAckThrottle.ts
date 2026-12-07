// term.ack 发送节流器。
//
// 背景：弱链路下终端镜像无背压推流，陈旧帧在内核 TCP 缓冲堆成十几秒（回显秒级卡死 + relay 10s 写超时
// 杀连接）。web 对「已真正写入 xterm」的字节回 term.ack，relay 据此做 per-(conn,session) 在途封顶。
// 本类只管**发送时机**（每会话去重 + 最小间隔节流 + 尾随补发），发送本身由构造注入（可测）。
//
// 语义要点：
//   - noteRecv 记每会话最近收到的 seq（收到 ≠ 消费）；consumed 才可能触发发送。
//   - 同 seq 不重发（无新帧零流量）；最小间隔内的 consumed 挂尾随计时器补发——突发尾帧的 ack
//     绝不被永久吞掉（否则 relay 账本滞留、下一波帧被误封顶）。
//   - reset 供重连：新连接在 relay 侧是全新账本，清去重态让首次 flush 立即 ack（尽快 engage 封顶）。

type Scheduler = (cb: () => void, ms: number) => ReturnType<typeof setTimeout>

export class TermAckThrottle {
  private recvSeq = new Map<string, number>()
  private lastSent = new Map<string, { at: number; seq: number }>()
  private timers = new Map<string, ReturnType<typeof setTimeout>>()

  constructor(
    private readonly send: (sessionId: string, seq: number) => void,
    private readonly minIntervalMs = 100,
    private readonly now: () => number = Date.now,
    private readonly schedule: Scheduler = (cb, ms) => setTimeout(cb, ms),
    private readonly cancel: (t: ReturnType<typeof setTimeout>) => void = clearTimeout,
  ) {}

  /** 记录收到某会话 term.output 至 seq（只进不退）。 */
  noteRecv(sessionId: string, seq: number): void {
    if (!sessionId || seq <= (this.recvSeq.get(sessionId) ?? 0)) return
    this.recvSeq.set(sessionId, seq)
  }

  /** 某会话的字节已真正消费（写入 xterm）：按节流规则发 ack。 */
  consumed(sessionId: string): void {
    if (!sessionId) return
    const seq = this.recvSeq.get(sessionId)
    if (seq == null) return
    const last = this.lastSent.get(sessionId)
    if (last && last.seq >= seq) return // 无新帧
    const elapsed = last ? this.now() - last.at : Infinity
    if (elapsed < this.minIntervalMs) {
      if (!this.timers.has(sessionId)) {
        this.timers.set(
          sessionId,
          this.schedule(() => {
            this.timers.delete(sessionId)
            this.flush(sessionId)
          }, this.minIntervalMs - elapsed),
        )
      }
      return
    }
    this.flush(sessionId)
  }

  /** 重连复位：清去重/节流态（不清 recvSeq——最新收位仍有效），新连接首次 consumed 立即 ack。 */
  reset(): void {
    for (const t of this.timers.values()) this.cancel(t)
    this.timers.clear()
    this.lastSent.clear()
  }

  private flush(sessionId: string): void {
    const seq = this.recvSeq.get(sessionId)
    if (seq == null) return
    const last = this.lastSent.get(sessionId)
    if (last && last.seq >= seq) return
    this.lastSent.set(sessionId, { at: this.now(), seq })
    this.send(sessionId, seq)
  }
}
