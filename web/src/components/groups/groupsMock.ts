// 群组预览的假数据：不接后端，只为让信息架构能点。字段名与设计稿 §3 的 wire 字段保持一致（camelCase）。
// i18n-allow-block: 预览假数据（群名、发言内容）是演示内容，不是界面文案
export type GroupTopicState = 'discussing' | 'paused' | 'ending' | 'ended'
export type PauseReason = '' | 'owner' | 'budget' | 'rounds'
export type MemberState = 'thinking' | 'queued' | 'read' | 'skipped' | 'paused' | 'joining' | 'joinFailed'

export interface GroupMember {
  memberId: string
  sessionId: string
  name: string
  machine: string
  agent: string
  /** 智能体种类：头像取它自己的标识（与会话页同一份登记）。 */
  vendor: string
  state: MemberState
  offline?: boolean
  /** 拉人进群时写的角色与要求（入群包里带给它）。 */
  role?: string
  /** 群主允许它拉人（每次仍要群主确认）。 */
  canInvite?: boolean
}

export interface GroupMessage {
  seq: number
  kind: 'say' | 'skip' | 'system' | 'minutes'
  from: string // memberId，或 'owner'
  /** kind=minutes：纪要文档卡（话题、摘要几行、纪要文件路径与版本）。 */
  minutes?: { topic: string; summary: string[]; path: string; version: number; body?: { conclusion: string[]; disagreement: string[]; open: string[] } }
  text: string
  mentions?: string[]
  toAll?: boolean
  truncatedFile?: string
  at: string
}

export interface GroupFile { path: string; version: number; by: string; at: string }

export interface GroupTopic {
  topicId: string
  title: string
  state: GroupTopicState
  pauseReason: PauseReason
  round: number
  maxRounds: number
  usedUsd: number
  budgetUsd: number
  usageComplete: boolean
}

export interface GroupSummary {
  groupId: string
  name: string
  members: GroupMember[]
  topic: GroupTopic | null
  lastText: string
  lastAt: string
  /** 左栏卡片的时间（ISO），与会话、终端同一套排序与显示。 */
  latest: string
  /** 群的目的：新成员入群包的第一行。 */
  purpose: string
  /** 你还没看的新发言条数（左栏卡片上显示）。 */
  unread?: number
  maxChars: number
  files: GroupFile[]
  pastTopics: { title: string; endedAt: string; minutes: string }[]
  messages: GroupMessage[]
  /** 最近一次纪要的摘要（3–5 行）：左栏卡片副行与群页纪要卡都用它。 */
  minutesSummary?: string[]
}

const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()

const M = {
  fable: { memberId: 'gm_fable', sessionId: 's_fable', name: 'Fable 5.2', machine: 'PC-A', agent: 'Claude Code', vendor: 'claude-code' },
  codex: { memberId: 'gm_codex', sessionId: 's_codex', name: 'codex astra', machine: 'PC-B', agent: 'Codex', vendor: 'codex' },
  agy: { memberId: 'gm_agy', sessionId: 's_agy', name: 'Antigravity', machine: 'PC-D', agent: 'Antigravity', vendor: 'antigravity' },
  opus: { memberId: 'gm_opus', sessionId: 's_opus', name: 'DeepSeek V4', machine: 'PC-C', agent: 'DeepSeek', vendor: 'deepseek-harness' },
}

export const candidateSessions = [
  { sessionId: 's_fable', title: 'Fable 5.2', machine: 'PC-A', agent: 'Claude Code', vendor: 'claude-code', busy: false, offline: false },
  { sessionId: 's_codex', title: 'codex astra', machine: 'PC-B', agent: 'Codex', vendor: 'codex', busy: true, offline: false },
  { sessionId: 's_agy', title: 'Antigravity', machine: 'PC-D', agent: 'Antigravity', vendor: 'antigravity', busy: false, offline: false },
  { sessionId: 's_opus', title: 'DeepSeek V4', machine: 'PC-C', agent: 'DeepSeek', vendor: 'deepseek-harness', busy: false, offline: false },
  { sessionId: 's_oc', title: 'opencode · 整理笔记', machine: 'PC-A', agent: 'OpenCode', vendor: 'opencode', busy: false, offline: true },
  { sessionId: 's_login', title: 'Login page fix', machine: 'PC-B', agent: 'Gemini CLI', vendor: 'gemini-cli', busy: true, offline: false },
]

