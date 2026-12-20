// 本地调试（mock）用的对话演示：对话内容来自 testdata 里真实记录样本经 daemon 投影出的统一消息
// （夹具由 internal/convproj 的 TestGenWebFixtures 生成，一个字没手改）；送达与草稿是假的服务。
// 只在 dev + mock 下通过动态 import 进来，生产构建里整块摇树掉。
// 场景由 URL 的 ?chatDemo=<场景> 选择（默认 claude-e1c）；dev 下 window.__kiteMockChat 可以现场切换场景、制造断网 / 排队 / 失败。
// 没有样本可录的状态（空对话、不支持、很长的对话）由夹具拼出来：条目照搬样本，只改编号与序号。
// i18n-allow-block: 只在 dev 的 mock 分支存在的演示数据，生产构建会摇掉；回复正文是演示内容
import { reactive } from 'vue'
import type { ConvQuestion, ConvSubtaskProcess, SessionChangesRequest, SessionChangesResponse, SessionFileDiffRequest, SessionFileDiffResponse, ConvCompacting, ConvDelta, ConvEdit, ConvItem, ConvLive, ConvSnapshot, ConvSupport, NoticeRef } from '../wire/events'
import { SessionMessageError, type SessionDelivery, type SessionDraft } from './session'
import { config } from './config'
import { locale } from '../i18n'
import { expandWireText } from '../components/chat/mention/mentionText'
import { DraftConflictError, WithdrawTooLateError, type DraftPut, type SessionMessages } from './convApi'
import { indexOf, navLongItems, perfLargeItems, perfReady, perfReplayTicks, windowOf } from './mockNav'
import { CONV_FEATURE_NAV_V1, CONV_FEATURE_SHELL_V1, CONV_FEATURE_SLASH_V1 } from '../wire/events'
import type { SnapshotWindow } from '../stores/conv'
import { pluginMockData } from '@lumenlanai/kite-web/hooks'

interface Fixture {
  scene: string
  source: string
  support: ConvSupport
  items: ConvItem[]
  patches?: Record<string, { path: string; patch: string }>
}
const raw = import.meta.glob<Fixture>('./chatFixtures/*.json', { eager: true, import: 'default' })
const FIXTURES: Record<string, Fixture> = {}
for (const fx of Object.values(raw)) FIXTURES[fx.scene] = fx

// 审批卡的几种收法：样本的等待卡改成 daemon 在各种结局下会写的样子（拒绝 / 自动拒绝 / 撤回），长命令是真机上折行的那一条。
const APPROVE_VARIANTS = ['claude-e1c-approve-open', 'claude-e1c-approve-long', 'claude-e1c-approve-denied', 'claude-e1c-approve-autodenied', 'claude-e1c-approve-withdrawn', 'claude-e1c-approve-field', 'claude-e1c-approve-field-answered'] as const
// 没成功的动作行：样本后面接两轮——一轮里夹着一次没成功、智能体自己换路跑通；一轮收尾处整组没成功、这一轮就此停下。
const FAIL_VARIANT = 'claude-e1c-fail'
// 提问卡的两种新形态：单选带「自己填写」与「聊聊这个问题」、多选带勾选框；选项说明在按钮下方。
// 提问的几种形态（题目来自记录，不从屏幕抄）。多题那一组照搬一次真实提问的题面。
// loading：题面还没读到；ended：这一轮结束时还没答（中性结论，不是取消）；withdrawn：记录里写了取消。
const FORM_VARIANTS = ['claude-form-one', 'claude-form-one-multi', 'claude-form-tabs', 'claude-form-review-long', 'claude-form-only-there', 'claude-form-answered', 'claude-form-left', 'claude-form-loading', 'claude-form-ended', 'claude-form-withdrawn', 'claude-form-driving', 'claude-form-answered-agent', 'claude-form-only-left', 'claude-form-tabs-many', 'claude-form-one-long', 'claude-form-preview', 'claude-form-preview-long', 'claude-form-preview-wide', 'claude-form-preview-only', 'claude-form-text-only'] as const
// 提问场景借的是审批样本：那条等批准的命令行（「执行命令中」）不属于提问，去掉，免得和「在等你选择」同屏。
const notAwaitingApproval = (it: ConvItem) => !(it.kind === 'action' && it.state === 'running')
// 一轮很长：智能体一直在干活，忙时送入的话都并进了这一轮，条目多到「最新一窗」放不下这一轮的开头。
const LONG_TURN = 'codex-long-turn'
// DeepSeek（收到回应才算送达）的提问卡各态与送达提示各态，一屏摆全；?dshReason=rejected|timeout|not_sent|invalid 换第二张失败卡的原因。
const DSH_LAYOUT = 'dsh-layout'
export const MOCK_SCENES = [...Object.keys(FIXTURES), ...APPROVE_VARIANTS, ...FORM_VARIANTS, FAIL_VARIANT, LONG_TURN, 'claude-notice', 'claude-notice-refs', 'claude-subtasks', 'claude-subtasks-login', 'claude-turn-failed', 'claude-model-stop', 'claude-thoughts', 'claude-run-row', 'claude-run-row-hold', 'claude-live-run', 'claude-live-done', 'claude-live-fill', 'codex-live-run', 'claude-sent', 'claude-compacting', 'claude-compacting-idle', 'claude-queue', 'claude-queue-turnend', 'claude-queue-wait', 'claude-queue-reply', 'empty', 'long', 'unsupported', 'opencode-v1', 'oldVersion', DSH_LAYOUT, 'nav-long', 'nav-old', 'perf-large', 'chat-path-links', 'chat-code-copy', 'chat-diagram'] as const
export type MockScene = (typeof MOCK_SCENES)[number]
export type MockDeliver = 'delivered' | 'unread' | 'waiting_tool' | 'queued_busy' | 'waiting_answer' | 'waiting_terminal' | 'waiting_draft' | 'not_confirmed' | 'failed' | 'unsupported' | 'native_queued' | 'native_queued_turn_end' | 'shell_running' | 'written'
// 强制送达这一次的结局（?chatForce=）：sent 已触发终端强制送达（Claude 使用立即发送键）；hold 请求一直在路上（演示「正在强制送达…」）；其余是服务端会回的拒绝码。
export type MockForce = 'sent' | 'hold' | 'unavailable' | 'machine_offline' | 'nothing_queued' | 'network'

export const mockControl = reactive({
  scene: (new URLSearchParams(location.search).get('chatDemo') ?? (new URLSearchParams(location.search).get('chatPathLinks') === '1' ? 'chat-path-links' : 'claude-e1c')) as MockScene,
  deliver: (new URLSearchParams(location.search).get('chatDeliver') ?? 'delivered') as MockDeliver, // ?chatDeliver=failed 等：让输入框里发的话直接呈现该送达状态
  offline: false,
  menu: (new URLSearchParams(location.search).get('chatMenu') ?? 'applied') as string, // ?chatMenu=hold 点选后卡不收（停在「已选择」）；=failed:<原因码> 点选没成功
  force: (new URLSearchParams(location.search).get('chatForce') ?? 'sent') as MockForce, // ?chatForce=input_busy 等：点强制送达时服务端的回答
  stop: (new URLSearchParams(location.search).get('chatStop') ?? 'stops') as string, // ?chatStop=hold 按了停止这一轮仍在跑（演示 30 秒后的「没停下来」）
})
if (import.meta.env.DEV) (window as unknown as { __kiteMockChat?: typeof mockControl }).__kiteMockChat = mockControl

interface Sink {
  event(d: ConvDelta): void
  snapshot(s: ConvSnapshot): void
}
let sink: Sink | null = null
export function setMockConvSink(next: Sink | null): void {
  sink = next
}

const EPOCH = 'mock-epoch'
interface Model {
  scene: MockScene
  items: ConvItem[]
  rev: number
  support: ConvSupport
  patches: Record<string, { path: string; patch: string }>
  /** 进行中层：记录里还没有的工具（与 rev 同一刻）。 */
  live?: ConvLive
  /** 对话级压缩标记（没有一轮开着时）。 */
  compacting?: ConvCompacting
}
const models = new Map<string, Model>()
const timers = new Set<ReturnType<typeof setTimeout>>()
function later(ms: number, fn: () => void) {
  const t = setTimeout(() => {
    timers.delete(t)
    fn()
  }, ms)
  timers.add(t)
}

const TIME_KEYS = ['at', 'startedAt', 'endedAt'] as const
/** 把样本里的时间整体平移到「刚刚」：正在跑的一轮看起来就是几十秒前开始的。 */
function shifted(items: ConvItem[], idPrefix: string, seqBase: number, back: number): ConvItem[] {
  // 等待卡是生成夹具时才补上去的，时间比录制晚得多：不算进「最后一刻」，平移后再压到现在以内。
  const latest = Math.max(0, ...items.filter((it) => it.kind !== 'waiting').flatMap((it) => TIME_KEYS.map((k) => it[k] ?? 0)))
  const delta = Date.now() - back - latest
  return items.map((it) => {
    const out: ConvItem = { ...it, id: idPrefix + it.id, seq: it.seq + seqBase }
    if (it.turn) out.turn = idPrefix + it.turn
    if (it.actionId) out.actionId = idPrefix + it.actionId
    for (const k of TIME_KEYS) if (it[k]) out[k] = Math.min(it[k]! + delta, Date.now())
    return out
  })
}

// 云鸢提醒：云鸢自己送进会话的自动提醒（发送者种类 system）夹在用户的话与智能体的回复之间；一条带几行动静、一条只有一句。
// 样本里没有这种记录可录，所以由条目拼出——形态与 daemon 配对出来的一致（source=kite、sender.kind=system）。
function noticeScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'nt:turn'
  const at = (i: number) => now - 60_000 + i * 5_000
  const user = (id: string, seq: number, n: number, text: string, sender: ConvItem['sender'], refs?: NoticeRef[]): ConvItem => ({ id, seq, kind: 'user', turn, at: at(n), text, source: 'kite', sender, ...(refs ? { refs } : {}) })
  return [
    { id: turn, seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(9), durationMs: 45_000, model: 'claude-opus-5-5', effort: 'high' },
    user('nt:u1', 2, 0, '帮我盯一下三个成员的进展，有结果告诉我', { kind: 'user' }),
    { id: 'nt:t1', seq: 3, kind: 'text', turn, at: at(1), text: '好的，我先看一眼三个成员现在的状态，之后有动静再告诉你。' },
    user(
      'nt:n1', 4, 3,
      '【云鸢 · 自动提醒，不是用户本人的消息】你派出的对话有新动静：\n- 「修登录页」：这一轮做完了。\n- 「改结算页」：停下来等人处理（审批或选项）。请先读屏核对；需要用户拍板的事交给用户，不要替用户批准。\n- 「补测试」：已结束。',
      { kind: 'system' },
      [
        { kind: 'session', id: 's_5c4d3e2f1a0b9c8d', label: '修登录页' },
        { kind: 'session', id: 's_7a6b5c4d3e2f1a0b', label: '改结算页' },
        { kind: 'session', id: 's_9c8d7e6f5a4b3c2d', label: '补测试' },
        { kind: 'event_cursor', id: '40' },
      ],
    ),
    { id: 'nt:t2', seq: 5, kind: 'text', turn, at: at(4), text: '「修登录页」这一轮做完了，「补测试」已经结束；「改结算页」停在一个确认上，需要你来决定。' },
    user('nt:n2', 6, 6, '【云鸢 · 自动提醒，不是用户本人的消息】成员上下文已超过约 40 万 token，请评估收尾或换新会话。', { kind: 'system' }),
    user('nt:n3', 7, 7, '【云鸢 · 自动提醒，不是用户本人的消息】成员「修登录页」「迁移计费表」「补测试夹具」「整理发布说明」都已做完这一轮，等你看一眼再决定下一步怎么走。', { kind: 'system' }),
    user('nt:u2', 8, 8, '改结算页那个确认我来处理，其余先收尾', { kind: 'user' }),
  ]
}

// 通知背后的编号：正文只写结论，编号随条目的 refs 来，画成标签行下面的小标签。
// 五种取样：1 个小标签；6 个（显示「另 2 个」）；名字很长被省略；没有 refs 的旧条目（正文里带编号也不画）；别的对话发来的话带 refs。
function noticeRefsScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'nr:turn'
  const at = (i: number) => now - 90_000 + i * 5_000
  const en = locale.value === 'en'
  const TASK = 'tk_example_mock_chat'
  const notice = (id: string, seq: number, n: number, text: string, refs?: NoticeRef[], sender: ConvItem['sender'] = { kind: 'system', class: 'notice' }): ConvItem =>
    ({ id, seq, kind: 'user', turn, at: at(n), text, source: 'kite', sender, ...(refs ? { refs } : {}) })
  const prefix = '【云鸢 · 自动提醒，不是用户本人的消息】'
  const longName = en ? 'Migrate the billing tables, backfill the fixtures and rewrite the release notes before the Friday cut' : '迁移计费表、补全测试夹具并在周五封版前重写发布说明，另外把遗留的两个老问题一并收掉'
  return [
    { id: turn, seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(14), durationMs: 70_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'nr:u1', seq: 2, kind: 'user', turn, at: at(0), text: en ? 'Keep an eye on the members and tell me when something needs me' : '帮我盯着几个成员，有需要我的事告诉我', source: 'kite', sender: { kind: 'user' } },
    // ① 一个小标签
    notice('nr:n1', 3, 1, en ? `${prefix}Members you dispatched have news:\n- “Fix the login page”: finished this round.` : `${prefix}你派出的对话有新动静：\n- 「修登录页」：这一轮做完了。`, [
      { kind: 'session', id: 's_5c4d3e2f1a0b9c8d', label: en ? 'Fix the login page' : '修登录页' },
      { kind: 'event_cursor', id: '40' },
    ]),
    // ② 六个小标签：显示前 4 个和「另 2 个」
    notice('nr:n2', 4, 3, en ? `${prefix}Six items need a look.` : `${prefix}有六件事需要你过一眼。`, [
      { kind: 'session', id: 's_1111111111111111', label: en ? 'Fix the login page' : '修登录页' },
      { kind: 'action', id: TASK, label: en ? 'Night flight' : '夜航' },
      { kind: 'decision', id: 'dc_9f8e7d6c5b4a3921', label: en ? 'Ship tonight?' : '今晚要不要发' },
      { kind: 'submission', id: 'sb_1a2b3c4d5e6f7a8b', label: en ? 'Form validation' : '表单校验', parent: TASK },
      { kind: 'intake', id: 'in_eab95bd5aabbccdd', label: en ? 'Add a dark theme' : '加一个暗色主题', parent: TASK },
      { kind: 'criterion', id: 'c_af2b787a5a5d', label: en ? 'Every page passes the visual check' : '各页通过视觉门', parent: TASK },
    ]),
    // ③ 名字很长：行内收成省略号，全名在 title 里
    notice('nr:n3', 5, 5, en ? `${prefix}A member finished its work.` : `${prefix}有成员做完了。`, [{ kind: 'session', id: 's_2222222222222222', label: longName }, { kind: 'submission', id: 'sb_3333333333333333' }]),
    // ④ 旧条目：没有 refs，正文里的编号照原样是文字，不画标签
    notice('nr:n4', 6, 7, en ? `${prefix}Members you dispatched have news:\n- “Fix the login page” (m1): finished this round.\nNext: look at its screen.` : `${prefix}你派出的会话有新动静：\n- 「修登录页」（m1）：这一轮做完了。\n下一步：看一眼它的屏幕。`),
    // ⑤ 别的对话发来的话，带 refs
    notice('nr:n5', 7, 9, en ? 'The review is done; the result is in the submitted work.' : '评审做完了，结果在交来的成果里。', [{ kind: 'submission', id: 'sb_1a2b3c4d5e6f7a8b', label: en ? 'Form validation' : '表单校验', parent: TASK }], { kind: 'session', name: en ? 'Host' : '牵线 主持', role: 'host' }),
    { id: 'nr:t1', seq: 8, kind: 'text', turn, at: at(11), text: en ? 'Got it, I will go through them in order.' : '收到，我按顺序逐个看。' },
  ]
}

