// 原型的假数据：三个产品，云鸢 v0.53.0 有 40 条验收条目。
import type { LocalText } from '../../../src/wire/events'
import type { DeliveryChoices, DeliveryFix, DeliveryItem, DeliveryProduct, DeliveryRound, DeliveryVersion, ItemStatus } from '../types'

const l = (zh: string, en: string): LocalText => ({ zh, en })
/** 前面带 ! 的是质量红线。 */
const TITLES: [string, string][] = [
  ['能从插件目录安装「产品交付」并打开', 'Product Delivery installs from the plugin catalog and opens'],
  ['!安装中途断网，不留下打不开的应用', 'Losing the network mid-install leaves no broken app behind'],
  ['继续安装时跳过已经装好的插件', 'Continuing an install skips plugins already in place'],
  ['连接知更账号后能看到自己的项目', 'Your projects appear after connecting a Robin account'],
  ['连接巡枝账号后能看到自己的项目', 'Your projects appear after connecting a Flicker account'],
  ['!先后连接两个账号，先连的那个仍然可用', 'Connecting a second account keeps the first one working'],
  ['没有关联代码仓时可以手动填写候选版本', 'A candidate can be entered by hand without a repository'],
  ['关联代码仓后自动认出最新的候选版本', 'The latest candidate is found once a repository is linked'],
  ['添加第二个产品，不影响第一个的进度', 'Adding a second product leaves the first one unchanged'],
  ['刷新页面后仍停在同一个版本和步骤', 'A page refresh returns to the same version and step'],
  ['换一台电脑打开，看到的进度一致', 'Another computer shows the same progress'],
  ['手机宽度下能完成方案确认前的全部操作', 'Everything up to plan confirmation works at phone width'],
  ['里程碑还没写时，能让智能体起草', 'An agent can draft the milestone when there is none'],
  ['发起开发后能从这里回到那段对话', 'The development session opens from here once started'],
  ['!验收由另一段对话完成，不能沿用开发对话', 'Acceptance runs in its own session, never the development one'],
  ['验收方案只能由本人确认', 'Only you can confirm the acceptance plan'],
  ['方案过期后能重新提交确认', 'An expired plan can be submitted again'],
  ['验收环境地址填错时说明原因', 'A wrong test environment address explains what to fix'],
  ['材料没交齐时显示还差几条', 'Missing material shows how many items are left'],
  ['由开发对话提交的材料有明显标记', 'Material from the development session is clearly marked'],
  ['复核结论与巡枝网页上看到的一致', 'Review results match what Flicker shows'],
  ['材料不足的条目不算作没通过', 'Items without enough material do not count as failed'],
  ['!碰到质量红线时不能发布', 'A failed red line stops the release'],
  ['没碰到质量红线时可以先发布再修', 'Without a failed red line you can release first and fix later'],
  ['选了「先修好再发」后不再出现发布按钮', 'Choosing Fix first removes the Release button'],
  ['连点两次只生成一个修复里程碑', 'Clicking twice creates only one fix milestone'],
  ['生成前能逐条改写怎样算修好', 'Each fix can be reworded before it is created'],
  ['修复里程碑带上原条目和材料链接', 'The fix milestone links to the original items and material'],
  ['!发布的提交与通过验收的不同时给出提醒', 'A release from a different commit than the accepted one is flagged'],
  ['出了新候选后，旧候选的结论不再算数', 'A new candidate no longer uses the old candidate’s result'],
  ['发布后自动切到下一个修复版本', 'The next fix version is selected after a release'],
  ['巡枝暂时打不开时不显示错误的下一步', 'No wrong next step appears while Flicker is unreachable'],
  ['停用知更插件后，说明缺什么并能启用', 'Turning off the Robin plugin shows what is missing and how to restore it'],
  ['重新启用插件后不用重新添加产品', 'Turning a plugin back on keeps your products'],
  ['!删除和花费类操作每次都会先问', 'Anything that deletes or costs money asks first every time'],
  ['切换中英文后所有文字随之变化', 'Switching language changes every piece of text'],
  ['深色模式下状态颜色仍能分清', 'Statuses stay distinguishable in dark mode'],
  ['40 条条目翻页时标题栏保持不动', 'The header stays put while paging through 40 items'],
  ['只用键盘能完成添加产品', 'A product can be added with the keyboard only'],
  ['从 v0.52.0 升级后，原有插件和账号都在', 'Plugins and accounts are intact after upgrading from v0.52.0'],
]
const clean = (s: string) => s.replace(/^!/, '')
type Make = (i: number) => Partial<DeliveryItem>
const items = (make: Make): DeliveryItem[] => TITLES.map(([zh, en], i) => ({ id: `i${i}`, title: l(clean(zh), en), redline: zh.startsWith('!'), status: 'todo', materials: 0, ...make(i) }))
const mats = (i: number) => 1 + ((i * 7) % 4)
const all = (status: ItemStatus): DeliveryItem[] => items((i) => ({ status, materials: mats(i), by: 'accept' }))
const mark = (idx: number[], status: ItemStatus, rest: ItemStatus = 'passed') => items((i) => ({ status: idx.includes(i) ? status : rest, materials: mats(i), by: 'accept' }))

