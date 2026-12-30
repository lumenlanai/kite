// 行动代号的 mock（只在 dev 的 mock 分支被调用）：四条示例——牵线（进行中）、星河（没人主持）、夜航（先存下）、归档（已结束）。
// 数据都放在内存里，启动 / 继续 / 换主持 / 删除会真的改状态，视觉门和自测都能走完整条路。
// i18n-allow-block: 只在 dev 的 mock 分支存在，生产构建会摇掉；示例数据本来就是中文
import type {
  ActionDependencies, ActionDependency, DependencyReason, DependsOn,
  ActionDoc, ActionHead, ActionLane, BindingView, ActionLogEntry, ActionRef, ActionState, ActionTodo, CodenameCheck, DocSlice, DossierView, DossierOp, RenameResult, StartPlan, StartRequest, StartResult,
} from './actionDossier'
import { TaskApiError } from './tasks'
import type { StorageFile, StorageFilePage, StorageFolder } from './storageTypes'
import type { ActionCriterion, BoundCriterion } from './actionDossier'
import type { DossierUsage } from '../wire/events'
import { overviewSeed, GOAL_QX_EN } from './actionOverviewMock'
import wireFixture from './__contract__/dossier-bound.json'
import { config } from './config'
import { buildMockEffortOptions, buildMockModelOptions } from './modelOptionsMock'
import { locale } from '../i18n'
import { projectsHook } from '@lumenlanai/kite-web/hooks'
import { useFleetStore } from '../stores/fleet'
import type { Session } from '../wire/view'

const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
const delay = () => new Promise((r) => setTimeout(r, 60))

interface MockAction {
  revisions?: Record<string, number>
  head: ActionHead
  refs: ActionRef[]
  lanes: ActionLane[]
  todos: ActionTodo[]
  log: ActionLogEntry[]
  docs: (ActionDoc & { content: string })[]
  /** 同一路径的旧版本：不进文件列表，只在版本列表、按版本读和下载时出现（和真服务端一样）。 */
  history?: (ActionDoc & { content: string })[]
  /** 放进回收站的文件：不进文件列表，恢复后回到 docs（存储页的删除 / 恢复走这里）。 */
  trashed?: (ActionDoc & { content: string; trashedAt: string })[]
  criteria?: ActionCriterion[]
}

// 与 actionDocAt 同一条：计划.md 是按名册当下生成的那一份（只有第 1 版、库里没有行），库里早先存在 计划.md 下的手写原件叫「旧版计划.md」。
const PLAN_PATH = '计划.md'
const LEGACY_PLAN_PATH = '旧版计划.md'
function generatedPlan(a: MockAction): ActionDoc & { content: string } {
  const content = ['# 计划', '', ...a.lanes.map((l) => `- ${l.laneKey} · ${l.title}`)].join('\n') + '\n'
  return { taskId: a.head.id, path: PLAN_PATH, version: 1, kind: 'other', sha256: 'generated', size: new TextEncoder().encode(content).length, writerKind: 'generated', createdAt: a.head.updatedAt, content }
}
const allVersions = (a: MockAction, path: string) => {
  if (path === PLAN_PATH) return [generatedPlan(a)]
  const stored = path === LEGACY_PLAN_PATH ? PLAN_PATH : path
  return [...a.docs, ...(a.history ?? [])].filter((d) => d.path === stored).map((d) => ({ ...d, path })).sort((x, y) => y.version - x.version)
}

// ?mockFiles=many（仅 dev）：给「牵线」多造 140 个文件，文件页滚到底按页取；?mockFiles=many-fail 让第一次取下一页失败、点「重试」后成功。
const FILES_MODE = import.meta.env.DEV ? new URLSearchParams(location.search).get('mockFiles') ?? '' : ''
const EVIDENCE = import.meta.env.DEV && new URLSearchParams(location.search).get('evidence') === '1'
const doc = (taskId: string, path: string, content: string, opts: { final?: number; version?: number; kind?: string } = {}): ActionDoc & { content: string } => ({
  taskId, path, version: opts.version ?? 1, kind: opts.kind ?? 'other', sha256: 'x', size: new TextEncoder().encode(content).length, writerKind: 'session',
  createdAt: ago(500), finalizedAt: opts.final != null ? ago(opts.final) : undefined, content,
})

// 很多文件的重度行动（?mockFiles=many）
const manyDocs = (taskId: string) => Array.from({ length: 140 }, (_, i) =>
  doc(taskId, `报告/批次-${String(Math.floor(i / 10) + 1).padStart(2, '0')}/总结-${String(i + 1).padStart(3, '0')}.md`, `# 总结 ${i + 1}\n\n第 ${i + 1} 份演示文件。\n`, { kind: 'report' }))

const GOAL_QX = `# 牵线

一个小团队把自己网页应用的新版发出去：新手引导、设置迁移、说明文档和上线检查，都在这一个行动里做完。

## 要做到

- 新用户第一次登录，就能看到引导并完成基本设置。
- 老用户升级后，设置一项不丢，不用重新登录。
- 每个新功能都有使用说明，写完经过审阅。
- 上线前的检查全部通过，出问题能一键退回。

## 不做

- 付费套餐的改版不在这里。
`

const ovLang = (): 'zh' | 'en' => (locale.value === 'en' ? 'en' : 'zh')
// 示例数据按界面语言取一套：中文取前者、英文取后者（不依赖 ?ov=）。
const T = (zh: string, en: string) => (ovLang() === 'en' ? en : zh)
// 成员报告所在的目录：英文界面的示例数据用英文目录名。
const REPORT_DIR = T('报告', 'Reports')
// 概览示例（?ov=）：只换「牵线」的待办与达成条件；不带 ?ov= 时和原来一样。
const ov = config.overviewMock.scene ? overviewSeed(config.overviewMock.scene, ovLang()) : null
// ?ov=office：办公室场景示例——牵线里有十位在岗成员（各种状态）、已下班的人、交付与等你决定。
const README_OFFICE = config.overviewMock.scene === 'workspace-readme'
const OFFICE = !README_OFFICE && config.overviewMock.scene.startsWith('workspace')
const readmeOfficeName = T('工作台新版上线', 'Workspace release')
const readmeOfficeMembers = [
  { name: T('林岚', 'Maya'), title: T('更新新手引导', 'Update onboarding'), agent: 'codex', status: 'running', session: { phase: 'turn_running' } },
  { name: T('许宁', 'Sam'), title: T('确认设置迁移方案', 'Confirm migration plan'), agent: 'claude', status: 'running', session: { phase: 'turn_running', phaseWaiting: true, blocked: true } },
  { name: T('顾安', 'Nora'), title: T('提交上线检查结果', 'Deliver launch checks'), agent: 'opencode', status: 'delivered', session: { phase: 'ready' } },
  { name: T('周禾', 'Alex'), title: T('运行兼容性检查', 'Run compatibility checks'), agent: 'codex', status: 'running', session: { phase: 'ready', backgroundShells: 1 } },
  { name: T('苏晴', 'Leo'), title: T('更新帮助文档', 'Update the help docs'), agent: 'claude', status: 'running', session: { phase: 'turn_running' } },
] satisfies { name: string; title: string; agent: string; status: ActionLane['status']; session: Partial<Session> }[]
const readmeMemberSessionId = (i: number) => `s_qx_readme_${i}`
const OFFICE_LANES: { key: string; title: [string, string]; state: 'working' | 'background' | 'roundDone' | 'failed' | 'starting' | 'waiting'; agent: string }[] = [
  { key: 'C', title: ['设置迁移', 'Settings migration'], state: 'working', agent: 'claude' },
  { key: 'E', title: ['说明文档', 'How-to notes'], state: 'background', agent: 'codex' },
  { key: 'F', title: ['上线检查', 'Pre-launch checks'], state: 'roundDone', agent: 'claude' },
  { key: 'G', title: ['登录提醒', 'Sign-in email'], state: 'failed', agent: 'opencode' },
  { key: 'H', title: ['导出数据', 'Data export'], state: 'starting', agent: 'claude' },
  { key: 'L', title: ['账单页', 'Billing page'], state: 'working', agent: 'gemini-cli' },
  { key: 'M', title: ['通知页', 'Notifications page'], state: 'working', agent: 'deepseek-harness' },
  { key: 'N', title: ['账号页', 'Account page'], state: 'waiting', agent: 'claude' },
]

// 视觉门夹具（sessionStorage，仅 dev / 视觉门用）：
//  kite.validation.startFailure   = JSON {machineId, machine, agent, code} → 没人主持的行动带上「上次没能启动」的事实
//  kite.validation.startExited    = machineId → 在这台电脑上点开始会得到 start_session_exited
//  kite.validation.planDelayMs    = 毫秒 → 预览请求慢回，用来截「正在核对…」
//  kite.validation.strictRunOptions = 1 → 预览像服务端一样按清单严格校验：claude 只认下面那几档与模型，其余家什么都不能选；清单外回 400
//  kite.validation.staleLaunch    = JSON {agent, model, effort} → 行动原来的启动设定（用来预填一个现在不能选的组合）
function validationFlag(key: string): string {
  try {
    return sessionStorage.getItem(`kite.validation.${key}`) ?? ''
  } catch {
    return ''
  }
}
function validationStaleLaunch(): Record<string, string> {
  const raw = validationFlag('staleLaunch')
  if (!raw) return {}
  try {
    return JSON.parse(raw) as Record<string, string>
  } catch {
    return {}
  }
}
const MOCK_CLAUDE_EFFORTS = ['low', 'medium', 'high', 'xhigh']
const MOCK_CLAUDE_MODELS = ['claude-opus-5-5', 'claude-sonnet-5-5', 'claude-haiku-5-5']
function validationStartFailure(): Partial<ActionHead> {
  if (config.startFailureMock) return { startFailure: { at: ago(3), machineId: config.startFailureMock, machine: config.startFailureMock, agent: 'claude', code: 'pty_spawn_failed' } }
  const raw = validationFlag('startFailure')
  if (!raw) return {}
  try {
    return { startFailure: { at: ago(3), ...JSON.parse(raw) } }
  } catch {
    return {}
  }
}