// 失败的一轮：这一轮没做成（done + endReason），页面说「这一轮没有完成」，不说「已结束」；前面一轮正常做完作对照。
const delFail = () => new URLSearchParams(location.search).get('delFail')
function turnFailedScene(code = 'agent_error'): ConvItem[] {
  const now = Date.now()
  const at = (i: number) => now - 120_000 + i * 8_000
  return [
    { id: 'tf:t1', seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(3), durationMs: 24_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'tf:u1', seq: 2, kind: 'user', turn: 'tf:t1', at: at(0), text: 'Shorten the release notes to three sentences', source: 'kite', sender: { kind: 'user' } },
    { id: 'tf:a1', seq: 3, kind: 'text', turn: 'tf:t1', at: at(1), text: 'Done, here are the three sentences.' },
    { id: 'tf:t2', seq: 4, kind: 'turn', at: at(5), state: 'done', endReason: code, startedAt: at(5), endedAt: at(6), durationMs: 8_000, model: 'claude-opus-5-5', effort: 'high' },
    // ?delFail=<原因>（视觉门）：这一轮的用户消息带着送达编号，配一条失败的送达记录（见 seedTurnFailedDelivery），气泡与失败卡同时出现。
    { id: 'tf:u2', seq: 5, kind: 'user', turn: 'tf:t2', at: at(5), text: delFail() ? 'hi' : 'Add a short summary line too', source: 'kite', sender: { kind: 'user' }, ...(delFail() ? { deliveryId: 'tf:d2' } : {}) },
    { id: 'tf:a2', seq: 6, kind: 'text', turn: 'tf:t2', at: at(6), text: 'Let me start by drafting the summary line,' },
  ]
}

// 模型报错停下：一轮因模型侧报错收尾（endReason=model_error），对话里随后有一条云鸢自动续上送入的话（来源在送达记录里，见 seedAutoContinue）。
// 更早还有一轮同样停下过——那一轮读不到原因，页面说「未识别」那一句。原因行的内容由会话上的 modelStop 决定（夹具页 ?modelStop= 注入）。
function modelStopScene(): ConvItem[] {
  const now = Date.now()
  const t1 = 'ms:turn1'
  const t2 = 'ms:turn2'
  const at = (i: number) => now - 600_000 + i * 20_000
  return [
    { id: t1, seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(3), durationMs: 60_000, model: 'gpt-6.1-sol', effort: 'high', endReason: 'model_error' },
    { id: 'ms:u1', seq: 2, kind: 'user', turn: t1, at: at(0), text: '把登录页的校验逻辑改掉，并补上对应的测试', source: 'kite', sender: { kind: 'user' } },
    { id: 'ms:t1', seq: 3, kind: 'text', turn: t1, at: at(2), text: '我先看一下现在的校验写在哪里，再决定怎么拆。' },
    { id: t2, seq: 4, kind: 'turn', at: at(6), state: 'done', startedAt: at(6), endedAt: at(9), durationMs: 70_000, model: 'gpt-6.1-sol', effort: 'high', endReason: 'model_error' },
    { id: 'ms:auto', seq: 5, kind: 'user', turn: t2, at: at(6), text: '上一轮因模型服务连接中断而停下，请从停下的地方继续（云鸢自动续上，第 1 次）。', source: 'kite', sender: { kind: 'system' }, deliveryId: 'ms-auto-1' },
    { id: 'ms:t2', seq: 6, kind: 'text', turn: t2, at: at(8), text: '好的，我接着往下看登录页的校验。' },
  ]
}
function seedAutoContinue(sid: string) {
  const arr = recordsOf(sid)
  if (arr.some((d) => d.deliveryId === 'ms-auto-1')) return
  const iso = new Date(Date.now() - 480_000).toISOString()
  arr.push({ sessionId: sid, deliveryId: 'ms-auto-1', text: '', source: 'auto_continue', state: 'done', outcome: 'delivered', attempts: 1, createdAt: iso, updatedAt: iso })
}

