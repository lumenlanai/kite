// 统一发卡（D-UNI）的决策卡：要你本人同意的操作在「等你决定」里的样子，覆盖待答、执行中、已完成、执行失败（可重试 / 情况已变）、
// 没同意、到期、对方撤回、你撤下。每张卡放在与「等你决定」弹框同尺寸的框里：答复前后卡片大小不变，结局在原位翻成一句话。
import { defineComponent, h, type PropType } from 'vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import type { Scene } from '../main'
import type { DecisionApproval, DecisionView } from '../../wire/events'

const Frame = defineComponent({
  props: { decision: { type: Object as PropType<DecisionView>, required: true } },
  setup: (props) => () => h('div', { style: 'width:440px;height:400px;display:flex;flex-direction:column' }, [h(DecisionCard, { decision: props.decision })]),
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
  kind: 'machine_update', actionId: '', subject: 'MacBook', running: 0, max: 0,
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
const handover: DecisionApproval = {
  kind: 'action_resume', variant: 'handover', actionId: 'tk_demo', subject: '应用', running: 0, max: 0,
  facts: [
    { code: 'machine', params: { name: '工作站（ubuntu）' } },
    { code: 'agent', params: { name: 'Claude Code' } },
    { code: 'closesPrevious', tone: 'warn' },
    { code: 'slots', params: { left: 2 } },
  ],
}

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
    '14-withdrawn-by-you': { props: { decision: card('ap_14', policy, { status: 'withdrawn', withdrawnBy: 'user', approval: { ...policy, outcome: { status: 'withdrawn', at: iso(0) } } }) } },
  },
}
export default scene
