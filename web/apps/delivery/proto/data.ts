// 原型的假数据：三个产品；云鸢 v0.53.0 有 30 条要求（另有 2 条已转交）、12 个对话、30 个合并请求、61 个文件。
import type { LocalText } from '../../../src/wire/events'
import type { DeliveryChoices, DeliveryFile, DeliveryFix, DeliveryItem, DeliveryJourney, DeliveryMilestone, DeliveryProduct, DeliveryPull, DeliveryRequirement, DeliveryRound, DeliveryVersion, ItemStatus } from '../types'
import { DEV, seed, at, type Seed } from './sessions'
import { versionOf } from './history'
import { ROWS } from './texts'

const l = (zh: string, en: string): LocalText => ({ zh, en })
const clean = (s: string) => s.replace(/^!/, '')
const OPEN = [1, 7, 8, 9, 13, 17, 21, 24, 26, 29, 30]
const HANDED = [27, 31]
const EVIDENCE: Record<number, string> = { 2: 'https://kite-test.example.com/checks/continue-install', 6: '候选识别-评审意见.md' }
const reqs = (open: number[]): DeliveryRequirement[] => ROWS.map(([zh, en], i) => ({ id: `r${i}`, text: l(clean(zh), en), met: !open.includes(i) && !HANDED.includes(i), handoff: HANDED.includes(i) ? l('v0.54.0', 'v0.54.0') : undefined, at: l(`12 月 ${17 + (i % 6)} 日 ${10 + (i % 9)}:${20 + i}`, `Dec ${17 + (i % 6)}, ${10 + (i % 9)}:${20 + i}`), evidence: EVIDENCE[i] }))
const mats = (i: number) => 1 + ((i * 7) % 4)
const items = (make: (i: number) => ItemStatus): DeliveryItem[] => ROWS.map(([zh, , a, b], i) => { const status = make(i); return { id: `i${i}`, title: l(a, b), redline: zh.startsWith('!'), status, materials: status === 'todo' || status === 'missing' ? 0 : mats(i), requirement: `r${i}` } }).filter((_, i) => !HANDED.includes(i))
/** 方案改过之后，旧方案留下的条目：没有原文，只剩结果。 */
const earlier = (...s: ItemStatus[]): DeliveryItem[] => s.map((status, i) => ({ id: `e${i}`, title: l('', ''), earlier: true, redline: false, status, materials: 1 }))
const all = (s: ItemStatus) => items(() => s)
const mark = (idx: number[], s: ItemStatus, rest: ItemStatus = 'passed') => items((i) => (idx.includes(i) ? s : rest))

const T1 = l('今天 09:35', 'Today 09:35'), T2 = l('今天 14:20', 'Today 14:20'), T3 = l('今天 16:05', 'Today 16:05')
const Y = (h: string) => l(`昨天 ${h}`, `Yesterday ${h}`), D = (h: string) => l(`今天 ${h}`, `Today ${h}`), B = (d: number) => l(`12 月 ${d} 日`, `Dec ${d}`)

