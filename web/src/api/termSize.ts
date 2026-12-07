// 最近一次 xterm 真实 fit 出的终端尺寸缓存（[残影修·出生即对宽度]）。
//
// 用途：起会话（session.start / shell.open）时把这个尺寸随命令发给 daemon，让远端 PTY **出生即** web 渲染
// 宽度，免去「daemon 80×24 兜底 → TerminalView 挂载后 term.resize 校正真实宽度」这一必然发生的初始宽度跳变
// ——正是它在输入行有长文本时触发 agent(readline/ink) 重排、把同句尾段残影再画一遍、经快照累积（真机「输入栏
// 标题重复累计」根因）。
//
// 纯前端内存单例、非响应式：只在起会话那一刻读一次快照值，无需 Vue 响应式。首个会话（尚无任何终端 fit 过）读到
// null → 起会话不带尺寸 → daemon 回落 80×24（与旧行为一致，向后兼容），随后 term.resize 仍会校正。TerminalView
// 每次真实 fit 落定即更新此值，故除「本次会话生命周期内第一个曾经打开过的终端」外，后续起会话都能拿到贴近真实的
// 尺寸。跨会话的容器尺寸通常一致（同一栅格格子），故缓存值≈真实值、跳变幅度→0。

let lastCols = 0
let lastRows = 0

/** TerminalView 每次按真实容器尺寸 fit 落定后调用，记录当前终端列/行。 */
export function setLastTerminalSize(cols: number, rows: number): void {
  if (cols > 0 && rows > 0) {
    lastCols = cols
    lastRows = rows
  }
}

/** 起会话时读取缓存尺寸；从未 fit 过任何终端时回 null（→ 起会话不带尺寸、daemon 回落 80×24）。 */
export function getLastTerminalSize(): { cols: number; rows: number } | null {
  if (lastCols > 0 && lastRows > 0) return { cols: lastCols, rows: lastRows }
  return null
}
