// 会话操作 composable（#4 / P12 WS-4）：封装重命名 / 删除，供右键菜单（MachineTree）
// 与会话详情面板共用，避免两处逻辑漂移。
//   - rename：调 PATCH，成功后乐观改本地 title（snapshot 推回为权威、会再覆盖一次）。
//   - remove：调 DELETE + fleet.removeSession 乐观移除；仅 !running 可删（对齐后端 running→409）。
// 二次确认 / 弹窗交互由调用方组件持有（各自 UX 不同），composable 只做核心动作 + 错误透出。

import { useFleetStore } from '../stores/fleet'
import { useSessionStore } from '../stores/session'
import { renameSession, deleteSession, reopenSession } from '../api/session'
import { config } from '../api/config'
import type { Session } from '../wire/view'

export function useSessionActions() {
  const fleet = useFleetStore()
  const sessions = useSessionStore()

  // 重命名：PATCH 成功后乐观改 fleet 里该 session 的 title（即时反馈）。
  async function rename(session: Session, title: string): Promise<void> {
    await renameSession(session.id, title)
    const s = fleet.sessions.find((x) => x.id === session.id)
    if (s) s.title = title // 乐观更新（snapshot 推回再覆盖一次）
  }

  // 删除：DELETE 成功后从 fleet 本地移除（snapshot 推回为权威）。
  async function remove(session: Session): Promise<void> {
    await deleteSession(session.id)
    fleet.removeSession(session.id)
    sessions.forgetSession(session.id)
  }

  // 是否可删：仅已结束会话可删（在跑会话后端返 409，需先 kill）。
  function canDelete(session: Session): boolean {
    return !session.running
  }

  // 是否可恢复：已结束 + daemon 判定可恢复 + 目标机在线（daemon 才能重挂 PTY）。
  function canResume(session: Session): boolean {
    if (!session.endedAt || !session.resumable) return false
    return !!fleet.machines.find((m) => m.id === session.machineId)?.online
  }

  // 恢复：POST /reopen 成功（202）后 daemon 随后 session.started 复活 → fleet 快照切 running。
  // mock 无 relay：本地乐观复活（置 running、清 endedAt）。
  async function resume(session: Session): Promise<void> {
    if (config.mock) {
      fleet.upsertSession({ ...session, running: true, endedAt: undefined, resumable: undefined })
      return
    }
    await reopenSession(session.id)
  }

  return { rename, remove, canDelete, canResume, resume }
}