type P = [string, string, DeliveryPull['state'], LocalText, number[]]
const PULLS: P[] = [
  ['保存时先核对有没有别人改过', 'Check for other changes before saving', 'draft', D('13:52'), [8]],
  ['刷新后停在选中的版本', 'Stay on the chosen version after a refresh', 'open', D('13:20'), [7]],
  ['装好之前不在左侧显示应用', 'Hide the app until every item is installed', 'open', D('12:48'), [1]],
  ['手机上每条要求显示成两行', 'Show each requirement in two lines on phones', 'open', D('12:31'), [9]],
  ['方案过期时不再写等你确认', 'Stop asking for confirmation once a plan expires', 'draft', D('12:05'), [13]],
  ['对照巡枝修正一条复核结果', 'Correct one review result to match Flicker', 'open', D('11:46'), [17]],
  ['缺插件时逐项说明', 'Explain each missing plugin', 'draft', D('11:30'), [26]],
  ['断网后从没装上的那项接着装', 'Resume the install from the item that failed', 'merged', D('10:58'), [1, 2]],
  ['连点两次只生成一个修复里程碑', 'Create only one fix milestone on a double click', 'merged', D('10:12'), [20]],
  ['生成前可以逐条改写', 'Let each fix be reworded first', 'merged', D('09:40'), []],
  ['新候选出来后重新计数', 'Start counting again for a new candidate', 'merged', Y('22:16'), [23]],
  ['提交不一致时给出提醒', 'Flag a release from a different commit', 'merged', Y('21:03'), [22]],
  ['先修好再发之后收起发布按钮', 'Remove Release after choosing Fix first', 'merged', Y('19:47'), [19]],
  ['没碰到红线时允许先发布', 'Allow a release when no red line failed', 'merged', Y('18:30'), []],
  ['碰到红线时不能发布', 'Stop the release on a failed red line', 'merged', Y('17:55'), [18]],
  ['材料不足单独计数', 'Count undecided items separately', 'merged', Y('16:41'), []],
  ['从要求看到验收结果', 'Show the acceptance result of a requirement', 'merged', Y('15:22'), [16]],
  ['显示还差几条材料', 'Show how many items still need material', 'merged', Y('14:08'), [15]],
  ['环境地址填错时说明原因', 'Explain a wrong environment address', 'merged', Y('11:36'), [14]],
  ['确认方案改为打开巡枝', 'Open Flicker to confirm a plan', 'merged', Y('10:20'), [12]],
  ['开发对话不能开始验收', 'Keep development sessions out of acceptance', 'merged', B(21), [11]],
  ['从应用发起的对话自动归入', 'Add sessions started here to the version', 'merged', B(21), []],
  ['让智能体起草里程碑', 'Let an agent draft the milestone', 'merged', B(21), [10]],
  ['多个产品互不影响', 'Keep products independent of each other', 'merged', B(20), []],
  ['认出最新的候选版本', 'Find the latest candidate', 'merged', B(20), [6]],
  ['手动填写候选版本', 'Enter a candidate by hand', 'merged', B(20), [5]],
  ['两个账号可以同时连着', 'Keep two accounts connected', 'merged', B(19), [3, 4]],
  ['从插件目录安装', 'Install from the plugin catalog', 'merged', B(19), [0]],
  ['试过的另一种首屏排法', 'Another first-screen layout we tried', 'closed', B(19), []],
  ['滚动时标题栏不动', 'Keep the header in place while scrolling', 'merged', B(19), []],
]
const pulls = (done = false): DeliveryPull[] => PULLS.map(([zh, en, state, t, c], i) => ({ id: `p${i}`, title: l(zh, en), state: done && state !== 'closed' ? 'merged' : state, at: t, covers: c.map((x) => `r${x}`) }))