// 在跑的动作单独一行、做完并入上一组：开场就有两条做完的命令和一条在跑的，之后按剧本一路演下去
// （命令做完并入 → 云鸢工具在跑 → 正文隔开后新起一行 → 命令与工具同时在跑 → 失败并入）。刷新页面重新开始。
const RR_TURN = 'rr:turn'
function runRowScene(): ConvItem[] {
  const now = Date.now()
  const t = (n: number) => now - 90_000 + n * 6_000
  return [
    { id: RR_TURN, seq: 1, kind: 'turn', at: t(0), state: 'running', startedAt: t(0), model: 'claude-opus-5-5', effort: 'high' },
    { id: 'rr:u1', seq: 2, kind: 'user', turn: RR_TURN, at: t(0), text: '帮我把登录页的校验改掉，顺便看看现在有哪些设备在线', source: 'kite', sender: { kind: 'user' } },
    { id: 'rr:t1', seq: 3, kind: 'text', turn: RR_TURN, at: t(1), text: '好，我先看一下登录页现在的写法。' },
    runRowAction('a1', 4, 'command', 'Bash', { command: 'git status --short', desc: '看改了哪些文件' }, 'done', t(2)),
    runRowAction('a2', 5, 'command', 'Bash', { command: 'rg -n "validate" src/login', desc: '找校验写在哪' }, 'done', t(3)),
    runRowAction('a3', 6, 'command', 'Bash', { command: 'pnpm test login', desc: '跑登录页的测试' }, 'running', now - 1_000),
  ]
}
function runRowAction(id: string, seq: number, actionKind: 'command' | 'mcp', tool: string, summary: ConvItem['summary'], state: string, at: number): ConvItem {
  return {
    id: `rr:${id}`, seq, kind: 'action', turn: RR_TURN, at, startedAt: at, state, actionKind, tool, summary,
    ...(state === 'running' ? {} : { endedAt: at + 2_000, result: { preview: state === 'failed' ? 'exit status 1' : 'ok', isError: state === 'failed', exitCode: state === 'failed' ? 1 : 0 } }),
  }
}
function playRunRow(sid: string) {
  // 开场先停 6 秒：给人（和视觉脚本）看清「在跑」那一行，再开始演。
  const step = (ms: number, fn: (m: Model) => void) => later(ms + 6_000, () => fn(modelOf(sid)))
  const now = () => Date.now()
  const put = (id: string, actionKind: 'command' | 'mcp', tool: string, summary: ConvItem['summary'], state: string, seqOf?: number) => {
    const m = modelOf(sid)
    const prev = m.items.find((x) => x.id === `rr:${id}`)
    upsert(sid, { ...runRowAction(id, prev?.seq ?? seqOf ?? nextSeq(m), actionKind, tool, summary, state, prev?.at ?? now()), at: prev?.at ?? now() })
  }
  const mcpSummary = { server: 'kite', tool: 'list_machines' }
  step(4_000, () => put('a3', 'command', 'Bash', { command: 'pnpm test login', desc: '跑登录页的测试' }, 'done'))
  step(6_500, () => put('m1', 'mcp', 'mcp__lumenlan__kite_list_machines', mcpSummary, 'running'))
  step(10_500, () => put('m1', 'mcp', 'mcp__lumenlan__kite_list_machines', mcpSummary, 'done'))
  step(12_000, (m) => upsert(sid, { id: 'rr:t2', seq: nextSeq(m), kind: 'text', turn: RR_TURN, at: now(), text: '在线的设备我看到了，再跑一遍构建确认没有问题。' }))
  step(13_000, () => put('d1', 'command', 'Bash', { command: 'pnpm build', desc: '构建' }, 'running'))
  step(17_000, () => put('d1', 'command', 'Bash', { command: 'pnpm build', desc: '构建' }, 'done'))
  step(19_000, () => put('e1', 'command', 'Bash', { command: 'pnpm lint', desc: '检查代码风格' }, 'running'))
  step(20_500, () => put('m2', 'mcp', 'mcp__lumenlan__kite_list_machines', mcpSummary, 'running'))
  step(24_000, () => put('m2', 'mcp', 'mcp__lumenlan__kite_list_machines', mcpSummary, 'done'))
  step(26_500, () => put('e1', 'command', 'Bash', { command: 'pnpm lint', desc: '检查代码风格' }, 'failed'))
  step(28_000, (m) => {
    upsert(sid, { id: 'rr:t3', seq: nextSeq(m), kind: 'text', turn: RR_TURN, at: now(), text: '校验已经改好，构建通过；代码风格检查有一处没过，我接着处理。' })
    const turn = modelOf(sid).items.find((x) => x.id === RR_TURN)
    if (turn) upsert(sid, { ...turn, state: 'done', endedAt: now(), durationMs: now() - (turn.startedAt ?? now()) })
  })
}
// 进行中层：记录还没落盘时由执行钩子补上的工具行（在跑 / 已完成），以及记录补齐那一刻。
// 进行中行与正式行用同一个条目编号、同一套渲染；它们在 live 里，不在 items 里，排在这一轮末尾。
const LV_TURN = 'lv:turn'
function liveScene(scene: MockScene): { items: ConvItem[]; live: ConvLive } {
  const now = Date.now()
  const en = locale.value === 'en'
  const items: ConvItem[] = [
    { id: LV_TURN, seq: 1, kind: 'turn', at: now - 200_000, state: 'running', startedAt: now - 200_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'lv:u1', seq: 2, kind: 'user', turn: LV_TURN, at: now - 200_000, text: en ? 'Sync the milestone criteria and tell the member to start.' : '把里程碑判据同步一下，再通知成员开工。', source: 'kite', sender: { kind: 'user' } },
    { id: 'lv:t1', seq: 3, kind: 'text', turn: LV_TURN, at: now - 190_000, text: en ? 'Checking the current state first.' : '我先看一下现在的状态。' },
    { id: 'lv:a1', seq: 4, kind: 'action', turn: LV_TURN, at: now - 180_000, startedAt: now - 180_000, endedAt: now - 179_000, state: 'done', actionKind: 'command', tool: 'Bash', summary: { command: 'git status --short', desc: '' }, result: { preview: 'M apps/kite-web/src/api/mockChat.ts', isError: false, exitCode: 0 } },
  ]
  const state = scene === 'claude-live-run' ? 'running' : 'done'
  const p1: ConvItem = {
    id: 'lv:p1', seq: 0, kind: 'action', turn: LV_TURN, at: now - 150_000, startedAt: now - 150_000, state, provisional: true,
    actionKind: 'mcp', tool: 'mcp__lumenlan__kite_send_session_input', summary: { server: 'kite', tool: 'kite_send_session_input' },
    ...(state === 'running' ? {} : { endedAt: now - 149_900 }),
  }
  return { items, live: { turnId: LV_TURN, actions: [p1] } }
}
// Codex 的进行中行只有「在跑」一种：调用开着、或调用已返回而命令转到后台（按进程号续上）。
// 前一条命令已完成（正式行）；这一条在后台跑，编号形如 <会话>:proc:<进程号>，与将来的正式行编号不同。
function codexLiveScene(): { items: ConvItem[]; live: ConvLive } {
  const now = Date.now()
  const en = locale.value === 'en'
  const T = 'cx:turn'
  const items: ConvItem[] = [
    { id: T, seq: 1, kind: 'turn', at: now - 120_000, state: 'running', startedAt: now - 120_000, model: 'gpt-5.5-codex', effort: 'high' },
    { id: 'cx:u1', seq: 2, kind: 'user', turn: T, at: now - 120_000, text: en ? 'Run the full test suite and tell me what fails.' : '跑一遍完整测试，告诉我哪些挂了。', source: 'kite', sender: { kind: 'user' } },
    { id: 'cx:t1', seq: 3, kind: 'text', turn: T, at: now - 110_000, text: en ? 'Installing dependencies first, then running the tests.' : '先装依赖，再跑测试。' },
    { id: 'cx:exec-1', seq: 4, kind: 'action', turn: T, at: now - 100_000, startedAt: now - 100_000, endedAt: now - 88_000, state: 'done', actionKind: 'command', tool: 'exec_command', summary: { command: 'pnpm install --frozen-lockfile', desc: '' }, result: { preview: 'Done in 12s', isError: false, exitCode: 0 } },
  ]
  const proc: ConvItem = { id: 'cx:proc:72278', seq: 0, kind: 'action', turn: T, at: now - 80_000, startedAt: now - 80_000, state: 'running', provisional: true, actionKind: 'command', tool: 'exec_command', summary: {} }
  return { items, live: { turnId: T, actions: [proc] } }
}
function playLiveFill(sid: string) {
  later(4_000, () => {
    const m = modelOf(sid)
    const prev = m.live?.actions.find((x) => x.id === 'lv:p1')
    if (!prev) return
    // 记录落盘：它前面多一段看不见的思考；这条以同一编号换成带结果的正式行，进行中层在同一帧里清空。
    upsert(sid, { id: 'lv:th1', seq: 6, kind: 'thinking', turn: LV_TURN, at: prev.at! - 1_000, text: '', hidden: true })
    const formal: ConvItem = { ...prev, seq: 7, provisional: undefined, result: { preview: '{"ok":true}', isError: false } }
    if (new URLSearchParams(location.search).get('dliveRekey')) {
      // 对照：补齐时换了编号。视觉门用它证明「同一节点」断言会变红。
      upsert(sid, { ...formal, id: 'lv:p1x' }, { turnId: LV_TURN, actions: [] })
    } else upsert(sid, formal, { turnId: LV_TURN, actions: [] })
    // 视觉门取样用：标出补齐已经发生（界面上补齐前后应当看不出差别）。
    document.documentElement.dataset.dliveFilled = String(m.rev)
  })
}
// 压缩上下文：一轮开着并在压缩（挂在这一轮的条目上）；或空闲时手动 /compact（挂在对话上，没有一轮开着）。
// 原生结束时：压缩标记撤掉，对话流里多一条「上下文已压缩」备注。
const CP_TURN = 'cp:turn'
function compactingScene(idle = false): ConvItem[] {
  const now = Date.now()
  const en = locale.value === 'en'
  const items: ConvItem[] = [
    { id: CP_TURN, seq: 1, kind: 'turn', at: now - 300_000, state: idle ? 'done' : 'running', startedAt: now - 300_000, ...(idle ? { endedAt: now - 120_000, durationMs: 180_000 } : { compacting: { since: new Date(now - 12_000).toISOString(), source: 'hook' as const } }), model: 'claude-opus-5-5', effort: 'high' },
    { id: 'cp:u1', seq: 2, kind: 'user', turn: CP_TURN, at: now - 300_000, text: en ? 'Go through the whole login flow and write down what to fix.' : '把整个登录流程过一遍，列出要改的地方。', source: 'kite', sender: { kind: 'user' } },
    { id: 'cp:t1', seq: 3, kind: 'text', turn: CP_TURN, at: now - 280_000, text: en ? 'I have read the three modules and noted five issues so far.' : '三个模块我都读完了，目前记下五处问题。' },
  ]
  return items
}
/** D6 调试页：?subtaskFinishMs=<毫秒> 让第一个在跑的子任务到点做完（看换组；指针在列表上时不换，移开才换）。 */
function playSubtaskFinish(sid: string) {
  const ms = Number(new URLSearchParams(location.search).get('subtaskFinishMs') ?? '0')
  if (!ms) return
  later(ms, () => {
    const cur = modelOf(sid).items.find((x) => x.subtask?.state === 'running')
    if (cur?.subtask) upsert(sid, { ...cur, subtask: { ...cur.subtask, state: 'done', endedAt: Date.now(), result: locale.value === 'en' ? 'Done.' : '做完了。' } })
  })
}
/** 压缩结束的演示：几秒后标记撤掉，对话流里出现「上下文已压缩」。 */
function playCompacting(sid: string, idle: boolean) {
  later(Number(new URLSearchParams(location.search).get('chatCompactMs') ?? '9000'), () => {
    const m = modelOf(sid)
    if (idle) {
      m.compacting = undefined
      m.rev++
      sink?.event({ sessionId: sid, epoch: EPOCH, rev: m.rev, op: 'compacting' })
    } else {
      const cur = m.items.find((x) => x.id === CP_TURN)
      if (cur) upsert(sid, { ...cur, compacting: undefined })
    }
    const m2 = modelOf(sid)
    upsert(sid, { id: 'cp:note', seq: nextSeq(m2), kind: 'note', noteKind: 'compacted', turn: CP_TURN, at: Date.now() })
  })
}
// 排队中的消息：一轮还在跑，用户忙时发的话进了智能体自己的排队。记录里还没有这几条，气泡来自本机送达记录（seedQueued）。
const QUEUE_TURN = 'qu:turn'
// 提问卡点选后代发的作答：questionItemId 是数组的原文（线上截图里的形态），对话里该显示成「题目 → 答案」。
const REPLY_MARK_RAW = '<send_user_message_question_reply>[{"answer":"允许重启并继续清理","question":"是否允许重启 mac 上的云鸢后台，以继续清理这个卡住的对话？这会短暂中断当前对话。","questionItemId":["request_user_input_async","call_00e0bf58ef034977a756eb7092fe29cd",0]}]</send_user_message_question_reply>'
function queueScene(withReply = false): ConvItem[] {
  const now = Date.now()
  const en = locale.value === 'en'
  const reply: ConvItem[] = withReply
    ? [
        { id: 'qu:r1', seq: 5, kind: 'user', turn: QUEUE_TURN, at: now - 60_000, text: REPLY_MARK_RAW, source: 'kite', sender: { kind: 'user' } },
        { id: 'qu:r2', seq: 6, kind: 'user', turn: QUEUE_TURN, at: now - 50_000, text: REPLY_MARK_RAW, source: 'kite', sender: { kind: 'session', name: '', role: 'session' } },
      ]
    : []
  return [
    { id: QUEUE_TURN, seq: 1, kind: 'turn', at: now - 90_000, state: 'running', startedAt: now - 90_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'qu:u1', seq: 2, kind: 'user', turn: QUEUE_TURN, at: now - 90_000, text: en ? 'Run the whole test suite and tell me what fails.' : '把整套测试跑一遍，告诉我哪些挂了。', source: 'kite', sender: { kind: 'user' } },
    { id: 'qu:t1', seq: 3, kind: 'text', turn: QUEUE_TURN, at: now - 80_000, text: en ? 'Running them now; this takes a few minutes.' : '正在跑，要几分钟。' },
    { id: 'qu:a1', seq: 4, kind: 'action', turn: QUEUE_TURN, at: now - 70_000, startedAt: now - 70_000, endedAt: now - 20_000, state: 'done', actionKind: 'command', tool: 'Bash', summary: { command: 'pnpm test:unit', desc: '' }, result: { preview: '212 passed', isError: false, exitCode: 0 } },
    ...reply,
  ]
}
function seedQueued(sid: string, scene: string) {
  const arr = recordsOf(sid)
  if (arr.some((d) => d.deliveryId.startsWith('qu-'))) return
  const en = locale.value === 'en'
  const turnEnd = scene === 'claude-queue-turnend'
  const base = en ? ["Don't run the slow tests, look at the log first", 'Also check the lint output'] : ['先别跑测试，看一下日志', '顺便看一下 lint 的输出']
  // ?chatQueueN=<条数>：排队很多条（长列表），最后一条是一大段话（长文本折行）。
  const n = Math.max(1, Number(new URLSearchParams(location.search).get('chatQueueN') ?? '2') || 2)
  const longText = en ? 'Before you continue, please also double-check the migration order, the rollback script and every place that still reads the old column name, then tell me what you found.' : '继续之前，请再核对一遍迁移的先后顺序、回滚脚本，以及所有还在读旧字段名的地方，然后告诉我查到了什么。'
  const texts = Array.from({ length: n }, (_, i) => (i === n - 1 && n > 2 ? longText : `${base[i % base.length]}${n > 2 ? ` (${i + 1})` : ''}`))
  texts.forEach((text, i) => {
    const at = new Date(Date.now() - 6_000 - (n - i) * 100).toISOString()
    arr.push({ sessionId: sid, deliveryId: `qu-${i + 1}`, text, source: 'web', attempts: 1, createdAt: at, updatedAt: at, state: 'done', outcome: 'written', reason: 'native_queued', queuedUntil: turnEnd ? 'turn_end' : 'tool' })
  })
  if (scene === 'claude-queue-reply') {
    const at = new Date(Date.now() - 3_000).toISOString()
    arr.push({ sessionId: sid, deliveryId: 'qu-reply-1', text: REPLY_MARK_RAW, source: 'web', attempts: 1, createdAt: at, updatedAt: at, state: 'done', outcome: 'written', reason: 'native_queued', queuedUntil: 'tool' })
  }
}
// 云鸢替用户送入的话：行动续接（长，带标题 / 列表 / 代码块 / 链接）、分路开工、任务交接、主持来信，夹在用户亲手输入的话之间。
// 同样是拼出来的条目，类别（sender.class）与 daemon 配对账本里落盘的一致；正文全是虚构的结构样例。
function senderName(): string {
  const o = new URLSearchParams(location.search).get('senderName')
  if (o) return o
  return locale.value === 'en' ? 'Platform v0.26.0 tag and release' : '平台 v0.26.0 打 tag 并投产'
}
// 子智能体：一次派出四个（在跑、做完、没成功、已停止），中间隔一段说明后再派一个用量口径不同的（Codex 累计，不显示用量）。
// 现状只看每个子任务自己的状态：外层「派出」动作早已做完，子任务仍在跑。
// D6 调试页：?subtasks=1|2|8|ended-now|ended|turns；配 ?subtaskFinishMs= 看换组 换子任务的数量与状态（不带 = 原来那一屏）。
function subtaskScene(): ConvItem[] {
  const pick = new URLSearchParams(location.search).get('subtasks')
  if (pick) return subtaskVariant(pick)
  return subtaskBase()
}
function subtaskVariant(pick: string): ConvItem[] {
  const now = Date.now()
  const en = locale.value === 'en'
  const out: ConvItem[] = []
  let seq = 0
  const turn = (id: string, startAgo: number, running: boolean, userText: string, lead: string) => {
    out.push({ id, seq: ++seq, kind: 'turn', at: now - startAgo, state: running ? 'running' : 'done', startedAt: now - startAgo, ...(running ? {} : { endedAt: now - startAgo + 60_000, durationMs: 60_000 }), model: 'claude-opus-5-5', effort: 'high' })
    out.push({ id: `${id}:u`, seq: ++seq, kind: 'user', turn: id, at: now - startAgo, text: userText, source: 'kite', sender: { kind: 'user' } })
    out.push({ id: `${id}:t`, seq: ++seq, kind: 'text', turn: id, at: now - startAgo + 2_000, text: lead })
  }
  const agent = (t: string, id: string, startAgo: number, sub: Omit<NonNullable<ConvItem['subtask']>, 'startedAt'>) =>
    out.push({ id, seq: ++seq, kind: 'action', turn: t, at: now - startAgo, startedAt: now - startAgo, endedAt: now - startAgo + 800, state: 'done', actionKind: 'agent', tool: 'Agent', summary: {}, subtask: { startedAt: now - startAgo, ...sub } })
  const tail = (t: string, text: string) => out.push({ id: `${t}:end`, seq: ++seq, kind: 'text', turn: t, at: now - 1_000, text })
  const N = (zh: string, enText: string) => (en ? enText : zh)
  const ended = (ago: number, dur: number) => ({ endedAt: now - ago, startedAt: now - ago - dur })
  // 登录页改版：与题图里主持派出两个成员的故事一致（一个在跑、一个已做完）。
  if (pick === 'login') {
    const t = 'v:login'
    turn(t, 600_000, true, N('先把登录页的校验和样式拆成两个任务对话，我这边盯着整体进度。', 'Split the login page validation and styling into two task conversations; I will keep an eye on the whole.'), N('好，我拆成两件事，分别派给两位成员。', 'Sure. I will split this into two pieces and hand each to a member.'))
    agent(t, 'v:l1', 590_000, { title: N('把登录页的表单校验改成提交时统一提示', 'Validate the login form once on submit'), state: 'running', steps: 9, tokens: 120_000, tokenBasis: 'claude', background: true, role: 'general-purpose' })
    agent(t, 'v:l2', 590_000, { title: N('对齐登录页样式', 'Match the login page to the new design'), state: 'done', ...ended(60_000, 420_000), steps: 14, tokens: 96_000, tokenBasis: 'claude', result: N('**样式已对齐**：按钮、间距、浅色与深色都核对过。', '**Styles matched:** buttons, spacing and both themes checked.') })
    tail(t, N('两位成员各做各的，我在这里盯着整体进度。', 'Both members are on it; I will watch the overall progress from here.'))
    return out
  }
  if (pick === 'turns') {
    const t1 = 'v:t1'
    turn(t1, 3_600_000, false, N('先摸一下创作台现在的结构，别改代码。', 'Map out how the creator page is built today. No code changes.'), N('好，派两个帮手分头看。', 'Sure, sending two helpers to look in parallel.'))
    agent(t1, 'v:a1', 3_590_000, { title: N('Kite 创作台调研', 'Survey the Kite creator page'), state: 'done', ...ended(3_400_000, 150_000), steps: 38, tokens: 412_000, tokenBasis: 'claude', result: N('创作台分三栏，入口在左栏。', 'The page has three columns; entry points live in the left one.') })
    agent(t1, 'v:a2', 3_590_000, { title: N('导航与交互摸底', 'Review the navigation and interactions'), state: 'done', ...ended(3_380_000, 170_000), steps: 41, tokens: 388_000, tokenBasis: 'claude', result: N('导航有两处叫法不一致。', 'Two places name the same thing differently.') })
    tail(t1, N('两边都看完了，结论在上面。', 'Both are done; findings are above.'))
    const t2 = 'v:t2'
    turn(t2, 240_000, true, N('按刚才的结论把发布准备拆开做。', 'Split the release prep based on what we found.'), N('派三个帮手同时做。', 'Sending three helpers at once.'))
    agent(t2, 'v:b1', 230_000, { title: N('整理发布说明', 'Tidy up the release notes'), state: 'running', steps: 7, tokens: 263_000, tokenBasis: 'claude', background: true, role: 'general-purpose' })
    agent(t2, 'v:b2', 230_000, { title: N('核对所有中英文案有没有漏翻', 'Check every translated string'), state: 'done', ...ended(40_000, 190_000), steps: 12, tokens: 8_600, tokenBasis: 'claude', result: N('**发现 3 处**缺英文，已补齐。', '**Found 3 strings** missing English; fixed.') })
    agent(t2, 'v:b3', 230_000, { title: N('和上一版逐项对比', 'Compare with last release'), state: 'running', steps: 19 })
    return out
  }
  const t = 'v:t'
  const allEnded = pick === 'ended' || pick === 'ended-now'
  const endBase = pick === 'ended-now' ? 8_000 : 70_000
  turn(t, 400_000, !allEnded, N('把发布准备拆给几个帮手同时做，做完告诉我。', 'Split the release prep across a few helpers and report back.'), N('好，我同时派出几个帮手。', 'On it: sending helpers out in parallel.'))
  const pool: Array<[string, string, Omit<NonNullable<ConvItem['subtask']>, 'startedAt' | 'title'>]> = [
    ['Kite 创作台调研', 'Survey the Kite creator page', { state: 'running', steps: 38, tokens: 412_000, tokenBasis: 'claude', model: 'claude-opus-5-5', effort: 'high' }],
    ['导航与交互摸底', 'Review the navigation and interactions', { state: 'running', steps: 41, tokens: 388_000, tokenBasis: 'claude', model: 'claude-sonnet-5-5', effort: 'medium' }],
    ['核对所有中英文案有没有漏翻', 'Check every translated string', { state: 'done', ...ended(120_000, 192_000), steps: 12, tokens: 8_600, tokenBasis: 'claude', result: N('**发现 3 处**缺英文版本，已全部补齐。', '**Found 3 strings** missing English; fixed.') }],
    ['跑一遍全量检查', 'Run the full check suite', { state: 'failed', ...ended(200_000, 45_000), failure: 'thread_limit', rounds: 2 }],
    ['和上一版逐项对比', 'Compare with last release', { state: 'stopped', ...ended(150_000, 90_000), failure: 'interrupted' }],
    ['起草更新日志，按模块分段并标出需要拍板的地方', 'Draft the changelog by module and flag open decisions', { state: 'running', steps: 9, tokens: 120_000, tokenBasis: 'codex_cumulative', model: 'gpt-6.1-sol', effort: 'xhigh' }],
    ['检查安装包大小', 'Check the installer size', { state: 'done', ...ended(90_000, 60_000), steps: 5, tokens: 21_000, tokenBasis: 'claude', result: N('比上一版小 2%。', '2% smaller than last release.') }],
    ['回看上一版的用户反馈', 'Go through feedback on the last release', { state: 'done', ...ended(30_000, 210_000), steps: 23, tokens: 96_000, tokenBasis: 'claude', result: N('有两条反馈和这次改动有关。', 'Two pieces of feedback relate to this change.') }],
  ]
  const count = pick === '1' ? 1 : pick === '2' ? 2 : 8
  pool.slice(0, count).forEach(([zh, enT, sub], i) => {
    // ended：全部结束满 60 秒（安静态）；ended-now：在跑的那几个刚做完（活跃态，约 50 秒后自己转安静）。
    const s = allEnded && sub.state === 'running' ? { ...sub, state: 'done' as const, ...ended(endBase + i * 3_000, 150_000), result: N('做完了。', 'Done.') } : pick === 'ended' ? { ...sub, ...ended(endBase + 20_000 + i * 3_000, 60_000) } : sub
    agent(t, `v:a${i + 1}`, 390_000 - i * 15_000, { title: en ? enT : zh, ...s })
  })
  tail(t, allEnded ? N('几个帮手都结束了，结论我汇总如下。', 'All helpers have finished; summary below.') : N('它们在做，我先看看别的。', 'While they work, I will look at something else.'))
  return out
}
function subtaskBase(): ConvItem[] {
  const now = Date.now()
  const en = locale.value === 'en'
  const T = 'sb:turn'
  const at = (n: number) => now - 400_000 + n * 20_000
  const agent = (id: string, seq: number, n: number, subtask: NonNullable<ConvItem['subtask']>): ConvItem => ({ id, seq, kind: 'action', turn: T, at: at(n), startedAt: at(n), endedAt: at(n) + 800, state: 'done', actionKind: 'agent', tool: 'Agent', summary: {}, subtask })
  return [
    { id: T, seq: 1, kind: 'turn', at: at(0), state: 'running', startedAt: at(0), model: 'claude-opus-5-5', effort: 'high' },
    { id: 'sb:u1', seq: 2, kind: 'user', turn: T, at: at(0), text: en ? 'Split the release prep across a few helpers and report back.' : '把发布准备拆给几个帮手同时做，做完告诉我。', source: 'kite', sender: { kind: 'user' } },
    { id: 'sb:t1', seq: 3, kind: 'text', turn: T, at: at(1), text: en ? 'On it: sending four helpers out in parallel.' : '好，我同时派出四个帮手。' },
    agent('sb:a1', 4, 2, { title: en ? 'Tidy up the release notes' : '整理发布说明', state: 'running', startedAt: at(2), steps: 7, tokens: 263_000, tokenBasis: 'claude', model: 'claude-opus-5-5', effort: 'high', background: true, role: 'general-purpose', recent: [{ kind: 'read', label: 'docs/release-notes/v0.27.1.md' }, { kind: 'command', label: 'go test ./apps/kite-relay/...' }, { kind: 'edit', label: 'docs/release-notes/v0.27.1.md' }] }),
    agent('sb:a2', 5, 2, { title: en ? 'Check every translated string' : '核对所有中英文案有没有漏翻', state: 'done', startedAt: at(2), endedAt: at(2) + 192_000, steps: 12, tokens: 8_600, tokenBasis: 'claude', model: 'claude-sonnet-5-5', effort: 'medium', result: en ? '**Found 3 strings** missing an English version; fixed all of them.' : '**发现 3 处**缺英文版本，已全部补齐。' }),
    agent('sb:a3', 6, 2, { title: en ? 'Run the full check suite' : '跑一遍全量检查', state: 'failed', startedAt: at(2), endedAt: at(2) + 45_000, failure: 'thread_limit', rounds: 2, model: 'claude-haiku-5-5', effort: 'low' }),
    agent('sb:a4', 7, 2, { title: en ? 'Compare with last release' : '和上一版逐项对比', state: 'stopped', startedAt: at(2), endedAt: at(2) + 90_000, failure: 'interrupted' }),
    { id: 'sb:t2', seq: 8, kind: 'text', turn: T, at: at(5), text: en ? 'While they work, one more helper for the changelog.' : '它们在做的时候，我再派一个去写更新日志。' },
    agent('sb:a5', 9, 6, { title: en ? 'Draft the changelog' : '起草更新日志', state: 'running', startedAt: at(6), tokens: 120_000, tokenBasis: 'codex_cumulative', model: 'gpt-6.1-sol', effort: 'xhigh' }),
  ]
}
// ?chatPathLinks=1：正文里指向本机文件的链接各种形态一屏摆全。在演示目录里的（readme.md、src/main.ts）问到「在」才成可点的预览；
// 其余（不在、目录外）是普通文字；一条网页链接照旧；file:// 那条换成路径判断。
function pathLinksScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'pl:turn'
  const text = [
    '三处都改好了：入口在[说明文档](/home/me/work/myrepo/readme.md:17)，实现在[主流程](src/main.ts#L42-L50)，',
    '旧路径写法的[预览页](file:///home/me/work/myrepo/preview.html)也同步了；这份[已经删掉的草稿](/home/me/work/myrepo/draft.md)不用再看，',
    '[目录外的那份](../../etc/hosts.md)只是对照。规则细节见[设计说明](https://example.com/design)。',
    '',
    '带行号的 `行内代码` 也一样：[`readme.md`](./readme.md:3) 在，[`gone.md`](./gone.md:3) 不在。',
  ].join('\n')
  return [
    { id: turn, seq: 1, kind: 'turn', at: now - 60_000, state: 'done', startedAt: now - 60_000, endedAt: now - 30_000, durationMs: 30_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'pl:u1', seq: 2, kind: 'user', turn, at: now - 59_000, text: '改完告诉我改了哪几处', source: 'terminal' },
    { id: 'pl:t1', seq: 3, kind: 'text', turn, at: now - 31_000, text },
  ]
}

