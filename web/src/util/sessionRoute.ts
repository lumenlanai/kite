// 会话在控制台里的地址（会话并进行动）：每个会话都是行动列表里的一行，
// /actions?session=<编号> 落到它所属行动的「对话」页并选中它。旧的 /session 只是一跳重定向（router/legacyRedirects.ts）。
export function sessionPath(id?: string | null): string {
  return id ? `/actions?session=${encodeURIComponent(id)}` : '/actions'
}