const REPORTS = ['安装流程-断网复现.md', '复核结果对照表.md', '两台电脑进度对照.md', '手机逐页检查.md', '账号连接-改动说明.md', '候选版本识别-改动说明.md', '修复里程碑-改动说明.md', '验收衔接-改动说明.md', '首屏耗时对比.md', '深色对比度.md', '缺插件的九种情形.md', '升级前后对照.md', '规划说明.md', '本周小结.md']
const REPORT_REQ = [1, 17, 8, 9, 4, 6, 20, 11, 7, 29, 26, 31, -1, -1]
const SHOTS = ['首屏', '要求详情', '交付物', '安装进度', '缺插件', '添加产品', '历史']
const LOOKS = ['浅色', '深色', '手机', '英文']
const CHECKS = ['安装', '首屏', '窄屏', '下一步', '插件状态', '发布之后', '键盘', '账号', '候选', '升级']
const REVIEWS = ['首屏', '安装流程', '保存冲突', '手机布局', '方案过期', '修复里程碑', '候选识别', '账号连接']
const F = (folder: LocalText) => (name: string, kind: DeliveryFile['kind'], size: string, t: LocalText, covers: number[], i: number): DeliveryFile => ({ id: `${folder.en}${i}`, folder, name, kind, size, at: t, covers: covers.filter((x) => x >= 0).map((x) => `r${x}`) })
const report = F(l('报告', 'Reports')), shot = F(l('截图', 'Captures')), check = F(l('检查记录', 'Check records')), review = F(l('评审', 'Reviews'))
const SHOT_REQ = [8, 16, -1, 1, 26, 30, -1]
const FILES: DeliveryFile[] = [
  ...REPORTS.map((n, i) => report(n, 'text', `${4 + ((i * 5) % 13)} KB`, D(`${13 - Math.floor(i / 3)}:${10 + i * 3}`), [REPORT_REQ[i]], i)),
  ...SHOTS.flatMap((s, i) => LOOKS.map((k, j) => shot(`${s}-${k}.png`, 'image', `${120 + ((i * 37 + j * 53) % 190)} KB`, D(`${12 - i % 4}:${12 + j * 11}`), [SHOT_REQ[i], j === 2 ? 9 : -1, j === 1 ? 29 : -1], i * 4 + j))),
  ...CHECKS.map((s, i) => check(`${s}-检查结果.txt`, 'text', `${2 + (i % 5)} KB`, D(`${13 - (i % 5)}:${15 + i * 4}`), [], i)),
  check('首屏-操作录屏.zip', 'other', '18 MB', D('13:44'), [], 99),
  ...REVIEWS.map((s, i) => review(`${s}-评审意见.md`, 'text', `${3 + (i % 4)} KB`, Y(`${20 - i}:${12 + i * 5}`), [], i)),
]
const packages = (rc: string) => ['mac-arm64.dmg', 'mac-x64.dmg', 'windows-x64.exe', 'windows-arm64.exe', 'linux-x64.AppImage', 'linux-arm64.AppImage', 'android.apk', 'checksums.txt'].map((n, i) => ({ id: `k${i}`, name: `Kite-0.53.0${rc && `-${rc}`}-${n}`, size: ['142 MB', '149 MB', '128 MB', '131 MB', '136 MB', '133 MB', '88 MB', '1 KB'][i] }))

const DONE: Record<number, LocalText> = {
  1: l('安装到一半断网后，应用不再出现在左侧；重新联网能从断开处继续装完。补上能复现它的自动化检查并通过。', 'After losing the network mid-install, the app no longer appears in the sidebar and the install continues from where it stopped. An automated check that reproduces it passes.'),
  9: l('390 宽时弹框底部的按钮完整可见、可以点到。补上能复现它的自动化检查并通过。', 'At 390 wide, dialog buttons are fully visible and can be pressed. An automated check that reproduces it passes.'),
  14: l('地址不是 https 开头、缺少域名时，输入框下方分别说明原因。补上能复现它的自动化检查并通过。', 'An address without https or without a domain explains the reason under the field. An automated check that reproduces it passes.'),
  29: l('深色模式下「没通过」与「下不了结论」的文字对比度都不低于 4.5。补上能复现它的自动化检查并通过。', 'In dark mode, “Didn’t pass” and “Undecided” both reach a contrast of at least 4.5. An automated check that reproduces it passes.'),
}
const fixes = (idx: number[], status: DeliveryFix['status']): DeliveryFix[] => idx.map((i) => ({ id: `i${i}`, title: l(ROWS[i][2], ROWS[i][3]), redline: ROWS[i][0].startsWith('!'), done: DONE[i], status }))
const NEXT = [9, 14, 29]
const BLOCK = [1, 9]