/** 代码块复制：一段多行 JSON 与一段很长的单行命令。 */
function codeCopyScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'cc:turn'
  const text = [
    '配置改成这样：',
    '',
    '```json',
    '{',
    '  "name": "kite-web",',
    '  "port": 5443,',
    '  "features": ["chat", "files"]',
    '}',
    '```',
    '',
    '然后跑：',
    '',
    '```bash',
    'pnpm --filter web exec vitest run src/components/MarkdownRenderer.output.test.ts src/components/MarkdownRenderer.embeds.test.ts --reporter=verbose --coverage=false',
    '```',
  ].join('\n')
  return [
    { id: turn, seq: 1, kind: 'turn', at: now - 60_000, state: 'done', startedAt: now - 60_000, endedAt: now - 30_000, durationMs: 30_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'cc:u1', seq: 2, kind: 'user', turn, at: now - 59_000, text: '配置怎么改？', source: 'terminal' },
    { id: 'cc:t1', seq: 3, kind: 'text', turn, at: now - 31_000, text },
  ]
}

/** 流程图（对话里没标语言的 flowchart，节点文字有中文与 <br/>）；第二段是写坏了的，画不出。 */
function diagramScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'dg:turn'
  const text = [
    '开一台云电脑再发消息，大致是这样走的：',
    '',
    '```',
    'flowchart TD',
    '    A[用户发起对话] --> B{电脑在线?}',
    '    B -- 是 --> C[直接开始<br/>第一轮回复]',
    '    B -- 否 --> D[云电脑开机<br/>保存的文件原样恢复]',
    '    D --> C',
    '    C --> E[完成后自动保存]',
    '```',
    '',
    '下面这张少写了一半：',
    '',
    '```mermaid',
    'flowchart TD',
    '    A[开始] -->',
    '```',
  ].join('\n')
  return [
    { id: turn, seq: 1, kind: 'turn', at: now - 60_000, state: 'done', startedAt: now - 60_000, endedAt: now - 30_000, durationMs: 30_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'dg:u1', seq: 2, kind: 'user', turn, at: now - 59_000, text: '流程怎么走？', source: 'terminal' },
    { id: 'dg:t1', seq: 3, kind: 'text', turn, at: now - 31_000, text },
  ]
}

function sentScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'st:turn'
  const at = (i: number) => now - 120_000 + i * 5_000
  const user = (id: string, seq: number, n: number, text: string, sender: ConvItem['sender']): ConvItem => ({ id, seq, kind: 'user', turn, at: at(n), text, source: 'kite', sender })
  const resume = [
    '【云鸢 · 行动续接】这个行动上次停在「整理发布说明」这一步，下面是接着做需要的全部背景。',
    '',
    '## 已完成',
    '- 迁移脚本已写好并通过本地检查',
    '- 测试夹具已补齐，覆盖空值与超长输入',
    '- 发布说明的第一稿已放进行动资料',
    '',
    '## 接下来',
    '1. 把第一稿按评审意见改一遍',
    '2. 跑一遍全量检查，确认没有新增的失败',
    '3. 结果写进报告，再交给主持',
    '',
    '检查可以直接用：',
    '',
    '```sh',
    'make check && make test',
    '```',
    '',
    '约束与验收标准见 [行动资料](https://example.com/action/doc)，遇到拿不准的地方先问主持，不要自己改范围。',
    '',
    '## 注意',
    '- 不要动已合入的部分',
    '- 报告里写清楚哪些是实测、哪些是推断',
    '<script>window.__pwned = 1</script>',
  ].join('\n')
  return [
    { id: turn, seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(14), durationMs: 70_000, model: 'claude-opus-5-5', effort: 'high' },
    user('st:u1', 2, 0, '接着上次的活干', { kind: 'user' }),
    user('st:r1', 3, 1, resume, { kind: 'system', class: 'resume' }),
    { id: 'st:t1', seq: 4, kind: 'text', turn, at: at(3), text: '收到，我先看一眼已完成的部分，再按「接下来」往下做。' },
    user('st:d1', 5, 5, '先用 read_action_doc 读取行动 tk_demo 的 任务单/成员甲.md（version=2），再执行以下任务。\n只改发布说明，不动其它文件。', { kind: 'system', class: 'dispatch' }),
    user('st:h1', 6, 6, '- 把「迁移脚本」的说明补进发布说明\n- 交付前跑一遍检查', { kind: 'system', class: 'handoff' }),
    user('st:m1', 7, 7, '主持提醒：这个成员先别合并，等另一个成员的结果出来再一起看。', { kind: 'session', name: '牵线 主持', role: 'host' }),
    { id: 'st:t2', seq: 8, kind: 'text', turn, at: at(9), text: '好的，我先把发布说明改完，合并等主持的通知。' },
    user('st:u2', 9, 10, '改完告诉我一声', { kind: 'user' }),
    // 成员发来的话：来源行说分路名称（relay 按分路取名）。?senderName= 可换成别的名字，走查长名与旧形态（会话首句）用。
    user('st:m2', 10, 11, locale.value === 'en' ? 'Release notes are done, ready for your review.' : '发布说明改完了，等你看一眼。', { kind: 'session', name: senderName(), role: 'member' }),
  ]
}

const LONG_QUESTION = '这次改动同时动了登录、计费和通知三块，而且其中两块是上一版就遗留下来的老问题，现在要把它们放进同一个版本一起验，还是拆开分两次投产？先说清楚你更在意哪一头：尽快上线，还是一次验完。'
const LONG_HINT = '等改名做完再投产，期间不再接新的需求，也不再动登录相关的任何文件，投产之后再统一回头补测试和文档。'
function longTurnScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'lt:turn'
  const start = now - 50 * 60_000
  const items: ConvItem[] = [
    { id: turn, seq: 1, kind: 'turn', at: start, state: 'running', startedAt: start, model: 'gpt-6.1-sol', effort: 'high' },
    { id: 'lt:u0', seq: 2, kind: 'user', turn, at: start, text: '把预约和问诊两条线的遗留问题逐个复现并修掉', source: 'terminal' },
  ]
  for (let i = 0; i < 130; i++) {
    const seq = 3 + i * 2
    const at = start + (i + 1) * 20_000
    items.push({ id: `lt:c${i}`, seq, kind: 'action', turn, at, state: 'done', startedAt: at, endedAt: at + 800, actionKind: 'command', tool: 'shell', summary: { command: `pnpm test -- appointment-${i}` } })
    items.push({ id: `lt:t${i}`, seq: seq + 1, kind: 'text', turn, at: at + 900, text: `第 ${i + 1} 项已复现，正在处理。` })
  }
  return items
}

const LONG_COMMAND =
  'cd /home/dev/work/site/docs/validation/visual/round-01 && sed -i "s#^const dirStop = .*#const dirStop = process.env.STOP_BEFORE_DIR || fileURLToPath(new URL(\'../../round-01/before/\', import.meta.url))#" before-run.mjs && mkdir -p /home/dev/work/site-stop/docs/validation/visual/round-01/before && cd /home/dev/work/site && rm -rf before/* && ls /home/dev/work/site-stop/docs/validation/visual/round-01/before | wc -l'
// 过程说明：智能体在动手之间写下的几段话。样本里的思考在录制那台机器上都被藏起来了（没有正文），
// 所以这一幕由条目拼出——命令取样本的形态，说明是占位文字（不含任何真实会话的原文）；其中一段很长，另有一条被藏起来的。
const THOUGHT_TEXTS = [
  '这是第一段过程说明（占位文字）：先确认现状，再动手。',
  '这是第二段过程说明的第 1 个自然段（占位文字）：用来撑出超过三行的篇幅，验证长说明默认折叠、点开后看全文。重复的句子只是为了凑长度，没有实际含义。\n\n这是第二段过程说明的第 2 个自然段（占位文字）：用来撑出超过三行的篇幅，验证长说明默认折叠、点开后看全文。重复的句子只是为了凑长度，没有实际含义。\n\n这是第二段过程说明的第 3 个自然段（占位文字）：用来撑出超过三行的篇幅，验证长说明默认折叠、点开后看全文。重复的句子只是为了凑长度，没有实际含义。\n\n这是第二段过程说明的第 4 个自然段（占位文字）：用来撑出超过三行的篇幅，验证长说明默认折叠、点开后看全文。重复的句子只是为了凑长度，没有实际含义。',
  '这是第三段过程说明（占位文字）：确认结果后给出回复。',
]
function thoughtScene(): ConvItem[] {
  const now = Date.now()
  const turn = 'th:turn'
  const at = (i: number) => now - 60_000 + i * 4_000
  const action = (n: number, command: string, desc: string, preview: string): ConvItem => ({
    id: `th:a${n}`, seq: n * 10 + 3, kind: 'action', turn, at: at(n), state: 'done', startedAt: at(n), endedAt: at(n) + 1500,
    actionKind: 'command', tool: 'Bash', summary: { command, desc }, result: { preview, bytes: preview.length },
  })
  const thought = (n: number, text?: string): ConvItem => ({ id: `th:t${n}`, seq: n * 10 + 2, kind: 'thinking', turn, at: at(n), ...(text ? { text } : { hidden: true }) })
  return [
    { id: turn, seq: 1, kind: 'turn', at: at(0), state: 'done', startedAt: at(0), endedAt: at(12), durationMs: 48_000, model: 'claude-opus-5-5', effort: 'high' },
    { id: 'th:u', seq: 2, kind: 'user', turn, at: at(0), text: '帮我看看生产机上有没有 mysql 8.0.13 的镜像，有的话起个临时库跑一遍集成用例', source: 'terminal' },
    thought(1, THOUGHT_TEXTS[0]),
    action(1, 'docker images --format "{{.Repository}}:{{.Tag}}" --filter reference=mysql', '列出本地 mysql 镜像', 'mysql:8.0.13'),
    action(2, 'docker ps --format "{{.Names}}"', '看有没有在跑的容器', 'kite-relay'),
    thought(3, THOUGHT_TEXTS[1]),
    action(4, 'docker run -d --name tmp-mysql -e MYSQL_ROOT_PASSWORD=probe mysql:8.0.13', '起临时库', 'a1b2c3d4e5f6'),
    thought(5),
    action(6, 'docker rm -f tmp-mysql', '停掉并删除临时库', 'tmp-mysql'),
    thought(7, THOUGHT_TEXTS[2]),
    { id: 'th:x', seq: 100, kind: 'text', turn, at: at(10), text: '集成用例已在 mysql 8.0.13 上跑完，全部通过；临时库已经删除。' },
  ]
}

