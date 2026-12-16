// 统一通知中心的 dev mock：与真实入口（KN 数据层）同形，只在 DEV + mock 下加载。
//
// 地址栏 ?notifyMode= 切能力信号：notify / fence / error（曾确认 notify、能力信号读不到）/ down（列表读不到）/ outside（不在灰度名单）；
// 不带 = legacy，与改动前的 mock 一致（旧面板的用例与其它路的预览都按「只有云鸢」写的）。
// 状态流：打开后约 6 秒到一条新的云鸢会话通知，用来看实时更新。

import type { CenterCounts, CenterNotification, ListQuery, NotifyBackend, NotifyLiveSink, PanelAuthority, ReadAllBody } from './notifyCenter'
import { NotifyFailure } from './notifyCenter'
import { pluginMockData } from '@lumenlanai/kite-web/hooks'
import { locale, t, type TParams } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import type { NativeList, NativeMutation } from './notifyNative'
import { mockBots, mockRuns } from '../components/bots/botsMock'
import { botAt } from '../components/bots/botTime'

// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉

function mode(): string {
  try {
    return new URLSearchParams(location.search).get('notifyMode') || 'legacy'
  } catch {
    return 'legacy'
  }
}
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()

let seq = 40
let idn = 0
function mk(min: number, n: Partial<CenterNotification> & Pick<CenterNotification, 'product' | 'category' | 'type' | 'title'>): CenterNotification {
  idn++
  return {
    id: `ntf_mock_${idn}`, accountId: 'acct_mock', severity: 'info', urgent: false, body: '', deepLink: { productRoute: '' },
    createdAt: ago(min), expiresAt: null, readAt: null, handledAt: null, revokedAt: null, version: '1', updatedAt: ago(min), ...n,
  }
}