function round(id: string, t: LocalText, version: string, candidate: string, total: number, bad: number[], result: DeliveryRound['result'], open?: ItemStatus): DeliveryRound {
  const list = (open ? all(open) : mark(bad, result === 'unknown' ? 'unknown' : 'failed')).slice(0, total)
  return { id, at: t, version, candidate, total, passed: list.filter((i) => i.status === 'passed').length, result, items: id.startsWith('n-rc1') ? [...list, ...earlier('passed', 'failed')] : list }
}
const at2 = (d: number, h: string) => l(`12 月 ${d} 日 ${h}`, `Dec ${d}, ${h}`)
const past: DeliveryRound[] = [
  round('h1', at2(20, '18:12'), 'v0.52.0', 'rc3', 30, [], 'released'), round('h2', at2(20, '16:40'), 'v0.52.0', 'rc3', 30, [], 'passed'),
  round('h3', at2(19, '21:05'), 'v0.52.0', 'rc2', 30, [6, 17], 'failed'), round('h4', at2(18, '11:30'), 'v0.52.0', 'rc1', 30, [3, 4, 9, 13, 18, 20, 29], 'unknown'),
  round('h5', at2(11, '19:48'), 'v0.51.1', 'rc1', 9, [], 'released'), round('h6', at2(8, '17:22'), 'v0.51.0', 'rc2', 28, [8, 24], 'released'), round('h7', at2(7, '10:16'), 'v0.51.0', 'rc1', 28, [2, 8, 11, 15, 24, 26], 'failed'),
]
const now = (rc: string, t: LocalText, bad: number[], result: DeliveryRound['result'], open?: ItemStatus) => round(`n-${rc}-${result}`, t, 'v0.53.0', rc, 30, bad, result, open)
const rc1Failed = now('rc1', T1, BLOCK, 'failed')

/** 一个版本加上它的对话脚本；真正的对话内容按节拍现算。 */
export interface Draft extends Omit<DeliveryVersion, 'sessions'> { seeds: Seed[] }
const planDone = seed('plan')
const allDev = () => DEV.map((id) => seed(id))
const ended = () => DEV.map((id, i) => seed(id, { state: 'ended', reason: undefined, minutes: 90 + i * 35, covers: id === 'keyboard' ? ['r30'] : seed(id).covers, ...(id === 'keyboard' ? { script: [['从打开弹框到保存，全程没有碰鼠标，走通了。', 'Went from opening the form to saving without touching the mouse.']] as Seed['script'] } : {}) }))
const base = (v: Partial<Draft> & Pick<Draft, 'step'>): Draft => ({ version: 'v0.53.0', requirements: reqs(OPEN), daily: [0, 3, 4, 2, 2, 4, 4], seeds: [], todos: [], pulls: [], packages: [], files: [], items: [], fixes: [], history: past, ...v })
const work = { pulls: pulls(), files: FILES }
const built = { requirements: reqs([]), pulls: pulls(true), files: FILES, seeds: [...ended(), planDone] }
const withAccept = (over: Partial<Seed> = {}) => [...built.seeds, seed('accept', over)]
const rc1 = { ...built, candidate: 'rc1', candidateAt: T1, packages: packages('rc1') }
const rc2 = { ...built, candidate: 'rc2', candidateAt: T2, packages: packages('rc2'), history: [now('rc2', T2, [], 'open', 'submitted'), rc1Failed, ...past] }
const acceptDone = { state: 'ended', minutes: 25 } as const
const todo = [{ id: 'todo1', title: l('确认升级说明里要不要提旧版本停用的日期', 'Decide whether the upgrade notes mention when the old version stops'), from: l('v0.53.0 收尾', 'Finishing v0.53.0'), minutes: 74 }]
const develop = base({ step: 'develop', ...work, seeds: [...allDev(), planDone], todos: [] })
const rcFail = { ...rc2, seeds: withAccept(acceptDone), target: 'v0.53.1', n: 3, items: mark(NEXT, 'failed'), fixes: fixes(NEXT, 'unrecorded'), history: [now('rc2', T2, NEXT, 'failed'), rc1Failed, ...past] }
const blocked = { ...rc1, seeds: withAccept(acceptDone), n: 2, target: 'v0.53.0', items: mark(BLOCK, 'failed'), fixes: fixes(BLOCK, 'unrecorded'), history: [rc1Failed, ...past] }
const passedAll = { ...rc2, seeds: withAccept(acceptDone), items: all('passed'), history: [now('rc2', T2, [], 'passed'), rc1Failed, ...past] }
const fixReqs = (idx: number[]): DeliveryRequirement[] => idx.map((i) => ({ id: `f${i}`, text: DONE[i], met: false }))
const review2 = { ...rc2, seeds: withAccept(acceptDone), items: all('submitted') }