// ── DeepSeek 场景 ──
// DeepSeek 场景的条目形态：ConvItem.waitQueued / ConvItem.reply；送达行带 SessionDelivery.writtenAt 与原因码。
const DSH_TURN1 = 'dsh:turn1'
const DSH_TURN2 = 'dsh:turn2'
function dshQuestion(text: string, options: string[], multi = false): ConvItem['questions'] {
  return [{ header: '', text, multi, options: options.map((label, index) => ({ index, label })) }]
}
function dshLayoutScene(): ConvItem[] {
  const now = Date.now()
  const at = (min: number) => now - min * 60_000
  const q = (id: string, seq: number, min: number, text: string, opts: string[], extra: Partial<ConvItem> = {}): ConvItem => ({
    id: `dsh:${id}`, seq, kind: 'waiting', turn: DSH_TURN1, at: at(min), state: 'open', waitKind: 'question', menuId: `ask:${id}`, waitQueued: true,
    prompt: text, questions: dshQuestion(text, opts), ...extra,
  })
  const params = new URLSearchParams(location.search)
  if (params.get('dshThought') === '1') {
    const en = params.get('lang') === 'en'
    const first = en ? 'I will check the release notes carefully. '.repeat(12) : '我先仔细核对发布说明里的每一项内容。'.repeat(12)
    const second = en ? 'The versions match; I will summarize the result.' : '版本号一致，我会整理核对结果。'
    return [
      { id: DSH_TURN1, seq: 1, kind: 'turn', at: at(5), state: 'done', startedAt: at(5), endedAt: at(1) },
      { id: 'dsh:u1', seq: 2, kind: 'user', turn: DSH_TURN1, at: at(5), text: en ? 'Check the release notes' : '核对发布说明', source: 'kite' },
      { id: 'dsh:thought1', seq: 3, kind: 'thinking', turn: DSH_TURN1, at: at(4), text: first },
      { id: 'dsh:action1', seq: 4, kind: 'action', turn: DSH_TURN1, at: at(3), state: 'done', actionKind: 'read', tool: 'Read' },
      { id: 'dsh:thought2', seq: 5, kind: 'thinking', turn: DSH_TURN1, at: at(2), text: second },
      { id: 'dsh:answer', seq: 6, kind: 'text', turn: DSH_TURN1, at: at(1), text: en ? 'The release notes are consistent.' : '发布说明核对完成。' },
    ]
  }
  const reason = params.get('dshReason') ?? 'timeout'
  // 夹具的「只看」：card:<态> 只留那一张提问卡，del:<态> 不留提问卡（送达行在 seedDshDeliveries 里筛）。
  const only = params.get('dshOnly') ?? ''
  const keep = (it: ConvItem) => it.kind !== 'waiting' || (only.startsWith('card:') ? it.id === `dsh:q-${only.slice(5)}` : !only.startsWith('del:'))
  const items: ConvItem[] = [
    { id: DSH_TURN1, seq: 1, kind: 'turn', at: at(40), state: 'done', startedAt: at(40), endedAt: at(31), durationMs: 540_000, model: 'deepseek-v4', effort: 'high' },
    { id: 'dsh:u1', seq: 2, kind: 'user', turn: DSH_TURN1, at: at(40), text: '把发布说明里的版本号核对一遍，有拿不准的地方问我', source: 'kite', sender: { kind: 'user' } },
    { id: 'dsh:t1', seq: 3, kind: 'text', turn: DSH_TURN1, at: at(39), text: '好，我先列出发布说明里出现的全部版本号，有几处需要你定一下。' },
    q('q-open', 4, 38, '发布说明里的版本号要写成 v0.26.8 还是 0.26.8？', ['带 v：v0.26.8', '不带 v：0.26.8']),
    q('q-queued', 5, 37, '「已知问题」一节要不要保留？', ['保留', '删掉'], { reply: { deliveryId: 'reply:ask:q-queued:1', attempt: 1, state: 'queued', cancellable: true, answer: '保留' } }),
    q('q-written', 6, 36, '更新日期写今天还是投产当天？', ['今天', '投产当天'], { reply: { deliveryId: 'reply:ask:q-written:1', attempt: 1, state: 'written', cancellable: false, answer: '投产当天' } }),
    q('q-uncertain', 7, 35, '英文版要不要一起改？', ['一起改', '先不改'], { reply: { deliveryId: 'reply:ask:q-uncertain:1', attempt: 1, state: 'not_confirmed', reason: 'uncertain', cancellable: false, answer: '一起改' } }),
    q('q-failed', 8, 34, '截图要不要换成深色主题的？', ['换', '不换'], { reply: { deliveryId: 'reply:ask:q-failed:1', attempt: 1, state: 'failed', reason, cancellable: false, answer: '不换' } }),
    { ...q('q-answered', 9, 33, '标题里要不要带产品名？', ['带', '不带']), state: 'answered', answeredVia: 'card', questions: [{ ...dshQuestion('标题里要不要带产品名？', ['带', '不带'])![0]!, answer: { picks: [0] } }] },
    { id: 'dsh:t2', seq: 10, kind: 'text', turn: DSH_TURN1, at: at(31), text: '版本号已经统一，剩下几处等你的回答。' },
    { id: DSH_TURN2, seq: 11, kind: 'turn', at: at(16), state: 'running', startedAt: at(16), model: 'deepseek-v4', effort: 'high' },
    { id: 'dsh:u2', seq: 12, kind: 'user', turn: DSH_TURN2, at: at(16), text: '顺便把 CHANGELOG 也对一下', source: 'kite', sender: { kind: 'user' } },
    { id: 'dsh:t3', seq: 13, kind: 'text', turn: DSH_TURN2, at: at(15), text: '在核对 CHANGELOG，条目比较多，要一会儿。' },
  ]
  return items.filter(keep)
}
/** 送达行：时间都落在第二轮里，按 createdAt 插进对话。 */
function seedDshDeliveries(sid: string) {
  const arr = recordsOf(sid)
  if (arr.some((d) => d.deliveryId.startsWith('dsh-'))) return
  const now = Date.now()
  const iso = (min: number) => new Date(now - min * 60_000).toISOString()
  const rec = (id: string, min: number, text: string, extra: Partial<SessionDelivery>): SessionDelivery => ({
    sessionId: sid, deliveryId: `dsh-${id}`, text, source: 'web', state: 'inflight', outcome: 'waiting', attempts: 1, createdAt: iso(min), updatedAt: iso(min), ...extra,
  })
  const only = new URLSearchParams(location.search).get('dshOnly') ?? ''
  const rows = [
    rec('long', 14, '版本号统一用带 v 的写法', { state: 'done', outcome: 'written', writtenAt: iso(14) }),
    rec('written', 3, '日期写投产当天', { state: 'done', outcome: 'written', writtenAt: iso(3) }),
    rec('uncertain', 2.5, '截图先不换', { state: 'done', outcome: 'not_confirmed', reason: 'uncertain' }),
    rec('rejected', 2, '英文版下一版再改', { state: 'failed', outcome: 'failed', reason: 'rejected' }),
    rec('timeout', 1.8, '记得把升级步骤放在最前面', { state: 'failed', outcome: 'failed', reason: 'timeout' }),
    rec('not-sent', 1.6, '已知问题保留', { state: 'failed', outcome: 'failed', reason: 'not_sent' }),
    rec('invalid', 1.4, '标题带产品名', { state: 'failed', outcome: 'failed', reason: 'invalid' }),
    rec('key-missing', 1.3, '把第三节的结论补成一句话', { state: 'failed', outcome: 'failed', reason: 'key_missing' }),
    rec('agent-error', 1.2, '再核对一遍目录结构', { state: 'failed', outcome: 'failed', reason: 'agent_error' }),
    rec('turn', 1, '核对完把差异列成表给我', { reason: 'waiting_turn' }),
  ]
  // 夹具的「只看」：del:<态> 只留那一条，card:<态> 一条都不留。
  arr.push(...rows.filter((d) => (only.startsWith('del:') ? d.deliveryId === `dsh-${only.slice(4)}` : !only.startsWith('card:'))))
}
/** 失败的送达记录：与 turnFailedScene 里那条带 deliveryId 的用户消息配成一对（对话记录里已有这句话，送达记录说没处理成）。 */
function seedTurnFailedDelivery(sid: string, reason: string) {
  const arr = recordsOf(sid)
  if (arr.some((d) => d.deliveryId === 'tf:d2')) return
  const at = new Date(Date.now() - 120_000 + 5 * 8_000).toISOString()
  arr.push({ sessionId: sid, deliveryId: 'tf:d2', text: 'hi', source: 'web', state: 'failed', outcome: 'failed', reason, attempts: 1, createdAt: at, updatedAt: at })
}
/** 答复往下走：等这一轮结束 → 已交给智能体 → 收到回应（收卡）。演示里各停几秒。 */
function playDshReply(sid: string, menuId: string) {
  const step = (ms: number, fn: (cur: ConvItem) => ConvItem) => later(ms, () => {
    const cur = modelOf(sid).items.find((it) => it.kind === 'waiting' && it.menuId === menuId && it.state === 'open')
    if (cur?.reply) upsert(sid, fn(cur))
  })
  step(4000, (cur) => ({ ...cur, reply: { ...cur.reply!, state: 'written', cancellable: false } }))
  step(9000, (cur) => ({ ...cur, state: 'answered', answeredVia: 'card', reply: { ...cur.reply!, state: 'delivered' } }))
}
// 对话预览场景（src/preview/scenes）用：按会话配置长对话与尾巴状态，不读网址参数。
// 长对话：items 条消息，最早的 hiddenHead 条是隐藏的思考（不占行），其余是一行一条的文字；
// window.__kiteConvRequests 按种类数演示服务收到的取快照请求。
// tailHold：库里读出的首屏之后，电脑上的尾巴一直不回（__kiteReleaseTail() 放出一份没有新条目的尾巴）；=fail：尾巴一直被回「正忙」，用尽重试后落成补不上。
// tailHold 都让这个对话的阶段是「进行中」（turn_running）。
interface PreviewChatConfig {
  items?: number
  hiddenHead?: number
  tailHold?: string
}
const previewChatConfig = new Map<string, PreviewChatConfig>()
function previewChatOf(sid: string): PreviewChatConfig {
  return previewChatConfig.get(sid) ?? {}
}
const requestCounts: Record<string, number> = { latest: 0, older: 0, newer: 0, tail: 0, jump: 0, index: 0 }
function synthItems(n: number, hidden: number): ConvItem[] {
  const now = Date.now()
  return Array.from({ length: n }, (_, i): ConvItem => {
    const seq = i + 1
    const base = { id: `mk:${seq}`, seq, turn: 'mk:turn', at: now - (n - seq) * 1000 }
    return seq <= hidden ? { ...base, kind: 'thinking', hidden: true } : { ...base, kind: 'text', text: `第 ${seq} 条消息` }
  })
}

const heldTails: { sid: string; requestId: string }[] = []
/** 尾巴请求怎么答：pass = 照常；hold = 先压住；busy = 回「正忙」。 */
export function mockTailGate(sid: string, requestId: string, window: SnapshotWindow): 'pass' | 'hold' | 'busy' {
  const hold = previewChatOf(sid).tailHold ?? ''
  if (!hold || !window.tail) return 'pass'
  if (hold === 'fail') return 'busy'
  heldTails.push({ sid, requestId })
  if (tailReleased) later(mockLatency(), releaseTail) // 放出之后才到的尾巴请求也直接答
  return 'hold'
}
let tailReleased = false
function releaseTail() {
  tailReleased = true
  for (const h of heldTails.splice(0)) {
    const m = modelOf(h.sid)
    const last = m.items[m.items.length - 1]?.seq ?? 0
    sink?.snapshot({ requestId: h.requestId, sessionId: h.sid, epoch: EPOCH, rev: m.rev, lastSeq: last, support: m.support, items: [], tail: true, through: last, compacting: null })
  }
}
/** 预览场景入口：按会话配置演示数据（长对话 / 压住尾巴）。 */
export function configureMockChatPreview(sid: string, cfg: PreviewChatConfig): void {
  previewChatConfig.set(sid, cfg)
  if ((cfg.items ?? 0) > 0) (window as unknown as { __kiteConvRequests?: Record<string, number> }).__kiteConvRequests = requestCounts
  if (cfg.tailHold) (window as unknown as { __kiteReleaseTail?: () => void }).__kiteReleaseTail = releaseTail
}
const tailPhaseSet = new Set<string>()
function markTurnRunning(sid: string) {
  if (!previewChatOf(sid).tailHold || tailPhaseSet.has(sid)) return
  tailPhaseSet.add(sid)
  void import('../stores/sessionPhase').then(({ useSessionPhaseStore }) => useSessionPhaseStore().applyPhase({ sessionId: sid, runId: 'mock-run', phase: 'turn_running', waiting: false, at: Date.now() }))
}

function build(scene: MockScene, sid: string): Model {
  const preview = previewChatOf(sid)
  if ((preview.items ?? 0) > 0) return { scene, items: synthItems(preview.items!, preview.hiddenHead ?? 0), rev: 1, support: { vendor: 'claude-code', version: '', supported: true }, patches: {} }
  const back = /-(running|approve|question)$/.test(scene) ? 40_000 : 20_000
  const support: ConvSupport = { vendor: 'claude-code', version: '', supported: true }
  if (scene === 'empty') return { scene, items: [], rev: 1, support, patches: {} }
  // OpenCode 1.x：daemon 如实回答这个版本用不了对话模式（只显示终端的那一块说原因）。
  if (scene === 'opencode-v1') return { scene, items: [], rev: 1, support: { ...support, vendor: 'opencode', version: '1.19.4', supported: false, reason: 'version_unsupported' }, patches: {} }
  if (scene === 'unsupported') return { scene, items: [], rev: 1, support: { ...support, vendor: 'opencode', supported: false, reason: 'unsupported_kind' }, patches: {} }
  if (scene === LONG_TURN) return { scene, items: longTurnScene(), rev: 1, support: { ...support, vendor: 'codex' }, patches: {} }
  if (scene === 'claude-subtasks') return { scene, items: subtaskScene(), rev: 1, support, patches: {} }
  // 登录页改版的对话演示（与题图的主持派出两个成员同一个故事）：场景名自带变体，不依赖会被换页冲掉的查询参数。
  if (scene === 'claude-subtasks-login') return { scene, items: subtaskVariant('login'), rev: 1, support, patches: {} }
  if (scene === 'claude-notice') return { scene, items: noticeScene(), rev: 1, support, patches: {} }
  if (scene === 'claude-notice-refs') return { scene, items: noticeRefsScene(), rev: 1, support, patches: {} }
  if (scene === 'claude-turn-failed') return { scene, items: turnFailedScene(new URLSearchParams(location.search).get('dsrFailure') ?? undefined), rev: 1, support, patches: {} }
  if (scene === 'claude-model-stop') return { scene, items: modelStopScene(), rev: 1, support, patches: {} }
  // claude-run-row-hold：同一段开场，但一直停在「命令在跑」，不往下演（视觉门逐帧量微光用）。
  if (scene === 'claude-run-row' || scene === 'claude-run-row-hold') return { scene, items: runRowScene(), rev: 1, support, patches: {} }
  if (scene === 'claude-live-run' || scene === 'claude-live-done' || scene === 'claude-live-fill') return { scene, rev: 1, support, patches: {}, ...liveScene(scene) }
  if (scene === 'codex-live-run') return { scene, rev: 1, support, patches: {}, ...codexLiveScene() }
  if (scene === 'claude-thoughts') return { scene, items: thoughtScene(), rev: 1, support, patches: {} }
  if (scene === 'claude-compacting') return { scene, items: compactingScene(), rev: 1, support, patches: {} }
  if (scene === 'claude-compacting-idle') return { scene, items: compactingScene(true), rev: 1, support, patches: {}, compacting: { since: new Date(Date.now() - 4_000).toISOString(), source: 'hook' } }
  if (scene === 'claude-queue' || scene === 'claude-queue-turnend' || scene === 'claude-queue-wait' || scene === 'claude-queue-reply') {
    const items = queueScene(scene === 'claude-queue-reply')
    // Claude 才报原生排队的事实；claude-queue-turnend 是 Codex 的普通发送排队（没有对话级排队计数，只有强制送达），claude-queue-wait 与 claude-queue 一样（保留旧场景名）。
    const queue = scene === 'claude-queue' || scene === 'claude-queue-wait' ? { count: 2 } : undefined
    return { scene, items, rev: 1, support: scene === 'claude-queue-turnend' ? { ...support, vendor: 'codex' } : support, patches: {}, live: { turnId: QUEUE_TURN, actions: [], ...(queue ? { queue } : {}) } }
  }
  if (scene === 'claude-sent') return { scene, items: sentScene(), rev: 1, support, patches: {} }
  if (scene === DSH_LAYOUT) return { scene, items: dshLayoutScene(), rev: 1, support: { vendor: 'deepseek-harness', version: '', supported: true }, patches: {} }
  // 对话导航：nav-long 是新版（带能力位），nav-old 同一份内容、旧版（没有能力位）；perf-large 是真实大对话样本。
  if (scene === 'nav-long' || scene === 'nav-old') return { scene, items: navLongItems(), rev: 1, support: scene === 'nav-old' ? { ...support, features: [] } : support, patches: {} }
  if (scene === 'perf-large') return { scene, items: perfLargeItems(), rev: 1, support, patches: {} }
  if (scene === 'chat-path-links') return { scene, items: pathLinksScene(), rev: 1, support, patches: {} }
  if (scene === 'chat-code-copy') return { scene, items: codeCopyScene(), rev: 1, support, patches: {} }
  if (scene === 'chat-diagram') return { scene, items: diagramScene(), rev: 1, support, patches: {} }
  if (scene === 'oldVersion') return { scene, items: [], rev: 1, support: { ...support, supported: false, reason: 'version_unverified' }, patches: {} }
  if (scene === 'long') {
    // 很长的对话：把几份完整样本首尾相接，编号与序号错开。
    const names = ['claude-e3-resume-ask', 'claude-stage', 'codex-c2', 'claude-e1c', 'claude-e3-resume-ask', 'claude-stage']
    const items: ConvItem[] = []
    const patches: Model['patches'] = {}
    names.forEach((n, i) => {
      const fx = FIXTURES[n]
      if (!fx) return
      const prefix = `p${i}:`
      items.push(...shifted(fx.items, prefix, i * 1000, back + (names.length - i) * 600_000))
      for (const [k, v] of Object.entries(fx.patches ?? {})) patches[prefix + k] = v
    })
    return { scene, items, rev: 1, support, patches }
  }
  if ((APPROVE_VARIANTS as readonly string[]).includes(scene)) {
    const fx = FIXTURES['claude-e1c-approve']!
    const items = shifted(fx.items, '', 0, back).map((it): ConvItem => {
      // 命令被拒绝（用户点 No / 无人应答自动拒绝）后，等着它的那条命令也是「被拒绝」，不能还停在「进行中」。
      if (it.kind === 'action' && it.state === 'running' && (scene.endsWith('-denied') || scene.endsWith('-autodenied'))) return { ...it, state: 'rejected' }
      if (it.kind !== 'waiting') return it
      // daemon 开出的确认卡不带问题文字，选项是终端原文的 Yes / No。
      const real: ConvItem = { ...it, prompt: '', options: [{ index: 0, label: 'Yes' }, { index: 1, label: 'No' }] }
      // Codex 的工具授权面板：题面与四个选项是终端原文，网址与来源原样给。
      if (scene.includes('-approve-field')) {
        const field: ConvItem = {
          ...it, menuId: 'conv:field:mock', detail: undefined,
          prompt: 'Allow download from https://example.com/test?\n\norigin: https://example.com',
          options: [
            { index: 0, label: 'Allow', hint: 'Run the tool and continue' },
            { index: 1, label: 'Allow for this session', hint: 'Run the tool and remember this choice for this session' },
            { index: 2, label: 'Always allow', hint: 'Run the tool and remember this choice for future tool calls' },
            { index: 3, label: 'Cancel', hint: 'Cancel this tool call' },
          ],
        }
        return scene.endsWith('-answered') ? { ...field, state: 'answered', answer: 'Allow' } : field
      }
      if (scene.endsWith('-long')) return { ...real, detail: LONG_COMMAND }
      if (scene.endsWith('-denied')) return { ...real, state: 'answered', answer: 'denied' }
      if (scene.endsWith('-autodenied')) return { ...real, state: 'answered', answer: 'auto_denied' }
      if (scene.endsWith('-withdrawn')) return { ...real, state: 'withdrawn' }
      return real
    })
    return { scene, items, rev: 1, support: fx.support, patches: fx.patches ?? {} }
  }
  if ((FORM_VARIANTS as readonly string[]).includes(scene)) {
    const fx = FIXTURES['claude-e1c-approve']!
    const ended = scene === 'claude-form-ended'
    const items = shifted(fx.items, '', 0, back).map((it): ConvItem => {
      // 这一轮结束时还没答：这一轮本身也收成「已结束」。
      if (ended && it.kind === 'turn' && it.state === 'running') return { ...it, state: 'ended', endedAt: Date.now() }
      if (it.kind !== 'waiting') return it
      const base: ConvItem = { ...it, waitKind: 'question', detail: undefined, menuId: 'q:mock-form', options: [], prompt: FORM_TABS[0]!.text }
      if (scene === 'claude-form-loading') return { ...base, prompt: '', phase: 'loading' }
      if (scene === 'claude-form-only-there') return { ...base, questions: FORM_TABS, terminalOnly: true }
      if (scene === 'claude-form-preview-only') return { ...base, prompt: FORM_PREVIEW.text, questions: [FORM_PREVIEW], terminalOnly: true }
      if (scene === 'claude-form-left') return { ...base, questions: FORM_TABS, phase: 'left' }
      // 兜底卡上的题在极客模式里答完、记录还没到：先判已离开。
      if (scene === 'claude-form-only-left') return { ...base, questions: FORM_TABS, terminalOnly: true, phase: 'left' }
      if (ended) return { ...base, questions: FORM_TABS, state: 'ended' }
      if (scene === 'claude-form-withdrawn') return { ...base, questions: FORM_TABS, state: 'withdrawn' }
      const long = scene === 'claude-form-one-long'
      const questions =
        scene === 'claude-form-one' ? [{ ...FORM_ONE, free: true }]
        : scene === 'claude-form-text-only' ? [{ ...FORM_ONE, free: true, options: [] }]
        : scene === 'claude-form-one-long' ? [{ ...FORM_ONE, text: LONG_QUESTION, free: true, options: FORM_ONE.options.map((o, i) => (i === 2 ? { ...o, hint: LONG_HINT } : o)) }]
        : scene === 'claude-form-one-multi' ? [{ ...FORM_MULTI, free: true }]
        : scene === 'claude-form-tabs-many' ? FORM_TABS_MANY
        : scene === 'claude-form-review-long' ? FORM_REVIEW_LONG
        : scene === 'claude-form-preview' ? [FORM_PREVIEW]
        : scene === 'claude-form-preview-long' ? [{ ...FORM_PREVIEW, options: FORM_PREVIEW.options.map((o, i) => (i === 0 ? { ...o, preview: PREVIEW_LONG } : o)) }]
        : scene === 'claude-form-preview-wide' ? [{ ...FORM_PREVIEW, options: FORM_PREVIEW.options.map((o, i) => (i === 1 ? { ...o, preview: PREVIEW_WIDE } : o)) }]
        : FORM_TABS
      // 页面重载时正在替你填：没有本页交出去的答案，只有服务端的 driving。
      if (scene === 'claude-form-driving') return { ...base, questions: FORM_TABS, phase: 'driving' }
      if (scene === 'claude-form-answered' || scene === 'claude-form-answered-agent') {
        return { ...base, state: 'answered', answeredVia: scene === 'claude-form-answered' ? 'terminal' : 'agent', questions: FORM_TABS.map((q, i) => ({ ...q, answer: i === 0 ? { picks: [1] } : i === 1 ? { picks: [], text: '保留手改，交给智能体逐栏比对' } : { picks: [0] } })) }
      }
      return { ...base, prompt: long ? LONG_QUESTION : questions[0]!.text, questions }
    })
    return { scene, items: items.filter(notAwaitingApproval), rev: 1, support: fx.support, patches: fx.patches ?? {} }
  }
  if (scene === FAIL_VARIANT) {
    const fx = FIXTURES['claude-e1c']!
    const items = shifted(fx.items, '', 0, back)
    const now = Date.now()
    const base = items.reduce((n, it) => Math.max(n, it.seq), 0)
    const cmd = (n: number, turn: string, command: string, state: 'done' | 'failed'): ConvItem => ({
      id: `${turn}:c${n}`, seq: base + n, kind: 'action', turn, at: now - 9_000 + n * 200, state, startedAt: now - 9_000 + n * 200, endedAt: now - 8_900 + n * 200,
      actionKind: 'command', tool: 'Bash', summary: { command },
      ...(state === 'failed' ? { result: { preview: 'rm: cannot remove: Permission denied', bytes: 36, isError: true } } : {}),
    })
    const turnA = 'mock:turn:fail-a'
    const turnB = 'mock:turn:fail-b'
    items.push(
      { id: turnA, seq: base + 1, kind: 'turn', at: now - 12_000, state: 'done', startedAt: now - 12_000, endedAt: now - 8_000, durationMs: 4000, model: 'claude-opus-5-5', effort: 'high' },
      { id: 'mock:fail-a:u', seq: base + 2, kind: 'user', turn: turnA, at: now - 12_000, text: '把 build 目录里的旧产物清掉，再重新构建一次', source: 'terminal' },
      cmd(3, turnA, 'rm -rf build/old', 'done'),
      cmd(4, turnA, 'rm -rf build/cache/locked', 'failed'),
      cmd(5, turnA, 'pnpm build', 'done'),
      { id: 'mock:fail-a:t', seq: base + 6, kind: 'text', turn: turnA, at: now - 8_000, text: '旧产物已清掉；有一个缓存目录删不掉，我跳过了它，重新构建已经跑通。' },
      { id: turnB, seq: base + 7, kind: 'turn', at: now - 6_000, state: 'interrupted', startedAt: now - 6_000, endedAt: now - 3_000, durationMs: 3000, model: 'claude-opus-5-5', effort: 'high' },
      { id: 'mock:fail-b:u', seq: base + 8, kind: 'user', turn: turnB, at: now - 6_000, text: '再把系统缓存目录也清一下', source: 'terminal' },
      cmd(9, turnB, 'rm -rf /var/cache/app', 'failed'),
      cmd(10, turnB, 'sudo rm -rf /var/cache/app', 'failed'),
    )
    return { scene, items, rev: 1, support: fx.support, patches: fx.patches ?? {} }
  }
  const fx = FIXTURES[scene] ?? FIXTURES['claude-e1c']!
  return { scene, items: shifted(fx.items, '', 0, back), rev: 1, support: fx.support, patches: fx.patches ?? {} }
}

