// 键位字形集 SSOT（[fix·移动键条 emoji→SVG]）：把跨平台渲染不稳的 Unicode 符号字形
// （↑↓←→ ⏎ ⌫ ⇧，各端时而 emoji 时而豆腐块时而忽大忽小）换成一套内联 SVG path，语义清晰、各端一致。
// 与 icons/FolderIcon、FileIcon 同 currentColor 契约；path 均在 24×24 viewBox、细线（stroke 1.7）描边。
// 发送字节与显示字形解耦（bytes 走 util/termDraft KEY_BYTES），此处只管「长什么样」。

export type KeyGlyphName = 'arrowUp' | 'arrowDown' | 'arrowLeft' | 'arrowRight' | 'enter' | 'backspace' | 'shift'

export const KEY_GLYPH_PATHS: Record<KeyGlyphName, string> = {
  // 方向键：直杆 + 箭头（Feather 风）。
  arrowUp: 'M12 20V4M6 10l6-6 6 6',
  arrowDown: 'M12 4v16M6 14l6 6 6-6',
  arrowLeft: 'M20 12H4M10 6l-6 6 6 6',
  arrowRight: 'M4 12h16M14 6l6 6-6 6',
  // Enter / Return：回车折线（从右上竖下、折向左、落在返回线上，带左下箭头）。
  enter: 'M9 10l-5 5 5 5M20 4v7a4 4 0 0 1-4 4H4',
  // Backspace：向左的尖角键身 + 内嵌 ✕（删除左侧字符）。
  backspace: 'M20 5H10L4 12l6 7h10a1 1 0 0 0 1-1V6a1 1 0 0 0-1-1zM16.5 9.5l-4 5M12.5 9.5l4 5',
  // Shift：空心上箭头（⇧，切模式/自动放行的 ⇧Tab 用）。
  shift: 'M12 3.5L19 11h-3.5v6.5h-7V11H5z',
}