function seed(): Map<string, MockAction> {
  const m = new Map<string, MockAction>()
  const mk = (id: string, codename: string, state: ActionState, brief: string, extra: Partial<MockAction> = {}): MockAction => {
    const a: MockAction = {
      head: {
        id, codename, state, brief, dossierRevision: 7, goalDoc: '目标.md', createdAt: ago(3000), updatedAt: ago(20),
        launch: { machineId: 'PC-B', workspace: '~/Projects', agent: 'claude', effort: 'high', ...validationStaleLaunch() },
        ...(state === 'unhosted' ? { unhostedAt: ago(95), ...validationStartFailure() } : {}),
        ...(state === 'ended' ? { endedAt: ago(1500) } : {}),
      },
      refs: [], lanes: [], todos: [], log: [], docs: [], ...extra,
    }
    m.set(id, a)
    return a
  }
  mk('t_qx', T('牵线', 'Qianxian'), 'active', T('一个小团队把自己网页应用的新版发出去', 'A small team ships the new version of its web app'), {
    docs: [
      doc('t_qx', '目标.md', ovLang() === 'en' ? GOAL_QX_EN : GOAL_QX, { final: 600, kind: 'goal' }),
      doc('t_qx', T('规则.md', 'Rules.md'), T('# 硬规则\n\n1. 新版本只发一次，发之前先过上线检查。\n2. 设置迁移必须能回退。\n3. 生产操作先请用户批准。\n', '# Hard rules\n\n1. Ship the new version once, and only after the pre-launch checks.\n2. Every settings migration must be reversible.\n3. Ask the user to approve any production action.\n'), { final: 600 }),
      doc('t_qx', T('启动步骤.md', 'Start-up steps.md'), T('1. 核对机器上的云鸢版本。\n2. 在项目管理应用里起草这一版的任务。\n3. 按成员逐一派出，每个成员一个对话。\n', '1. Check the Kite version on the computer.\n2. Draft this release\'s tasks in the Planner app.\n3. Dispatch members one by one, one conversation each.\n'), {}),
      doc('t_qx', '规格/定稿要点.md', '| 区域 | 要点 |\n|---|---|\n| 顶栏 | 按使用频率排列 |\n| 左栏 | 统一「牵线」视觉 |\n', { final: 600, version: 2 }),
      doc('t_qx', '任务单/J.md', '# 成员 J\n\n会话代号与续接。\n', {}),
      doc('t_qx', '报告/复盘.md', '# 复盘\n\n## 目标对照\n\n目标四条里完成了三条，发布自动推进还在路上。\n\n## 改进项\n\n1. 每路开工前先读共同任务单。\n', {}),
      doc('t_qx', `${REPORT_DIR}/J.md`, T('# 成员 J 的报告\n\n设计已交，等主持审。\n', '# Member J report\n\nThe design is delivered and waiting for the host to review.\n'), { kind: 'report' }),
      ...(FILES_MODE ? manyDocs('t_qx') : []),
      // ?evidence=1：证据文件（截图与日志）和引用它们的报告。
      ...(EVIDENCE ? [
        doc('t_qx', '报告/UI/证据/首屏.png', '', { kind: 'report' }),
        doc('t_qx', '报告/UI/证据/测试输出.txt', 'Test Files  33 passed (33)\n     Tests  390 passed (390)\n', { kind: 'report' }),
        doc('t_qx', '报告/UI/报告.md', '# 成员 UI 的报告\n\n## 结论与依赖\n\n概览按项目分组已交，截图见 [首屏截图](kite-action://t_qx/files/%E6%8A%A5%E5%91%8A%2FUI%2F%E8%AF%81%E6%8D%AE%2F%E9%A6%96%E5%B1%8F.png?version=1)，测试输出见 [测试输出](kite-action://t_qx/files/%E6%8A%A5%E5%91%8A%2FUI%2F%E8%AF%81%E6%8D%AE%2F%E6%B5%8B%E8%AF%95%E8%BE%93%E5%87%BA.txt?version=1)。\n\n另一条行动里的文件：[星河的迁移报告第一版](kite-action://t_xh/files/%E6%8A%A5%E5%91%8A%2F%E8%BF%81%E7%A7%BB.md?version=1)。\n', { kind: 'report' }),
      ] : []),
    ],
    refs: [
      { kind: 'robin_milestone', ref: 'mls-5f27e7aa', label: T('牵线', 'Qianxian'), createdAt: ago(900) },
      { kind: 'deerlight_doc', ref: 'doc-f1ed5e95@2', label: T('新手引导与迁移说明', 'First-run guide and migration notes'), pin: '2', createdAt: ago(900) },
    ],
    lanes: [
      { laneKey: 'J', title: T('新手引导', 'First-run guide'), agent: 'claude', model: 'Opus 5.5', effort: 'high', status: 'running', sessionId: 's_qx_j', updatedAt: ago(5), reportDoc: `${REPORT_DIR}/J.md` },
      { laneKey: 'B', title: T('外壳与动效', 'Shell and motion'), agent: 'claude', model: 'Sonnet 5.5', effort: 'high', status: 'in_review', sessionId: 's_qx_b', updatedAt: ago(40), reportDoc: `${REPORT_DIR}/B.md` },
      { laneKey: 'D', title: T('发布与回退', 'Release and rollback'), agent: 'claude', model: 'Sonnet 5.5', effort: 'high', status: 'done', updatedAt: ago(300) },
      { laneKey: 'K', title: T('邮件摘要', 'Email digest'), agent: 'codex', status: 'planned', updatedAt: ago(800) },
      ...(OFFICE ? OFFICE_LANES.map((o, i): ActionLane => ({ laneKey: o.key, title: T(o.title[0], o.title[1]), agent: o.agent, status: 'running', sessionId: `s_qx_${o.key.toLowerCase()}`, updatedAt: ago(10 + i) })) : []),
    ],
    ...(ov ? { criteria: ov.criteria } : {}),
    todos: ov ? ov.todos : [
      { id: 1, body: T('确认安全补丁先发单独版本，还是并进本次发布。', 'Decide whether the security fix ships on its own or with this release.'), who: 'user', state: 'open', laneKey: 'J', decisionId: 'dec_mock_1', createdAt: ago(200), updatedAt: ago(200) },
      { id: 2, body: T('到云服务商后台轮换密钥（之前在命令行里出现过）。', 'Rotate the key in your cloud provider console (it showed up in a command line earlier).'), who: 'host', state: 'open', createdAt: ago(900), updatedAt: ago(900) },
      { id: 3, body: T('审 J 路网页交付，通过后合入。', 'Review lane J\'s web delivery and merge if it passes.'), who: 'host', state: 'open', laneKey: 'J', createdAt: ago(30), updatedAt: ago(30) },
    ],
    log: [
      { id: 1, kind: 'state', body: T('建立草稿', 'Draft created'), writer: 'user', at: ago(3000) },
      { id: 2, kind: 'decision', body: T('版本线定为 2.3，改动一律提到 release/2.3 分支。', 'Release line set to 2.3; every change goes to the release/2.3 branch.'), writer: 'session:s_qx_main', at: ago(2500) },
      { id: 3, kind: 'dispatch', body: T('成员 J 派出对话（claude · Opus 5.5 · high）', 'Member J dispatched (claude · Opus 5.5 · high)'), writer: 'relay', at: ago(900) },
      { id: 4, kind: 'review', body: T('B 路外壳第 1 轮审查：需修改 3 处。', 'Lane B shell, review round 1: 3 changes needed.'), writer: 'session:s_qx_main', at: ago(400) },
      { id: 5, kind: 'merge', body: T('B 路外壳合入 release/2.3。', 'Lane B shell merged into release/2.3.'), writer: 'session:s_qx_main', at: ago(120) },
      { id: 6, kind: 'handoff', body: T('换主持：ubuntu · claude → mac · claude', 'Host handed over: ubuntu · claude → mac · claude'), writer: 'user', at: ago(60) },
    ],
  })
  mk('t_xh', T('星河', 'Galaxy'), 'unhosted', T('把旧版日志面板迁到新的看板', 'Move the old log panel to the new board'), {
    docs: [
      doc('t_xh', '目标.md', T('# 星河\n\n把旧版日志面板迁到新的看板，保留筛选与导出。\n', '# Galaxy\n\nMove the old log panel to the new board, keeping filters and export.\n'), { kind: 'goal' }),
      // ?evidence=1：报告引用另一条行动里的固定版本文件。
      ...(EVIDENCE ? [doc('t_xh', '报告/迁移.md', '# 迁移报告\n\n第二版：筛选与导出都已迁完。\n', { kind: 'report', version: 2 })] : []),
    ],
    history: EVIDENCE ? [doc('t_xh', '报告/迁移.md', '# 迁移报告\n\n第一版：筛选已迁完，导出还在做。\n', { kind: 'report', version: 1 })] : [],
    lanes: [{ laneKey: 'A', title: T('迁移筛选', 'Migrate filters'), agent: 'claude', status: 'running', sessionId: 's_xh_a', updatedAt: ago(8) }],
    todos: [{ id: 1, body: T('选一个导出格式。', 'Pick an export format.'), who: 'host', state: 'open', createdAt: ago(120), updatedAt: ago(120) }],
    log: [{ id: 1, kind: 'state', body: T('主持结束，会话进入「没人主持」。', 'The host ended, so the action is now “No host”.'), writer: 'relay', at: ago(95) }],
  })
  mk('t_yh', T('夜航', 'Night flight'), 'draft', T('周末前把安装包的签名流程理顺', 'Straighten out the installer signing process before the weekend'), {
    head: { id: 't_yh', codename: T('夜航', 'Night flight'), state: 'draft', brief: T('周末前把安装包的签名流程理顺', 'Straighten out the installer signing process before the weekend'), dossierRevision: 2, goalDoc: '目标.md', createdAt: ago(300), updatedAt: ago(300), launch: { machineId: 'PC-B', workspace: '~/Projects/installer', agent: 'claude' } },
    docs: [doc('t_yh', '目标.md', T('# 夜航\n\n把 Windows 与 macOS 安装包的签名流程理顺，做到一条命令出包。\n', '# Night flight\n\nStraighten out the signing process for the Windows and macOS installers, down to one command.\n'), { kind: 'goal' })],
    log: [{ id: 1, kind: 'state', body: T('建立草稿', 'Draft created'), writer: 'user', at: ago(300) }],
  })
  mk('t_gd', T('归档', 'Archive'), 'ended', T('整理上个月的会话归档', 'Tidy last month\'s session archive'), {
    docs: [doc('t_gd', '目标.md', T('# 归档\n\n整理上个月的会话归档。\n', '# Archive\n\nTidy last month\'s session archive.\n'), { final: 1600, kind: 'goal' })],
    lanes: [{ laneKey: T('整理', 'Tidy'), title: T('去重与打标签', 'Deduplicate and tag'), agent: 'codex', status: 'done', updatedAt: ago(1500) }],
    log: [{ id: 1, kind: 'state', body: T('会话结束：done', 'Session ended: done'), writer: 'session:s_gd', at: ago(1500) }],
  })
  // 牵线由 s_qx_main 主持（与会话列表里的主持会话对上），办公室里主持桌才有人。
  const qx = m.get('t_qx')!
  qx.head.mainSessionId = 's_qx_main'
  if (README_OFFICE) {
    qx.head.codename = readmeOfficeName
    qx.head.brief = T('发布工作台新版，同步更新引导、设置和帮助文档。', 'Ship the workspace update with new onboarding, settings, and help docs.')
    qx.lanes = readmeOfficeMembers.map((member, i) => ({
      laneKey: member.name,
      title: member.title,
      agent: member.agent,
      status: member.status,
      sessionId: readmeMemberSessionId(i),
      updatedAt: ago(5 + i),
    }))
  }
  return m
}