const calmSeeds = develop.seeds.map((s) => (s.state === 'waiting' ? { ...s, state: 'running' as const, reason: undefined, script: s.script && s.script.slice(0, -1) } : s))

const verifying = items((i) => (i < 22 ? 'submitted' : 'missing'))
/** 很多对话、很长的文字、要处理的没取全。 */
const LONG = l('在两台不同系统的电脑上同时打开同一个产品，其中一台在半小时内多次断网又恢复，另一台一直在线并持续修改版本和候选，两边最后看到的四段进度、每条要求的状态和验收数字都逐项一致，而且谁都没有丢掉自己的修改', 'With the same product open on two computers running different systems, one losing and regaining its connection several times within half an hour while the other stays online and keeps changing versions and candidates, both end up showing the same progress for all four stages, the same status for every requirement and the same acceptance figures, and neither loses its own changes')
const many: Draft = {
  ...develop, todosMore: true, requirements: develop.requirements.map((r) => (r.id === 'r8' ? { ...r, text: LONG } : r)),
  seeds: [
    ...develop.seeds.map((s) => (s.id === 'home' ? { ...s, title: l('首屏与刷新：两台电脑同时修改时怎样合并，断网恢复之后怎样补上中间错过的内容', 'First screen and refresh: merging edits from two computers and catching up after a lost connection') } : s)),
    seed('o3', { id: 'gone', state: 'unavailable' }),
    ...Array.from({ length: 47 }, (_, i) => { const s = seed(DEV[i % DEV.length]); return { ...s, id: `x${i}`, title: l(`${s.title.zh} ${i + 2}`, `${s.title.en} ${i + 2}`), state: i < 18 ? ('waiting' as const) : ('ended' as const), reason: i < 18 ? (['answer', 'approval', 'choice', 'result'] as const)[i % 4] : undefined, minutes: 30 + i * 13 } }),
  ],
}

