// autoRepaintGate —— 切会话自动重绘的**跨组件实例**节流闸。
//
// 为何必须是模块级、不能复用 TerminalView 内的 REPAINT_MIN_INTERVAL_MS/lastRepaintAt：
// 那两者声明在 `<script setup>` 里 = **每个组件实例独享**；而会话舞台用 `:key=sid` 渲染终端
// （切会话即销毁重建，见其模板注释），故每次切会话都是新实例、实例内的节流器恒为初始值 0
// ——「复用现有节流」在切会话这条路上根本不成立，用户狂点标签页会把 SIGWINCH 打成风暴。
// 本闸挂模块作用域，跨实例存活，真正约束「切会话自动重绘」的频率。
//
// 另一层意义：自动路与手动路**各自计账，互不吃额度**。共用一个 lastRepaintAt 会让「切完会话立刻点
// 重绘」被自动那次的额度挡掉 → 按钮看起来是坏的（用户恰恰最在意这个按钮）。分开后最坏是自动 + 手动
// 两次抖动，远非风暴，却保住了手动按钮恒可用。

/** 自动重绘的最小间隔：与手动按钮同量级（3s），约束跨会话快速切换时的 SIGWINCH 频率。 */
const AUTO_REPAINT_MIN_INTERVAL_MS = 3000

/** now 可注入，便于测试；生产恒用 Date.now。 */
function createAutoRepaintGate(now: () => number = Date.now) {
  let lastAt = 0
  let lastSid: string | null = null
  return {
    /**
     * allow 判断此刻是否放行一次「切会话自动重绘」。
     *
     * 切到**不同会话**时不受上一会话的冷却影响——每个会话的残影是独立的，
     * 用户切到新会话理应当场擦一次；只有「反复切回同一会话」才走冷却。
     */
    allow(sid: string): boolean {
      const t = now()
      if (sid !== lastSid) {
        lastSid = sid
        lastAt = t
        return true
      }
      if (t - lastAt < AUTO_REPAINT_MIN_INTERVAL_MS) return false
      lastAt = t
      return true
    },
    /** 仅测试用：复位闸门状态。 */
    reset() {
      lastAt = 0
      lastSid = null
    },
  }
}

/** 生产单例：所有 TerminalView 实例共享。 */
export const autoRepaintGate = createAutoRepaintGate()
