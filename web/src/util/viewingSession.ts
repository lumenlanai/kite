// 「现在正在看哪个对话」：行动页选中对话时写进来，其它地方（一轮完成的提示）只读。
// 唯一来源，不依赖路由。
let current = ''
export function setViewingSession(sessionId: string): void {
  current = sessionId
}
export function viewingSession(): string {
  return current
}
