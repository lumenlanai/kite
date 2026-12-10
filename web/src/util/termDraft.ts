// 草稿层投递纯函数：字节序列构造 / 卫生校验 / vendor 判定 / 特殊键表 / 文件读 base64。
// 全抽成纯函数（不依赖 Vue / DOM 状态），草稿输入类组件调、单测精确覆盖（AC-10/11/12/13）。
// 填入的正文只表达「按粘贴送进去」这个意图（paste）：加不加粘贴标记由后台按终端此刻的状态和这一家的登记决定，网页不判断是哪一家。
// 原生填入继续复用 term.input；完整消息由调用方传入的持久送达接口处理，
// 浏览器不拆分正文与回车，不以网络两帧之间的停顿代替本机提交。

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
  send: (data: string, opts?: { paste?: boolean }) => unknown,
  text: string,
  withEnter: boolean,
  deliver?: (text: string) => Promise<unknown>,
): Promise<void> {
  if (withEnter && text) {
    if (!deliver) throw new Error('input_not_sent')
    await deliver(text)
    return
  }
  if (text) {
    if (send(text, { paste: true }) === false) throw new Error('input_not_sent')
  } else if (withEnter && send(KEY_BYTES.enter) === false) {
    throw new Error('input_not_sent')
  }
}