const extraNotices = pluginMockData().noticeExamples
const bt = (key: string, p?: TParams) => t(key as MessageKey, p)
const bn = (zh: string, en: string) => (locale.value === 'en' ? en : zh)
// 自动化的通知按它自己最近一次运行写时间与原因，与运行记录对得上。
const lastRunOf = (id: string) => { const b = mockBots().find((x) => x.id === id); return b ? mockRuns(b)[0] : undefined }
const minsSince = (iso?: string) => (iso ? Math.max(1, Math.round((Date.now() - Date.parse(iso)) / 60_000)) : 1)
const missedRun = lastRunOf('bot_quota')
const failedRun = lastRunOf('bot_ci')
const pausedRun = lastRunOf('bot_weekly')
const rows: CenterNotification[] = [
  // 机器人（信息架构预览）：错过、没跑成、因花费上限暂停。标题与正文由服务端按界面语言拼好，这里按当前语言取。
  mk(minsSince(missedRun?.at), { product: 'kite', category: 'session', type: 'bot.missed', title: bt('automations.notify.missed.title', { name: bn('卡住提醒', 'Stall watch'), time: missedRun ? botAt(missedRun.at, locale.value) : '' }), body: bt('automations.notify.missed.bodyCatchUp', { machine: 'MacBook' }),
    deepLink: { productRoute: '/automations?automation=bot_quota' }, actions: [{ id: 'bot.open', label: 'waiting.open', kind: 'product_action', route: '/automations?automation=bot_quota' }] }),
  mk(minsSince(failedRun?.at) - 6, { product: 'kite', category: 'session', type: 'bot.failed', title: bt('automations.notify.failed.title', { name: bn('CI 巡检', 'CI patrol') }), body: bt('automations.notify.failed.body', { n: 3, reason: bn('智能体出错停下', 'the agent stopped with an error') }), urgent: true,
    deepLink: { productRoute: '/automations?automation=bot_ci' }, actions: [{ id: 'bot.open', label: 'waiting.open', kind: 'product_action', route: '/automations?automation=bot_ci' }] }),
  mk(minsSince(pausedRun?.at) - 3, { product: 'kite', category: 'session', type: 'bot.paused', title: bt('automations.notify.paused.title', { name: bn('周报', 'Weekly report') }), body: bt('automations.notify.paused.bodyMonthly', { limit: '20.00' }),
    deepLink: { productRoute: '/automations?automation=bot_weekly' }, actions: [{ id: 'bot.open', label: 'waiting.open', kind: 'product_action', route: '/automations?automation=bot_weekly' }] }),
  mk(2, { product: 'kite', category: 'session', type: 'turn.done', title: 'claude 在 ubuntu 上做完了一轮', body: '修好了登录页的按钮遮挡，截图已经放在会话记录里。', deepLink: { productRoute: '/actions?mock=1' },
    source: { payload: { actionProjectId: 'ap_mock_1' } },
    actions: [{ id: 'action.open', label: 'waiting.open', kind: 'product_action', route: '/actions?project=ap_mock_1' }] }),
  mk(1, { product: 'kite', category: 'session', type: 'turn.done', title: '一轮已完成 · 『ZY-IOS-SYNC 任务单盘点与方案』与后续的几项事务整理', body: '云鸢 3m06s',
    source: { payload: { actionProjectId: 'ap_mock_2' } },
    actions: [{ id: 'action.open', label: 'waiting.open', kind: 'product_action', route: '/actions?project=ap_mock_2' }] }),
  mk(6, { product: 'kite', category: 'session', type: 'session.blocked', title: 'codex 在等你回复', body: '要不要把旧的构建脚本一起删掉？', urgent: true, deepLink: { productRoute: '/session?mock=1' } }),
  mk(9, { product: 'lanlan', category: 'session', type: 'reminder.due', title: '桌面设备提醒：下午三点和设计评审', body: '会议链接在日历里。' }),
  mk(14, { product: 'beemail', category: 'mail', type: 'mail.new', title: '新邮件：季度账单已出', body: '来自 账单中心', deepLink: { productRoute: '', webUrl: 'https://mail.example.com/inbox/m_8231' } }),
  mk(31, { product: 'beemail', category: 'mail', type: 'mail.new', title: '新邮件：一封非常非常长的标题，用来看两行截断和窄屏下是不是还能好好显示，不挤掉右边的时间', body: '来自 产品周报', deepLink: { productRoute: '', webUrl: 'https://mail.example.com/inbox/m_8199' } }),
  mk(45, { product: 'account', category: 'security', type: 'login.new_device', title: '有一台新设备登录了你的账号', body: 'macOS · 上海。不是你的话，请尽快修改密码。', severity: 'warning', urgent: true, deepLink: { productRoute: '', webUrl: 'https://account.example.com/me/security' } }),
  // 固定编号：e2e 用通知链接 ?notification=<平台编号 / 旧公告编号> 定位它。
  mk(70, { id: 'ntf_mock_announce', announcementId: 'ann_mock_1', product: 'kite', category: 'system', type: 'announcement', title: '云鸢 v0.16.0 已上线', body: '通知现在按会话、系统公告、邮件等分开放了。' }),
  ...(extraNotices ? [mk(95, extraNotices.history)] : []),
  mk(130, { product: 'kite', category: 'share', type: 'share.granted', title: '小鹿把「构建机」分享给了你', deepLink: { productRoute: '/fleet?mock=1' }, // retired-path-ok: 模拟历史通知仍停在旧地址
    source: { legacyId: 'n_mock_share', payload: { machineId: 'PC-D', shareDisposition: 'manage' } } }),
  mk(4, { product: 'kite', category: 'session', type: 'debug.tunnel.ask', title: 'claude 想请你看一眼调试页', body: '结算页改完了，看一眼优惠券那块。',
    source: { legacyId: 'n_mock_debug', actionState: 'pending', payload: { machineId: 'PC-A', machineLabel: 'PC-A', agent: 'claude', port: 5173, path: '/checkout', title: '结算页' } },
    actions: [{ id: 'debug.open', label: 'debug.ask.open', kind: 'product_action', route: '/debug?ask=n_mock_debug' }, { id: 'debug.ignore', label: 'debug.ask.ignore', kind: 'product_action', route: '/debug?ask=n_mock_debug' }] }),
  mk(20, { product: 'kite', category: 'session', type: 'decision.requested', title: '主持在等你拍板：要不要先发预览版', urgent: true,
    source: { legacyId: 'n_mock_decision', actionState: 'pending', payload: { decisionId: 'dec_mock_1' } },
    actions: [{ id: 'decision.open', label: 'waiting.open', kind: 'product_action', route: '/fleet?dialog=waiting&dialogFocus=decision%3Adec_mock_1' }] }), // retired-path-ok: 模拟历史通知仍停在旧地址
  mk(180, { product: 'robin', category: 'digest', type: 'board.digest', title: '项目管理应用：本周有 3 件事在等你拍板', body: '看板上的待决项。' }),
  // 升级后自动续接失败：同一个通知类型（machine.upgrade_waiting），载荷带对话编号和原因码；第二条是没见过的码，走兜底文案。
  mk(3, { product: 'kite', category: 'session', type: 'machine.upgrade_waiting', title: '更新后对话没有续上', body: '请打开对话手动继续。原因：machine_offline', deepLink: { productRoute: '/session?session=s_demo2' },
    source: { payload: { sessionId: 's_demo2', reason: 'machine_offline' } } }),
  mk(5, { product: 'kite', category: 'session', type: 'machine.upgrade_waiting', title: '更新后对话没有续上', body: '请打开对话手动继续。原因：some_future_code', deepLink: { productRoute: '/session?session=s_demo2' },
    source: { payload: { sessionId: 's_demo2', reason: 'some_future_code' } } }),
  // 分路开启：标题与正文按界面语言由载荷现拼；第二条用长名字看窄屏下的截断。
  mk(2, { product: 'kite', category: 'session', type: 'session.lane_started', title: '会话「牵线」来了一个新成员', body: 'J 设计 · PC-A · Claude Code', deepLink: { productRoute: '/session?mock=1' },
    source: { legacyId: 'n_mock_lane', payload: { noticeKind: 'lane_started', sessionId: 's_mock_lane', actionCodename: '牵线', laneName: 'J 设计', machineLabel: 'PC-A', agentLabel: 'Claude Code' } } }),
  mk(3, { product: 'kite', category: 'session', type: 'session.lane_started', title: '会话「跨仓发布准备与回滚演练」来了一个新成员', body: '发布前置检查与凭据核对 · 一台名字特别特别长的开发机 · Claude Code', deepLink: { productRoute: '/session?mock=1' },
    source: { legacyId: 'n_mock_lane_long', payload: { noticeKind: 'lane_started', sessionId: 's_mock_lane_long', actionCodename: '跨仓发布准备与回滚演练', laneName: '发布前置检查与凭据核对', machineLabel: '一台名字特别特别长的开发机', agentLabel: 'Claude Code' } } }),
  // 有成员在等主持：标题与正文按界面语言由载荷现拼；第一条是交审、第二条是等回复且代号与路名都很长（看两行截断）。
  mk(2, { product: 'kite', category: 'session', type: 'agent.notice', title: '有成员在等主持', body: '会话「牵线」的「J 设计」交来了成果，已经等了 12 分钟，主持还没有接手。', deepLink: { productRoute: '/session?mock=1' },
    source: { legacyId: 'n_mock_waiting_submission', payload: { noticeKind: 'member_waiting_host', actionId: 'tk_mock_1', actionCodename: '牵线', laneKey: 'J 设计', subject: 'submission', waitedMinutes: 12 } } }),
  mk(3, { product: 'kite', category: 'session', type: 'agent.notice', title: '有成员在等主持', body: '会话「跨仓发布准备与回滚演练」的「发布前置检查与凭据核对」在等主持回复，已经等了 35 分钟。', deepLink: { productRoute: '/session?mock=1' },
    source: { legacyId: 'n_mock_waiting_input', payload: { noticeKind: 'member_waiting_host', actionId: 'tk_mock_2', actionCodename: '跨仓发布准备与回滚演练', laneKey: '发布前置检查与凭据核对', subject: 'needs_input', waitedMinutes: 35 } } }),
  mk(240, { product: 'kite', category: 'session', type: 'session.done', title: 'opencode 的对话结束了', readAt: ago(200), version: '2' }),
  mk(300, { product: 'beemail', category: 'mail', type: 'mail.new', title: '新邮件：欢迎使用邮件应用', readAt: ago(290), version: '2', deepLink: { productRoute: '', webUrl: 'https://mail.example.com/inbox/m_1' } }),
]
// ?notifyTargets=1（D3 视觉门 / e2e）：每类通知各两条——「新」带语义目的地 target，「旧」照历史通知的样子
// 没有 target、productRoute 停在旧地址（「新」的 target 在通知顶层，与 relay 对外接口一致）。点开都该落到新页。标题前缀 [新] / [旧] 供 e2e 按标题找。
function targetsDemo(): boolean {
  try {
    return new URLSearchParams(location.search).get('notifyTargets') === '1'
  } catch {
    return false
  }
}
// retired-path-allow-block: 演示历史通知停在旧地址的 productRoute，验证点开后改写到新页（D3 兼容）
if (targetsDemo()) {
  const pair = (min: number, label: string, base: Pick<CenterNotification, 'category' | 'type'>, target: Record<string, string>, payload: Record<string, unknown>, oldRoute: string) => {
    rows.unshift(mk(min, { product: 'kite', ...base, title: `[新] ${label}`, deepLink: { productRoute: oldRoute }, target, source: { payload } }))
    rows.unshift(mk(min + 0.5, { product: 'kite', ...base, title: `[旧] ${label}`, deepLink: { productRoute: oldRoute }, source: { payload } }))
  }
  pair(0.1, '机器离线：PC-C', { category: 'session', type: 'machine.offline' }, { kind: 'machine', machineId: 'PC-C' }, { machineId: 'PC-C' }, '/fleet')
  pair(0.2, '有一台电脑在等更新：PC-B', { category: 'session', type: 'machine.upgrade_waiting' }, { kind: 'machine.upgrade', machineId: 'PC-B' }, { machineId: 'PC-B' }, '/fleet?upgrade=PC-B')
  pair(0.3, '小鹿把「构建机」分享给了你', { category: 'share', type: 'share.granted' }, { kind: 'share' }, { machineId: 'PC-D' }, '/fleet?notify=share')
  // 平台存量的旧分享卡：relay 投影带 shareDisposition；对不上真实分享的只剩「历史记录」。
  rows.unshift(mk(0.35, { product: 'kite', category: 'share', type: 'share.granted', title: '[存量] 小鹿把「测试机」分享给了你', deepLink: { productRoute: '/fleet?notify=share' }, source: { legacyId: 'n_mock_share_old', payload: { machineId: 'PC-E', shareDisposition: 'historical' } } }))
  pair(0.4, '主持在等你拍板', { category: 'session', type: 'decision.requested' }, { kind: 'decision', decisionId: 'dec_mock_1' }, { decisionId: 'dec_mock_1' }, '/fleet?dialog=waiting&dialogFocus=decision%3Adec_mock_1')
  pair(0.5, '有一份评审在等你', { category: 'session', type: 'review.request' }, { kind: 'decision', decisionId: 'dec_mock_2' }, { decisionId: 'dec_mock_2' }, '/fleet?dialog=waiting&dialogFocus=decision%3Adec_mock_2')
  pair(0.6, 'claude 想请你看一眼调试页', { category: 'system', type: 'debug.quota' }, { kind: 'debugAsk', askId: 'n_mock_debug' }, { route: '/debug' }, '/debug')
  pair(0.7, '会话有结果了', { category: 'session', type: 'turn.done' }, { kind: 'action', actionProjectId: 'ap_mock_1' }, { actionProjectId: 'ap_mock_1' }, '/actions?project=ap_mock_1')
  pair(0.8, 'claude 在 PC-A 上做完了', { category: 'session', type: 'session.done' }, { kind: 'session', sessionId: 's_demo2' }, { sessionId: 's_demo2' }, '/session?session=s_demo2')
  if (extraNotices) {
    const { title, category, type, kind } = extraNotices.target
    pair(0.9, title, { category, type }, { kind }, {}, '/fleet')
  }
}
// retired-path-allow-block-end

