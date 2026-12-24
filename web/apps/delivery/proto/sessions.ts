// 原型的假对话。每句前面带 › 的是动作，带 ? 的是在问用户，其余是智能体自己写的话。
import type { LocalText } from '../../../src/wire/events'
import type { DeliverySession, OutputLine } from '../types'

const l = (zh: string, en: string): LocalText => ({ zh, en })
const HOME = l('书房电脑', 'Study PC'), OFFICE = l('办公室电脑', 'Office PC'), MINI = l('客厅 Mac', 'Living room Mac')
type Script = [string, string][]
const r = (...n: number[]) => n.map((i) => `r${i}`)
interface Seed extends Omit<DeliverySession, 'lines'> { script: Script | null; from?: number; pace?: number }

const SEEDS: Seed[] = [
  {
    id: 'home', title: l('首屏与刷新', 'First screen and refresh'), agent: 'Claude', machine: HOME, role: 'dev', covers: r(9, 10), state: 'running', minutes: 42, from: 7, pace: 1, script: [
      ['先看刷新后为什么会跳回最新版本：选中的版本只记在页面里，没有存下来。', 'First, why a refresh jumps back to the newest version: the choice only lives in the page and is never saved.'],
      ['› 查看 版本下拉', '› Read the version picker'],
      ['› 编辑 应用数据的读写', '› Edit how app data is saved and loaded'],
      ['选中的版本现在会一起存进应用数据，换电脑打开也能读到。', 'The chosen version is now saved with the app data, so another computer reads it too.'],
      ['› 运行 首屏的检查', '› Run the first-screen checks'],
      ['14 项里有 1 项没过：两台电脑同时改时，后写的会盖掉先写的。', '1 of 14 checks failed: when two computers save at once, the later one overwrites the earlier.'],
      ['› 编辑 保存时的冲突处理', '› Edit conflict handling on save'],
      ['保存前会先核对有没有别人改过；改过就重新读一次再合并，不直接覆盖。', 'Saving now checks whether someone else changed it first. If so, it reads again and merges instead of overwriting.'],
      ['› 运行 首屏的检查', '› Run the first-screen checks'],
      ['14 项全部通过。接着用两台电脑真的点一遍，看进度是不是逐项一致。', 'All 14 pass. Next I’ll click through on two real computers and compare the progress figure by figure.'],
      ['› 打开 办公室电脑上的应用', '› Open the app on the office PC'],
      ['规划、开发两段一致，验收那段差了几秒才更新，在允许范围内。', 'Plan and Build match. Accept caught up a few seconds later, which is within what we allow.'],
      ['› 编辑 刷新间隔的说明', '› Edit the note on refresh intervals'],
      ['再补一个用例：在 v0.53.1 上刷新三次，每次都要停在 v0.53.1。', 'Adding one more case: refresh three times on v0.53.1 and stay on v0.53.1 each time.'],
      ['› 运行 新增的用例', '› Run the new case'],
      ['通过了。把改动整理成一个合并请求，说明里写清两台电脑的对照结果。', 'It passes. I’ll put this into one pull request, with the two-computer comparison in the description.'],
      ['› 提交 改动', '› Commit the changes'],
      ['顺手看了一眼启动耗时：首屏从 1.8 秒降到 1.1 秒，因为少读了一次版本列表。', 'I also looked at start-up time: the first screen went from 1.8 to 1.1 seconds because the version list is read once less.'],
    ],
  },
  {
    id: 'install', title: l('安装流程', 'Install flow'), agent: 'Claude', machine: HOME, role: 'dev', covers: r(1), state: 'waiting', reason: 'choice', minutes: 18, script: [
      ['断网后装到一半的情形复现出来了：左侧会留下一个点不开的图标。', 'I reproduced the half-finished install after losing the network: an icon that won’t open is left in the sidebar.'],
      ['› 编辑 安装进度', '› Edit install progress'],
      ['现在三项全部装好之前，左侧不会出现「产品交付」。断线重连后从没装上的那一项接着来。', 'Product Delivery no longer appears until all three items are in place. After reconnecting, it continues from the one that failed.'],
      ['› 运行 安装的检查', '› Run the install checks'],
      ['9 项都过了。还有一处要你定。', 'All 9 pass. One thing needs your call.'],
      ['? 装到一半关掉窗口再回来，想要哪一种？A 自动接着装；B 停在原处，等你点「继续安装」。我倾向 B，免得在你不知情时继续下载。', '? If you close the window mid-install and come back, which do you want? A: continue on its own. B: stay put until you choose Continue. I lean towards B, so nothing downloads without you knowing.'],
    ],
  },
  {
    id: 'review', title: l('复核结果对照', 'Review results'), agent: 'Codex', machine: OFFICE, role: 'dev', covers: r(20), state: 'waiting', reason: 'result', minutes: 6, script: [
      ['抽了 10 条，和巡枝网页逐条对照。', 'I picked 10 items and compared each with Flicker.'],
      ['› 打开 巡枝里的上一轮验收', '› Open the previous round in Flicker'],
      ['9 条一致。剩下 1 条在巡枝里是「下不了结论」，这边原先写成了没通过，已经改正。', '9 match. The last one is Undecided in Flicker but we showed it as not passed. That’s corrected.'],
      ['› 新增 对照表', '› Add the comparison table'],
      ['? 对照表放在「报告」文件夹里了，请看一眼第 7 行的写法是否合适。', '? The table is in the Reports folder. Please check whether row 7 reads right to you.'],
    ],
  },
  {
    id: 'phone', title: l('手机与深色', 'Phone and dark mode'), agent: 'Claude', machine: MINI, role: 'dev', covers: r(11, 36), state: 'running', minutes: 27, from: 5, pace: 2, script: [
      ['在 390 宽下逐页看：标题栏放得下，表格那一页要横向滑，先改它。', 'Going page by page at 390 wide: the header fits, but the table needs sideways scrolling. Fixing that first.'],
      ['› 编辑 表格的窄屏样式', '› Edit the table’s narrow layout'],
      ['每条改成两行：上面是要求，下面是谁在做、产出了什么。', 'Each row is now two lines: the requirement on top, who’s on it and the output below.'],
      ['› 截图 首屏、要求、交付物', '› Capture the first screen, requirements and output'],
      ['深色下「没通过」和「下不了结论」太接近，红色要再亮一点。', 'In dark mode, Didn’t pass and Undecided look too similar. The red needs to be a little brighter.'],
      ['› 编辑 深色下的状态颜色', '› Edit the dark status colours'],
      ['文字对比度现在是 5.2 和 7.1，两种都看得清。', 'Text contrast is now 5.2 and 7.1. Both read clearly.'],
      ['› 截图 深色的三个页面', '› Capture three pages in dark mode'],
      ['对着截图看，切换对话的下拉离边太近，挪开 8 像素。', 'From the captures, the session picker sits too close to the edge. Moving it 8 pixels in.'],
      ['› 运行 窄屏的检查', '› Run the narrow-screen checks'],
      ['6 个页面都只有一条滚动条，没有被截断的按钮。', 'All 6 pages have a single scrollbar and no clipped buttons.'],
      ['再用真手机打开一次，确认弹框底部的按钮不会被键盘挡住。', 'One more pass on a real phone to make sure the keyboard doesn’t cover the dialog buttons.'],
    ],
  },
  {
    id: 'expire', title: l('方案过期后重交', 'Resubmitting expired plans'), agent: 'Codex', machine: OFFICE, role: 'dev', covers: r(16), state: 'running', minutes: 15, from: 4, pace: 2, script: [
      ['方案过期后，应用仍显示「等你确认」，这不对。', 'After a plan expires, the app still says it’s waiting for you. That’s wrong.'],
      ['› 查看 确认状态的读取', '› Read how confirmation status is loaded'],
      ['原来只读了「有没有提交」，没有读「是不是还有效」。', 'It only checked whether a plan was submitted, not whether it’s still valid.'],
      ['› 编辑 下一步的判断', '› Edit how the next step is decided'],
      ['过期和被拒现在是同一种提示，主按钮是「打开对话」。', 'Expired and declined now show the same message, with Open session as the main button.'],
      ['› 运行 下一步的检查', '› Run the next-step checks'],
      ['23 种情形里有 2 种要更新预期，都是过期这一类，改的是期望值里写错的那句。', '2 of 23 cases need new expectations, both about expiry. The wording expected there was wrong.'],
      ['› 运行 下一步的检查', '› Run the next-step checks'],
      ['23 种都对上了。再补一种：过期后重新提交，提示要变回等你确认。', 'All 23 match. Adding one more: after resubmitting, it should return to waiting for you.'],
      ['› 编辑 重新提交的用例', '› Edit the resubmit case'],
    ],
  },
  {
    id: 'missing', title: l('缺插件时的提示', 'Missing plugin messages'), agent: 'Claude', machine: HOME, role: 'dev', covers: r(32), state: 'running', minutes: 9, from: 3, pace: 3, script: [
      ['停用知更再打开应用，页面是空白的，没有说缺什么。', 'With Robin turned off, the app opens to a blank page and doesn’t say what’s missing.'],
      ['› 编辑 缺少插件的页面', '› Edit the missing-plugin page'],
      ['现在会列出缺的每一项，后面跟着能点的按钮：启用、连接或更新。', 'It now lists each missing item with a button next to it: turn on, connect or update.'],
      ['› 运行 插件状态的检查', '› Run the plugin status checks'],
      ['9 种状态都有对应的一句话和按钮。', 'All 9 states have their own line and button.'],
      ['点「启用」之后要等两秒才变，中间看着像没反应，我让按钮先变成不可点。', 'After Turn on, nothing changes for two seconds and it looks stuck. I’ll disable the button in the meantime.'],
      ['› 编辑 按钮的等待状态', '› Edit the button’s waiting state'],
      ['› 运行 插件状态的检查', '› Run the plugin status checks'],
    ],
  },
  {
    id: 'keyboard', title: l('键盘操作', 'Keyboard use'), agent: 'OpenCode', machine: OFFICE, role: 'dev', covers: [], state: 'running', minutes: 1, script: [] },
  {
    id: 'reflow', title: l('修复里程碑', 'Fix milestones'), agent: 'Claude', machine: HOME, role: 'dev', covers: r(24, 25, 26, 27, 28, 29), state: 'idle', minutes: 55, script: [
      ['连点两次只会生成一个修复里程碑了：第二次点会直接打开已经建好的那个。', 'Clicking twice now creates only one fix milestone. The second click opens the one already there.'],
      ['› 运行 发布之后的检查', '› Run the after-release checks'],
      ['12 项通过。原条目的文字还没带过去，这一条留到下一轮再做。', '12 pass. The original wording isn’t carried over yet. I’ll leave that for the next round.'],
    ],
  },
  {
    id: 'accounts', title: l('账号连接', 'Account connections'), agent: 'Claude', machine: HOME, role: 'dev', covers: r(0, 2, 3, 4, 5), state: 'ended', minutes: 190, script: [
      ['› 运行 先后连接两个账号的检查', '› Run the check for connecting two accounts in turn'],
      ['先连的那个不会再被顶掉，刷新后仍然能读到要求。', 'The first account is no longer pushed out. Requirements still load after a refresh.'],
      ['改动已经合并，这一段做完了。', 'The changes are merged. This part is done.'],
    ],
  },
  {
    id: 'candidate', title: l('候选版本识别', 'Finding candidates'), agent: 'Codex', machine: OFFICE, role: 'dev', covers: r(6, 7, 8, 12, 13), state: 'ended', minutes: 240, script: [
      ['› 编辑 候选标签的匹配', '› Edit candidate tag matching'],
      ['rc10 现在排在 rc9 后面，不会再把 rc9 当成最新的。', 'rc10 now sorts after rc9, so rc9 is no longer taken as the latest.'],
      ['合并请求已合并。', 'The pull request is merged.'],
    ],
  },
  {
    id: 'plan-flow', title: l('验收衔接', 'Acceptance hand-off'), agent: 'Aider', machine: OFFICE, role: 'dev', covers: r(14, 15, 17, 18, 19, 21, 22, 23), state: 'ended', minutes: 320, script: null },
]
const PLAN: Seed = {
  id: 'plan', title: l('写 v0.53.0 的规划', 'Plan for v0.53.0'), agent: 'Claude', machine: HOME, role: 'plan', covers: [], state: 'ended', minutes: 1500, from: 5, pace: 1, script: [
    ['先读了上一版留下的问题和你标过重点的反馈，一共 17 条。', 'I started with what the last version left open and the feedback you starred: 17 notes in all.'],
    ['› 查看 v0.52.0 的验收结果', '› Read the acceptance results of v0.52.0'],
    ['其中 6 条说的是同一件事：做到哪一步要去三个地方看。这一版就解决它。', '6 of them say the same thing: finding out where a release stands takes three places. This version solves that.'],
    ['› 新增 规划草稿', '› Add a draft plan'],
    ['把「能看到进度」拆成能逐条验证的要求，每条只写一件事。', 'Breaking “see progress” into requirements that can each be checked, one thing per line.'],
    ['安装与账号 6 条，进度与对话 14 条，验收与发布 12 条，其余 8 条是手机、深色和升级。', '6 on install and accounts, 14 on progress and sessions, 12 on acceptance and release, and 8 on phone, dark mode and upgrades.'],
    ['› 编辑 验收与发布的要求', '› Edit the acceptance and release requirements'],
    ['有 6 条碰到了就不能发布，我标成了质量红线，理由写在后面。', '6 of them must stop a release if they fail. I marked them as red lines, with the reason next to each.'],
    ['再检查一遍有没有写成做法而不是结果的，改了 3 条。', 'Checking for lines that describe how instead of what. Reworded 3.'],
    ['› 编辑 规划草稿', '› Edit the draft plan'],
  ],
}
const ACCEPT: Seed = {
  id: 'accept', title: l('v0.53.0 验收', 'Acceptance of v0.53.0'), agent: 'Codex', machine: MINI, role: 'accept', covers: [], state: 'running', minutes: 64, from: 6, pace: 1, script: [
    ['按方案逐条来，每条都留截图。先装好候选版本。', 'Going through the plan item by item, with a capture for each. Installing the candidate first.'],
    ['› 安装 候选版本', '› Install the candidate'],
    ['装到第二项时拔掉了网线：左侧没有出现打不开的图标，符合要求。', 'I unplugged the network during the second item. No broken icon appeared in the sidebar, as required.'],
    ['› 提交 2 份材料', '› Submit 2 files'],
    ['重新联网后点「继续安装」，已装好的那项没有重装，用时 11 秒。', 'After reconnecting and continuing, the installed item was skipped. It took 11 seconds.'],
    ['› 提交 1 份材料', '› Submit 1 file'],
    ['接着看两台电脑的进度是否一致：两边同时打开，四段数字逐项对。', 'Next, whether two computers agree: opening both at once and comparing the four figures.'],
    ['› 截图 两台电脑的首屏', '› Capture the first screen on both computers'],
    ['都是 38/38，验收数字也一致。', 'Both show 38/38, and the acceptance figures match.'],
    ['› 提交 2 份材料', '› Submit 2 files'],
    ['下一条要在手机上做，正在换成 390 宽。', 'The next one is on a phone. Switching to 390 wide.'],
    ['› 打开 手机上的首屏', '› Open the first screen on the phone'],
    ['不用横向滑动，能切换对话。弹框底部的按钮有一半被挡住，记下来。', 'No sideways scrolling, and sessions can be switched. Half of the dialog’s bottom button is covered. Noting that.'],
    ['› 提交 3 份材料', '› Submit 3 files'],
  ],
}
/** 与这一版无关、可以在选择框里勾上的对话。 */
const OTHERS: Seed[] = [
  { id: 'o1', title: l('整理插件目录的图标', 'Tidy up plugin icons'), agent: 'Claude', machine: HOME, role: 'dev', covers: [], state: 'running', minutes: 22, script: [['› 编辑 三个图标的留白', '› Edit the padding of three icons'], ['深色底上边缘发虚，换成了矢量文件，放大也清楚。', 'Edges looked soft on dark backgrounds. They’re vector files now and stay sharp when enlarged.']] },
  { id: 'o2', title: l('上一版的反馈汇总', 'Feedback on the last version'), agent: 'Codex', machine: OFFICE, role: 'dev', covers: [], state: 'idle', minutes: 130, script: [['一共 17 条，按出现次数排好了，最多的是找不到进度。', '17 notes, sorted by how often they come up. The most common is not finding the progress.']] },
  { id: 'o3', title: l('萤火素材导出', 'Lumi asset export'), agent: 'Claude', machine: MINI, role: 'dev', covers: [], state: 'ended', minutes: 410, script: [['86 个文件都导出来了。', 'All 86 files are exported.']] },
  { id: 'o4', title: l('升级说明草稿', 'Draft of the upgrade notes'), agent: 'Claude', machine: HOME, role: 'dev', covers: [], state: 'ended', minutes: 700, script: [['草稿分三段：新增、改进、升级前要知道的。', 'The draft has three parts: what’s new, what’s better, and what to know before upgrading.']] },
]

