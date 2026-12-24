// 统一发卡（D-UNI）的决策卡：要你本人同意的操作在「等你决定」里的样子，覆盖待答、执行中、已完成、执行失败（可重试 / 情况已变）、
// 没同意、到期、对方撤回、你撤下。每张卡放在与「等你决定」弹框同尺寸的框里：答复前后卡片大小不变，结局在原位翻成一句话。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, type PropType } from 'vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import type { Scene } from '../main'
import type { DecisionApproval, DecisionView } from '../../wire/events'

const Frame = defineComponent({
  props: { decision: { type: Object as PropType<DecisionView>, required: true } },
  setup: (props) => () => h('div', { style: 'width:min(440px,calc(100vw - 48px));height:400px;display:flex;flex-direction:column' }, [h(DecisionCard, { decision: props.decision })]),
})

const now = Date.now()
const iso = (offsetMin: number) => new Date(now + offsetMin * 60000).toISOString()

const launch: DecisionApproval = {
  kind: 'action_launch', actionId: 'tk_demo', subject: '统一发卡', running: 0, max: 0,
  facts: [
    { code: 'machine', params: { name: '工作站（ubuntu）' } },
    { code: 'agent', params: { name: 'Claude Code · Opus · 深度思考' } },
    { code: 'members', params: { max: 3, mode: 'ask' } },
    { code: 'slots', params: { left: 4 } },
  ],
}
const policy: DecisionApproval = {
  kind: 'dispatch_policy', actionId: '', running: 0, max: 0,
  facts: [
    { code: 'tierChange', params: { name: '设计与排障', from: 'Claude Code · Opus · 中', to: 'Claude Code · Opus · 深' } },
    { code: 'tierAdd', params: { name: '批量改文案', to: 'Codex · 快' } },
    { code: 'tierRemove', params: { name: '临时档' } },
  ],
}
const close: DecisionApproval = {
  kind: 'session_close', actionId: '', subject: '修复登录页闪烁', running: 0, max: 0,
  facts: [
    { code: 'machine', params: { name: 'MacBook' } },
    { code: 'interrupts', params: { n: 1 }, tone: 'warn' },
  ],
}
const update: DecisionApproval = {
  kind: 'machine_update', variant: 'now', actionId: '', subject: 'MacBook', running: 0, max: 0,
  facts: [
    { code: 'version', params: { from: '0.50.0', to: '0.51.0' } },
    { code: 'when.now' },
    { code: 'interrupts', params: { n: 2 }, tone: 'warn' },
  ],
}
const remove: DecisionApproval = {
  kind: 'bot_delete', actionId: '', subject: '每日巡检', running: 0, max: 0,
  facts: [{ code: 'runs', params: { n: 37 } }, { code: 'irreversible', tone: 'warn' }],
}
const botWrite: DecisionApproval = {
  kind: 'bot_write', variant: 'create', actionId: '', subject: '清理临时文件', running: 0, max: 0,
  machine: 'ubuntu', agent: 'Grok', triggers: [{ kind: 'daily', time: '04:00' }],
  brief: '清理 /tmp：删掉 7 天没动过的普通文件，再删掉因此变空的文件夹。不碰锁文件、通信文件、链接，不碰名字以 kite- 或 claude- 开头的。最后写腾出多少空间、哪些没删掉。',
}
const handover: DecisionApproval = {
  kind: 'action_resume', variant: 'handover', actionId: 'tk_demo', subject: '应用', running: 0, max: 0,
  facts: [
    { code: 'machine', params: { name: '工作站（ubuntu）' } },
    { code: 'agent', params: { name: 'Claude Code' } },
    { code: 'closesPrevious', tone: 'warn' },
    { code: 'slots', params: { left: 2 } },
  ],
}