const DONE: Record<number, LocalText> = {
  1: l('已修复：安装到一半断网后，应用不再出现在侧栏；重新联网能从断开处继续装完。补上能复现它的自动化测试并通过，合入发布线。', 'Fixed: after losing the network mid-install, the app no longer appears in the sidebar, and the install continues from where it stopped. An automated test that reproduces it passes and is merged into the release line.'),
  11: l('已修复：390 像素宽时弹框底部的按钮完整可见、可以点到。补上能复现它的自动化测试并通过，合入发布线。', 'Fixed: at 390 pixels wide, dialog buttons are fully visible and can be clicked. An automated test that reproduces it passes and is merged into the release line.'),
  17: l('已修复：地址不是 https 开头、缺少域名时，输入框下方分别说明原因。补上能复现它的自动化测试并通过，合入发布线。', 'Fixed: an address without https or without a domain explains the reason under the field. An automated test that reproduces it passes and is merged into the release line.'),
  36: l('已修复：深色模式下「没通过」与「无法判断」的文字对比度都不低于 4.5。补上能复现它的自动化测试并通过，合入发布线。', 'Fixed: in dark mode, “Not passed” and “Undecided” both reach a contrast of at least 4.5. An automated test that reproduces it passes and is merged into the release line.'),
}
const fixes = (idx: number[], status: DeliveryFix['status']): DeliveryFix[] => idx.map((i) => ({ id: `i${i}`, title: l(clean(TITLES[i][0]), TITLES[i][1]), redline: TITLES[i][0].startsWith('!'), done: DONE[i], status }))

const past: DeliveryRound[] = [
  { id: 'h1', at: l('12 月 20 日 18:12', 'Dec 20, 18:12'), version: 'v0.52.0', candidate: 'rc3', passed: 34, total: 34, result: 'released' },
  { id: 'h2', at: l('12 月 20 日 16:40', 'Dec 20, 16:40'), version: 'v0.52.0', candidate: 'rc3', passed: 34, total: 34, result: 'passed' },
  { id: 'h3', at: l('12 月 19 日 21:05', 'Dec 19, 21:05'), version: 'v0.52.0', candidate: 'rc2', passed: 32, total: 34, result: 'failed' },
  { id: 'h4', at: l('12 月 18 日 11:30', 'Dec 18, 11:30'), version: 'v0.52.0', candidate: 'rc1', passed: 27, total: 34, result: 'unknown' },
  { id: 'h5', at: l('12 月 11 日 19:48', 'Dec 11, 19:48'), version: 'v0.51.1', candidate: 'rc1', passed: 9, total: 9, result: 'released' },
  { id: 'h6', at: l('12 月 8 日 17:22', 'Dec 8, 17:22'), version: 'v0.51.0', candidate: 'rc2', passed: 29, total: 31, result: 'released' },
  { id: 'h7', at: l('12 月 7 日 10:16', 'Dec 7, 10:16'), version: 'v0.51.0', candidate: 'rc1', passed: 25, total: 31, result: 'failed' },
]
const round = (candidate: string, at: LocalText, passed: number, result: DeliveryRound['result']): DeliveryRound => ({ id: `n-${candidate}-${result}`, at, version: 'v0.53.0', candidate, passed, total: 40, result })
const T1 = l('今天 09:35', 'Today 09:35')
const T2 = l('今天 14:20', 'Today 14:20')
const T3 = l('今天 16:05', 'Today 16:05')
const rc1Failed = round('rc1', T1, 37, 'failed')
const V: Pick<DeliveryVersion, 'version' | 'criteria' | 'redlines'> = { version: 'v0.53.0', criteria: 12, redlines: 6 }
const rc2 = { candidate: 'rc2', candidateAt: T2 }
const base = (v: Partial<DeliveryVersion> & Pick<DeliveryVersion, 'step'>): DeliveryVersion => ({ ...V, items: [], fixes: [], history: past, ...v })

