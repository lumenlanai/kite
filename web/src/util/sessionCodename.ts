import type { Session } from '../wire/view'

type UpgradeSource = Pick<Session, 'tui' | 'kind' | 'endedAt' | 'task' | 'action'>

/** 这段对话所在的轻量行动编号（没有代号的行动里的主对话）；不是则返回空串。 */
export function lightActionId(s: Pick<Session, 'task' | 'action'>): string {
  const a = s.action
  if (a) return a.kind === 'light' && a.role === 'main' ? a.id : ''
  const t = s.task
  return t && !t.codename?.trim() && t.role === 'main' ? t.id : ''
}

/**
 * 这段对话所在的行动是不是别的账号发起的（relay 按观看账号现算，缺省 = 本人的）：会话在你的电脑上看得见，
 * 行动归发起人，只有发起人能做的事（升级为代号行动、结束……）对你一律不给入口，免得点了才失败。
 */
export function isForeignSession(s: Pick<Session, 'task'>): boolean {
  return s.task?.foreign === true
}

/**
 * 能不能「升级为代号行动」：交互会话（不是 shell 终端），属于一条还没有代号的轻量行动，且行动是本人发起的。
 * 已结束但没删的也能升级（Q7）。还没有行动归属的老会话沿用起代号的口径：只有还在运行的才行。
 * 行动页头与会话侧栏共用这一个判断。
 */
export function canUpgrade(s: UpgradeSource): boolean {
  if (!s.tui || s.kind === 'shell' || isForeignSession(s)) return false
  if (lightActionId(s)) return true
  return !s.action && !s.task && !s.endedAt
}