export const candidateProjects = ['人生牌局', '云鸢核心库 kite', '官网改版']

const prdMessages: GroupMessage[] = [
  { seq: 1, kind: 'system', from: 'owner', text: 'topicStart', at: '09:02' },
  { seq: 2, kind: 'system', from: 'owner', text: 'rounds', at: '09:02' },
  { seq: 3, kind: 'say', from: 'owner', toAll: true, text: 'PRD 在群文件 PRD-v1.0.md。一句话：值不值得做两周小额验证？每人先给立场和最关键的一条理由。', at: '09:02' },
  { seq: 4, kind: 'say', from: 'gm_fable', text: '有条件做。最强的一点是「每天一张牌」的仪式感能留人；最致命的是单人内容消耗太快，两周内就会重复。先验证七日留存，低于 25% 就停。', at: '09:03' },
  { seq: 5, kind: 'say', from: 'gm_codex', text: '做。d20 判定加卡组构筑的核心循环成立，我算了前 7 天的牌池，重复率 18%，够撑两周验证。数值推演写在群文件里了。', truncatedFile: '数值推演-codex.md', at: '09:04' },
  { seq: 6, kind: 'skip', from: 'gm_agy', text: '', at: '09:04' },
  { seq: 7, kind: 'say', from: 'owner', mentions: ['gm_fable'], text: '@Fable 5.2 你说的 25% 是拍的还是有依据？', at: '09:06' },
  { seq: 8, kind: 'say', from: 'gm_fable', text: '参照同类日签产品公开的七日留存区间（20–30%），取中位。拿不到我们自己的数据前，这是能用的最保守线。', at: '09:06' },
  { seq: 9, kind: 'say', from: 'owner', toAll: true, text: '那就按七日留存 25% 作为判定线。还有谁反对？', at: '09:07' },
  { seq: 10, kind: 'system', from: 'gm_codex', text: 'inviteAsk', at: '09:08' },
]