const NEXT = [11, 17, 36]
const BLOCK = [1, 11]
/** 云鸢 v0.53.0 在每个状态下的样子。 */
export const VERSIONS = {
  setup: base({ step: 'setup', criteria: 0, history: [] }),
  plan: base({ step: 'plan', criteria: 0 }),
  startDev: base({ step: 'startDev' }),
  developing: base({ step: 'developing' }),
  candidate: base({ step: 'candidate' }),
  draft: base({ step: 'draft', candidate: 'rc1', candidateAt: T1 }),
  confirm: base({ step: 'confirm', candidate: 'rc1', candidateAt: T1, items: items(() => ({})) }),
  rejected: base({ step: 'rejected', candidate: 'rc1', candidateAt: T1, items: items(() => ({})) }),
  environment: base({ step: 'environment', candidate: 'rc1', candidateAt: T1, items: items(() => ({})) }),
  verify: base({ step: 'verify', ...rc2, n: 12, items: items((i) => (i < 28 ? { status: 'submitted', materials: mats(i), by: 'accept' } : { status: 'missing' })), history: [round('rc2', T2, 0, 'open'), rc1Failed, ...past] }),
  review: base({ step: 'review', ...rc2, items: all('submitted'), history: [round('rc2', T2, 0, 'open'), rc1Failed, ...past] }),
  reviewDev: base({ step: 'review', ...rc2, byDev: 4, items: items((i) => ({ status: 'submitted', materials: mats(i), by: [2, 6, 9, 18].includes(i) ? 'dev' : 'accept' })), history: [round('rc2', T2, 0, 'open'), rc1Failed, ...past] }),
  passed: base({ step: 'passed', ...rc2, items: all('passed'), history: [round('rc2', T2, 40, 'passed'), rc1Failed, ...past] }),
  releasable: base({ step: 'releasable', ...rc2, n: 3, target: 'v0.53.1', items: mark(NEXT, 'failed'), fixes: fixes(NEXT, 'unrecorded'), history: [round('rc2', T2, 37, 'failed'), rc1Failed, ...past] }),
  mismatch: base({ step: 'mismatch', ...rc2, items: all('passed'), history: [round('rc2', T2, 40, 'passed'), rc1Failed, ...past] }),
  blocked: base({ step: 'blocked', candidate: 'rc1', candidateAt: T1, n: 2, target: 'v0.53.0', items: mark(BLOCK, 'failed'), fixes: fixes(BLOCK, 'unrecorded'), history: [round('rc1', T1, 38, 'failed'), ...past] }),
  blockedByChoice: base({ step: 'blocked', ...rc2, n: 3, target: 'v0.53.0', items: mark(NEXT, 'failed'), fixes: fixes(NEXT, 'unrecorded'), history: [round('rc2', T2, 37, 'failed'), rc1Failed, ...past] }),
  fix: base({ step: 'fix', candidate: 'rc1', candidateAt: T1, n: 2, target: 'v0.53.0', items: mark(BLOCK, 'failed'), fixes: fixes(BLOCK, 'recorded'), history: [round('rc1', T1, 38, 'failed'), ...past] }),
  reflow: base({ step: 'reflow', ...rc2, releasedAt: T3, n: 3, target: 'v0.53.1', items: mark(NEXT, 'failed'), fixes: fixes(NEXT, 'unrecorded'), history: [round('rc2', T3, 37, 'released'), round('rc2', T2, 37, 'failed'), rc1Failed, ...past] }),
  supplement: base({ step: 'supplement', ...rc2, n: 2, items: mark([10, 27], 'unknown'), history: [round('rc2', T2, 38, 'unknown'), rc1Failed, ...past] }),
  done: base({ step: 'done', ...rc2, releasedAt: T3, items: all('passed'), history: [round('rc2', T3, 40, 'released'), round('rc2', T2, 40, 'passed'), rc1Failed, ...past] }),
  next: base({ step: 'startDev', version: 'v0.53.1', criteria: 3, redlines: 0, fixes: fixes(NEXT, 'recorded') }),
  doneNoRecord: base({ step: 'done', releasedAt: T3, noRecord: true }),
  unreachable: base({ step: 'unreachable', ...rc2, source: l('巡枝', 'Flicker') }),
} satisfies Record<string, DeliveryVersion>
export type VersionKey = keyof typeof VERSIONS