const FORM_ONE: ConvQuestion = {
  free: true, header: '排期', text: '两条新要求放进哪个版本？',
  options: [
    { index: 0, label: '流量进本版，改名下一版（推荐）', hint: '本版加左下角流量显示，改名先出叫法方案、放进下一版' },
    { index: 1, label: '两条都放下一版', hint: '本版按现有内容尽快投产' },
    { index: 2, label: '两条都进本版', hint: '等改名做完再投产，预计多推迟半天以上' },
  ],
}
// 带预览的单选题（Claude 把 preview 画成选项旁的方框）：不能自己填写；预览是原文，等宽显示。
const PREVIEW_SHORT = ['┌──────────────┐', '│ 流量  1.2 GB │', '└──────────────┘'].join('\n')
const PREVIEW_MID = ['┌──────────── 机器 ────────────┐', '│ ubuntu      在线   v0.27.1   │', '│ win-lab     在线   v0.27.1   │', '│ mac         离线              │', '├──────────────────────────────┤', '│ 本月流量            1.2 GB   │', '└──────────────────────────────┘'].join('\n')
const PREVIEW_LONG = Array.from({ length: 30 }, (_, i) => `${String(i + 1).padStart(2, '0')}  ${i % 5 === 0 ? '## 第 ' + (i / 5 + 1) + ' 段' : '    pnpm test --filter web  # 第 ' + (i + 1) + ' 行'}`).join('\n')
const PREVIEW_WIDE = ['{', '  "machine": "ubuntu", "version": "v0.27.1", "note": "这一行故意写得很长，用来看预览块里横向滚动而不是把卡片撑宽，后面还有很多字很多字很多字很多字很多字",', '  "endpoints": ["https://example.com/v1/machines", "https://example.com/v1/sessions", "https://example.com/v1/actions"]', '}'].join('\n')
const FORM_PREVIEW: ConvQuestion = {
  free: false, header: '布局', text: '左下角的流量显示用哪一种样子？',
  options: [
    { index: 0, label: '常驻小卡片（推荐）', hint: '一直显示本月流量', preview: PREVIEW_SHORT },
    { index: 1, label: '机器列表里的一栏', hint: '和每台电脑的状态放在一起', preview: PREVIEW_MID },
    { index: 2, label: '只在设置里看', hint: '界面上不出现', preview: '设置 › 流量' },
  ],
}
const FORM_MULTI: ConvQuestion = {
  free: true, header: '范围', text: '哪些要进本版？', multi: true,
  options: [
    { index: 0, label: '流量显示', hint: '左下角常驻显示本月流量' },
    { index: 1, label: '改名', hint: '「行动」全站改叫「会话」' },
    { index: 2, label: '文档', hint: '补发布说明与使用规范' },
  ],
}
const FORM_TABS: ConvQuestion[] = [
  {
    free: true, header: '剩余修复', text: '剩余 11 组（R01/R06/R07/R08/R16/R31/R33-R37）怎么处理？',
    options: [
      { index: 0, label: '先做无界面变化的部分（推荐）', hint: '预留号权限、日期映射、后台拒绝不合格通过先落地；涉及按钮与提示的另出前后对照给你看' },
      { index: 1, label: '全部 11 组直接做', hint: '视为这些组的界面改动已同意，按清单方案实施' },
      { index: 2, label: '只做审核，不继续修', hint: '本次到此为止，先处理上面 4 点问题' },
    ],
  },
  {
    free: true, header: 'R15 口径', text: 'R15 语音回填：医生已手改过的栏，语音结果变了怎么办？',
    options: [
      { index: 0, label: '直接覆盖（现状）', hint: '覆盖对应字段，不弹冲突窗口' },
      { index: 1, label: '保留手改，交给智能体梳理', hint: '只对未被手改的栏覆盖' },
    ],
  },
  {
    free: true, header: '验证方式', text: '验证在哪里跑？',
    options: [
      { index: 0, label: '推分支走自动检查（推荐）', hint: '提交后推到任务分支，由合并请求的自动检查来跑' },
      { index: 1, label: '换到另一台电脑上跑', hint: '在那台电脑上拉分支跑检查，需要你放行' },
    ],
  },
]
// 四道题、页签名长一些：手机宽度下页签一行放不下，用来看横滑的边缘渐隐与「核对答案」整个露出来。
// 核对页的版式：两题都没有 header，题干约 80 字、选的答案约 15 字（题干长而答案短时，核对页不能把答案挤成一字一行）。
const FORM_REVIEW_LONG: ConvQuestion[] = [
  {
    free: true, header: '', text: '这份报告最后交付给财务部门时，需要以哪一种形式提交，才能算作这一项工作已经完成、可以关闭对应的任务单？',
    options: [
      { index: 0, label: '给出 PDF 打印页面即算完成', hint: '' },
      { index: 1, label: '另外附上原始数据表格', hint: '' },
    ],
  },
  {
    free: true, header: '', text: '如果交付之前发现有一部分数据与上个月对不上，是先停下来等你确认，还是先按现有数据出一版并在文末标注差异？',
    options: [
      { index: 0, label: '先出一版并标注差异', hint: '' },
      { index: 1, label: '先停下来等我确认', hint: '' },
    ],
  },
]
const FORM_TABS_MANY: ConvQuestion[] = [
  { ...FORM_TABS[0]!, header: '剩余修复怎么排' },
  { ...FORM_TABS[1]!, header: 'R15 回填口径' },
  { ...FORM_TABS[2]!, header: '验证在哪里跑' },
  { free: true, header: '什么时候上线', text: '修完之后什么时候上线？', options: [{ index: 0, label: '本周五' }, { index: 1, label: '等下个版本一起' }] },
]

// ?chatLines=none|mixed（XKW6 追加 3）：原生记录没给行数的样子——none 去掉所有改动的行数，mixed 只去掉第一个文件的。
// 界面上这些改动只写文件名，不写 +0 / −0；改动统计（变更卡）跟着同一份数据走。
const LINES_DEMO = new URLSearchParams(location.search).get('chatLines') ?? ''
function withoutLineCounts(m: Model): Model {
  if (LINES_DEMO !== 'none' && LINES_DEMO !== 'mixed') return m
  let first = ''
  const items = m.items.map((it) => {
    if (it.kind !== 'action' || !it.changes?.length) return it
    return {
      ...it,
      changes: it.changes.map((c) => {
        first ||= c.path
        if (LINES_DEMO === 'mixed' && c.path !== first) return c
        const { added: _a, removed: _r, ...rest } = c
        return rest
      }),
    }
  })
  return { ...m, items }
}

// 版本自带的演示对话（团队版）用的场景名：不在 MOCK_SCENES 里（不随 ?chatDemo= 切换），只作模型上的标记。
const TEAM_SCENE = 'team-workbench' as unknown as MockScene
function modelOf(sid: string): Model {
  let m = models.get(sid)
  // 版本自带的演示对话（团队版 ?edition=team&role=member）：每个会话自带内容，不随 ?chatDemo= 的场景走。
  if (!m) {
    const team = pluginMockData().chat?.(sid) ?? null
    if (team) {
      m = { scene: TEAM_SCENE, items: team.items, rev: 1, support: team.support, patches: team.patches }
      models.set(sid, m)
    }
  }
  if (m?.scene === TEAM_SCENE) return m
  // perf-large 的样本是异步取回的：样本到之前被别的请求（发送列表、改动统计）先建出来的是空模型，样本到了就重建。
  const perfLate = m?.scene === 'perf-large' && m.items.length === 0 && perfLargeItems().length > 0
  if (!m || m.scene !== mockControl.scene || perfLate) {
    m = withoutLineCounts(build(mockControl.scene, sid))
    models.set(sid, m)
    if (m.scene === 'claude-run-row') playRunRow(sid)
    if (m.scene === 'claude-compacting' || m.scene === 'claude-compacting-idle') playCompacting(sid, m.scene === 'claude-compacting-idle')
    if (m.scene === 'claude-queue' || m.scene === 'claude-queue-turnend' || m.scene === 'claude-queue-wait' || m.scene === 'claude-queue-reply') seedQueued(sid, m.scene)
    if (m.scene === 'claude-live-fill') playLiveFill(sid)
    if (m.scene === 'claude-subtasks') playSubtaskFinish(sid)
    if (m.scene === DSH_LAYOUT) seedDshDeliveries(sid)
    if (m.scene === 'claude-model-stop') seedAutoContinue(sid)
    if (m.scene === 'nav-long' || m.scene === 'nav-old') playNavTick(sid)
  }
  return m
}

// ?chatTick=<秒>：对话导航演示里每隔这么久尾部来一段新回复（看跳走之后「回到最新」上的小圆点）。
function playNavTick(sid: string) {
  const sec = Number(new URLSearchParams(location.search).get('chatTick') ?? '0')
  if (!(sec > 0)) return
  const scene = mockControl.scene
  let n = 0
  const step = () => {
    const m = models.get(sid)
    if (!m || m.scene !== scene) return
    n++
    upsert(sid, { id: `nl:tick:${n}`, seq: nextSeq(m), kind: 'text', at: Date.now(), text: `新的进展 ${n}：单测和类型检查都过了。` })
    later(sec * 1000, step)
  }
  later(sec * 1000, step)
}

/** 快照应答延迟（毫秒）：默认 150；?chatLatency=<毫秒> 压长，看跳转在途的浮条（超过 300ms 才出现）。 */
export function mockLatency(): number {
  const v = Number(new URLSearchParams(location.search).get('chatLatency') ?? '')
  return v > 0 ? v : 150
}

/** perf-large 的样本要先取回来（vite 中间件提供）；其余场景立刻就绪。 */
export function mockReady(): Promise<void> {
  return mockControl.scene === 'perf-large' ? perfReady() : Promise.resolve()
}

const LATEST_WINDOW = 200
// ?chatWindow=<n>（≤1500）：改演示服务最新一窗的条数（性能门用，看长对话挂着很多行时的表现）。
function latestWindow(): number {
  const n = Number(new URLSearchParams(location.search).get('chatWindow') ?? '')
  return n > 0 ? Math.min(1500, n) : LATEST_WINDOW
}