for (let i = 0; i < 18; i++) {
  rows.push(mk(320 + i * 25, { product: 'kite', category: 'session', type: 'turn.done', title: `claude 做完了第 ${i + 1} 轮`, readAt: ago(300), version: '2' }))
}

// ?adminOps=（视觉门）：账号发来的「有运营操作等你确认」提醒。正文是登记里的操作标题。
// one = 一条；many = 三条；expire = 两条、其中一条约 8 秒后过期；handled = 两条、其中一条约 8 秒后在确认页处理完。
function adminOpsDemo(): string {
  try {
    return new URLSearchParams(location.search).get('adminOps') || ''
  } catch {
    return ''
  }
}
const inMin = (min: number) => new Date(Date.now() + min * 60_000).toISOString()
function adminOp(min: number, requestId: string, body: string, expiresAt = inMin(30)): CenterNotification {
  return mk(min, {
    product: 'account', category: 'system', type: 'admin_op.pending', title: '有运营操作等你确认', body, expiresAt,
    deepLink: { productRoute: `/admin-ops/${requestId}`, webUrl: `https://confirm.example.com/r/${requestId}` },
  })
}
const adminDemo = adminOpsDemo()
const adminRows: CenterNotification[] = []
if (adminDemo === 'one') adminRows.push(adminOp(3, 'aor_mock_1', '发布系统公告'))
if (adminDemo === 'many') adminRows.push(adminOp(3, 'aor_mock_1', '发布系统公告'), adminOp(12, 'aor_mock_2', '撤回系统公告'), adminOp(26, 'aor_mock_3', '为一个连接开启更多工具'))
if (adminDemo === 'expire') adminRows.push(adminOp(3, 'aor_mock_1', '发布系统公告'), adminOp(9, 'aor_mock_2', '撤回系统公告', new Date(Date.now() + 8_000).toISOString()))
if (adminDemo === 'handled') adminRows.push(adminOp(3, 'aor_mock_1', '发布系统公告'), adminOp(9, 'aor_mock_2', '撤回系统公告'))
rows.unshift(...adminRows)
let adminHandledLater = adminDemo === 'handled'