/** 云鸢这一版在每个状态下的样子。 */
export const VERSIONS = {
  setup: base({ step: 'setup', daily: undefined, requirements: [], history: [] }),
  plan: base({ step: 'plan', daily: undefined, requirements: [] }),
  planning: base({ step: 'plan', daily: undefined, requirements: [], seeds: [seed('plan', { state: 'running', minutes: 12 })] }),
  develop,
  devCalm: { ...develop, seeds: calmSeeds },
  devStuck: { ...develop, seeds: calmSeeds.map((s) => (s.id === 'missing' ? { ...s, state: 'stalled' as const, minutes: 48 } : s)) },
  devMore: { ...develop, todos: todo },
  devIdle: base({ step: 'develop', ...work, seeds: [...DEV.map((id, i) => seed(id, { state: id === 'install' ? 'stalled' : 'ended', reason: undefined, minutes: 20 + i * 31 })), planDone] }),
  devEmpty: base({ step: 'develop', daily: undefined, requirements: reqs(ROWS.map((_, i) => i).filter((i) => !HANDED.includes(i))), seeds: [planDone] }),
  devUnmatched: { ...develop, seeds: develop.seeds.map((s) => ({ ...s, covers: [] })) },
  devMet: base({ step: 'develop', ...built }),
  devOffline: { ...develop, seeds: develop.seeds.map((s) => (s.machine.en === 'Study PC' && ['running', 'waiting'].includes(s.state) ? { ...s, state: 'offline' as const, reason: undefined, minutes: 4 } : s)) },
  loading: { ...develop, loading: true },
  candidate: base({ step: 'candidate', ...built, noRepo: true, pulls: [] }),
  draft: base({ step: 'draft', ...rc1 }),
  sameSession: base({ step: 'sameSession', ...rc1 }),
  confirm: base({ step: 'confirm', ...rc1, items: all('todo'), seeds: withAccept({ state: 'idle', minutes: 8, script: [['方案写好了：30 条，其中 6 条碰到就不能发布。每条都写明怎么做、看到什么算通过。', 'The plan is ready: 30 items, 6 of which stop a release if they fail. Each says what to do and what counts as a pass.'], ['› 提交 验收方案', '› Submit the acceptance plan'], ['已经交给你确认。确认之后我就开始逐条验收。', 'It’s with you to confirm. I’ll start going through it as soon as you do.']] }) }),
  rejected: base({ step: 'rejected', ...rc1, items: all('todo'), seeds: withAccept({ state: 'idle', minutes: 31, script: [['方案被退回：你希望手机上的条目用真手机做，不用缩小的窗口代替。', 'The plan came back: you want the phone items done on a real phone, not a resized window.'], ['› 编辑 手机相关的 3 条', '› Edit the 3 phone items'], ['改好了，等你看过再提交。', 'Updated. I’ll resubmit once you’ve had a look.']] }) }),
  environment: base({ step: 'environment', ...rc1, items: all('todo'), seeds: withAccept({ state: 'idle', minutes: 3, script: [['方案已确认。还缺一个能打开的验收环境，填好地址后我就开始。', 'The plan is confirmed. I still need a test environment I can open. Enter its address and I’ll begin.']] }) }),
  verify: base({ step: 'verify', ...rc2, seeds: withAccept(), n: 8, items: verifying }),
  review: base({ step: 'review', ...review2 }),
  supplement: base({ step: 'supplement', ...rc2, seeds: withAccept(acceptDone), n: 2, items: mark([8, 21], 'unknown'), history: [now('rc2', T2, [8, 21], 'unknown'), rc1Failed, ...past] }),
  mismatch: base({ step: 'mismatch', ...passedAll }),
  blocked: base({ step: 'blocked', ...blocked }),
  blockedByChoice: base({ step: 'blocked', ...rcFail, target: 'v0.53.0' }),
  fix: base({ step: 'fix', ...blocked, requirements: [...reqs([]).slice(2), ...fixReqs(BLOCK)], fixes: fixes(BLOCK, 'recorded') }),
  passed: base({ step: 'passed', ...passedAll }),
  releasable: base({ step: 'releasable', ...rcFail }),
  reflow: base({ step: 'reflow', ...rcFail, releasedAt: T3, packages: packages(''), history: [now('rc2', T3, NEXT, 'released'), now('rc2', T2, NEXT, 'failed'), rc1Failed, ...past] }),
  done: base({ step: 'done', ...passedAll, releasedAt: T3, packages: packages(''), history: [now('rc2', T3, [], 'released'), now('rc2', T2, [], 'passed'), rc1Failed, ...past] }),
  doneNoRecord: base({ step: 'done', ...rc2, releasedAt: T3, packages: packages(''), noRecord: true, history: past }),
  next: base({ step: 'develop', daily: undefined, version: 'v0.53.1', requirements: fixReqs(NEXT), fixes: fixes(NEXT, 'recorded') }),
  noRobin: { ...develop, failed: { robin: true } },
  noFlicker: base({ step: 'verify', ...rc2, seeds: withAccept(), n: 8, failed: { flicker: true } }),
  noGithub: { ...develop, failed: { github: true } },
  noKite: { ...develop, failed: { kite: true } },
  denied: { ...develop, denied: { sessions: true, files: true } },
  deniedFiles: { ...develop, denied: { files: true } },
  deniedVerify: base({ step: 'verify', ...rc2, seeds: withAccept(), n: 8, items: verifying, denied: { sessions: true } }),
  noPacks: base({ step: 'draft', ...rc1, packages: [] }),
  amended: base({ step: 'verify', ...rc2, seeds: withAccept(), n: 8, items: [...verifying, ...earlier('submitted', 'submitted', 'failed')] }),
  many,
  stale: { ...develop, failed: { kite: l('14:02', '14:02'), robin: l('13:58', '13:58') } },
} satisfies Record<string, Draft>
export type VersionKey = keyof typeof VERSIONS
export const live = ({ seeds, ...v }: Draft, tick: number): DeliveryVersion => ({ ...v, sessions: seeds.map((s) => at(s, tick)) })