// ?chatReplay=1（perf-large）：模型以样本里的 items 起头；第一次快照应答后等 chatReplayDelay（默认 3000ms），
// 再按样本 replay.ticks 每 250ms 一拍，用同一套 upsert / 撤回发出该拍的全部条目。性能门读 window.__kiteReplay 对时与计数。
const REPLAY_ON = new URLSearchParams(location.search).get('chatReplay') === '1'
const REPLAY_BEAT_MS = 250
interface ReplayProbe {
  started: boolean
  /** 已发出的拍数。 */
  ticks: number
  done: boolean
  /** 每拍发出时刻（performance.now()，与长任务 / Vue 渲染计时同一时钟）。 */
  tickAt: number[]
  /** 每拍发出的条目数（取自样本）。 */
  tickItems: number[]
  /** 回放开始后演示服务应答的快照与索引次数。 */
  replies: number
  /** 最后一拍最后一条对应的行键。 */
  lastKey: string
}
const replay: ReplayProbe = { started: false, ticks: 0, done: false, tickAt: [], tickItems: [], replies: 0, lastKey: '' }
if (REPLAY_ON) (window as unknown as { __kiteReplay?: ReplayProbe }).__kiteReplay = replay
let replayArmed = false
function playReplay(sid: string) {
  const ticks = perfReplayTicks()
  replay.started = true
  const step = (i: number) => {
    const m = models.get(sid)
    const tick = ticks[i]
    if (!m || !tick) {
      replay.done = true
      return
    }
    replay.tickAt.push(performance.now())
    replay.tickItems.push(tick.items.length)
    for (const it of tick.items) upsert(sid, it)
    for (const r of tick.retract ?? []) {
      const at = m.items.findIndex((x) => x.id === r.id)
      if (at < 0) continue
      m.items.splice(at, 1)
      m.rev++
      sink?.event({ sessionId: sid, epoch: EPOCH, rev: m.rev, op: 'retract', id: r.id })
    }
    const last = tick.items[tick.items.length - 1]
    if (last) replay.lastKey = last.kind === 'thinking' ? `th:${last.id}` : last.id
    replay.ticks = i + 1
    if (i + 1 >= ticks.length) replay.done = true
    else later(REPLAY_BEAT_MS, () => step(i + 1))
  }
  step(0)
}
export function mockSnapshot(sid: string, requestId: string | undefined, window: SnapshotWindow = {}): ConvSnapshot {
  const m = modelOf(sid)
  const kind = window.indexOnly ? 'index' : window.tail ? 'tail' : window.aroundSeq !== undefined ? 'jump' : window.beforeSeq !== undefined ? 'older' : window.afterSeq !== undefined ? 'newer' : 'latest'
  requestCounts[kind] = (requestCounts[kind] ?? 0) + 1
  // 库里读出的首屏（只在预览场景压住尾巴时）：带 stored，电脑上的尾巴另要。
  const storedFirstPaint = !!previewChatOf(sid).tailHold && kind === 'latest' && !window.record && !window.epoch
  if (storedFirstPaint) markTurnRunning(sid)
  if (REPLAY_ON && m.scene === 'perf-large') {
    if (replay.started) replay.replies++
    else if (!replayArmed && !window.indexOnly) {
      replayArmed = true
      later(Number(new URLSearchParams(location.search).get('chatReplayDelay') ?? '3000'), () => playReplay(sid))
    }
  }
  // 新版带能力位（nav-old / 不支持的场景除外）；与 daemon 一致。
  // Claude Code 的对话还带「能直接运行命令」（与 daemon 的 ShellVendor 一致）。
  const features = [CONV_FEATURE_NAV_V1, ...(m.support.vendor === 'claude-code' ? [CONV_FEATURE_SHELL_V1, CONV_FEATURE_SLASH_V1] : [])]
  const support: ConvSupport = m.support.features || !m.support.supported ? m.support : { ...m.support, features, ...(m.support.vendor === 'claude-code' ? { slashCommands: ['compact'] } : {}) }
  const nav = !!support.features?.includes(CONV_FEATURE_NAV_V1)
  const index = nav && (window.index || window.indexOnly) ? indexOf(m.items, window.indexSinceSeq ?? 0) : undefined
  const base = { requestId, sessionId: sid, epoch: EPOCH, rev: m.rev, lastSeq: m.items[m.items.length - 1]?.seq ?? 0, support, compacting: null as ConvCompacting | null, ...(index ? { index } : {}) }
  if (window.indexOnly) return { ...base, items: [] }
  // 旧版不认得 aroundSeq：回最新一窗。
  const w = nav ? window : { ...window, aroundSeq: undefined }
  const win = windowOf(m.items, { beforeSeq: w.beforeSeq, afterSeq: w.afterSeq, aroundSeq: w.aroundSeq, limit: w.limit ?? latestWindow() })
  // 与 daemon 一致：只有尾部那一窗（最新一窗、往后取到底）带最近一轮与进行中层；往上翻 / 以某条为锚 / 往后还有的不带。
  const tail = !w.aroundSeq && w.beforeSeq === undefined && !win.more
  const turn = tail ? [...m.items].reverse().find((it) => it.kind === 'turn') : undefined
  return {
    ...base,
    items: win.items,
    // 回放时只看最新一窗：不提供更早的页（门量的是新消息到达，不是翻页）。
    ...(win.olderSeq && !REPLAY_ON ? { olderSeq: win.olderSeq } : {}),
    ...(win.more ? { more: true } : {}),
    ...(turn ? { turn } : {}),
    ...(tail && m.live ? { live: m.live } : {}),
    ...(tail && m.compacting ? { compacting: m.compacting } : {}),
    ...(storedFirstPaint ? { stored: true, storedThrough: base.lastSeq } : {}),
  }
}

function upsert(sid: string, item: ConvItem, live?: ConvLive) {
  const m = modelOf(sid)
  const at = m.items.findIndex((x) => x.id === item.id)
  if (at >= 0) m.items[at] = item
  else m.items.push(item)
  m.rev++
  // 这一轮收束：进行中层与收束的 turn 同一帧清空（与 daemon 一致）。
  if (!live && item.kind === 'turn' && item.state !== 'running' && m.live) live = { turnId: '', actions: [] }
  if (live) m.live = live
  sink?.event({ sessionId: sid, epoch: EPOCH, rev: m.rev, op: 'upsert', item, ...(live ? { live } : {}) })
  // 这一轮结束：暂存的话从队首送一条；被停止：留着不自动送（与 relay 一致）。
  if (item.kind === 'turn' && item.state !== 'running') {
    void import('./mockStaged').then((st) => (item.state === 'interrupted' ? st.mockStagedOnStop(sid) : st.mockStagedOnTurnEnd(sid, item.id)))
  }
}
/** 智能体这会儿正在跑一轮：网页发的话进暂存列表，不直接送。 */
export function mockIsBusy(sid: string): boolean {
  return !!runningTurn(modelOf(sid))
}
const nextSeq = (m: Model) => (m.items[m.items.length - 1]?.seq ?? 0) + 1
const runningTurn = (m: Model) => [...m.items].reverse().find((it) => it.kind === 'turn' && it.state === 'running')
/** 视觉门用：智能体在正在跑的那一轮里又出了一条正文（记进演示服务的对话里，与服务端推来的条目同形；对话页卸下再挂上重取快照时还在）。 */
export function mockAgentSays(sid: string, text: string): void {
  const m = modelOf(sid)
  upsert(sid, { id: `mock:say:${m.rev}`, seq: nextSeq(m), kind: 'text', turn: runningTurn(m)?.id, at: Date.now(), text })
}

/** 智能体回话：开一轮 → 一条正文 → 这一轮结束。 */
function agentReply(sid: string, userItem: ConvItem) {
  const m = modelOf(sid)
  const turn: ConvItem = { id: `mock:turn:${m.rev}`, seq: nextSeq(m), kind: 'turn', state: 'running', startedAt: Date.now(), model: 'claude-opus-5-5', effort: 'high' }
  upsert(sid, turn)
  later(1400, () => {
    const m2 = modelOf(sid)
    const live = m2.items.find((x) => x.id === turn.id)
    if (!live || live.state !== 'running') return
    upsert(sid, { id: `mock:text:${m2.rev}`, seq: nextSeq(m2), kind: 'text', turn: turn.id, at: Date.now(), text: `收到：${userItem.text ?? ''}` })
    later(500, () => {
      const cur = modelOf(sid).items.find((x) => x.id === turn.id)
      if (cur && cur.state === 'running') upsert(sid, { ...cur, state: 'done', endedAt: Date.now(), durationMs: Date.now() - (cur.startedAt ?? Date.now()) })
    })
  })
}

export function mockOnStop(sid: string): void {
  if (mockControl.stop === 'hold') return
  const m = modelOf(sid)
  const t = runningTurn(m)
  if (t) upsert(sid, { ...t, state: 'interrupted', endedAt: Date.now() })
}

type MockMenuOutcome = { result: 'applied' | 'failed' | 'unconfirmed'; reason?: string }
export function mockOnMenuSelect(sid: string, menuId: string, optionIndex: number): MockMenuOutcome | Promise<MockMenuOutcome> {
  const m = modelOf(sid)
  const w = m.items.find((it) => it.kind === 'waiting' && it.menuId === menuId && it.state === 'open')
  if (!w) return { result: 'failed', reason: 'menu_changed' }
  const opt = w.options?.find((o) => o.index === optionIndex)
  // 审批与普通选项：选了就收卡，回给卡的答案是那一项的叫法。
  const close = (cur: ConvItem) => upsert(sid, { ...cur, state: 'answered', answer: opt?.label })
  if (mockControl.menu === 'hold') return { result: 'applied' }
  // ?chatMenu=slow：2.5 秒后才答成（调试页里能看清「已选择」那一行），随后卡收成已答。
  if (mockControl.menu === 'slow') {
    return new Promise((resolve) => later(2500, () => {
      const cur = modelOf(sid).items.find((it) => it.kind === 'waiting' && it.menuId === menuId && it.state === 'open')
      if (cur) close(cur)
      resolve({ result: 'applied' })
    }))
  }
  if (mockControl.menu.startsWith('failed:')) return { result: 'failed', reason: mockControl.menu.slice(7) }
  close(w)
  return { result: 'applied' }
}

// 提问卡一起交答案：演示里先停一会儿（那台电脑在一步步替你填），再收卡并写上每题的答案；
// ?chatMenu=failed:stopped 演示「填到一半停手」；failed:<别的码> 演示可以再试一次的失败；=unconfirmed 演示没等到回应（卡仍开着）；
// 'chat' 是这一组作废、回到对话。
export function mockOnConvAnswer(sid: string, menuId: string, answers: { picks?: number[]; text?: string }[] | 'chat', replaces?: string): Promise<MockMenuOutcome> | MockMenuOutcome {
  const w = modelOf(sid).items.find((it) => it.kind === 'waiting' && it.menuId === menuId && it.state === 'open')
  if (!w) return { result: 'failed', reason: 'menu_changed' }
  // DeepSeek 的提问卡不受理「放下这一组、回到对话」，与 relay 一致回 unsupported；网页对它本来也不发这个动作。
  if (answers === 'chat' && (w.waitQueued || w.reply)) return { result: 'failed', reason: 'unsupported' }
  if (answers === 'chat') {
    upsert(sid, { ...w, state: 'withdrawn' })
    return { result: 'applied' }
  }
  if (mockControl.menu.startsWith('failed:')) return new Promise((resolve) => later(1800, () => resolve({ result: 'failed', reason: mockControl.menu.slice(7) })))
  // DeepSeek：答复是一条排在这一轮之后的消息，卡先进「答复待送达（可撤回）」，再往下走；正文的形态与 relay 一致（题面 + 换行 + 所选项文字）。
  if (modelOf(sid).scene === DSH_LAYOUT) {
    const said = (w.questions ?? []).map((q, i) => {
      const picked = (answers[i]?.picks ?? []).map((p) => q.options.find((o) => o.index === p)?.label ?? '').concat(answers[i]?.text ? [answers[i]!.text!] : []).join('、')
      return q.text ? `${q.text}\n${picked}` : picked
    }).join('\n\n')
    const attempt = replaces ? (w.reply?.attempt ?? 0) + 1 : 1
    if (replaces && replaces !== w.reply?.deliveryId) return { result: 'failed', reason: 'answer_taken' }
    if (!replaces && w.reply && w.reply.state !== 'failed') return { result: 'failed', reason: 'answer_taken' }
    upsert(sid, { ...w, reply: { deliveryId: `reply:${menuId}:${attempt}`, attempt, state: 'queued', cancellable: true, answer: said } })
    playDshReply(sid, menuId)
    return { result: 'applied' }
  }
  if (mockControl.menu === 'unconfirmed') return new Promise((resolve) => later(1800, () => resolve({ result: 'unconfirmed', reason: 'no_reply' })))
  return new Promise((resolve) => later(2200, () => {
    const cur = modelOf(sid).items.find((it) => it.kind === 'waiting' && it.menuId === menuId && it.state === 'open')
    if (cur) upsert(sid, { ...cur, state: 'answered', answeredVia: 'card', questions: (cur.questions ?? []).map((q, i) => ({ ...q, answer: answers[i] })) })
    resolve({ result: 'applied' })
  }))
}

export function mockConvEdit(sessionId: string, requestId: string, actionId: string, index: number): ConvEdit {
  const p = modelOf(sessionId).patches[`${actionId}#${index}`]
  if (!p) return { sessionId, requestId, actionId, index, ok: false, reason: 'not_diffable' }
  return { sessionId, requestId, actionId, index, ok: true, path: p.path, patch: p.patch }
}

// 子任务自己的过程（claude-subtasks 场景）：形态照 daemon 把子记录投影后的结果——第一条是交给它的任务，
// 之后 3 条连续命令、2 次读文件、一段说明、再一条命令；在跑的那个末尾还有一条没做完的命令。
// ?subtaskProcess=<码> 让取数一律失败（unavailable / not_found / outdated / ended），看各原因的说法。
function subtaskProcessItems(running: boolean): ConvItem[] {
  const now = Date.now()
  const en = locale.value === 'en'
  const T = 'sp:turn'
  const at = (n: number) => now - 200_000 + n * 8_000
  const cmd = (id: string, seq: number, command: string, preview: string): ConvItem => ({ id, seq, kind: 'action', turn: T, at: at(seq), startedAt: at(seq), endedAt: at(seq) + 900, state: 'done', actionKind: 'command', tool: 'Bash', summary: { command, desc: '' }, result: { preview, isError: false, exitCode: 0 } })
  const read = (id: string, seq: number, path: string): ConvItem => ({ id, seq, kind: 'action', turn: T, at: at(seq), startedAt: at(seq), endedAt: at(seq) + 300, state: 'done', actionKind: 'read', tool: 'Read', summary: { path } })
  const out: ConvItem[] = [
    { id: T, seq: 1, kind: 'turn', at: at(0), state: running ? 'running' : 'done', startedAt: at(0), model: 'claude-opus-5-5', effort: 'high' },
    { id: 'sp:u1', seq: 2, kind: 'user', turn: T, at: at(0), text: en ? 'Read the drafts under docs/release, tidy them into release notes following the template, and flag anything that still needs a decision. Keep the wording plain and short, and list every file you touched at the end.' : '读 docs/release 下的草稿，按模板整理成发布说明，把还需要拍板的地方标出来。语言要平实简短，最后列出你动过的每一个文件。', source: 'kite', sender: { kind: 'user' } },
    read('sp:r1', 3, 'docs/release/template.md'),
    read('sp:r2', 4, 'docs/release/v0.27.0.md'),
    { id: 'sp:t1', seq: 5, kind: 'text', turn: T, at: at(5), text: en ? 'Template and last release read. Now checking the repo state.' : '模板与上一版都看过了，接着核对仓库现状。' },
    cmd('sp:c1', 6, 'git status --short', 'M docs/release/draft.md'),
    cmd('sp:c2', 7, 'git log --oneline -5', '9808aca merge release/v0.27.3'),
    cmd('sp:c3', 8, 'ls docs/release', 'template.md\nv0.27.0.md\ndraft.md'),
  ]
  if (running) out.push({ id: 'sp:c4', seq: 9, kind: 'action', turn: T, at: at(9), startedAt: at(9), state: 'running', actionKind: 'command', tool: 'Bash', summary: { command: 'go test ./apps/kite-relay/...', desc: '' } })
  return out
}
export function mockConvSubtask(sessionId: string, requestId: string, actionId: string, q: { beforeSeq?: number; sinceRev?: number; epoch?: string }): ConvSubtaskProcess {
  const forced = new URLSearchParams(location.search).get('subtaskProcess')
  const base = { sessionId, requestId, actionId }
  if (forced) return { ...base, ok: false, reason: forced }
  const item = modelOf(sessionId).items.find((it) => it.id === actionId)
  if (!item?.subtask) return { ...base, ok: false, reason: 'not_found' }
  const items = subtaskProcessItems(item.subtask.state === 'running')
  // 演示里每次都回整窗（delta 缺省为假）；beforeSeq 往上翻没有更早的了。
  return { ...base, ok: true, epoch: 'mock-sp', rev: 1, lastSeq: items[items.length - 1]!.seq, items: q.beforeSeq ? [] : items }
}