const store = seed()
let seq = 0
let seeded = false

/** 把示例行动的会话放进机群（只做一次）：进行中的牵线有主持与两个成员，星河有一个成员还在做。 */
export function seedCodenameSessions(): Session[] {
  const base = { vendor: 'claude-code', agent: 'claude', workspace: '~/Projects', startedVia: 'web', tui: true }
  const qx = (id: string, extra: Partial<Session>): Session => ({ ...base, machineId: 'PC-B', startedAt: ago(900), updatedAt: ago(4), running: true, id, ...extra }) as Session
  const office: Session[] = OFFICE
    ? [
        ...OFFICE_LANES.map((o, i) => {
          const phase: Partial<Session> =
            o.state === 'working' ? { phase: 'turn_running' }
            : o.state === 'background' ? { phase: 'ready', backgroundShells: 1 }
            : o.state === 'roundDone' ? { phase: 'ready' }
            : o.state === 'failed' ? { phase: 'turn_failed' }
            : o.state === 'starting' ? { phase: 'preparing' }
            : { blocked: true, phase: 'turn_running', phaseWaiting: true }
          return qx(`s_qx_${o.key.toLowerCase()}`, { title: `${o.agent} · ${o.key}`, agent: o.agent, vendor: o.agent === 'claude' ? 'claude-code' : o.agent, startedAt: ago(800 - i * 30), dispatchedBy: { sessionId: 's_qx_main', name: 'claude' }, task: { id: 't_qx', title: T('牵线', 'Qianxian'), codename: T('牵线', 'Qianxian'), role: 'member', lane: o.key }, ...phase })
        }),
        qx('s_qx_d', { title: 'claude · D', running: false, endedAt: ago(300), task: { id: 't_qx', title: T('牵线', 'Qianxian'), codename: T('牵线', 'Qianxian'), role: 'member', lane: 'D' } }),
      ]
    : []
  const members = README_OFFICE ? readmeOfficeMembers.map((member, i) => qx(readmeMemberSessionId(i), {
    title: member.name,
    goal: member.title,
    agent: member.agent,
    vendor: member.agent === 'claude' ? 'claude-code' : member.agent,
    startedAt: ago(800 - i * 30),
    dispatchedBy: { sessionId: 's_qx_main', name: 'Claude Code' },
    task: { id: 't_qx', title: readmeOfficeName, codename: readmeOfficeName, role: 'member', lane: member.name },
    ...member.session,
  })) : [
    ...office,
    qx('s_qx_j', { title: 'claude · J', goal: T('新手引导：网页', 'First-run guide: web'), dispatchedBy: { sessionId: 's_qx_main', name: 'claude' }, task: { id: 't_qx', title: T('牵线', 'Qianxian'), codename: T('牵线', 'Qianxian'), role: 'member', lane: 'J' }, lastNotice: { kind: 'progress', text: T('引导的两个页面已做完，正在做第三个。', 'Two guide pages are done; working on the third.'), at: ago(5) } }),
    qx('s_qx_b', { title: 'claude · B', goal: T('外壳与动效', 'Shell and motion'), blocked: true, dispatchedBy: { sessionId: 's_qx_main', name: 'claude' }, task: { id: 't_qx', title: T('牵线', 'Qianxian'), codename: T('牵线', 'Qianxian'), role: 'member', lane: 'B' } }),
  ]
  const name = store.get('t_qx')!.head.codename
  return [
    ...members,
    qx('s_qx_main', { title: `claude · ${name}`, task: { id: 't_qx', title: name, codename: name, role: 'main' }, context: { used: 92_000, window: 200_000, at: ago(1) } }),
    qx('s_xh_a', { title: `claude · ${T('星河', 'Galaxy')} A`, goal: T('迁移筛选', 'Migrate filters'), dispatchedBy: { sessionId: 's_xh_old', name: 'claude' }, task: { id: 't_xh', title: T('星河', 'Galaxy'), codename: T('星河', 'Galaxy'), role: 'member', lane: 'A' } }),
    qx('s_xh_old', { title: `claude · ${T('星河', 'Galaxy')}`, running: false, endedAt: ago(95), task: { id: 't_xh', title: T('星河', 'Galaxy'), codename: T('星河', 'Galaxy'), role: 'former' } }),
  ]
}

function officeSubmissions(): NonNullable<DossierView['submissions']> {
  const row = (id: string, lane: string, state: string, min: number, kind = 'delivery') => ({ kind: 'submission', id, version: 1, data: { laneKey: lane, kind, state }, createdAt: ago(min), updatedAt: ago(min) })
  if (README_OFFICE) return readmeOfficeMembers.filter((m) => m.status === 'delivered').map((m, i) => row(`sub_${i + 1}`, m.name, 'host_passed', 10))
  return [row('sub_1', 'D', 'host_passed', 600), row('sub_2', 'B', 'host_returned', 300), row('sub_3', 'J', 'submitted', 90), row('sub_4', 'F', 'shown_to_user', 30), row('sub_5', 'D', 'host_passed', 700, 'ruling')]
}

function head(a: MockAction): ActionHead {
  return { ...a.head }
}

// ── 会话档案用量（?dossier=ok|near|full，仅 dev）：加大后上限 +128 MiB，用量按新上限重算状态 ──
const MIB = 1 << 20
// ?dossier=max：上限已是最大（512 MiB）、用量 505 MiB，看「已到上限」。
let mockLimit = config.dossierMock === 'max' ? 512 * MIB : 128 * MIB
// ?dossier=grow：每读一次概览多用 3 MiB，从快满走到满了，用来看「页面开着时变满」的那一次浮层提示。
let mockGrowReads = 0
let mockGrowAt = 0
function mockGrowTick(): void {
  // 页面刚打开时会连读几次概览：间隔不到 5 秒的读取算同一次，免得一开始就满了。
  if (config.dossierMock !== 'grow' || Date.now() - mockGrowAt < 5000) return
  mockGrowAt = Date.now()
  mockGrowReads++
}
const mockUsedBy = (): number =>
  config.dossierMock === 'max' ? 505 * MIB : config.dossierMock === 'full' ? 128 * MIB + 3 * MIB : config.dossierMock === 'near' ? 121 * MIB : config.dossierMock === 'grow' ? 124 * MIB + 3 * MIB * Math.max(mockGrowReads, 1) : 40 * MIB
export function mockDossierUsage(): DossierUsage {
  const used = mockUsedBy()
  const max = 512 * MIB
  const state: DossierUsage['state'] = used >= mockLimit ? 'full' : used >= mockLimit * 0.9 ? 'near' : 'ok'
  const canAsk = used >= mockLimit * 0.8 && mockLimit < max
  return {
    usedBytes: used, limitBytes: mockLimit, maxLimitBytes: max, trashBytes: 0, essentialBytes: 4 * MIB, state,
    ...(canAsk ? { nextLimitBytes: mockLimit + 128 * MIB } : {}),
    ...(config.dossierMock && canAsk ? { expandDecisionId: 'av_dexp_mock' } : {}),
  }
}
/** 用户答了「加大」（卡上或气泡里）：上限加一档，返回新的用量。 */
export function mockExpandDossier(): DossierUsage {
  mockLimit = Math.min(mockLimit + 128 * MIB, 512 * MIB)
  return mockDossierUsage()
}

function viewOf(a: MockAction): DossierView {
  const en = locale.value === 'en'
  const sess = (id: string, state: NonNullable<ActionLane['session']>['state']): Pick<ActionLane, 'sessionId' | 'session'> => ({ sessionId: id, session: { sessionId: id, state, machine: 'PC-B', agent: 'codex' } })
  const sampleLanes: ActionLane[] = config.axStateMock && a.head.id === 't_qx' ? [
    { laneKey: 'AX', title: en ? 'Action and debug pages' : '会话页与调试页', agent: 'codex', status: 'session_ended', declaredStatus: 'running', updatedAt: ago(5), reportDoc: '报告/AX/报告.md', ...sess('s_ax_ended', 'ended') },
    { laneKey: 'OF', title: en ? 'Notification centre' : '通知中心', agent: 'codex', status: 'offline', declaredStatus: 'running', updatedAt: ago(6), reportDoc: '报告/OF/报告.md', ...sess('s_of_off', 'offline') },
    { laneKey: 'DL', title: en ? 'Release notes' : '发布说明', agent: 'claude', model: 'Sonnet 5.5', effort: 'high', status: 'delivered', updatedAt: ago(9), reportDoc: '报告/DL/报告.md', ...sess('s_dl_end', 'removed') },
    // 页面比服务端旧：服务端新增了页面不认识的状态码。
    { laneKey: 'NX', title: en ? 'Newer status from the server' : '服务端新增的状态', agent: 'codex', status: 'paused_by_host' as ActionLane['status'], updatedAt: ago(7), sessionId: 's_nx', session: { sessionId: 's_nx', state: 'parked' as 'ended', machine: 'PC-B', agent: 'codex' } },
    { laneKey: 'DR', title: en ? 'Old log panel' : '旧日志面板', agent: 'claude', status: 'dropped', updatedAt: ago(700) },
  ] : []
  const bound: BindingView | undefined = config.boundMock && a.head.id === 't_qx' ? boundView(config.boundMock, en) : undefined
  // ?bound=real：分路与绑定进度取自真实 relay 路由产出的响应（黄金文件 __contract__/dossier-bound.json），
  // 行动头与文件沿用示例，免得页面的其它接口对不上编号。
  if (config.boundMock === 'real' && a.head.id === 't_qx') {
    const real = wireFixture as unknown as Pick<DossierView, 'bindingView' | 'lanes'>
    return {
      bindingView: real.bindingView, lanes: real.lanes, action: head(a), refs: a.refs, todos: a.todos.map((x) => ({ ...x })), log: a.log,
      ...docsSummary(a), criteria: [], criteriaRev: 0,
    }
  }
  return {
    ...(bound ? { bindingView: bound } : {}),
    action: head(a), refs: a.refs, lanes: [...a.lanes, ...sampleLanes], todos: a.todos.map((x) => ({ ...x })), log: a.log, ...docsSummary(a),
    ...((OFFICE || README_OFFICE) && a.head.id === 't_qx' ? { submissions: officeSubmissions() } : {}),
    ...(config.dossierMock && a.head.id === 't_qx' ? (mockGrowTick(), { dossier: mockDossierUsage() }) : {}),
    ...(a.criteria ? { criteria: a.criteria.map((c) => ({ ...c })), criteriaRev: a.criteria.length } : {}),
  }
}

