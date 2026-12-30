// 行动概览的示例数据（只在 dev 的 mock 分支被调用）：行动「牵线」的达成条件与待办，按 ?ov= 分四种情形：
// zero 什么都没有 / two 两件事 + 十条条件（默认）/ eight 八件事（含长文本、带与不带关联、已完成的）/ done 条件全部达成 /
// writers 在 two 的基础上让条件分别由你、主持、你确认了主持的申请、智能体替你写过（看「谁更新的」四种写法）。
// 中英两套：示例数据跟着界面语言走，视觉门要看英文排版。
// 等你的待办都挂着一张决策卡（服务端要求），卡也放进「等你决定」（overviewDecisionSeeds）；没挂卡的旧待办照服务端的读法按主持记账给出。
// i18n-allow-block: 只在 dev 的 mock 分支存在，生产构建会摇掉；示例数据按语言各写一套
import type { ActionCriterion, ActionTodo, CriterionState, CriterionWriter } from './actionDossier'

const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()

type L = 'zh' | 'en'
type Pair = [zh: string, en: string]
const pick = (l: L, p: Pair) => (l === 'zh' ? p[0] : p[1])

export const GOAL_QX_EN = `# Qianxian

A small team ships the new version of its own web app: the first-run guide, the settings migration, the how-to notes and the pre-launch checks are all finished in this one action.

## Done means

- A new user sees the guide and finishes the basic setup right after first sign-in.
- Existing users keep every setting after the upgrade and do not need to sign in again.
- Every new feature has a how-to note that has been reviewed.
- All pre-launch checks pass, and a bad release can be rolled back with one click.

## Out of scope

- The redesign of the paid plans is handled separately.
`

interface CritSeed { t: Pair; d?: Pair; s: CriterionState; p?: number; n?: Pair; ev?: { label: Pair; url: string }[]; at: number }

const CRITERIA: CritSeed[] = [
  {
    t: ['新用户第一次登录就能看到引导并完成基本设置', 'A new user sees the guide and finishes the basic setup on first sign-in'],
    s: 'active', p: 60, n: ['引导和基本设置已经可用，邀请同事还在接', 'The guide and basic setup work; inviting teammates is next'], at: 42,
  },
  {
    t: ['老用户升级后设置一项不丢，不用重新登录', 'Existing users keep every setting after the upgrade and do not sign in again'],
    s: 'active', p: 40, n: ['五个设置页里三个已经迁完', 'Three of five settings pages are migrated'], at: 180,
  },
  {
    t: ['各页在真实数据上通过宽屏与窄屏、浅色与深色的检查', 'Every page passes wide, narrow, light and dark checks on real data'],
    s: 'active', n: ['账号、通知、账单三页在复查', 'Account, notifications and billing pages are being rechecked'], at: 300,
  },
  {
    t: ['导出数据时只需点一下，文件里不含别人的数据', 'Exporting data takes one click, and the file holds nobody else\'s data'],
    s: 'pending', at: 1440,
  },
  {
    t: ['上线前的检查全部通过，出问题能一键退回', 'All pre-launch checks pass, and a bad release can be rolled back with one click'],
    s: 'met', ev: [{ label: ['发布记录', 'Release record'], url: 'https://example.com/releases' }], at: 2200,
  },
  {
    t: ['登录提醒邮件不再重复发送', 'The sign-in email is no longer sent twice'],
    s: 'met', at: 2600,
  },
  {
    t: ['每个新功能都有对应的使用说明和排错说明', 'Every new feature comes with a how-to and a troubleshooting note'],
    s: 'active', p: 70, n: ['还差导出与账单两块的说明', 'Notes for export and billing are still missing'], at: 95,
  },
  {
    t: ['页面上显示的版本号和更新日期与实际一致', 'The version and update date shown in the app match the real ones'],
    s: 'met', at: 3100,
  },
  {
    t: ['换了浏览器或电脑，登录后能接着上次的位置继续', 'After switching browser or computer, signing in picks up where you left off'],
    s: 'active', p: 80, n: ['网页已完成，等最后一轮检查', 'The web part is done, waiting for a final check'], at: 25,
  },
  {
    t: ['每天早上的邮件摘要准时发出、内容和网页上一致，并能一键退订', 'The daily email digest arrives on time, matches what the web shows and can be unsubscribed in one click'],
    d: ['准时要做到：每天 8 点前发出，误差不超过 5 分钟。', 'On time means: sent before 8:00 every day, within 5 minutes.'],
    s: 'deferred', n: ['发信服务商要换，顺延到下一阶段', 'The mail provider is being switched, so this moves to the next phase'], at: 520,
  },
]

function criteria(l: L, allMet: boolean, writers = false): ActionCriterion[] {
  const list: ActionCriterion[] = CRITERIA.map((c, i) => ({
    id: `c${i + 1}`,
    title: pick(l, c.t),
    detail: c.d ? pick(l, c.d) : undefined,
    state: allMet ? 'met' : c.s,
    progress: allMet ? undefined : c.p,
    note: allMet ? undefined : c.n ? pick(l, c.n) : undefined,
    evidence: c.ev?.map((e) => ({ label: pick(l, e.label), url: e.url })),
    sortOrder: i,
    version: 3,
    updatedByKind: 'session' as CriterionWriter,
    createdAt: ago(5000),
    updatedAt: ago(allMet ? 30 + i * 7 : c.at),
  }))
  if (writers) {
    list[1].updatedByKind = 'user'
    list[3].updatedByKind = 'decision'
    list[3].updatedById = 'cc_mock1'
    list[6].updatedByKind = 'credential'
  }
  return list
}

