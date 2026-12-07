// 结束会话时的复盘提示（缺复盘 / 复盘不完整）与「强制结束」。只说用户看得见的事实。

/** 行动档案里复盘文件的路径（与服务端约定一致）。 */
export const RETRO_DOC_PATH = '报告/复盘.md'
/** 服务端回报的节标题固定是中文，这里按标题对应到各语言的名字（键见下面的 retro.section.*）。 */
export const RETRO_SECTION_KEY = {
  目标对照: 'tasks.end.retro.section.goal',
  花费: 'tasks.end.retro.section.cost',
  失效模式: 'tasks.end.retro.section.failure',
  做得好与不好: 'tasks.end.retro.section.review',
  派活策略评估: 'tasks.end.retro.section.dispatch',
  改进项: 'tasks.end.retro.section.improve',
} as const satisfies Record<string, `tasks.end.retro.section.${string}`>
export const endRetroZh = {
  'tasks.end.retro.section.goal': '目标对照',
  'tasks.end.retro.section.cost': '花费',
  'tasks.end.retro.section.failure': '失效模式',
  'tasks.end.retro.section.review': '做得好与不好',
  'tasks.end.retro.section.dispatch': '派活策略评估',
  'tasks.end.retro.section.improve': '改进项',
  'tasks.end.force': '强制结束',
  'tasks.end.forceTitle': '强制结束这个会话？',
  'tasks.end.forceMessage': '没完成的条件和复盘检查都会跳过，直接结束。',
  'tasks.end.forceLine1': '会话记录、档案和已写的文件都会保留',
  'tasks.end.forceLine2': '结束记录里会写明这是你选择的强制结束',
  'tasks.end.forceConfirm': '强制结束',
  'tasks.end.forceCancel': '再想想',
} as const

export const endRetroEn = {
  'tasks.end.retro.section.goal': 'Goal check',
  'tasks.end.retro.section.cost': 'Cost',
  'tasks.end.retro.section.failure': 'Failure modes',
  'tasks.end.retro.section.review': 'What went well and badly',
  'tasks.end.retro.section.dispatch': 'Dispatch review',
  'tasks.end.retro.section.improve': 'Improvements',
  'tasks.end.force': 'Force end',
  'tasks.end.forceTitle': 'Force end this session?',
  'tasks.end.forceMessage': 'Unfinished criteria and the retrospective check are skipped, and the session ends now.',
  'tasks.end.forceLine1': 'The session record, dossier and written files are kept',
  'tasks.end.forceLine2': 'The end record will note that you chose to force end',
  'tasks.end.forceConfirm': 'Force end',
  'tasks.end.forceCancel': 'Not yet',
} as const