// 详情只带概览：目标 / 启动步骤 / 已定稿的文件（与真服务端一致），完整目录走 mockFilesPage。
// ?dossierEmpty=1（仅 dev）：「牵线」的文件页签没有任何文件，看用量行在空目录下的样子。
const docsOf = (a: MockAction) => (config.dossierEmpty && a.head.id === 't_qx' ? [] : a.docs)
function docsSummary(a: MockAction): Pick<DossierView, 'keyDocs' | 'docsTotal' | 'docsStamp'> {
  const key = docsOf(a).filter((d) => d.path === (a.head.goalDoc || '目标.md') || d.path === '目标.md' || d.path === '启动步骤.md' || d.finalizedAt)
  return {
    keyDocs: key.map(({ content: _c, ...d }) => d).sort((x, y) => (x.path < y.path ? -1 : 1)),
    docsTotal: docsOf(a).length,
    docsStamp: docsOf(a).length + (a.history?.length ?? 0),
  }
}

const FILE_PAGE = 50
let filesFailedOnce = false
async function mockFilesPage(a: MockAction, q: URLSearchParams): Promise<StorageFilePage> {
  if (FILES_MODE) await new Promise((r) => setTimeout(r, 450))
  if (FILES_MODE === 'many-fail' && q.get('after') && !filesFailedOnce) {
    filesFailedOnce = true
    throw new TaskApiError('network', 0)
  }
  const sorted = docsOf(a).map(({ content: _c, ...d }) => d).sort((x, y) => (x.path < y.path ? -1 : 1))
  const limit = Math.min(Number(q.get('limit')) || FILE_PAGE, 100)
  // 按层列（与 storage_files_list.go 同形）：文件夹与文件共用一个游标——键是 d:<路径> / f:<路径>|<编号>|<版本>，
  // 按键排好后从 after 之后切一页，nextAfter 是这一页最后一行的键（请求里再按 base64url 带回）。文件夹多时首屏可能全是文件夹。
  const after = q.get('after') ? fromCursor(q.get('after')!) : ''
  const prefix = q.get('dir') ? `${q.get('dir')}/` : ''
  const refs = (path: string) => mockActionFiles.refs(a.head.id, path).map((r) => ({ kind: r.kind, id: a.head.id, version: 1, path }))
  const fileRows = sorted.filter((d) => d.path.startsWith(prefix) && !d.path.slice(prefix.length).includes('/')).map((d) => {
    const r = refs(d.path)
    const file: StorageFile = {
      kind: 'action_file', id: a.head.id, actionId: a.head.id, path: d.path, version: d.version, bytes: d.size, state: 'active',
      refs: r, name: d.path.slice(prefix.length), updatedAt: d.createdAt, versionCount: allVersions(a, d.path).length, refCount: r.length, refsComplete: true,
    }
    return { key: `f:${d.path}|${a.head.id}|${d.version}`, file }
  })
  const rows = [...mockFolders(sorted, prefix).map((folder) => ({ key: `d:${folder.path}`, folder })), ...fileRows].sort((x, y) => (x.key < y.key ? -1 : 1))
  const rest = rows.filter((r) => r.key > after)
  const page = rest.slice(0, limit)
  return {
    folders: page.flatMap((r) => ('folder' in r ? [r.folder] : [])),
    files: page.flatMap((r) => ('file' in r ? [r.file] : [])),
    ...(rest.length > limit ? { nextAfter: page[page.length - 1].key } : {}),
  }
}

function fromCursor(c: string): string {
  const bin = atob(c.replace(/-/g, '+').replace(/_/g, '/'))
  return new TextDecoder().decode(Uint8Array.from(bin, (ch) => ch.charCodeAt(0)))
}

/** 一层里的子文件夹：文件数和字节把更深的各层都算上。 */
function mockFolders(docs: ActionDoc[], prefix: string): StorageFolder[] {
  const by = new Map<string, StorageFolder>()
  for (const d of docs) {
    if (!d.path.startsWith(prefix)) continue
    const seg = d.path.slice(prefix.length).split('/')
    if (seg.length < 2) continue
    const f = by.get(seg[0]) ?? by.set(seg[0], { path: `${prefix}${seg[0]}`, name: seg[0], count: 0, bytes: 0 }).get(seg[0])!
    f.count += 1
    f.bytes += d.size
  }
  return [...by.values()].sort((x, y) => x.name.localeCompare(y.name, 'zh'))
}

/**
 * 存储页的删除 / 恢复要动的示例档案（与会话页「文件」同一份数据）。
 * trash 把路径（或文件夹前缀）下的文件移出目录，restore 放回去；refs 是写入时登记的引用（示例里写死几条）。
 */