const patterns = { branchPattern: 'release/v*', candidatePattern: 'v*-rc*', releasePattern: 'v*' }
const LUMI: [string, string][] = [
  ['上传参考图后 3 秒内出现预览', 'A reference image previews within 3 seconds'], ['生成前显示要花多少积分', 'The credit cost is shown before generating'], ['生成失败自动退回积分', 'Credits are returned when generation fails'],
  ['同一作品可以下载原图和无水印版', 'The original and clean versions can both be downloaded'], ['关掉页面后任务继续，回来能看到结果', 'Jobs continue after closing the page and show up on return'], ['视频预览在手机上能全屏播放', 'Video previews play full screen on phones'],
  ['音乐时长与所选一致，误差不超过 1 秒', 'Music length matches the choice within 1 second'], ['作品可以按产品和日期筛选', 'Works can be filtered by product and date'],
]
const DEER: [string, string][] = [['笔记可以按日期回看', 'Notes can be browsed by date'], ['长笔记打开不超过 1 秒', 'Long notes open within 1 second'], ['离线写的内容联网后不丢', 'Offline writing survives going back online'], ['搜索能找到图片里的文字', 'Search finds text inside images'], ['导出后格式不变', 'Formatting survives an export'], ['分享链接可以随时收回', 'Shared links can be taken back any time'], ['深色下图片不刺眼', 'Images are easy on the eyes in dark mode']]
const req = (rows: [string, string][], met: number): DeliveryRequirement[] => rows.map(([zh, en], i) => ({ id: `r${i}`, text: l(zh, en), met: i < met }))
const lumi: Draft = {
  ...base({ step: 'verify', daily: [1, 2, 0, 3, 1, 1, 0] }), version: 'v2.8.0', requirements: req(LUMI, 8), candidate: 'rc1', candidateAt: l('今天 11:08', 'Today 11:08'), n: 3,
  seeds: [seed('accept', { id: 'lumi-a', title: l('v2.8.0 验收', 'Acceptance of v2.8.0'), minutes: 33, from: 3, script: [['› 生成 一段 30 秒的音乐', '› Generate 30 seconds of music'], ['实际 30.4 秒，在允许范围内。', 'It came out at 30.4 seconds, within the limit.'], ['› 提交 1 份材料', '› Submit 1 file'], ['故意让一次生成失败，积分 6 秒后退回来了。', 'I made one generation fail on purpose. The credits came back after 6 seconds.'], ['› 截图 积分记录', '› Capture the credit history'], ['接着看关掉页面后任务会不会继续。', 'Next, whether a job keeps going after the page is closed.']] }), seed('accounts', { id: 'lumi-d', title: l('积分退回', 'Credit returns'), covers: ['r1', 'r2'] })],
  items: LUMI.map(([zh, en], i) => ({ id: `i${i}`, title: l(zh, en), redline: i === 1 || i === 2, status: i < 5 ? 'submitted' : 'missing', materials: i < 5 ? mats(i) : 0, requirement: `r${i}` })), history: [],
}
const deer: Draft = {
  ...base({ step: 'develop', daily: [0, 0, 1, 0, 1, 0, 1] }), version: 'v1.14.0', requirements: req(DEER, 3), history: [],
  seeds: [
    seed('phone', { id: 'deer-a', title: l('图片里的文字搜索', 'Search text inside images'), covers: ['r3'], minutes: 38, from: 3, pace: 2, script: [['先用 200 张图试：中文识别得准，手写的差一些。', 'Trying 200 images first: printed text is accurate, handwriting less so.'], ['› 编辑 识别后的索引', '› Edit the index after recognition'], ['› 运行 搜索的检查', '› Run the search checks'], ['搜「发票」能找到 12 张里的 11 张，漏的那张太模糊。', 'Searching “invoice” finds 11 of 12. The one it missed is too blurry.'], ['› 编辑 模糊图片的处理', '› Edit how blurry images are handled']] }),
    seed('expire', { id: 'deer-b', title: l('导出格式', 'Export formatting'), covers: ['r4'], minutes: 11, from: 2, pace: 2, script: [['表格导出后列宽会变，正在比对两边的数值。', 'Column widths change on export. Comparing the values on both sides.'], ['› 编辑 表格导出', '› Edit table export'], ['› 运行 导出的检查', '› Run the export checks'], ['列宽现在一致，图片说明还少一行。', 'Widths match now. Image captions still lose one line.']] }),
  ],
}
const some = (minor: number[], major: number): DeliveryMilestone[] => minor.map((m, i) => ({ id: `${major}.${m}`, version: `v${major}.${m}.0`, name: i ? l('更快、更稳', 'Faster and steadier') : l('第一个公开的版本', 'The first public version'), status: 'released', met: 6 + i, total: 6 + i, releasedAt: `2026-${String(3 + i * 2).padStart(2, '0')}-${10 + i * 3}` }))
/** seen：历程上正在看的那一版，不在手边时照里程碑拼出来 */
export function products(kite: Draft, environmentUrl: string, tick: number, journey: DeliveryJourney, seen: string): DeliveryProduct[] {
  const bare = kite.step === 'setup'
  const mine = kite.version === 'v0.53.1' ? [kite, { ...VERSIONS.reflow, step: 'done' as const, superseded: true }] : [kite]
  const extra = (have: Draft[], items: DeliveryMilestone[]) => items.filter((m) => m.version === seen && m.status !== 'abandoned' && !have.some((v) => v.version === seen)).map(versionOf)
  return [
    { id: 'kite', name: l('云鸢', 'Kite'), milestoneProject: bare ? '' : 'kite', acceptanceProject: bare ? '' : 'kite', repo: kite.noRepo ? '' : 'lumenlanai/kite', ...patterns, environmentUrl, versions: [...mine.map((v) => live(v, tick)), ...extra(mine, journey.items)], journey },
    { id: 'lumi', name: l('萤火', 'Lumi'), milestoneProject: 'lumi', acceptanceProject: 'lumi', repo: 'lumenlanai/lumi', ...patterns, environmentUrl: 'https://lumi-test.example.com', versions: [live(lumi, tick), ...extra([lumi], some([4, 5, 6, 7], 2))], journey: { items: some([4, 5, 6, 7], 2) } },
    { id: 'deerlight', name: l('鹿灯', 'Deerlight'), milestoneProject: 'deerlight', acceptanceProject: 'deerlight', repo: 'lumenlanai/deerlight', ...patterns, environmentUrl: '', versions: [live(deer, tick)], journey: { items: [] } },
  ]
}
const named = [['kite', '云鸢'], ['lumi', '萤火'], ['deerlight', '鹿灯'], ['beemail', '信蜂']].map(([value, label]) => ({ value, label }))
export const CHOICES: DeliveryChoices = {
  milestone: named, acceptance: named,
  repo: ['kite', 'lumi', 'deerlight', 'beemail'].map((x) => ({ value: `lumenlanai/${x}`, label: `lumenlanai/${x}` })),
}
export const NAMES = { robin: l('知更', 'Robin'), flicker: l('巡枝', 'Flicker'), github: l('GitHub', 'GitHub') }
