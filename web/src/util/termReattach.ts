// 终端重挂拼接状态机。
//
// 切换机器或会话时，重放屏幕模型快照，并按 seq 合并实时差分流。
// 快照竞态和尺寸变化可使两个终端模型分叉：
//   1) 晚到快照竞态：800ms 空兜底放行（baseSeq=0、pending 差分帧写上空白网格）后，真快照晚到走
//      「ended 最终屏」分支直写——不重置 baseSeq（快照渲染时刻~到达时刻之间已写入的帧被快照清屏
//      覆盖、效果永久丢失）、不经 coalescer（rAF 积压旧字节可乱序叠上新快照）→ web 网格与 TUI 自身
//      模型分叉，TUI 差分重绘只画自己认为变了的格子 → 分叉行成永久残影。
//   2) 尺寸抖动：mount 早期 doFit 可在首帧布局前算错行列并立即上报 PTY resize（错误尺寸 SIGWINCH
//      抖动）；快照按 daemon 渲染时行列生成，web 以不同行列写入即触发 xterm.js/vt/ink 三方 reflow
//      分叉（CJK 行折行结果必不一致）。
//
// 本模块把拼接决策抽成**纯状态机**：事件入（output/snapshot/emptyFallback/fitDone）→ 动作出
// （write/resize/…的纯描述，由 TerminalView 顺序执行）——全时序可 vitest 直测。要点：
//   - 尺寸锚定：快照带原生行列（新 daemon）→ 先 resize 锚定再写字节（零 reflow），写完 syncResize
//     一次收敛容器尺寸；旧 daemon（行列=0）回落「fit 后直写」现行为。
//   - resize 上报抑制：首快照应用前不上报 PTY resize（掐错误初 fit 抖动），应用后强制上报一次。
//   - 晚到快照精确拼接：空兜底放行起**留存尾帧**（replayTail，有界 1MB）；真快照晚到时
//     flushLive（保序）→ 锚定 → 写快照 → 重放 seq>lastSeq 的尾帧 → rebase baseSeq——精确重建、零丢帧。
//     尾帧超界（极端洪峰）放弃精确重放，退化为「快照 + rebase」（有界陈旧、TUI 活跃区重绘即收敛，
//     仍严格优于旧行为的永久分叉）。
//   - seq 缺口自愈：daemon 每帧 seq+1 单泵有序，链路上有两处**静默
//     丢帧点**（daemon 上行 relaylink.emitBinary 满丢本帧 / relay 扇出 conn.enqueuePTYBinary 满丢最旧）。
//     差分渲染 TUI（claude 主界面 Ink 增量重绘）丢中间帧后，后续差分落在错误网格 → 真实 cell 永久分叉
//     = 残影。稳态流上 seq > lastRecvSeq+1 即必有丢帧（零误报）→ 发 resync 动作（组件重拉快照，单飞+
//     节流在组件侧）→ 快照走晚到事务化路径 rebase 抹平分叉。ws 闪断漏帧同样被重连后首帧缺口兜住，无需
//     特判。resync 窗口内持续留存尾帧，快照到达后精确重放 seq>lastSeq 尾链；尾链/pending 链内再见缺口 →
//     追加一轮 resync（每轮 rebase 后分叉只可能来自新缺口，必收敛）。
//
// passive（PiP 只读镜像）：行列在出生钉死、CSS 缩放——不 fit / 不 resize / 不上报，仅字节拼接语义。
// passive 同样做缺口自愈（镜像分叉一样是残影，快照请求对 passive 同样可用）。