function live(n: CenterNotification) {
  return !n.revokedAt && (!n.expiresAt || Date.parse(n.expiresAt) > Date.now())
}
function counts(): CenterCounts {
  const c: CenterCounts = { total: 0, byCategory: {}, byProduct: {}, accountSeq: String(seq), cursor: `c${seq}` }
  for (const n of rows) {
    if (!live(n) || n.readAt || n.handledAt) continue
    c.total++
    c.byCategory[n.category] = (c.byCategory[n.category] ?? 0) + 1
    c.byProduct[n.product] = (c.byProduct[n.product] ?? 0) + 1
  }
  return c
}
function sorted() {
  return rows.filter(live).sort((a, b) => (a.createdAt < b.createdAt ? 1 : -1))
}
function bump(n: CenterNotification) {
  seq++
  n.version = String(Number(n.version) + 1)
  n.updatedAt = new Date().toISOString()
}
const sinks = new Set<NotifyLiveSink>()
function emit(n: CenterNotification) {
  const c = counts()
  for (const k of sinks) {
    k.notification({ ...n })
    k.counts(c)
  }
}
const wait = (ms = 120) => new Promise((r) => setTimeout(r, ms))
let arrived = false
function mutation(n?: CenterNotification, affected = 1): NativeMutation {
  const c = counts()
  return { notification: n ? { ...n } : undefined, affected, counts: c, cursor: c.cursor }
}