export const groups: GroupSummary[] = [
  {
    groupId: 'grp_prd',
    name: '人生牌局 PRD 评估',
    members: [
      { ...M.fable, state: 'read' },
      { ...M.codex, state: 'thinking' },
      { ...M.agy, state: 'queued', offline: true, role: '扮演挑刺的投资人，只认数据' },
    ],
    topic: { topicId: 'gt_1', title: '值不值得做两周小额验证', state: 'discussing', pauseReason: '', round: 2, maxRounds: 5, usedUsd: 0.84, budgetUsd: 5, usageComplete: true },
    lastText: '那就按七日留存 25% 作为判定线。还有谁反对？',
    lastAt: '09:07',
    latest: ago(6),
    purpose: '决定人生牌局要不要投入两周做小额验证',
    unread: 2,
    maxChars: 200,
    files: [
      { path: 'PRD-v1.0.md', version: 1, by: '你', at: '09:01' },
      { path: '数值推演-codex.md', version: 2, by: 'codex astra', at: '09:05' },
      { path: '留存参考.md', version: 1, by: 'Fable 5.2', at: '09:06' },
    ],
    pastTopics: [],
    messages: prdMessages,
  },
  {
    groupId: 'grp_arch',
    name: '插件化拆分',
    members: [
      { ...M.opus, state: 'paused' },
      { ...M.codex, state: 'paused' },
      { memberId: 'gm_gem', sessionId: 's_gem', name: 'Gemini 审稿', machine: 'PC-B', agent: 'Gemini CLI', vendor: 'gemini-cli', state: 'joinFailed', role: '只看接口兼容性' },
    ],
    topic: { topicId: 'gt_2', title: '插件边界放在哪一层', state: 'paused', pauseReason: 'budget', round: 4, maxRounds: 6, usedUsd: 3.0, budgetUsd: 3, usageComplete: true },
    lastText: '本话题用量到了上限，已自动暂停',
    lastAt: '昨天',
    latest: ago(26 * 60),
    purpose: '把核心库拆成插件之前，先定边界',
    maxChars: 200,
    files: [{ path: '边界草图.md', version: 3, by: 'DeepSeek V4', at: '昨天' }],
    pastTopics: [],
    messages: [
      { seq: 1, kind: 'system', from: 'owner', text: 'topicStart', at: '昨天' },
      { seq: 2, kind: 'say', from: 'gm_opus', text: '边界放在 relay 的工具注册层：插件只登记工具和页面，不碰投递。', at: '昨天' },
      { seq: 3, kind: 'say', from: 'gm_codex', text: '同意一半。页面可以插，但数据表必须走核心迁移号段，否则换钉时对不上。', at: '昨天' },
      { seq: 4, kind: 'system', from: 'owner', text: 'pausedBudget', at: '昨天' },
    ],
  },
  {
    groupId: 'grp_name',
    name: '新品起名',
    members: [
      { ...M.fable, state: 'read' },
      { ...M.agy, state: 'read' },
    ],
    topic: { topicId: 'gt_3', title: '三个候选名挑一个', state: 'ended', pauseReason: '', round: 3, maxRounds: 3, usedUsd: 0.41, budgetUsd: 2, usageComplete: false },
    lastText: '纪要已存进群文件',
    lastAt: '12月9日',
    latest: ago(50 * 60),
    purpose: '给新品挑一个名字',
    maxChars: 200,
    files: [{ path: '纪要/三个候选名挑一个.md', version: 1, by: 'Fable 5.2', at: '12月9日' }],
    pastTopics: [{ title: '三个候选名挑一个', endedAt: '12月9日', minutes: '纪要/三个候选名挑一个.md' }],
    messages: [
      { seq: 1, kind: 'system', from: 'owner', text: 'topicStart', at: '12月9日' },
      { seq: 2, kind: 'say', from: 'gm_fable', text: '选「灯塔」：好记、不和现有产品撞名。', at: '12月9日' },
      { seq: 3, kind: 'say', from: 'gm_agy', text: '更倾向「引航」，「灯塔」在应用商店已有十几个同名。', at: '12月9日' },
      { seq: 4, kind: 'say', from: 'gm_fable', text: '同名问题成立。那就「引航」，域名和商标我去查。', at: '12月9日' },
      { seq: 5, kind: 'minutes', from: 'gm_fable', text: '', at: '12月9日', minutes: { topic: '三个候选名挑一个', summary: ['结论：用「引航」', '分歧：「灯塔」更好记，但商店里同名太多', '待定：域名与商标还要查'], path: '纪要/三个候选名挑一个.md', version: 1, body: { conclusion: ['新品名用「引航」', '「灯塔」在应用商店已有十几个同名，放弃'], disagreement: ['Fable 认为「灯塔」更好记；Antigravity 认为同名太多会被淹没，最后采纳后者'], open: ['域名与商标是否可注册，由 Fable 去查'] } } },
    ],
    minutesSummary: ['结论：用「引航」', '分歧：「灯塔」更好记，但商店里同名太多', '待定：域名与商标还要查'],
  },
]

export const minutesSample = {
  conclusion: ['够做两周小额验证，不够开发，也不够融资', '判定线：七日留存 25%，低于就停'],
  disagreement: ['codex 认为牌池重复率 18% 能撑两周；Fable 认为单人内容两周内必然重复'],
  open: ['验证期的获客渠道与预算还没定'],
}
// i18n-allow-block-end

// 行动卡片的「达成进度」（预览用假数）：按行动编号算一个稳定的 已达成 / 共几条。
export function actionProgressMock(key: string): { met: number; total: number } {
  let h = 0
  for (const c of key) h = (h * 31 + c.charCodeAt(0)) >>> 0
  const total = 3 + (h % 5)
  return { met: h % (total + 1), total }
}