export type ReattachAction =
  | { kind: 'fit' } // 请求组件 doFit（可能被 0 尺寸护卫跳过，成功后组件回喂 fitDone）
  | { kind: 'resize'; cols: number; rows: number } // xterm 锚定到快照原生行列
  | { kind: 'write'; data: Uint8Array } // 直写 term.write（快照/拼接路径，顺序敏感）
  | { kind: 'writeLive'; data: Uint8Array } // 经 coalescer 合批写（live 流稳态路径）
  | { kind: 'flushLive' } // coalescer.flush()——晚到快照写入前的保序屏障
  | { kind: 'scrollBottom' } // 重放后视口贴底
  | { kind: 'reveal' } // 揭开加载遮罩（仅首次快照应用）
  | { kind: 'syncResize' } // 清 dedup 基线 + fit + 上报一次（收敛到容器尺寸）
  | { kind: 'resync' } // seq 缺口检出 → 组件重拉快照 rebase（单飞+节流由组件负责）

interface SeqChunk {
  data: Uint8Array
  seq: number
}

// 尾帧留存上界：空兜底 → 晚到快照的窗口通常 ≤ 数秒，1MB 远超正常流量；超界=极端洪峰，放弃精确重放。
const REPLAY_TAIL_MAX_BYTES = 1024 * 1024

export class TermReattach {
  private readonly passive: boolean
  private snapshotApplied = false
  private baseSeq = 0
  private pending: SeqChunk[] = []
  // 旧 daemon（快照无行列）+ 容器暂无尺寸时缓存的真快照：待首次真实 fit 落定按正确行列重放。
  private pendingSnapshot: { data: Uint8Array; lastSeq: number } | null = null
  private realFitDone: boolean
  // 首次应用是否已有真画面 / 晚到快照是否已用掉（一次性；同时承接 ended 最终屏「恰好覆盖一次」语义）。
  private lateUsed = false
  // 空兜底放行后的尾帧留存（null=未激活/已放弃/已消费）。
  private replayTail: SeqChunk[] | null = null
  private replayTailBytes = 0
  // 首快照应用前抑制 PTY resize 上报（错误初 fit 抖动）；应用后由 syncResize 强制上报一次。
  private reportAllowed = false
  // 已收 live 帧的最高 seq（含快照覆盖位点）——seq 缺口检测基线。
  // 0 = 尚无基线（首帧不判缺口：流从任意 seq 接入是合法的，如中途 attach）。
  private lastRecvSeq = 0
  // resync 在途（已发 resync 动作、其快照尚未回灌）：不重复发、快照到达走重入路径。
  private resyncing = false

  constructor(opts?: { passive?: boolean }) {
    this.passive = !!opts?.passive
    // 被动镜像行列在出生钉死 = 视作「已按真实尺寸就绪」（与旧实现一致）。
    this.realFitDone = this.passive
  }

  /** 组件 doFit 是否允许上报 PTY resize（首快照应用前抑制）。passive 恒 false（从不上报）。 */
  get resizeReportAllowed(): boolean {
    return !this.passive && this.reportAllowed
  }

  /** 首次快照（含空兜底）是否已应用——供组件路由 live 字节（未应用前入 pending）。 */
  get applied(): boolean {
    return this.snapshotApplied
  }

  /** live 差分帧到达。 */
  output(data: Uint8Array, seq: number): ReattachAction[] {
    if (!this.snapshotApplied) {
      this.pending.push({ data, seq })
      return []
    }
    if (seq <= this.baseSeq) return []
    // seq 缺口检测：daemon 每帧 +1 单泵有序 → 缺口 = 链路丢帧（daemon 上行 / relay
    // 扇出 / ws 闪断），差分流已分叉。发 resync 重拉快照 rebase；分叉帧照常写出（屏已错，快照整体抹平）。
    // lastRecvSeq=0 无基线不判（流从任意 seq 接入合法）；resync 在途不重复发。
    let needResync = false
    if (this.lastRecvSeq > 0 && seq > this.lastRecvSeq + 1 && !this.resyncing) {
      this.resyncing = true
      needResync = true
      // 开启尾帧留存（空兜底窗已开则沿用）：resync 快照渲染位点之后的帧需精确重放。
      if (this.replayTail === null) {
        this.replayTail = []
        this.replayTailBytes = 0
      }
    }
    if (seq > this.lastRecvSeq) this.lastRecvSeq = seq
    // 尾帧留存（晚到快照 / resync 的精确拼接窗口）：有界，超界放弃精确重放（见 REPLAY_TAIL_MAX_BYTES）。
    if (this.replayTail !== null) {
      this.replayTailBytes += data.length
      if (this.replayTailBytes > REPLAY_TAIL_MAX_BYTES) {
        this.replayTail = null
      } else {
        this.replayTail.push({ data, seq })
      }
    }
    const acts: ReattachAction[] = [{ kind: 'writeLive', data }]
    if (needResync) acts.push({ kind: 'resync' })
    return acts
  }