// ── 裁定 #24：原有四种并入同一条路径，各有专门问法；建群 / 加人、继续原对话、取消 / 跳过各自出话 ──
const startMember: DecisionApproval = {
  kind: 'start_member', actionId: 'tk_demo', subject: '应用', running: 2, max: 3,
  facts: [
    { code: 'machine', params: { name: 'MacBook' } },
    { code: 'agent', params: { name: 'Codex · 高' } },
    { code: 'goal', params: { text: '修复登录页闪烁' } },
    { code: 'running', params: { m: 2, n: 3 } },
    { code: 'slots', params: { left: 3 } },
  ],
}
const raise: DecisionApproval = {
  kind: 'raise_concurrency', actionId: 'tk_demo', subject: '应用', running: 3, max: 3, to: 6,
  facts: [{ code: 'limitChange', params: { from: 3, to: 6 } }, { code: 'running', params: { m: 3, n: 3 } }],
}
const widen: DecisionApproval = {
  kind: 'defaults_widen', actionId: '', running: 0, max: 3,
  facts: [{ code: 'defaultMode', params: { from: '逐个问你', to: '不逐个问' } }, { code: 'defaultMax', params: { from: 3, to: 5 } }],
}
const groupCreate: DecisionApproval = {
  kind: 'group_add_member', variant: 'create', actionId: '', subject: '发布小组', running: 0, max: 0,
  facts: [
    { code: 'groupNew', params: { name: '发布检查', agent: 'Claude Code · Sonnet', path: '~/worktree/kite-release' } },
    { code: 'groupJoin', params: { name: '修复登录页闪烁' } },
    { code: 'slots', params: { left: 3 } },
  ],
}
const groupAdd: DecisionApproval = {
  kind: 'group_add_member', variant: 'add', actionId: '', subject: '发布小组', running: 0, max: 0,
  facts: [{ code: 'groupJoin', params: { name: '整理发布说明' } }],
}
const cont: DecisionApproval = {
  kind: 'action_resume', variant: 'continue', actionId: 'tk_demo', subject: '应用', running: 0, max: 0,
  facts: [{ code: 'sameMain', params: { name: '主持 · 应用' } }, { code: 'machine', params: { name: '工作站（ubuntu）' } }, { code: 'slots', params: { left: 2 } }],
}
const restartCancel: DecisionApproval = {
  kind: 'machine_restart', variant: 'cancel', actionId: '', subject: 'MacBook', running: 0, max: 0,
  facts: [{ code: 'scheduled', params: { when: '等对话停下来再重启' } }],
}
const updateSkip: DecisionApproval = {
  kind: 'machine_update', variant: 'skip', actionId: '', subject: 'MacBook', running: 0, max: 0,
  facts: [{ code: 'skipVersion', params: { version: '0.51.0' } }],
}
// 以后加的新种类：网页还不认得，显示服务端的问题原文，不套用开成员之类别的说法。
const grantAll: DecisionApproval = {
  kind: 'dispatch_grant', actionId: 'tk_demo', subject: '应用', running: 0, max: 0,
  facts: [
    { code: 'grantMachinesAll' },
    { code: 'grantScope', params: { text: '智能体和任务类型不限，目录不限' } },
  ],
}
const grantListed: DecisionApproval = {
  kind: 'dispatch_grant', actionId: 'tk_demo', subject: '应用', running: 0, max: 0,
  facts: [
    { code: 'grantMachines', params: { names: 'MacBook、ubuntu' } },
    { code: 'grantScope', params: { text: '只用 Claude Code；任务类型不限' } },
  ],
}
const future: DecisionApproval = { kind: 'calendar_share', actionId: '', subject: '团队日历', running: 0, max: 0, facts: [{ code: 'calendarScope', params: { n: 3 } }] }

function card(id: string, approval: DecisionApproval, over: Partial<DecisionView> = {}): DecisionView {
  return {
    id, status: 'pending', question: '', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'],
    asker: { kind: 'session', name: '主持 · 应用' }, createdAt: iso(-3), expiresAt: iso(117), approval, ...over,
  } as DecisionView
}
const answered = (approval: DecisionApproval, outcome: DecisionApproval['outcome']): Partial<DecisionView> & { approval: DecisionApproval } => ({
  status: 'answered', answer: '同意', answerCode: 'approval.approve', answeredBy: 'user', answeredAt: iso(-1), approval: { ...approval, outcome },
})