// 样本里的路径是绝对的；真实的 daemon 给的是相对会话目录的路径，演示里照这个形态给。
const relOf = (p: string) => p.replace(/^\/home\/demo\/notes\//, '')

function changesOf(sid: string) {
  // 行数不知道的改动（演示 ?chatLines）：那个文件的行数也不写。
  const out = new Map<string, { path: string; op: 'create' | 'modify' | 'delete'; added?: number; removed?: number }>()
  for (const it of modelOf(sid).items) {
    if (it.kind !== 'action') continue
    for (const c of it.changes ?? []) {
      const prev = out.get(c.path)
      const unknown = (prev && prev.added === undefined) || (c.added === undefined && c.removed === undefined)
      out.set(c.path, unknown ? { path: c.path, op: prev?.op ?? c.op } : { path: c.path, op: prev?.op ?? c.op, added: (prev?.added ?? 0) + (c.added ?? 0), removed: (prev?.removed ?? 0) + (c.removed ?? 0) })
    }
  }
  return [...out.values()]
}

// ?chatChanges=105（视觉门用）：变更卡里放这么多个文件，名字和目录有长有短，夹着一条极长的英文路径和一条极长的中文名，
// 看外层浮层会不会多出滚动条、长名字是不是在行内省略。
function manyChanges(n: number): ReturnType<typeof changesOf> {
  const dirs = ['apps/kite-web/src/components/chat', 'apps/kite-relay/internal/orchestrator/headless/lead/dispatch/rules', 'docs/milestones/v0.29.3/plans', 'deployments']
  const names = ['ChatSummaryCard.vue', 'orchestrator_unattended_worker_dispatch_rules_with_retry_and_cooldown_test.go', '登录页面在窄屏窗口中显示表单与帮助链接时的布局示例和样式说明.md', 'README.md']
  return Array.from({ length: n }, (_, i) => {
    const dir = i === 7 ? 'apps/kite-web/src/components/chat/very/deep/nested/folder/structure/that/keeps/going/and/going/without/any/break' : dirs[i % dirs.length]!
    const op = i % 9 === 0 ? 'create' : i % 13 === 0 ? 'delete' : 'modify'
    return { path: `/home/demo/notes/${dir}/${i}-${names[i % names.length]}`, op, added: (i * 7) % 90, removed: (i * 3) % 40 } as const
  })
}

export function mockSessionChanges(req: SessionChangesRequest): SessionChangesResponse {
  const many = Number(new URLSearchParams(location.search).get('chatChanges') ?? '0')
  const files = many > 0 ? manyChanges(many) : changesOf(req.sessionId)
  if (!files.length) return { reqId: req.reqId, sessionId: req.sessionId, state: 'unavailable', reason: 'not_git' }
  return {
    reqId: req.reqId,
    sessionId: req.sessionId,
    state: 'ok',
    files: files.map((f) => ({ path: relOf(f.path), status: f.op === 'create' ? 'added' : f.op === 'delete' ? 'deleted' : 'modified', added: f.added, removed: f.removed })),
    added: files.reduce((n, f) => n + (f.added ?? 0), 0),
    removed: files.reduce((n, f) => n + (f.removed ?? 0), 0),
    foreign: false,
  }
}

export function mockSessionFileDiff(req: SessionFileDiffRequest): SessionFileDiffResponse {
  const patch = Object.values(modelOf(req.sessionId).patches).find((p) => relOf(p.path) === req.path || p.path === req.path)
  if (!patch) return { reqId: req.reqId, sessionId: req.sessionId, path: req.path, status: 'error', error: 'not_found' }
  return { reqId: req.reqId, sessionId: req.sessionId, path: req.path, status: 'ok', diff: patch.patch }
}

// ── 假的送达服务 ──
const deliveries = new Map<string, SessionDelivery[]>()
const nowIso = () => new Date().toISOString()
function recordsOf(sid: string): SessionDelivery[] {
  let arr = deliveries.get(sid)
  if (!arr) deliveries.set(sid, (arr = []))
  return arr
}

/** 送达：纯演示时记录里出现这条用户消息并由假智能体回话；联调时（真对话、假送达）把文字原样写进真实终端。 */
function forwardOrReply(sid: string, rec: SessionDelivery): void {
  if (config.mockDelivery && !config.mock) {
    void import('./ws').then(({ kite }) => {
      kite.sendTermInput(sid, rec.text)
      later(150, () => kite.sendTermInput(sid, '\r'))
    })
    return
  }
  later(300, () => {
    const m = modelOf(sid)
    const user: ConvItem = {
      id: `mock:user:${rec.deliveryId}`,
      seq: nextSeq(m),
      kind: 'user',
      turn: runningTurn(m)?.id,
      at: Date.now(),
      text: rec.text,
      source: 'kite',
      deliveryId: rec.deliveryId,
      sender: { kind: 'user' },
      attachments: (rec.attachments ?? []).map((a) => ({ kind: a.kind, path: a.path, name: a.name, mime: a.mime, size: a.size })),
    }
    upsert(sid, user)
    agentReply(sid, user)
  })
}

export async function mockSend(sessionId: string, text: string, deliveryId: string, draftRev?: number, attachments?: SessionDelivery['attachments'], replaces?: string, acceptedAt?: number): Promise<SessionDelivery> {
  if (mockControl.offline) throw new TypeError('network')
  const arr = recordsOf(sessionId)
  const existing = arr.find((d) => d.deliveryId === deliveryId)
  if (existing) return { ...existing }
  const mode = mockControl.deliver
  // ?chatDeliver=unsupported：这台电脑的接入程序太旧，服务端按 409 delivery_unsupported 拒绝。
  if (mode === 'unsupported') throw new SessionMessageError('x', 'delivery_unsupported')
  const now = nowIso()
  // 与服务端一致：排队条交出的消息 createdAt 是进排队条的时刻（首次受理），sentAt 才是交出的时刻。
  const accepted = acceptedAt !== undefined && acceptedAt < Date.now() ? new Date(acceptedAt).toISOString() : now
  // 与服务端一致：占位在送达入口展开成名字（不带 @、不带编号），记录里是展开后的样子。
  const base = { sessionId, deliveryId, text: expandWireText(text), source: 'web', draftRev, attempts: 1, createdAt: accepted, sentAt: now, updatedAt: now, ...(attachments?.length ? { attachments } : {}) }
  let rec: SessionDelivery
  if (mode === 'delivered') rec = { ...base, state: 'done', outcome: 'delivered' }
  else if (mode === 'unread') rec = { ...base, state: 'inflight', outcome: '' } // ?chatDeliver=unread：停在「未读」（服务端还没给原因）
  else if (mode === 'waiting_tool') rec = { ...base, state: 'inflight', outcome: 'waiting', reason: 'waiting_tool' } // ?chatDeliver=waiting_tool：已交给智能体，等下一次工具调用结束读到（未读，可撤回、可强制送达）
  else if (mode === 'failed') rec = { ...base, state: 'failed', outcome: 'failed', reason: 'echo_mismatch' }
  // 与服务端一致：等待是 outcome=waiting + 原因码；写了但没在记录里确认是 not_confirmed（不是失败）。
  else if (mode === 'waiting_answer' || mode === 'waiting_terminal' || mode === 'waiting_draft') rec = { ...base, state: 'inflight', outcome: 'waiting', reason: mode }
  else if (mode === 'not_confirmed') rec = { ...base, state: 'done', outcome: 'not_confirmed', reason: 'pair_timeout' }
  // ?chatDeliver=shell_running：命令已在终端里开始运行（送达原因 shell_running，不是失败）。
  // ?chatDeliver=written：写进了终端、记录里还没有回显（斜杠形正文显示「已发给智能体」）。
  else if (mode === 'written') rec = { ...base, state: 'done', outcome: 'written' }
  else if (mode === 'shell_running') rec = { ...base, state: 'done', outcome: 'delivered', reason: 'shell_running' }
  // ?chatDeliver=native_queued：写进了智能体自己的排队（回执 written/native_queued），读回带 queuedUntil。
  else if (mode === 'native_queued' || mode === 'native_queued_turn_end') rec = { ...base, state: 'done', outcome: 'written', reason: 'native_queued', queuedUntil: mode === 'native_queued' ? 'tool' : 'turn_end' }
  else rec = { ...base, state: 'inflight', outcome: mode }
  arr.push(rec)
  // 与服务端一致：重发带了旧失败记录的编号，那条同一时刻让位。
  if (replaces && replaces !== deliveryId) {
    const at = arr.findIndex((d) => d.deliveryId === replaces && d.state === 'failed')
    if (at >= 0) arr.splice(at, 1)
  }
  if (mode === 'delivered') forwardOrReply(sessionId, rec)
  const w = window as unknown as { __kiteTermDeliverLog?: { sessionId: string; deliveryId: string; text: string }[] }
  ;(w.__kiteTermDeliverLog ??= []).push({ sessionId, deliveryId, text })
  return { ...rec }
}

export async function mockList(sessionId: string): Promise<SessionMessages> {
  if (mockControl.offline) throw new TypeError('network')
  if (mockControl.scene === DSH_LAYOUT) seedDshDeliveries(sessionId)
  if (mockControl.scene === 'claude-model-stop') seedAutoContinue(sessionId)
  if (mockControl.scene === 'claude-turn-failed' && delFail()) seedTurnFailedDelivery(sessionId, delFail()!)
  if (mockControl.scene === 'claude-queue' || mockControl.scene === 'claude-queue-turnend' || mockControl.scene === 'claude-queue-wait' || mockControl.scene === 'claude-queue-reply') seedQueued(sessionId, mockControl.scene)
  const items = recordsOf(sessionId).map((d) => ({ ...d }))
  return { items, pendingDeliveryCount: items.filter((d) => d.outcome === 'queued_busy').length }
}

export async function mockCancel(sessionId: string, deliveryId: string): Promise<{ returnedToStaged?: number }> {
  if (mockControl.offline) throw new TypeError('network')
  // 提问卡的答复：撤回后那一次记为「没发出去（canceled）」，卡回到待答。
  const ask = modelOf(sessionId).items.find((it) => it.kind === 'waiting' && it.state === 'open' && it.reply?.deliveryId === deliveryId)
  if (ask?.reply) {
    later(500, () => {
      const cur = modelOf(sessionId).items.find((it) => it.id === ask.id)
      if (cur?.reply?.deliveryId === deliveryId && cur.reply.state === 'queued') upsert(sessionId, { ...cur, reply: { ...cur.reply, state: 'failed', reason: 'canceled', cancellable: false } })
    })
    return {}
  }
  const rec = recordsOf(sessionId).find((d) => d.deliveryId === deliveryId)
  if (!rec) return {}
  // 停在 Claude 排队里：排队里的全部退回待发送（与服务端一致）。
  if (rec.outcome === 'written' && (rec.reason === 'native_queued' || rec.reason === 'send_now_unavailable')) {
    const queued = recordsOf(sessionId).filter((d) => d.outcome === 'written' && d.state !== 'failed' && (d.reason === 'native_queued' || d.reason === 'send_now_unavailable'))
    for (const d of queued) {
      d.state = 'failed'
      d.outcome = 'failed'
      d.reason = 'withdrawn'
      d.updatedAt = nowIso()
    }
    const st = await import('./mockStaged')
    st.mockStagedReturnQueued(sessionId, queued.map((d) => ({ text: d.text, attachments: d.attachments?.map(({ path, name, mime, size }) => ({ path, name, mime, size })) })))
    return { returnedToStaged: queued.length }
  }
  // 已写入的撤不回（与服务端一致：409 withdraw_too_late）。
  if (rec.outcome === 'written') {
    throw new WithdrawTooLateError()
  }
  later(500, () => {
    rec.state = 'failed'
    rec.outcome = 'failed'
    rec.reason = 'canceled'
    rec.updatedAt = nowIso()
  })
  return {}
}

/** 强制送达：按 ?chatForce= 回答；sent 时 1.5 秒后「智能体收下了」：排队里的话配上记录、排队清空（记录照常由原生配对改成已送达，状态由这里像服务端一样推出去）。 */
export async function mockForceQueue(sessionId: string, idempotencyKey: string): Promise<{ ok: true } | { ok: false; code: string }> {
  const w = window as unknown as { __kiteQueueSendNowLog?: { sessionId: string; key: string }[] }
  ;(w.__kiteQueueSendNowLog ??= []).push({ sessionId, key: idempotencyKey })
  if (mockControl.force === 'network') throw new TypeError('network')
  if (mockControl.force === 'hold') return new Promise(() => {})
  if (mockControl.force !== 'sent') return { ok: false, code: mockControl.force }
  later(1500, () => {
    for (const d of recordsOf(sessionId)) {
      if (d.outcome === 'written' && d.reason === 'native_queued') {
        d.outcome = 'delivered'
        d.reason = undefined
        d.queuedUntil = undefined
        d.updatedAt = nowIso()
      }
    }
    const m = modelOf(sessionId)
    if (m.live) {
      m.live = { ...m.live, queue: { count: 0 } }
      m.rev++
      sink?.event({ sessionId, epoch: EPOCH, rev: m.rev, op: 'live', live: m.live })
    }
  })
  return { ok: true }
}

export async function mockListDrafts(): Promise<string[]> {
  return [...drafts].filter(([, d]) => d.text.trim() !== '').map(([id]) => id)
}

// ── 假的草稿服务 ──
// 草稿存在 sessionStorage 里：刷新页面后还在，像真服务端那样；存储不可用就只留在内存。
const DRAFTS_KEY = 'kite.mock.drafts'
const drafts = new Map<string, SessionDraft>(
  (() => {
    try {
      return Object.entries(JSON.parse(sessionStorage.getItem(DRAFTS_KEY) ?? '{}') as Record<string, SessionDraft>)
    } catch {
      return []
    }
  })(),
)
function saveDrafts() {
  try {
    sessionStorage.setItem(DRAFTS_KEY, JSON.stringify(Object.fromEntries(drafts)))
  } catch {
    // 存不下就算了：演示用。
  }
}
function draftOf(sid: string): SessionDraft {
  return drafts.get(sid) ?? { text: '', rev: 0, deliveryId: '', clientId: '', updatedAt: nowIso() }
}
export async function mockDiscard(sessionId: string, deliveryId: string): Promise<void> {
  if (mockControl.offline) throw new TypeError('network')
  const arr = recordsOf(sessionId)
  const at = arr.findIndex((d) => d.deliveryId === deliveryId && d.state === 'failed')
  if (at < 0) throw new Error('delivery_not_failed')
  arr.splice(at, 1)
}
export async function mockGetDraft(sessionId: string): Promise<SessionDraft> {
  if (mockControl.offline) throw new TypeError('network')
  return { ...draftOf(sessionId) }
}
export async function mockPutDraft(sessionId: string, put: DraftPut): Promise<SessionDraft> {
  if (mockControl.offline) throw new TypeError('network')
  const cur = draftOf(sessionId)
  if (put.expectedRev !== cur.rev) throw new DraftConflictError({ ...cur })
  const next: SessionDraft = { text: put.text, rev: cur.rev + 1, deliveryId: put.deliveryId ?? '', clientId: put.clientId ?? '', restoredFrom: put.restoredFrom ?? '', ...(put.mentions?.length ? { mentions: put.mentions } : {}), updatedAt: nowIso() }
  drafts.set(sessionId, next)
  saveDrafts()
  return { ...next }
}

export function resetMockChatForTest(): void {
  for (const t of timers) clearTimeout(t)
  timers.clear()
  models.clear()
  deliveries.clear()
  drafts.clear()
  mockControl.scene = 'claude-e1c'
  mockControl.deliver = 'delivered'
  mockControl.offline = false
  sink = null
}
// i18n-allow-block-end
