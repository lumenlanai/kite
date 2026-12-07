// 草稿层投递纯函数：字节序列构造 / 卫生校验 / vendor 判定 / 特殊键表 / 文件读 base64。
// 全抽成纯函数（不依赖 Vue / DOM 状态），草稿输入类组件调、单测精确覆盖（AC-10/11/12/13）。
// 原生填入继续复用 term.input；完整消息由调用方传入的持久送达接口处理，
// 浏览器不拆分正文与回车，不以网络两帧之间的停顿代替本机提交。

// bracketed paste 包裹（复用 TerminalView 同款序列；受支持的 agent TUI 默认开 bracketed
// paste mode）：把整段多行文本当一次「粘贴」插入终端输入行，TUI 不会逐行把 \n 当回车提交。
const BP_START = '\x1b[200~'
const BP_END = '\x1b[201~'

// 哪些 vendor 开 bracketed paste（allowlist，默认三家 + shell 全开）。不在表内 / 未来新 vendor → 回退逐行 \n，
// 不盲发 bracketed 包裹（防某 vendor 关 bracketed paste 致多行被逐行当回车误提交，RK8）。
const BRACKETED_PASTE_VENDORS = new Set(['claude-code', 'codex', 'opencode', 'kimi', 'shell'])
// 结构化对话承载（acp）没有交互式 TUI，不存在「往输入行里粘贴」这回事：看承载，不看是哪一家。
function vendorSupportsBracketedPaste(vendor: string | undefined, transport?: string): boolean {
  if (transport === 'acp') return false
  // vendor 缺省（旧 relay 未下发 / 刚重连）默认按支持处理：三家现行全开，缺省走主路不降级。
  return !vendor || BRACKETED_PASTE_VENDORS.has(vendor)
}

// 构造文本投递字节：默认 bracketed paste 包裹；vendor 关时回退裸文本（\n 由 TUI 当插入换行、不提交）。
// 空串返回空串（调用方据此跳过发帧）。
function buildTextBytes(text: string, vendor: string | undefined, transport?: string): string {
  if (!text) return ''
  return vendorSupportsBracketedPaste(vendor, transport) ? `${BP_START}${text}${BP_END}` : text
}

// 特殊键裸字节表（点即发，操控活 TUI 原生菜单 / 中断 / 补全 / 历史）。enter=\r 是「提交」字节，
// 仅「填入并发送」追发；其余键由特殊键条直注（不进草稿正文）。
const KEY_BYTES = {
  esc: '\x1b',
  tab: '\t',
  shiftTab: '\x1b[Z',
  ctrlC: '\x03',
  up: '\x1b[A',
  down: '\x1b[B',
  right: '\x1b[C',
  left: '\x1b[D',
  enter: '\r',
  backspace: '\x7f', // DEL：xterm 默认 Backspace 字节，三家 TUI 输入框据此删光标前一字符
} as const
export type SpecialKey = keyof typeof KEY_BYTES

// Sending a complete message is one daemon transaction. Native fill-only input
// still uses term.input; no browser timer or second Enter frame remains.
export async function deliverTextThenEnter(
  send: (data: string) => unknown,
  text: string,
  vendor: string | undefined,
  withEnter: boolean,
  deliver?: (text: string) => Promise<unknown>,
  transport?: string,
): Promise<void> {
  if (withEnter && text) {
    if (!deliver) throw new Error('input_not_sent')
    await deliver(text)
    return
  }
  if (text) {
    const bytes = text.includes('\n') || vendor === 'codex' || vendor === 'claude-code'
      ? buildTextBytes(text, vendor, transport) : text
    if (send(bytes) === false) throw new Error('input_not_sent')
  } else if (withEnter && send(KEY_BYTES.enter) === false) {
    throw new Error('input_not_sent')
  }
}
