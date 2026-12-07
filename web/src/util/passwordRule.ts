// 团队版密码规则的单一来源：激活页与「修改密码」弹框共用。按字符数计（与服务端一致），不是 UTF-16 码元数。
export const TEAM_PASSWORD_MIN = 6

export function passwordLongEnough(p: string): boolean {
  return [...p].length >= TEAM_PASSWORD_MIN
}