const old: DeliveryVersion = {
  version: 'v0.52.0', step: 'done', criteria: 11, redlines: 6, candidate: 'rc3', releasedAt: l('12 月 20 日', 'Dec 20'), superseded: true,
  items: all('passed').slice(0, 34).map((x, i) => ({ ...x, title: l(clean(TITLES[39 - i][0]), TITLES[39 - i][1]), redline: TITLES[39 - i][0].startsWith('!') })), fixes: [], history: past,
}
const patterns = { candidatePattern: 'v*-rc*', releasePattern: 'v*' }
const lumi = (title: LocalText, i: number, redline = false): DeliveryItem => ({ id: `l${i}`, title, redline, status: i < 5 ? 'submitted' : 'missing', materials: i < 5 ? mats(i) : 0, by: i < 5 ? 'accept' : undefined })
const LUMI = [
  l('上传参考图后 3 秒内出现预览', 'A reference image previews within 3 seconds'), l('生成前显示要花多少积分', 'The credit cost is shown before generating'),
  l('生成失败自动退回积分', 'Credits are returned when generation fails'), l('同一作品可以下载原图和无水印版', 'The original and clean versions can both be downloaded'),
  l('关掉页面后任务继续，回来能看到结果', 'Jobs continue after closing the page and show up on return'), l('视频预览在手机上能全屏播放', 'Video previews play full screen on phones'),
  l('音乐时长与所选一致，误差不超过 1 秒', 'Music length matches the choice within 1 second'), l('作品可以按产品和日期筛选', 'Works can be filtered by product and date'),
]
export function products(kite: DeliveryVersion, environmentUrl: string): DeliveryProduct[] {
  return [
    { id: 'kite', name: l('云鸢', 'Kite'), milestoneProject: kite.step === 'setup' ? '' : 'kite', acceptanceProject: kite.step === 'setup' ? '' : 'kite', repo: kite.step === 'candidate' ? '' : 'lumenlanai/kite', ...patterns, environmentUrl, versions: kite.version === 'v0.53.1' ? [kite, { ...VERSIONS.reflow, step: 'done', superseded: true }, old] : [kite, old] },
    {
      id: 'lumi', name: l('萤火', 'Lumi'), milestoneProject: 'lumi', acceptanceProject: 'lumi', repo: 'lumenlanai/lumi', ...patterns, environmentUrl: 'https://lumi-test.example.com',
      versions: [{ version: 'v2.8.0', step: 'verify', criteria: 9, redlines: 2, candidate: 'rc1', candidateAt: l('今天 11:08', 'Today 11:08'), n: 3, items: LUMI.map((x, i) => lumi(x, i, i === 1 || i === 2)), fixes: [], history: [{ id: 'a', at: l('今天 11:20', 'Today 11:20'), version: 'v2.8.0', candidate: 'rc1', passed: 0, total: 8, result: 'open' }] }],
    },
    {
      id: 'deerlight', name: l('鹿灯', 'Deerlight'), milestoneProject: 'deerlight', acceptanceProject: 'deerlight', repo: 'lumenlanai/deerlight', ...patterns, environmentUrl: '',
      versions: [{ version: 'v1.14.0', step: 'developing', criteria: 7, redlines: 0, items: [], fixes: [], history: [] }],
    },
  ]
}
const named = [['kite', '云鸢'], ['lumi', '萤火'], ['deerlight', '鹿灯'], ['beemail', '信蜂']].map(([value, label]) => ({ value, label }))
export const CHOICES: DeliveryChoices = {
  milestone: named, acceptance: named,
  repo: ['kite', 'lumi', 'deerlight', 'beemail'].map((x) => ({ value: `lumenlanai/${x}`, label: `lumenlanai/${x}` })),
}
export const NAMES = { robin: l('知更', 'Robin'), flicker: l('巡枝', 'Flicker'), github: l('GitHub', 'GitHub') }
