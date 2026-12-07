// 会话卡片上「草稿」小标的判定：这个会话里有一个还在的对话、输入框里留着没发出的话，而且它不是现在打开的那一个。
// 对话行上的小标同一条规则（只看自己这一行）。
export function hasOtherDraft(sessions: readonly { id: string; running: boolean }[], openId: string, has: (sessionId: string) => boolean): boolean {
  return sessions.some((s) => s.running && s.id !== openId && has(s.id))
}