/** 走到第几拍时这个对话最近的几行；在做的会一直往下走。 */
export function at(s: Seed, tick: number, keep = 10): DeliverySession {
  const { script, from, pace, ...rest } = s
  if (!script) return { ...rest, lines: null }
  const live = s.state === 'running' && script.length > 2
  const end = live ? (from ?? script.length) + Math.floor(tick / (pace ?? 1)) : script.length
  const lines: OutputLine[] = []
  for (let i = Math.max(0, end - keep); i < end; i++) {
    const [zh, en] = script[i % script.length]
    const kind = zh.startsWith('› ') ? 'do' : zh.startsWith('? ') ? 'ask' : 'say'
    lines.push({ seq: i, kind, text: kind === 'say' ? l(zh, en) : l(zh.slice(2), en.slice(2)) })
  }
  return { ...rest, lines }
}
const POOL = [...SEEDS, PLAN, ACCEPT, ...OTHERS]
export const seed = (id: string, over: Partial<Seed> = {}): Seed => ({ ...POOL.find((s) => s.id === id)!, ...over })
export const DEV = SEEDS.map((s) => s.id)
export const OTHER = OTHERS.map((s) => s.id)
/** 可以整个关联的行动。 */
export const ACTIONS = [{ id: 'act1', title: l('v0.53.0 收尾', 'Finishing v0.53.0'), sessions: ['o1', 'o4'] }]
export type { Seed }
