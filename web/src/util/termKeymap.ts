// 会话终端的快捷键表。
//
// 起因：用户在 opencode 会话里按 Ctrl+C 想复制，结果把会话打断了。原因不在 opencode——
// claude / codex / opencode 这类 TUI 都开着鼠标跟踪，**普通拖拽被当成鼠标事件发给 TUI、
// 不形成网页选区**，于是「有选区才复制」这条规则永远不成立，每一次 Ctrl+C 都落到中断那条路。
//
// 这里把散在事件处理器里的判断收成一张表，理由有两个：
//   1. 表能被逐条断言，「四种会话表现一致」才成为一件可验证的事，而不是读代码读出来的印象；
//   2. 新增一个键时只改表，不必再在 200 行的键盘处理里找位置。
//
// 默认表（Codex 自管选区时 Ctrl+C 交回 TUI；裸 shell 的 Shift+Enter 维持原生提交）：
//
//	Ctrl+C        有选区 → 复制；没选区 → **先提醒一次**，1.5 秒内再按才真的打断
//	Ctrl+Shift+C  永远只复制，绝不打断（没选区就什么也不做）
//	Ctrl+V        交给浏览器的粘贴事件（图片走上传、文本走终端粘贴）
//	Ctrl+Shift+V  同上
//	Shift+Enter   插入换行（裸 shell 除外）
//	其余          原样交给终端
//
// 「先提醒一次」是用户决定的取舍：打断能力一次都不能少，但也不该被一次复制的手势顺手触发。

// Codex owned-screen 的选区由 TUI 持有，网页无法查询；此时 Ctrl+C 必须交回原生处理。
export type TermKeyIntent =
  /** 原生 TUI 持有选区，由它判断复制或中断。 */
  | 'nativeCopyOrInterrupt'
  /** 有选区：写剪贴板，不发任何字节。 */
  | 'copy'
  /** 只复制语义但没有选区：什么都不做——尤其**不许**变成打断。 */
  | 'copyNoop'
  /** 送出打断字节。 */
  | 'interrupt'
  /** 先提醒「再按一次才会打断」，本次不送字节。 */
  | 'armInterrupt'
  /** 交给浏览器的粘贴事件处理。 */
  | 'paste'
  /** 发一个换行（不是提交）。 */
  | 'softNewline'
  /** 原样交给终端。 */
  | 'passthrough'

export interface TermKeyInput {
  key: string
  ctrlKey: boolean
  shiftKey: boolean
  altKey: boolean
  metaKey: boolean
  /** 终端里当前是否有选中的文本（xterm 的选区；按住 Shift 拖拽可以在鼠标跟踪态下选中）。 */
  hasSelection: boolean
  /** 已核实的原生选区模式；网页没有 xterm 选区不等于 TUI 没有选区。 */
  nativeSelection?: boolean
  /** 上一次 Ctrl+C 提醒是否仍在有效期内。 */
  interruptArmed: boolean
  /** 会话类型：裸 shell 的 Shift+Enter 维持原生提交。 */
  sessionKind?: string
  /** 中文输入法组合中（组合确认的 Enter 不算 Shift+Enter）。 */
  composing?: boolean
}

/** 提醒的有效期：过了就当没提醒过，下一次 Ctrl+C 重新从提醒开始。 */
export const INTERRUPT_ARM_WINDOW_MS = 1500

function isKey(input: TermKeyInput, letter: string): boolean {
  return input.key === letter.toLowerCase() || input.key === letter.toUpperCase()
}

export function decideTermKey(input: TermKeyInput): TermKeyIntent {
  const plainCtrl = input.ctrlKey && !input.shiftKey && !input.altKey && !input.metaKey
  const ctrlShift = input.ctrlKey && input.shiftKey && !input.altKey && !input.metaKey

  if (plainCtrl && isKey(input, 'c')) {
    if (input.hasSelection) return 'copy'
    if (input.nativeSelection) return 'nativeCopyOrInterrupt'
    return input.interruptArmed ? 'interrupt' : 'armInterrupt'
  }
  if (ctrlShift && isKey(input, 'c')) {
    return input.hasSelection ? 'copy' : 'copyNoop'
  }
  if ((plainCtrl || ctrlShift) && isKey(input, 'v')) {
    return 'paste'
  }
  if (input.key === 'Enter' && input.shiftKey && !input.composing && input.sessionKind !== 'shell') {
    return 'softNewline'
  }
  return 'passthrough'
}

/** 这次按键是否应该清掉「再按一次就打断」的提醒——除了 Ctrl+C 本身，任何输入都算改变了主意。 */
export function shouldDisarmInterrupt(input: TermKeyInput): boolean {
  const plainCtrl = input.ctrlKey && !input.shiftKey && !input.altKey && !input.metaKey
  return !(plainCtrl && isKey(input, 'c'))
}