  /**
   * 组件主动发起 resync：ws 重连后 TUI 若静默，闪断期丢的帧不会有「下一帧」来暴露
   * 缺口，屏会无限期陈旧——重连即主动重拉快照刷新。仅首快照已应用后有意义（未应用走首次快照路）。
   */
  forceResync(): ReattachAction[] {
    if (!this.snapshotApplied || this.resyncing) return []
    this.resyncing = true
    if (this.replayTail === null) {
      this.replayTail = []
      this.replayTailBytes = 0
    }
    return [{ kind: 'resync' }]
  }

  /** 组件侧 resync 在途窗口过期 / ws 断开：解除在途态，让后续缺口能重新触发（快照回包可能已丢）。 */
  cancelResync(): void {
    if (!this.resyncing) return
    this.resyncing = false
    this.replayTail = null
  }

  /** 快照回包到达（首个 / 晚到均走此口；组件收到后应清掉 800ms 兜底计时器）。 */
  snapshot(data: Uint8Array, lastSeq: number, cols: number, rows: number): ReattachAction[] {
    if (!this.snapshotApplied) {
      // 尺寸锚定路（新 daemon）：显式 resize 不依赖容器尺寸，可立即重放，无需等 fit。
      if (data.length && cols > 0 && rows > 0 && !this.passive) {
        return this.applyFirst(data, lastSeq, cols, rows)
      }
      // 旧 daemon / passive：沿用「真实 fit 落定后按正确行列重放」路径。
      if (data.length && !this.realFitDone) {
        this.pendingSnapshot = { data, lastSeq }
        return [{ kind: 'fit' }]
      }
      return this.applyFirst(data, lastSeq, 0, 0)
    }
    // 晚到路：空兜底已放行 / ended 最终屏回灌（一次性）/ seq 缺口 resync 回灌（可重入）。
    const viaResync = this.resyncing
    if ((this.lateUsed && !viaResync) || !data.length) {
      // resync 在途撞上空快照（daemon 侧暂无可渲染内容 / 异常）→ 解除在途，后续缺口可再触发。
      if (viaResync && !data.length) this.cancelResync()
      return []
    }
    this.lateUsed = true
    this.resyncing = false
    const acts: ReattachAction[] = [{ kind: 'flushLive' }] // 保序屏障：先清 rAF 积压再写快照
    if (cols > 0 && rows > 0 && !this.passive) acts.push({ kind: 'resize', cols, rows })
    acts.push({ kind: 'write', data })
    // 精确拼接 + 尾链缺口校验：重放快照截止 seq 之后已消费的尾帧（其效果刚被快照清屏覆盖）；
    // 尾链内再见缺口（resync 窗口里又丢帧）→ 追加一轮 resync，直至链连续（必收敛：分叉只来自新缺口）。
    const tail = this.replayTail
    this.replayTail = null
    let expected = lastSeq
    let gapInChain = false
    if (tail) {
      for (const c of tail) {
        if (c.seq <= lastSeq) continue
        if (c.seq > expected + 1) gapInChain = true
        expected = c.seq
        acts.push({ kind: 'write', data: c.data })
      }
    }
    this.baseSeq = Math.max(this.baseSeq, lastSeq)
    this.lastRecvSeq = Math.max(this.lastRecvSeq, expected, this.baseSeq)
    acts.push({ kind: 'scrollBottom' })
    if (!this.passive) acts.push({ kind: 'syncResize' })
    // 再触发条件：① 尾链内有缺口；② resync 窗口内尾帧超界被放弃（洪峰）且快照没盖住已收位点——本轮
    // rebase 后 (lastSeq, lastRecvSeq] 的差分已被快照清屏覆盖且无从重放，分叉仍在 → 再来一轮（组件 ≥2s
    // 节流限频，洪峰停即收敛；快照位点 ≥ 已收位点则本就干净，不再触发）。置于动作尾：先收敛画面再补请求。
    if (gapInChain || (viaResync && tail === null && this.lastRecvSeq > lastSeq)) {
      this.resyncing = true
      this.replayTail = []
      this.replayTailBytes = 0
      acts.push({ kind: 'resync' })
    }
    return acts
  }