const scene: Scene = {
  component: Frame,
  cases: {
    '1-pending-launch': { props: { decision: card('ap_1', launch) } },
    '2-pending-policy': { props: { decision: card('ap_2', policy, { asker: { kind: 'agent', name: '外部智能体 · 笔记本' } }) } },
    '3-pending-handover': { props: { decision: card('ap_3', handover) } },
    '4-pending-close': { props: { decision: card('ap_4', close) } },
    '5-pending-update': { props: { decision: card('ap_5', update) } },
    '6-pending-bot-delete': { props: { decision: card('ap_6', remove) } },
    '7-applying': { props: { decision: card('ap_7', launch, answered(launch, { status: 'applying', at: iso(0) })) } },
    '8-done': { props: { decision: card('ap_8', launch, answered(launch, { status: 'applied', at: iso(0) })) } },
    '9-failed-retryable': { props: { decision: card('ap_9', update, answered(update, { status: 'failed', code: 'machine_offline', retryable: true, at: iso(0) })) } },
    '10-failed-stale': { props: { decision: card('ap_10', policy, answered(policy, { status: 'failed', code: 'preview_stale', retryable: false, at: iso(0) })) } },
    '11-declined': { props: { decision: card('ap_11', close, { status: 'answered', answer: '不同意', answerCode: 'approval.decline', answeredBy: 'user', approval: { ...close, outcome: { status: 'declined', at: iso(0) } } }) } },
    '12-expired': { props: { decision: card('ap_12', remove, { status: 'expired', approval: { ...remove, outcome: { status: 'expired', at: iso(0) } } }) } },
    '13-withdrawn-by-asker': { props: { decision: card('ap_13', handover, { status: 'withdrawn', withdrawnBy: 'asker', approval: { ...handover, outcome: { status: 'withdrawn', at: iso(0) } } }) } },
    '15-pending-start-member': { props: { decision: card('ap_15', startMember) } },
    '16-pending-raise': { props: { decision: card('ap_16', raise) } },
    '17-pending-defaults': { props: { decision: card('ap_17', widen, { asker: { kind: 'agent', name: '外部智能体 · 笔记本' } }) } },
    '18-pending-group-create': { props: { decision: card('ap_18', groupCreate) } },
    '19-pending-group-add': { props: { decision: card('ap_19', groupAdd) } },
    '20-pending-continue': { props: { decision: card('ap_20', cont) } },
    '21-pending-restart-cancel': { props: { decision: card('ap_21', restartCancel) } },
    '22-pending-update-skip': { props: { decision: card('ap_22', updateSkip) } },
    '23-pending-unknown-kind': { props: { decision: card('ap_23', future, { question: '想把团队日历共享给 3 位同事，同意吗？' }) } },
    '24-result-unknown': { props: { decision: card('ap_24', policy, answered(policy, { status: 'unknown', at: iso(0), attempt: 1 })) } },
    '25-done-group-create': { props: { decision: card('ap_25', groupCreate, answered(groupCreate, { status: 'applied', at: iso(0) })) } },
    '26-done-restart-cancel': { props: { decision: card('ap_26', restartCancel, answered(restartCancel, { status: 'applied', at: iso(0) })) } },
    '27-pending-grant-all': { props: { decision: card('ap_27', grantAll) } },
    '28-pending-grant-listed': { props: { decision: card('ap_28', grantListed, { asker: { kind: 'agent', name: '外部智能体 · 笔记本' } }) } },
    '29-pending-bot-write': { props: { decision: card('ap_29', botWrite, { asker: { kind: 'agent', name: '整理电脑' } }) } },
    '14-withdrawn-by-you': { props: { decision: card('ap_14', policy, { status: 'withdrawn', withdrawnBy: 'user', approval: { ...policy, outcome: { status: 'withdrawn', at: iso(0) } } }) } },
  },
}
export default scene