export function mockNotifyBackend(): NotifyBackend {
  let listAttempts = 0
  const scenario = new URLSearchParams(location.search).get('ntScenario') || ''
  if (scenario === 'empty') rows.length = 0
  if (scenario === 'unread-many') {
    const en = locale.value === 'en'
    rows.length = 0
    rows.push(...Array.from({length:47}, (_,i) => mk(i+1,{product:'kite',category:'session',type:'turn.done',title:en?'A conversation is ready to review':'一段对话等你看一眼',body:en?'The results have been saved to the session.':'结果已记进会话，点开即可查看。'})))
  }
  if (scenario === 'unread') {
    const en = locale.value === 'en'
    rows.length = 0
    rows.push(
      mk(2, {product:'kite',category:'session',type:'turn.done',title:en?'Login page fixes are ready':'登录页修好了',body:en?'The button and focus states have been checked.':'按钮和聚焦状态已检查。',readAt:ago(1)}),
      mk(4, {product:'kite',category:'session',type:'machine.offline',title:en?'A machine is offline':'一台机器掉线了',body:en?'Build machine is offline. Trying to reconnect.':'构建机暂时离线，正在尝试重连。',readAt:ago(1),source:{payload:{machineId:'PC-C',machineLabel:en?'Build machine':'构建机'}}}),
      mk(8, {product:'kite',category:'session',type:'machine.upgrade_waiting',title:en?'A computer is waiting to update':'有一台电脑在等更新',body:en?'Work laptop will update after its conversation finishes.':'工作电脑会在对话结束后更新。',readAt:ago(1),source:{payload:{machineId:'PC-B',machineLabel:en?'Work laptop':'工作电脑',targetVersion:'v0.22.1'}}}),
      mk(12, {product:'kite',category:'system',type:'announcement',title:en?'Kite has been updated':'云鸢更新了',body:en?'View the latest changes in the release notes.':'本次变化可以在更新说明里查看。',readAt:ago(1)})
    )
    rows.push(...Array.from({length:30}, (_,i) => mk(20+i,{product:'kite',category:'session',type:'turn.done',title:en?'A conversation finished a turn':'一轮已完成',body:en?'The progress has been saved to the session.':'本轮进展已记进会话记录。',readAt:ago(1)})))
    rows.push(mk(500,{id:'ntf_nt_unread',product:'kite',category:'session',type:'turn.done',title:en?'Notification fixes are ready to review':'通知中心修好了，等你看一眼',body:en?'Reconnect and unread markers have been checked.':'重连和未读标记已检查，截图已经准备好。',deepLink:{productRoute:'/actions'}}))
  }
  return {
    async authority(): Promise<PanelAuthority> {
      const m = mode()
      // 默认（legacy）立即答复：旧面板的用例与预览不因这一步多等一拍。
      if (m === 'legacy' || m === 'outside') return 'legacy'
      await wait(60)
      if (m === 'error') throw new NotifyFailure('notify.unavailable')
      return m === 'fence' ? 'fence' : 'notify'
    },
    // error 模式模拟「本账号曾确认 notify 为权威」：读不到时显示可重试错误；其余情况都当没确认过。
    confirmed: () => mode() === 'error',
    confirm: () => undefined,
    async list(q: ListQuery): Promise<NativeList> {
      listAttempts++
      await wait(scenario === 'slow' ? 4000 : 120)
      if (scenario === 'flaky' && listAttempts <= 2) throw new NotifyFailure('notify.rate_limited')
      if (mode() === 'down' || mode() === 'fence') throw new NotifyFailure('notify.unavailable')
      let all = scenario === 'empty' ? [] : sorted()
      if (q.category) all = all.filter((n) => n.category === q.category)
      if (q.product) all = all.filter((n) => n.product === q.product)
      if (q.unread) all = all.filter((n) => !n.readAt && !n.handledAt)
      const start = q.cursor ? Number(q.cursor) : 0
      const limit = q.limit ?? 30
      const c = counts()
      return {
        items: all.slice(start, start + limit).map((n) => ({ ...n })), total: all.length,
        nextCursor: start + limit < all.length ? String(start + limit) : '',
        snapshotCursor: c.cursor, snapshotAt: new Date().toISOString(), counts: c,
      }
    },
    async counts() {
      await wait(40)
      return counts()
    },
    async get(id: string) {
      await wait(40)
      const n = rows.find((x) => x.id === id)
      if (!n) throw new NotifyFailure('notify.notification_not_found')
      return { ...n }
    },
    async read(id: string) {
      await wait()
      const n = rows.find((x) => x.id === id)
      if (!n) throw new NotifyFailure('notify.notification_not_found')
      if (!n.readAt) {
        n.readAt = new Date().toISOString()
        bump(n)
        emit(n)
      }
      return mutation(n)
    },
    async handle(id: string) {
      await wait()
      const n = rows.find((x) => x.id === id)
      if (!n) throw new NotifyFailure('notify.notification_not_found')
      if (!n.handledAt) {
        const now = new Date().toISOString()
        n.handledAt = now
        n.readAt ||= now
        bump(n)
        emit(n)
      }
      return mutation(n)
    },
    async readAll(body: ReadAllBody) {
      await wait()
      let affected = 0
      const now = new Date().toISOString()
      for (const n of rows) {
        if (!live(n) || n.readAt || n.handledAt || n.createdAt > body.cutoffAt) continue
        if (body.category && n.category !== body.category) continue
        n.readAt = now
        bump(n)
        affected++
      }
      return mutation(undefined, affected)
    },
    live(sink: NotifyLiveSink) {
      sinks.add(sink)
      const first = setTimeout(() => {
        const c = counts()
        sink.snapshot({ items: sorted().map((n) => ({ ...n })), total: rows.length, nextCursor: '', snapshotCursor: c.cursor, snapshotAt: new Date().toISOString(), counts: c })
      }, 0)
      const timer = arrived
        ? undefined
        : setTimeout(() => {
            arrived = true
            const n = mk(0, { product: 'kite', category: 'session', type: 'turn.done', title: 'codex 在 ubuntu 上做完了一轮', body: '测试全部通过。', deepLink: { productRoute: '/actions?mock=1' } })
            rows.unshift(n)
            seq++
            emit(n)
          }, 6000)
      // 「处理完自动移除」的演示：约 8 秒后第二条在确认页被处理（账号把提醒标为已处理）。
      const handled = adminHandledLater
        ? setTimeout(() => {
            adminHandledLater = false
            const n = adminRows[1]
            if (!n) return
            n.handledAt = new Date().toISOString()
            bump(n)
            emit(n)
          }, 8000)
        : undefined
      return () => {
        clearTimeout(first)
        clearTimeout(timer)
        clearTimeout(handled)
        sinks.delete(sink)
      }
    },
  }
}
// i18n-allow-block-end