export const mockActionFiles = {
  actions(): { id: string; codename: string; files: number; bytes: number; updatedAt: string }[] {
    return [...store.values()].map((a) => ({
      id: a.head.id, codename: a.head.codename, files: a.docs.length, bytes: a.docs.reduce((s, d) => s + d.size, 0), updatedAt: a.head.updatedAt,
    })).filter((x) => x.files > 0)
  },
  codename(taskId: string): string {
    return store.get(taskId)?.head.codename ?? taskId
  },
  /** 这个行动目录里的全部文件（最新版，不含已在回收站的）。 */
  all(taskId: string): ActionDoc[] {
    return (store.get(taskId)?.docs ?? []).map(({ content: _c, ...d }) => d)
  },
  /** 路径（文件）或前缀（文件夹）下的文件，不含已在回收站的。 */
  under(taskId: string, path: string, folder: boolean): ActionDoc[] {
    const a = store.get(taskId)
    if (!a) return []
    return a.docs.filter((d) => (folder ? d.path.startsWith(`${path}/`) : d.path === path)).map(({ content: _c, ...d }) => d)
  },
  trash(taskId: string, paths: string[]) {
    const a = store.get(taskId)
    if (!a) return
    const gone = a.docs.filter((d) => paths.includes(d.path))
    a.docs = a.docs.filter((d) => !paths.includes(d.path))
    a.trashed = [...(a.trashed ?? []), ...gone.map((d) => ({ ...d, trashedAt: new Date().toISOString() }))]
    a.head.dossierRevision += 1
  },
  purge(taskId: string, paths: string[]) {
    const a = store.get(taskId)
    if (a) a.trashed = (a.trashed ?? []).filter((d) => !paths.includes(d.path))
  },
  restore(taskId: string, paths: string[]) {
    const a = store.get(taskId)
    if (!a) return
    const back = (a.trashed ?? []).filter((d) => paths.includes(d.path))
    a.trashed = (a.trashed ?? []).filter((d) => !paths.includes(d.path))
    a.docs.push(...back.map(({ trashedAt: _t, ...d }) => d))
    a.head.dossierRevision += 1
  },
  trashed(taskId?: string): { taskId: string; codename: string; path: string; bytes: number; trashedAt: string }[] {
    return [...store.values()]
      .filter((a) => !taskId || a.head.id === taskId)
      .flatMap((a) => (a.trashed ?? []).map((d) => ({ taskId: a.head.id, codename: a.head.codename, path: d.path, bytes: d.size, trashedAt: d.trashedAt })))
  },
  /** 谁引用了这个文件：示例里报告引用证据、任务单被成员报告引用。 */
  refs(taskId: string, path: string): { kind: string; label: string }[] {
    if (taskId !== 't_qx') return []
    if (/证据\//.test(path)) return [{ kind: 'criterion_evidence', label: T('达成条件「全部状态覆盖中英两种语言」的证据', 'Evidence for the criterion “every state covers both languages”') }]
    if (path.startsWith('任务单/')) return [{ kind: 'lane_brief', label: T('成员的任务单', 'The member\'s task brief') }]
    if (path === `${REPORT_DIR}/J.md`) return [{ kind: 'submission', label: T('成员 J 的交审', 'Member J\'s submission for review') }]
    return []
  },
}

function boundView(scene: string, en: boolean): BindingView {
  if (scene === 'groups') return groupsView(en)
  if (scene === 'regroup') return regroupView(en)
  if (scene === 'flicker') return flickerView(en)
  const text = en
    ? ['Lane status reads in plain words', 'Overview shows the milestone progress', 'Report links tell the lanes apart', 'Pages follow server events', 'Notification centre reports real failures', 'List endpoints return [] for empty sets', 'Every state is covered in zh and en', 'Screenshots are checked in']
    : ['成员表状态显示人话', '概览显示里程碑判据进度', '各成员的报告链接分得清是哪个成员', '网页以服务端事件为准', '通知中心只把真实失败显示为不可用', '列表接口空集返回 []', '全部状态覆盖中英两种语言', '浏览器实渲截图入仓']
  const criteria = text.map((x, i) => ({ id: `robin:p-kite:mls-mock:C${i + 1}`, projectId: 'p-kite', milestoneId: 'mls-mock', code: `C${i + 1}`, text: x, met: scene === 'done' ? true : i < 3 }))
  return { criteriaStatus: scene === 'unavailable' ? 'unavailable' : 'available', governance: { criterionRefs: criteria.map(({ projectId, milestoneId, code }) => ({ projectId, milestoneId, code })), binding: { projects: [{ robinProjectId: 'p-kite', milestoneIds: ['mls-mock'], basis: { kind: 'workspace', laneKey: 'PROJ', machineId: 'PC-A', path: '/home/you/worktree/kite-damo-proj', repo: 'lumenlanai/kite' } }] } }, criteria: scene === 'unavailable' ? [] : criteria }
}

// ?bound=groups：绑了两个项目三个里程碑。名字由项目页同一份示例数据给出；
// 有已达成、未达成、转交到下一个里程碑的，也有一条转交后已不在绑定里的里程碑（只剩引用）。
function groupsView(en: boolean): BindingView {
  const L = (zh: string, e: string) => (en ? e : zh)
  const c = (projectId: string, milestoneId: string, code: string, text: string, met: boolean, handoff?: BoundCriterion['handoff']): BoundCriterion =>
    ({ id: `robin:${projectId}:${milestoneId}:${code}`, projectId, milestoneId, code, text, met, ...(handoff ? { handoff } : {}) })
  const criteria = [
    c('p-console', 'm4', 'C1', L('新账号第一次登录就能用邮件、项目、知识', 'A new account can use mail, projects and docs on first sign-in'), true),
    c('p-console', 'm4', 'C2', L('打开独立产品不再登录、不弹授权页', 'Opening a product needs no second sign-in'), true),
    c('p-console', 'm4', 'C3', L('项目页能看到进度和验收结论', 'The project page shows progress and review results'), false),
    c('p-console', 'm4', 'C4', L('知识页能读文档正文', 'The docs page shows the full text'), true),
    c('p-console', 'm4', 'C6', L('发布页用户点一次就能走完发布', 'A release takes a single click'), false, { toMilestoneId: 'm5', reason: L('依赖的发布通道下一版才上线', 'The release channel it needs ships next version') }),
    c('p-console', 'm4', 'C7', L('中英双语、浅色深色都检查过', 'Chinese and English, light and dark all checked'), true),
    c('p-console', 'm5', 'C1', L('首页两秒内出现', 'The home page appears within two seconds'), false),
    c('p-console', 'm5', 'C2', L('切换会话不卡', 'Switching sessions doesn’t stall'), false),
    c('p-mobile', 'n2', 'C1', L('说完一句就能看到文字', 'Text appears as soon as you finish a sentence'), true),
    c('p-mobile', 'n2', 'C2', L('嘈杂环境也能听清', 'Works in noisy places'), false),
    c('p-mobile', 'n2', 'C3', L('能用耳机按键开始说话', 'Start talking with the headset button'), false, { reason: L('交给手机端二期统一做', 'Moved to the next phase of the app') }),
  ]
  return {
    criteriaStatus: 'available',
    governance: { mode: 'enforce', criterionRefs: criteria.map(({ projectId, milestoneId, code }) => ({ projectId, milestoneId, code })), binding: { projects: [
      { robinProjectId: 'p-console', milestoneIds: ['m4', 'm5'], basis: { kind: 'milestone', laneKey: 'PROJ', milestoneId: 'm4', codes: ['C1', 'C3'] } },
      { robinProjectId: 'p-mobile', milestoneIds: ['n2'], basis: { kind: 'workspace', laneKey: 'APP', machineId: 'PC-B', path: '/home/you/worktree/mobile-voice', repo: 'lumenlanai/mobile' } },
    ] } },
    criteria,
  }
}

// ?bound=验收应用：同 groups，另给每个里程碑一种验收应用关联状态（已关联 / 版本名没有版本号 / 验收应用连不上 / 验收应用里没有这个项目）。
function flickerView(en: boolean): BindingView {
  const v = groupsView(en)
  const at = new Date().toISOString()
  const projects = v.governance.binding.projects.map((p) => {
    if (p.robinProjectId === 'p-console') return { ...p, flickerLinks: [{ milestoneId: 'm4', version: 'v1.4.0', flickerProject: 'fp-console', flickerMilestoneId: 'fm-4', state: 'linked', checkedAt: at }, { milestoneId: 'm5', state: 'version_unnamed', checkedAt: at }] }
    return { ...p, flickerLinks: [{ milestoneId: 'n2', version: 'v0.9.0', state: 'unavailable', checkedAt: at }] }
  })
  projects.push({ robinProjectId: 'p-docs', milestoneIds: ['d1'], basis: { kind: 'manual' }, flickerLinks: [{ milestoneId: 'd1', version: 'v0.3.0', state: 'project_missing', checkedAt: at }, { milestoneId: 'd2', version: 'v0.4.0', state: 'not_connected', checkedAt: at }] } as (typeof projects)[number])
  // 仓库对应项目管理应用中的两个候选项目且都未绑定时，界面给出提示（i18n-allow: 示例数据）。
  const repoLinkHints = [{ laneKey: 'DOCS', repo: 'example/planner', candidates: [{ robinProjectId: 'p-robin', name: '规划项目' }, { robinProjectId: 'p-robin-qa', name: 'M0.6.3 验收专用（勿用于真实推进）' }], at }] // i18n-allow: 示例数据
  return { ...v, governance: { ...v.governance, repoLinkHints, binding: { projects } } }
}

// ?bound=regroup：同一条行动后来解除了控制台的绑定、只绑手机端。控制台 v1.3 里已经闭合的引用（一条已达成、
// 一条转交到 v1.4）服务端照样留着，概览要照样成组并标明已不再绑定。
function regroupView(en: boolean): BindingView {
  const v = groupsView(en)
  const kept = v.criteria.filter((c) => c.projectId === 'p-mobile' || (c.milestoneId === 'm4' && (c.code === 'C1' || c.code === 'C6')))
  return {
    ...v,
    governance: { ...v.governance, criterionRefs: kept.map(({ projectId, milestoneId, code }) => ({ projectId, milestoneId, code })), binding: { projects: [{ robinProjectId: 'p-mobile', milestoneIds: ['n2'], basis: { kind: 'manual' } }] } },
    criteria: kept,
  }
}

/** 示例行动的列表项（和真服务端的 taskListItem 同形）。 */
export function codenameListItems(): Record<string, unknown>[] {
  return [...store.values()].map((a) => ({
    id: a.head.id, title: a.head.codename, codename: a.head.codename, brief: a.head.brief, dossierRevision: a.head.dossierRevision,
    status: a.head.state, createdAt: a.head.createdAt, endedAt: a.head.endedAt, members: a.lanes.filter((l) => l.sessionId).length,
    running: a.lanes.filter((l) => l.status === 'running').length, waiting: a.lanes.filter((l) => l.sessionId === 's_qx_b').length,
  }))
}

function find(id: string): MockAction {
  const a = store.get(decodeURIComponent(id))
  if (!a) throw new TaskApiError('action_not_found', 404)
  return a
}

export const mockDossierApi = {
  async call(method: string, path: string, body?: unknown): Promise<unknown> {
    await delay()
    const url = new URL(path, 'http://x')
    const parts = url.pathname.split('/').filter(Boolean)
    if (parts[0] === 'codenames' && parts[1] === 'check') return mockCheck(url.searchParams.get('name') ?? '')
    if (parts[0] === 'tasks' && parts[1] === 'draft') throw new TaskApiError('not_found', 404)
    if (parts[0] === 'tasks' && method === 'POST' && parts.length === 1) return mockCreateDraft(body as Record<string, unknown>)
    if (parts[0] === 'sessions' && parts[2] === 'codename' && method === 'POST') return mockNameSession(decodeURIComponent(parts[1]), String((body as { name?: string })?.name ?? ''))
    if (parts[0] !== 'tasks') throw new TaskApiError('not_found', 404)
    if (parts[2] === 'rename' && method === 'POST') return mockRename(decodeURIComponent(parts[1]), body as RenameReq)
    const a = find(parts[1])
    const tail = parts[2]
    if (tail === 'dossier' && method === 'GET') return viewOf(a)
    if (tail === 'dossier' && parts[3] === 'expand' && method === 'POST') {
      // 与服务端一致：请求的下一档与现算的下一档不同就回 409 并附现状；相同才加大。
      const want = (body as { nextLimitBytes?: number } | undefined)?.nextLimitBytes
      const now = mockDossierUsage()
      if (!now.nextLimitBytes) throw new TaskApiError('dossier_expand_not_needed', 409, { dossier: now })
      if (want !== now.nextLimitBytes) throw new TaskApiError('dossier_expand_stale', 409, { dossier: now })
      return { dossier: mockExpandDossier() }
    }
    if (tail === 'dossier' && method === 'PATCH') return mockPatch(a, body as { expectedRevision: number; ops: DossierOp[]; confirmed?: boolean })
    if (tail === 'docs' && parts[3] === 'versions') {
      const p = url.searchParams.get('path') ?? ''
      return { versions: allVersions(a, p).map(({ content: _c, ...d }) => d) }
    }
    if (tail === 'docs') return mockReadDoc(a, url.searchParams)
    if (tail === 'files') return mockFilesPage(a, url.searchParams)
    if (tail === 'draft' && method === 'DELETE') {
      if (a.head.state !== 'draft') throw new TaskApiError('action_state_invalid', 409)
      store.delete(a.head.id)
      return { status: 'deleted' }
    }
    if (tail === 'criteria') return mockCriteria(a, parts[3], method, (body ?? {}) as CriteriaReq)
    if (tail === 'dependencies') return mockDependencies(a, method, parts[3], body as { dependsOn?: DependsOn } | undefined)
    if (tail === 'start-plan') {
      await assertDependenciesMet(a)
      const slow = config.planDelayMock || Number(validationFlag('planDelayMs'))
      if (slow > 0) await new Promise((r) => setTimeout(r, slow))
      return mockPlan(a, body as Partial<StartRequest>)
    }
    if (tail === 'start') { await assertDependenciesMet(a); return mockStart(a, body as StartRequest) }
    throw new TaskApiError('not_found', 404)
  },
}

interface RenameReq { name: string; asCodename?: boolean; expectedRevision?: number; expectedTitle?: string }

/** 改名 / 补代号：代号行动改代号，普通行动（只存在于机群会话 / 结束记录里）改名称，勾「设为代号」则升级。 */
async function mockRename(id: string, req: RenameReq): Promise<RenameResult> {
  const fleet = useFleetStore()
  const { patchMockSessions, renameMockTaskRecord } = await import('./mockFeed')
  const name = (req.name ?? '').trim().replace(/\s+/g, ' ')
  const retitle = (title: string, codename?: string) => {
    patchMockSessions(fleet, (list) => list.map((s) => (s.task?.id === id ? { ...s, task: { ...s.task, title, ...(codename ? { codename } : {}) } } : s)))
    renameMockTaskRecord(id, title)
  }
  const hit = store.get(id)
  if (hit) {
    const c = mockCheck(name)
    if (!c.valid && !(c.error === 'codename_taken' && c.takenBy === id)) throw new TaskApiError(c.error!, c.error === 'codename_invalid' ? 400 : 409, c.takenBy ? { takenBy: c.takenBy } : {})
    checkReadCursor(hit, req.expectedRevision)
    if (name === hit.head.codename) return { id, title: name, codename: name, state: hit.head.state, dossierRevision: hit.head.dossierRevision, changed: false }
    checkObjectRevision(hit, 'codename', 'codename', req.expectedRevision)
    const old = hit.head.codename
    hit.head.codename = name
    hit.head.dossierRevision++
    ;(hit.revisions ??= {})['codename:codename'] = hit.head.dossierRevision
    hit.log.push({ id: hit.log.length + 1, kind: 'state', body: `代号由「${old}」改为「${name}」`, writer: 'user', at: new Date().toISOString() })
    retitle(name, name)
    return { id, title: name, codename: name, state: hit.head.state, dossierRevision: hit.head.dossierRevision, changed: true }
  }
  const mine = fleet.sessions.filter((s) => s.task?.id === id)
  const record = renameMockTaskRecord(id)
  const current = record?.title || mine[0]?.task?.title || ''
  if (!mine.length && !record) throw new TaskApiError('action_not_found', 404)
  if (req.expectedTitle != null && req.expectedTitle !== current) throw new TaskApiError('conflict', 409)
  const ended = !!record || !mine.some((s) => s.running)
  if (req.asCodename) {
    const c = mockCheck(name)
    if (!c.valid) throw new TaskApiError(c.error!, c.error === 'codename_invalid' ? 400 : 409, c.takenBy ? { takenBy: c.takenBy } : {})
    const state: ActionState = ended ? 'ended' : mine.some((s) => s.task?.role === 'main' && s.running) ? 'active' : 'unhosted'
    const a: MockAction = {
      head: { id, codename: name, state, brief: current, dossierRevision: 2, goalDoc: '目标.md', createdAt: ago(60), updatedAt: ago(0), ...(ended ? { endedAt: ago(10) } : {}) },
      refs: [], lanes: [], todos: [], log: [{ id: 1, kind: 'state', body: `补上代号「${name}」`, writer: 'user', at: new Date().toISOString() }],
      docs: [doc(id, '目标.md', current, { kind: 'goal' })],
    }
    store.set(id, a)
    retitle(name, name)
    return { id, title: name, codename: name, state, dossierRevision: 2, changed: true, promoted: true }
  }
  if (!name || [...name].length > 60) throw new TaskApiError('title_invalid', 400)
  if (name === current) return { id, title: name, state: ended ? 'ended' : 'active', dossierRevision: 0, changed: false }
  retitle(name)
  return { id, title: name, state: ended ? 'ended' : 'active', dossierRevision: 0, changed: true }
}

/** 在一段还没有行动的对话上起代号：建一条以它为主对话的代号行动；撞名什么都不建。 */
async function mockNameSession(sessionId: string, raw: string): Promise<RenameResult> {
  const fleet = useFleetStore()
  const { patchMockSessions } = await import('./mockFeed')
  const name = raw.trim().replace(/\s+/g, ' ')
  const c = mockCheck(name)
  if (!c.valid) throw new TaskApiError(c.error!, c.error === 'codename_invalid' ? 400 : 409, c.takenBy ? { takenBy: c.takenBy } : {})
  if (!fleet.sessions.some((s) => s.id === sessionId)) throw new TaskApiError('dossier_not_writable', 403)
  const id = `t_ns_${++seq}`
  store.set(id, {
    head: { id, codename: name, state: 'active', brief: '', dossierRevision: 1, goalDoc: '', createdAt: ago(0), updatedAt: ago(0) },
    refs: [], lanes: [], todos: [], log: [{ id: 1, kind: 'state', body: `这个对话起了代号「${name}」`, writer: 'user', at: new Date().toISOString() }],
    docs: [],
  })
  patchMockSessions(fleet, (list) => list.map((s) => (s.id === sessionId ? { ...s, task: { id, title: name, codename: name, role: 'main' } } : s)))
  return { id, title: name, codename: name, state: 'active', dossierRevision: 1, changed: true, promoted: true }
}

function mockCheck(name: string): CodenameCheck {
  const n = name.trim()
  if (!n || [...n].length > 12 || /^\d+$/.test(n) || /[^\p{L}\p{N} ·-]/u.test(n)) return { valid: false, error: 'codename_invalid' }
  const hit = [...store.values()].find((x) => x.head.codename.toLowerCase() === n.toLowerCase())
  if (hit) return { valid: false, codename: n, error: 'codename_taken', takenBy: hit.head.id, takenByCodename: hit.head.codename }
  return { valid: true, codename: n }
}

function mockCreateDraft(req: Record<string, unknown>): unknown {
  const c = mockCheck(String(req.codename ?? ''))
  if (!c.valid) throw new TaskApiError(c.error!, 409, c.takenBy ? { takenBy: c.takenBy } : {})
  const id = `t_dr_${++seq}`
  const goal = String(req.goal ?? '')
  const a: MockAction = {
    head: {
      id, codename: c.codename!, state: 'draft', brief: String(req.brief ?? ''), dossierRevision: 1, goalDoc: '目标.md', createdAt: ago(0), updatedAt: ago(0),
      launch: { machineId: req.machineId as string, workspace: req.workspace as string, agent: req.agent as string },
    },
    refs: [], lanes: [], todos: [], log: [{ id: 1, kind: 'state', body: '建立草稿', writer: 'user', at: ago(0) }],
    docs: [doc(id, '目标.md', goal, { kind: 'goal' })],
  }
  store.set(id, a)
  return { taskId: id, state: 'draft', codename: a.head.codename }
}

function checkReadCursor(a: MockAction, expected?: number) {
  if (expected != null && (!Number.isSafeInteger(expected) || expected < 0 || expected > a.head.dossierRevision)) {
    throw new TaskApiError('invalid_arguments', 400, { hint: '修订号比当前还新，请重新读取。' })
  }
}
function checkObjectRevision(a: MockAction, object: string, key: string, expected?: number) {
  const rev = a.revisions?.[`${object}:${key}`] ?? 0
  if (expected != null && rev > expected) throw new TaskApiError('conflict', 409, {
    dossierRevision: a.head.dossierRevision,
    conflicts: [{ object, key, yourRevision: expected, currentRevision: rev, changedAt: a.head.updatedAt, changedBy: 'user' }],
  })
}
function mockPatch(a: MockAction, req: { expectedRevision: number; ops: DossierOp[]; confirmed?: boolean }): unknown {
  if (req.expectedRevision == null) throw new TaskApiError('invalid_arguments', 400)
  checkReadCursor(a, req.expectedRevision)
  // Stage all changes so a later conflict or confirmation cannot leak a partial write.
  const staged: MockAction = JSON.parse(JSON.stringify(a))
  const changed = new Set<string>()
  const next = a.head.dossierRevision + 1
  const touch = (object: string, key: string) => {
    if (!changed.has(`${object}:${key}`)) checkObjectRevision(a, object, key, req.expectedRevision)
    changed.add(`${object}:${key}`)
    ;(staged.revisions ??= {})[`${object}:${key}`] = next
  }
  for (const op of req.ops) {
    if (op.op === 'set_brief') {
      if (staged.head.brief === (op.text ?? '')) continue
      touch('brief', 'brief'); staged.head.brief = op.text ?? ''
    } else if (op.op === 'set_goal') {
      const prev = staged.docs.find((d) => d.path === '目标.md')
      if (prev?.content === (op.text ?? '')) continue
      if (prev?.finalizedAt && !req.confirmed) throw new TaskApiError('confirmation_required', 409, { reasons: ['overwrite_finalized:目标.md'] })
      if (/sk-[A-Za-z0-9]{16,}/.test(op.text ?? '')) throw new TaskApiError('secret_like_content', 400)
      touch('doc', '目标.md')
      if (prev) (staged.history ??= []).push(prev)
      staged.docs = staged.docs.filter((d) => d.path !== '目标.md')
      staged.docs.unshift({ ...doc(a.head.id, '目标.md', op.text ?? '', { kind: 'goal', version: (prev?.version ?? 0) + 1 }), rev: next })
      staged.head.goalDoc = '目标.md'
    } else if (op.op === 'set_launch') {
      if (JSON.stringify(staged.head.launch) === JSON.stringify(op.launch)) continue
      touch('launch', 'launch'); staged.head.launch = op.launch
    } else if (op.op === 'rename') {
      const name = (op.text ?? '').trim().replace(/\s+/g, ' ')
      if (staged.head.codename === name) continue
      const c = mockCheck(name)
      if (!c.valid) throw new TaskApiError(c.error!, 409)
      touch('codename', 'codename'); staged.head.codename = name
    } else if (op.op === 'finalize') {
      for (const path of op.paths ?? []) {
        const d = staged.docs.find((d) => d.path === path)
        if (!d) throw new TaskApiError('doc_not_found', 404)
        if (d.finalizedAt) continue
        if (!req.confirmed) throw new TaskApiError('confirmation_required', 409)
        touch('doc', path); d.finalizedAt = ago(0); d.rev = next
      }
    } else if (op.op === 'upsert_todo' && op.todo) {
      const old = staged.todos.find((t) => t.id === op.todo?.id)
      if (old && old.body === op.todo.body && old.who === op.todo.who && (old.laneKey ?? '') === (op.todo.laneKey ?? '')) continue
      if (op.todo.id && !old) throw new TaskApiError('todo_not_found', 404)
      const todoId = old?.id ?? Math.max(0, ...staged.todos.map((t) => t.id)) + 1
      touch('todo', String(todoId))
      if (old) Object.assign(old, op.todo, { rev: next, version: (old.version ?? 0) + 1, updatedAt: ago(0) })
      else staged.todos.push({ ...op.todo, id: todoId, state: 'open', createdAt: ago(0), updatedAt: ago(0), version: 1, rev: next })
      changed.add('todos')
    } else {
      throw new TaskApiError('invalid_arguments', 400)
    }
  }
  if (changed.size) {
    staged.head.dossierRevision = next
    staged.head.updatedAt = ago(0)
    Object.assign(a, staged)
  }
  return { revision: a.head.dossierRevision, applied: req.ops.length, codename: a.head.codename }
}

// ── 行动概览：等你处理的事「完成了 / 撤销」「回主持一句话」，以及你亲手改达成条件 ──
// 真服务端会在这里往主持那一路送一条「用户动了待办 / 条件」的提醒；mock 只记一笔运行记录。
// ?ovConflict=1：第一次写入前，主持恰好先改过这一条——返回 409 conflict（版本已经往前走了），看静默刷新和那一句提示。
const zhNow = () => ovLang() === 'zh'
const clip = (s: string, n = 24) => ([...s].length > n ? [...s].slice(0, n).join('') + '…' : s)
let conflictArmed = config.overviewMock.conflict
function bump(a: MockAction) {
  a.head.dossierRevision++
  a.head.updatedAt = ago(0)
}
function logLine(a: MockAction, kind: string, body: string) {
  a.log.push({ id: a.log.length + 1, kind, writer: 'user', at: ago(0), body })
}

interface CriteriaReq { title?: string; detail?: string; sortOrder?: number; expectedVersion?: number }
function writeResult(a: MockAction, items: ActionCriterion[]) {
  return { items: items.map((c) => ({ ...c })), criteriaRev: a.criteria?.length ?? 0, dossierRevision: a.head.dossierRevision }
}
function mockCriteria(a: MockAction, cid: string | undefined, method: string, req: CriteriaReq): unknown {
  a.criteria ??= []
  if (!cid && method === 'POST') {
    const title = (req.title ?? '').trim()
    if (!title) throw new TaskApiError('invalid_arguments', 400)
    if (a.criteria.length >= 30) throw new TaskApiError('criteria_limit_reached', 400)
    const c: ActionCriterion = { id: `c_u${Date.now()}`, title, detail: req.detail?.trim() || undefined, state: 'pending', sortOrder: a.criteria.length, version: 1, updatedByKind: 'user', createdAt: ago(0), updatedAt: ago(0) }
    a.criteria.push(c)
    logLine(a, 'criteria', zhNow() ? `你添加了达成条件：${clip(title)}` : `You added a criterion: ${clip(title)}`)
    bump(a)
    return writeResult(a, [c])
  }
  const c = a.criteria.find((x) => x.id === cid)
  if (!c) throw new TaskApiError('criterion_not_found', 404)
  if (conflictArmed) {
    conflictArmed = false
    c.version++
    c.note = zhNow() ? '主持刚更新了进展' : 'The host just updated the progress'
    c.updatedByKind = 'session'
    c.updatedAt = ago(0)
    bump(a)
    throw new TaskApiError('conflict', 409)
  }
  if (req.expectedVersion !== c.version) throw new TaskApiError('conflict', 409)
  if (method === 'DELETE') {
    a.criteria = a.criteria.filter((x) => x.id !== cid)
    logLine(a, 'criteria', zhNow() ? `你删掉了达成条件：${clip(c.title)}` : `You removed a criterion: ${clip(c.title)}`)
    bump(a)
    return writeResult(a, [c])
  }
  if (req.title != null) c.title = req.title.trim() || c.title
  if (req.detail != null) c.detail = req.detail.trim() || undefined
  if (req.sortOrder != null) c.sortOrder = req.sortOrder
  c.version++
  c.updatedAt = ago(0)
  c.updatedByKind = 'user'
  logLine(a, 'criteria', zhNow() ? `你改了达成条件：${clip(c.title)}` : `You edited a criterion: ${clip(c.title)}`)
  bump(a)
  return writeResult(a, [c])
}

/** 用户在「等你决定」里同意了主持的修改申请：照单改「牵线」的达成条件（写入方记为这次确认）。 */
export function applyCriteriaProposal(id: string, changes: { op: 'add' | 'edit' | 'remove' | 'reorder'; from?: { title: string }; to?: { title: string } }[]) {
  const a = store.get('t_qx')
  if (!a) return
  a.criteria ??= []
  for (const c of changes) {
    if (c.op === 'add' && c.to) a.criteria.push({ id: `c_p${a.criteria.length + 1}`, title: c.to.title, state: 'pending', sortOrder: a.criteria.length, version: 1, updatedByKind: 'decision', updatedById: id, createdAt: ago(0), updatedAt: ago(0) })
    const hit: ActionCriterion | undefined = c.from ? a.criteria.find((x) => x.title === c.from!.title) : undefined
    if (c.op === 'edit' && hit && c.to) Object.assign(hit, { title: c.to.title, version: hit.version + 1, updatedByKind: 'decision', updatedById: id, updatedAt: ago(0) })
    if (c.op === 'remove' && hit) a.criteria = a.criteria.filter((x: ActionCriterion) => x !== hit)
  }
  logLine(a, 'criteria', zhNow() ? '你同意了主持对达成条件的修改' : 'You approved the host\'s change to the criteria')
  bump(a)
}

const isBinaryPath = (p: string) => /\.(png|jpe?g|gif|webp|zip|pdf)$/i.test(p)
function mockReadDoc(a: MockAction, q: URLSearchParams): DocSlice {
  const path = q.get('path') ?? ''
  const version = Number(q.get('version') ?? 0)
  const d = version ? allVersions(a, path).find((x) => x.version === version) : allVersions(a, path)[0]
  if (!d) throw new TaskApiError('doc_not_found', 404)
  const { content, ...meta } = d
  if (isBinaryPath(d.path)) return { ...meta, text: '', offset: 0, returned: 0, totalRunes: 0, truncated: false, binary: true }
  const runes = [...content]
  const offset = Number(q.get('offset') ?? 0)
  const limit = Number(q.get('limit') ?? 20000)
  const end = Math.min(runes.length, offset + limit)
  return { ...meta, text: runes.slice(offset, end).join(''), offset, returned: end - offset, totalRunes: runes.length, truncated: end < runes.length, ...(end < runes.length ? { nextOffset: end } : {}) }
}

/** 原件下载：文本给原文，图片现画一张能认出是「截图」的 PNG。 */
export async function mockDownloadDoc(taskId: string, path: string, version: number): Promise<Blob> {
  await delay()
  const d = allVersions(find(taskId), path).find((x) => x.version === version)
  if (!d) throw new TaskApiError('doc_not_found', 404)
  if (!/\.png$/i.test(path)) return new Blob([d.content], { type: 'application/octet-stream' })
  const c = document.createElement('canvas')
  c.width = 640
  c.height = 360
  const g = c.getContext('2d')
  if (g) {
    g.fillStyle = '#26323f'
    g.fillRect(0, 0, 640, 360)
    g.fillStyle = '#3f8f7f'
    g.fillRect(40, 60, 380, 10)
    g.fillStyle = '#c9a24a'
    g.fillRect(420, 60, 120, 10)
    g.fillStyle = '#cfd8e3'
    g.font = '20px sans-serif'
    g.fillText('screenshot', 40, 120)
  }
  return new Promise((resolve) => c.toBlob((b) => resolve(b ?? new Blob([], { type: 'image/png' })), 'image/png'))
}

async function mockPlan(a: MockAction, req: Partial<StartRequest>): Promise<StartPlan> {
  const fleet = useFleetStore()
  const mode = ({ draft: 'launch', unhosted: 'resume', active: 'handover', ended: 'reopen' } as const)[a.head.state]
  const machineId = req.machineId || a.head.launch?.machineId || ''
  const m = fleet.activeMachines.find((x) => x.id === machineId)
  if (!m || !req.workspace || !req.agent) throw new TaskApiError('invalid_arguments', 400)
  if (!m.online) throw new TaskApiError('agent_unavailable', 409)
  // 视觉门夹具：像服务端一样按「电脑 × 智能体」的清单严格校验，清单外的值回 400（不静默改写）。
  const strict = validationFlag('strictRunOptions') === '1'
  // OpenCode 的深度因模型而异：扁平清单恒空，档位走 modelEfforts（与真服务端的启动预览同形）。
  const oc = req.agent === 'opencode'
  const ocEfforts = oc ? buildMockEffortOptions(fleet.activeMachines).find((o) => o.machineId === machineId && o.agent === 'opencode')?.modelEfforts : undefined
  const ocModels = oc ? buildMockModelOptions(fleet.activeMachines).find((o) => o.machineId === machineId && o.agent === 'opencode')?.models ?? [] : []
  const efforts = oc ? [] : strict && req.agent !== 'claude' ? [] : MOCK_CLAUDE_EFFORTS
  const models = oc ? ocModels : req.agent === 'claude' ? MOCK_CLAUDE_MODELS : []
  if (oc && req.effort) {
    // 视觉门读这个计数：界面发出过多少次被拒的预览（归一化做对了应当是 0）。
    const rejected = !req.model ? 'effort_requires_model' : (ocEfforts?.[req.model] ?? []).includes(req.effort) ? '' : 'effort_unsupported'
    if (rejected) {
      const g = globalThis as { __kitePlanRejects?: number }
      g.__kitePlanRejects = (g.__kitePlanRejects ?? 0) + 1
      throw new TaskApiError(rejected, 400)
    }
  }
  if (!oc && strict && req.effort && !efforts.includes(req.effort)) throw new TaskApiError('effort_unsupported', 400)
  if (strict && req.model && !models.includes(req.model)) throw new TaskApiError('invalid_model', 400)
  const running = a.lanes.filter((l) => l.status === 'running').length
  const waiting = a.lanes.filter((l) => l.sessionId === 's_qx_b').length
  const warnings: string[] = []
  if (mode === 'resume') warnings.push('previous_host_may_be_online')
  if (mode === 'reopen') warnings.push('reopen_needs_new_members')
  const prev = fleet.sessions.find((s) => s.task?.id === a.head.id && s.task.role === 'main')
  return {
    mode, action: head(a),
    params: { machineId, workspace: req.workspace, agent: req.agent, model: req.model, effort: req.effort, keepPrevious: req.keepPrevious },
    machineName: m.displayName || m.hostname || m.id,
    previous: prev ? { sessionId: prev.id, machine: fleet.machineLabel(prev.machineId), agent: prev.agent, running: prev.running } : undefined,
    closesPrevious: mode === 'handover' && !req.keepPrevious && !!prev?.running,
    pack: {
      members: a.lanes.filter((l) => l.sessionId).length, running, waiting, openTodos: a.todos.filter((t) => t.state === 'open').length,
      userTodos: a.todos.filter((t) => t.state === 'open' && t.who === 'user').length, heldNotices: mode === 'resume' ? 3 : 0,
      lastLogAt: a.log.at(-1)?.at, goal: (a.docs.find((d) => d.path === '目标.md')?.content ?? '').replace(/^#.*\n+/, '').replace(/\s+/g, ' ').slice(0, 120),
    },
    concurrentSlotsRequired: 1,
    effortOptions: efforts,
    ...(ocEfforts ? { modelEfforts: ocEfforts } : {}),
    modelOptions: models,
    warnings,
  }
}

async function mockStart(a: MockAction, req: StartRequest): Promise<StartResult> {
  const fleet = useFleetStore()
  const mode = ({ draft: 'launch', unhosted: 'resume', active: 'handover', ended: 'reopen' } as const)[a.head.state]
  if (req.expectedMode && req.expectedMode !== mode) throw new TaskApiError('handoff_conflict', 409)
  const exitedOn = config.startExitedMock || validationFlag('startExited')
  if (exitedOn && exitedOn === req.machineId) {
    throw new TaskApiError('start_session_exited', 409, { machineId: req.machineId, machine: fleet.machineLabel(req.machineId), agent: req.agent, reason: 'pty_spawn_failed' })
  }
  const sid = `s_mock_${a.head.id}_${++seq}`
  const now = new Date().toISOString()
  const session = {
    id: sid, machineId: req.machineId, agent: req.agent, vendor: req.agent === 'claude' ? 'claude-code' : req.agent, workspace: req.workspace,
    title: `${req.agent} · ${a.head.codename}`, tui: true, running: true, startedVia: 'web',
    task: { id: a.head.id, title: a.head.codename, codename: a.head.codename, role: 'main' as const },
    context: { used: 6_000, window: 200_000, at: now }, startedAt: now, updatedAt: now,
  } as Session
  const { patchMockSessions } = await import('./mockFeed')
  patchMockSessions(fleet, (list) => {
    const next = list.map((s) => (s.task?.id === a.head.id && s.task.role === 'main' ? { ...s, running: req.keepPrevious ? s.running : false, task: { ...s.task, role: 'former' as const } } : s))
    next.push(session)
    return next
  })
  a.head.state = 'active'
  a.head.unhostedAt = undefined
  a.head.endedAt = undefined
  a.head.mainSessionId = sid
  a.head.dossierRevision++
  a.log.push({ id: a.log.length + 1, kind: 'handoff', body: `${({ launch: '启动', resume: '继续', handover: '换主持', reopen: '继续' })[mode]}：新主持在 ${fleet.machineLabel(req.machineId)} · ${req.agent}`, writer: 'user', at: now })
  seeded = true
  return { status: 'started', taskId: a.head.id, sessionId: sid, mode }
}

// ── 启动依赖（仅 dev）─────────────────────────────────────────────────────────
// 依赖只挂在先存下的行动上。是否满足每次现算：被等的行动结束了、里程碑关闭了、判据达成了。
// 项目管理应用读不到（?pj=down）时按「没满足、原因是读不到」处理，和真服务端一致。

interface MockDep { id: string; kind: ActionDependency['kind']; label: string; targetActionId?: string; robinProjectId?: string; milestoneId?: string; criterionCode?: string; createdAt: string }
const depStore = new Map<string, MockDep[]>()
let depSeeded = false

function seedDependencies() {
  if (depSeeded) return
  depSeeded = true
  const mk = (kind: MockDep['kind'], label: string, extra: Partial<MockDep>): MockDep => ({ id: `dp_${kind}_${(extra.targetActionId ?? extra.milestoneId ?? '') + (extra.criterionCode ?? '')}`, kind, label, createdAt: ago(40), ...extra })
  const scene = config.depMock
  const act = (id: string, label: string) => mk('action', label, { targetActionId: id })
  const ms = (project: string, id: string, label: string) => mk('milestone', label, { robinProjectId: project, milestoneId: id })
  const cr = (project: string, id: string, code: string, label: string) => mk('criterion', `${label} · ${code}`, { robinProjectId: project, milestoneId: id, criterionCode: code })
  const byScene: Record<string, MockDep[]> = {
    waiting: [act('t_qx', '牵线')],
    mixed: [act('t_qx', '牵线'), ms('p-console', 'm4', 'v1.3 · 工作台'), cr('p-console', 'm4', 'C1', 'v1.3 · 工作台')],
    ready: [act('t_gd', '归档'), ms('p-console', 'm3', 'v1.2 · 多人协作')],
    broken: [act('t_gone', '已删掉的会话'), ms('p-mobile', 'n2', 'v1.0 · 语音'), cr('p-console', 'm4', 'C3', 'v1.3 · 工作台')],
    many: [act('t_qx', '牵线'), act('t_xh', '星河'), ms('p-console', 'm4', 'v1.3 · 工作台'), ms('p-console', 'm5', 'v1.4 · 更快'), cr('p-console', 'm4', 'C5', 'v1.3 · 工作台')],
  }
  if (byScene[scene]) depStore.set('t_yh', byScene[scene])
}

async function evalDep(d: MockDep): Promise<ActionDependency> {
  const base = { ...d } as ActionDependency
  const unmet = (reason: DependencyReason): ActionDependency => ({ ...base, satisfied: false, reason })
  if (d.kind === 'action') {
    const target = store.get(d.targetActionId ?? '')
    if (!target) return unmet('target_missing')
    return target.head.state === 'ended' ? { ...base, satisfied: true } : unmet('waiting')
  }
  const res = await projectsHook().milestones(d.robinProjectId ?? '')
  if (res.state !== 'connected') return unmet('robin_unreadable')
  const m = res.milestones.find((x) => x.id === d.milestoneId)
  if (!m) return unmet('target_missing')
  if (d.kind === 'milestone') return m.status === 'closed' ? { ...base, satisfied: true } : unmet('waiting')
  const c = m.criteria.find((x) => x.code === d.criterionCode)
  if (!c) return unmet('target_missing')
  return c.met ? { ...base, satisfied: true } : unmet('waiting')
}

async function mockDependencyList(a: MockAction): Promise<ActionDependencies> {
  seedDependencies()
  if (a.head.state !== 'draft') return { dependencies: [], canLaunch: true }
  const dependencies = await Promise.all((depStore.get(a.head.id) ?? []).map(evalDep))
  return { dependencies, canLaunch: dependencies.every((d) => d.satisfied) }
}

async function assertDependenciesMet(a: MockAction) {
  const { dependencies } = await mockDependencyList(a)
  const unmet = dependencies.filter((d) => !d.satisfied)
  if (unmet.length) throw new TaskApiError('dependency_unmet', 409, { unmet })
}

async function mockDependencies(a: MockAction, method: string, depId: string | undefined, body: { dependsOn?: DependsOn } | undefined): Promise<unknown> {
  seedDependencies()
  const list = depStore.get(a.head.id) ?? []
  if (method === 'GET') return mockDependencyList(a)
  if (a.head.state !== 'draft') throw new TaskApiError('action_state_invalid', 409)
  if (method === 'DELETE') {
    const id = decodeURIComponent(depId ?? '')
    if (!list.some((d) => d.id === id)) throw new TaskApiError('dependency_not_found', 404)
    depStore.set(a.head.id, list.filter((d) => d.id !== id))
    a.head.dossierRevision++
    return { status: 'removed' }
  }
  const to = body?.dependsOn
  if (!to) throw new TaskApiError('invalid_arguments', 400)
  let dep: MockDep
  if (to.kind === 'action') {
    const target = store.get(to.actionId)
    if (!target) throw new TaskApiError('dependency_target_not_found', 404)
    if (target.head.id === a.head.id) throw new TaskApiError('dependency_cycle', 409)
    if ((depStore.get(target.head.id) ?? []).some((d) => d.kind === 'action' && d.targetActionId === a.head.id)) throw new TaskApiError('dependency_cycle', 409)
    dep = { id: `dp_action_${target.head.id}`, kind: 'action', label: target.head.codename, targetActionId: target.head.id, createdAt: new Date().toISOString() }
  } else {
    const res = await projectsHook().milestones(to.robinProjectId)
    if (res.state !== 'connected') throw new TaskApiError('robin_unavailable', 409)
    const m = res.milestones.find((x) => x.id === to.milestoneId)
    if (!m) throw new TaskApiError('dependency_target_not_found', 404)
    if (to.kind === 'criterion' && !m.criteria.some((x) => x.code === to.criterionCode)) throw new TaskApiError('dependency_target_not_found', 404)
    dep = to.kind === 'milestone'
      ? { id: `dp_milestone_${to.milestoneId}`, kind: 'milestone', label: m.name, robinProjectId: to.robinProjectId, milestoneId: to.milestoneId, createdAt: new Date().toISOString() }
      : { id: `dp_criterion_${to.milestoneId}${to.criterionCode}`, kind: 'criterion', label: `${m.name} · ${to.criterionCode}`, robinProjectId: to.robinProjectId, milestoneId: to.milestoneId, criterionCode: to.criterionCode, createdAt: new Date().toISOString() }
  }
  const exists = list.some((d) => d.id === dep.id)
  if (!exists) {
    if (list.length >= 20) throw new TaskApiError('dependency_limit_reached', 400)
    depStore.set(a.head.id, [...list, dep])
    a.head.dossierRevision++
  }
  return { dependency: await evalDep(dep), created: !exists }
}

export function codenameMockSeeded(): boolean {
  return seeded
}
// i18n-allow-block-end
