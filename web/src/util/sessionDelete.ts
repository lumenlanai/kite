// 删除/移除会话的文案分流：agent 会话结束**自动生成只读归档**（可在归档页回放），列表操作其实是
// 「移除会话记录」且会同步清掉 daemon 的原生恢复 key。旧文案把这个动作也叫「归档」，与自动归档同名，
// 让用户误以为自动归档会禁用恢复；明确叫「从列表移除」，并直说恢复能力随之清除。
// 智能体会话（不论哪一家、哪种承载）结束后 relay 都会生成可回放的归档；仅远端 shell / ssh 终端不是智能体资产，不归档。
// 判据看会话本身（承载与类别），不查智能体名单。与 useSessionLifecycle.archivable 同口径（复用本函数）。

import type { MessageKey } from '../i18n'
import type { Session } from '../wire/view'

type ArchiveSource = Pick<Session, 'vendor' | 'transport' | 'kind'>

// isArchivableSession 报告该会话是否有可回放归档：结构化对话承载（acp）一定有；其余要求有智能体 vendor 且不是 shell / ssh。
export function isArchivableSession(session: ArchiveSource | null | undefined): boolean {
  if (!session) return false
  if (session.transport === 'acp') return true
  return !!session.vendor && session.kind !== 'shell' && session.kind !== 'ssh'
}

export interface SessionDeleteCopy {
  archivable: boolean
  titleKey: MessageKey
  descKey: MessageKey
  okKey: MessageKey
  actionKey: MessageKey // 触发按钮/菜单项标签
}

// sessionDeleteCopy 据会话选「保留只读归档的移除」还是「无归档移除」文案键；没有会话身份（vendor 空）用中性文案。
export function sessionDeleteCopy(session: ArchiveSource | null | undefined): SessionDeleteCopy {
  if (isArchivableSession(session)) {
    return {
      archivable: true,
      titleKey: 'session.archiveConfirm.title',
      descKey: 'session.archiveConfirm.desc',
      okKey: 'session.archiveConfirm.ok',
      actionKey: 'session.archiveAction',
    }
  }
  if (session && !session.vendor && session.kind !== 'shell' && session.kind !== 'ssh') {
    return {
      archivable: false,
      titleKey: 'session.remove.neutral.title',
      descKey: 'session.remove.neutral.desc',
      okKey: 'session.remove.neutral.ok',
      actionKey: 'session.remove.neutral.ok',
    }
  }
  return {
    archivable: false,
    titleKey: 'session.deleteConfirm.title',
    descKey: 'session.deleteConfirm.desc',
    okKey: 'session.deleteConfirm.ok',
    actionKey: 'session.deleteConfirm.ok', // '移除'（与确认按钮一致；session.delete='删除' 保留给其它泛用处）
  }
}