function todo(id: number, l: L, body: Pair, extra: Partial<ActionTodo> = {}): ActionTodo {
  return { id, body: pick(l, body), who: 'user', state: 'open', version: 1, createdAt: ago(60 * id), updatedAt: ago(60 * id), ...extra }
}

function userTodos(l: L, scene: string): ActionTodo[] {
  const base: ActionTodo[] = [
    todo(1, l, ['确认安全补丁先单独发一个版本，还是并进这次发布。', 'Decide whether the security fix ships on its own or with this release.'], {
      kind: 'decide', laneKey: 'J', decisionId: 'd_qx_1', createdAt: ago(200),
    }),
    todo(2, l, ['到云服务商后台轮换密钥（之前在命令行里出现过）。', 'Rotate the key in your cloud provider console (it showed up in a command line earlier).'], {
      kind: 'external', links: [{ kind: 'url', ref: 'https://example.com/account/keys', label: pick(l, ['云服务商后台', 'Cloud console']) }], createdAt: ago(900),
      replies: [{ id: 'r1', text: pick(l, ['好，今晚弄。', 'OK, tonight.']), byKind: 'user', delivery: 'delivered', createdAt: ago(600) }],
    }),
  ]
  if (scene === 'writers') {
    base[0].replies = [{ id: 'r0', text: pick(l, ['先单独发。', 'Ship it on its own.']), byKind: 'credential', delivery: 'queued', createdAt: ago(5) }]
    return base
  }
  if (scene === 'two' || scene === '' || scene.startsWith('workspace')) return base
  if (scene === 'done') return [base[1]]
  if (scene === 'zero') return []
  return [
    ...base,
    todo(3, l, ['看一眼设置页改版的两个样例，选一个。', 'Look at the two settings page samples and pick one.'], {
      kind: 'do', laneKey: 'B', decisionId: 'd_qx_3', links: [{ kind: 'session', ref: 's_qx_b', label: pick(l, ['外壳与动效', 'Shell and motion']) }, { kind: 'doc', ref: l === 'zh' ? '报告/B.md' : 'Reports/B.md', label: pick(l, ['报告', 'Report']) }],
    }),
    todo(4, l, [
      '到域名服务商后台给状态页子域名加一条 CNAME 记录，指向新的状态页地址；改完告诉主持一声，主持会接着把证书申请和自动续期配好，再请你确认一次页面能正常打开。',
      'In your domain registrar, add a CNAME record for the status page subdomain pointing to the new status page address. Tell the host when it is done; the host will set up the certificate and auto-renewal, then ask you to confirm the page opens.',
    ], { kind: 'external' }),
    todo(5, l, ['读一下新手引导的报告，决定先合入哪一半。', 'Read the first-run guide report and decide which half to merge first.'], {
      kind: 'decide', laneKey: 'J', decisionId: 'd_qx_5', links: [{ kind: 'doc', ref: l === 'zh' ? '报告/J.md' : 'Reports/J.md', label: pick(l, ['报告', 'Report']) }],
    }),
    todo(6, l, ['在手机上重新登录一次，确认登录提醒邮件不再重复。', 'Sign in again on your phone and check that the sign-in email no longer repeats.'], { kind: 'external' }),
    todo(7, l, ['定一下这一轮的版本号。', 'Pick the version number for this round.'], { kind: 'decide', decisionId: 'd_qx_7' }),
    todo(8, l, ['给新的启动步骤提意见。', 'Comment on the new start-up steps.'], {
      kind: 'do', links: [{ kind: 'doc', ref: l === 'zh' ? '启动步骤.md' : 'Start-up steps.md', label: pick(l, ['启动步骤', 'Start-up steps']) }],
    }),
    todo(9, l, ['确认测试账号可以删掉。', 'Confirm the test account can be deleted.'], { kind: 'decide', state: 'done', doneAt: ago(50), doneBy: 'user' }),
    todo(10, l, ['在 GitHub 上接受组织邀请。', 'Accept the organization invite on GitHub.'], { kind: 'external', state: 'done', doneAt: ago(400), doneBy: 'user' }),
  ]
}

/** 「牵线」在当前情形下的待办（等你的 + 主持自己的）与达成条件。 */
export function overviewSeed(scene: string, l: L): { todos: ActionTodo[]; criteria: ActionCriterion[] } {
  const host: ActionTodo = { id: 50, body: pick(l, ['审外壳与动效的第二轮交付，通过后合入。', 'Review the second shell and motion delivery and merge if it passes.']), who: 'host', state: 'open', laneKey: 'B', createdAt: ago(30), updatedAt: ago(30) }
  const asRead = (td: ActionTodo): ActionTodo => (td.who === 'user' && !td.decisionId ? { ...td, who: 'host' } : td)
  const own = scene === 'zero' ? [] : criteria(l, scene === 'done', scene === 'writers')
  if (scene === 'handoff' && own.length) {
    const last = own[own.length - 1]!
    last.state = 'handoff'
    last.handoff = { actionId: 't_yh', reason: pick(l, ['后续会话继续', 'Continued in the next session']) }
    last.note = last.handoff.reason
  }
  return {
    todos: [...userTodos(l, scene).map(asRead), host],
    criteria: own,
  }
}

/** 概览示例里挂着决策卡的那几件：同样放进「等你决定」，分路行上的小入口才点得开。 */
export function overviewDecisionSeeds(scene: string, l: L): { id: string; question: string; laneKey?: string; createdAt: string }[] {
  return userTodos(l, scene)
    .filter((td) => td.state === 'open' && td.decisionId)
    .map((td) => ({ id: td.decisionId!, question: td.body, laneKey: td.laneKey, createdAt: td.createdAt }))
}
