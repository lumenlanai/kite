const BRACKETED_PASTE_START = '\x1b[200~'
const BRACKETED_PASTE_END = '\x1b[201~'

// 浏览器剪贴板的行尾取决于来源与平台，可能是 LF，也可能是 CRLF。终端输入不能把 CRLF 的两个
// code point 各当一次 Enter：xterm 自带 paste 路径会先把 CRLF/LF 都收敛为单个 CR，再交给 PTY。
// TerminalView 为图片粘贴在 capture 阶段接管了文本路径，因此必须在这条自定义边界履行同一合同。
//
// 只规范“一个逻辑换行的编码”，不压缩连续换行：两个 CRLF 会得到两个 CR，真实空行完整保留。
function normalizeTerminalPasteLineEndings(text: string): string {
  return text.replace(/\r?\n/g, '\r')
}

export function prepareBracketedTerminalPaste(text: string): string {
  return `${BRACKETED_PASTE_START}${normalizeTerminalPasteLineEndings(text)}${BRACKETED_PASTE_END}`
}
