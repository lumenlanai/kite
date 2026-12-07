// 删除/移除会话的文案分流：agent 会话结束**自动生成只读归档**（可在归档页回放），列表操作其实是
// 「移除会话记录」且会同步清掉 daemon 的原生恢复 key。旧文案把这个动作也叫「归档」，与自动归档同名，
// 让用户误以为自动归档会禁用恢复；明确叫「从列表移除」，并直说恢复能力随之清除。
// 归档放开全 TUI vendor（daemon 端 codex 走原生 rollout、opencode/qoder/copilot/trae
// 走 termstream 兜底）——故所有 agent vendor 均可归档回放；仅 shell（远端原生终端，非 agent 资产）不归档。
// 判据与 useSessionLifecycle.archivable 同口径（复用本函数）。

import type { MessageKey } from '../i18n'

// ARCHIVABLE_VENDORS 是有可回放归档的 agent vendor 白名单（与 daemon 归档能力对齐）。
// 用白名单而非「非 shell」：避免未知/空 vendor 误标可归档。trae 随接入一并纳入。
const ARCHIVABLE_VENDORS: ReadonlySet<string> = new Set([
  'claude-code',
  'codex',
  'opencode',
  'qoder',
  'copilot',
  'trae',
  'kimi',
  'codebuddy',
])

// isArchivableVendor 报告该 vendor 的会话是否有可回放归档（全 agent TUI vendor；shell 不归档）。
// 结构化对话承载（acp）的会话同样有对话记录可回放：看承载，不看是哪一家。
export function isArchivableVendor(vendor: string | undefined, transport?: string): boolean {
  return transport === 'acp' || (!!vendor && ARCHIVABLE_VENDORS.has(vendor))
}

export interface SessionDeleteCopy {
  archivable: boolean
  titleKey: MessageKey
  descKey: MessageKey
  okKey: MessageKey
  actionKey: MessageKey // 触发按钮/菜单项标签
}

// sessionDeleteCopy 据会话 vendor 选「保留只读归档的移除」还是「无归档移除」文案键。
export function sessionDeleteCopy(vendor: string | undefined, transport?: string): SessionDeleteCopy {
  if (isArchivableVendor(vendor, transport)) {
    return {
      archivable: true,
      titleKey: 'session.archiveConfirm.title',
      descKey: 'session.archiveConfirm.desc',
      okKey: 'session.archiveConfirm.ok',
      actionKey: 'session.archiveAction',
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