  /** 800ms 空兜底触发（快照迟迟未回：旧 daemon 无此能力 / 网络慢）。 */
  emptyFallback(): ReattachAction[] {
    if (this.snapshotApplied) return []
    // 已有缓存的真快照（容器一直 0 尺寸没 fit 上）→ 优先放真快照，别让空帧覆盖它（原语义保留）。
    if (this.pendingSnapshot) {
      const s = this.pendingSnapshot
      this.pendingSnapshot = null
      return this.applyFirst(s.data, s.lastSeq, 0, 0)
    }
    // 空兜底放行后仍可能等来真快照 → 开启尾帧留存，晚到时精确拼接。
    const acts = this.applyFirst(new Uint8Array(0), 0, 0, 0)
    this.replayTail = []
    this.replayTailBytes = 0
    return acts
  }

  /** 组件按真实容器尺寸 fit 成功后回喂（驱动旧 daemon 路缓存快照的补放）。 */
  fitDone(): ReattachAction[] {
    this.realFitDone = true
    if (!this.snapshotApplied && this.pendingSnapshot) {
      const s = this.pendingSnapshot
      this.pendingSnapshot = null
      return this.applyFirst(s.data, s.lastSeq, 0, 0)
    }
    return []
  }

  // 首次应用：锚定（或 fit）→ 写快照 → 放行 pending 中 seq>lastSeq 的差分帧 → 贴底 → 揭遮罩 → 收敛尺寸。
  private applyFirst(data: Uint8Array, lastSeq: number, cols: number, rows: number): ReattachAction[] {
    this.snapshotApplied = true
    this.reportAllowed = true
    if (data.length) this.lateUsed = true // live 已有真画面，ended 最终屏不再覆盖（原 endedSnapshotApplied 语义）
    this.baseSeq = lastSeq
    const acts: ReattachAction[] = []
    if (!this.passive) {
      // 锚定路显式 resize；旧 daemon 路兜底 fit（与旧 writeSnapshotNow 的 doFit() 前置一致）。
      if (cols > 0 && rows > 0) acts.push({ kind: 'resize', cols, rows })
      else acts.push({ kind: 'fit' })
    }
    if (data.length) acts.push({ kind: 'write', data })
    // pending 链重放 + 缺口校验：attach 窗口内丢帧同样自愈。expected 从快照位点起步；
    // 空兜底（lastSeq=0）首帧无基线不判、之后链内缺口照判。
    let expected = lastSeq
    let gapInChain = false
    for (const p of this.pending) {
      if (p.seq <= this.baseSeq) continue
      if (expected > 0 && p.seq > expected + 1) gapInChain = true
      expected = p.seq
      acts.push({ kind: 'write', data: p.data })
    }
    this.pending = []
    this.lastRecvSeq = Math.max(this.lastRecvSeq, expected)
    acts.push({ kind: 'scrollBottom' })
    acts.push({ kind: 'reveal' })
    if (!this.passive) acts.push({ kind: 'syncResize' })
    if (gapInChain && !this.resyncing) {
      this.resyncing = true
      this.replayTail = []
      this.replayTailBytes = 0
      acts.push({ kind: 'resync' })
    }
    return acts
  }
}
