// 统一发卡的答复流程（用户定的 U2，裁定 #25、#26）：点「同意 / 不需要了 / 重试」之后，卡片留在原位，
// 依次翻成「正在执行… → 结局」，点「知道了」才收起。走真实的 store（answer / dismiss / retryApproval / applyUpdate），
// 只把服务端换成这里的脚本：接口先回「执行中」，稍后由推送送来结局；重试回带新尝试号的整张卡。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { computed, defineComponent, h, type PropType } from 'vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import { mockDecisionsApi } from '../../api/mockFeed'
import { useDecisionsStore } from '../../stores/decisions'
import type { Scene } from '../main'
import type { DecisionApproval, DecisionView } from '../../wire/events'

const now = Date.now()
const iso = (offsetMin: number) => new Date(now + offsetMin * 60000).toISOString()

type Script = 'success' | 'failThenRetry' | 'unknownThenRetry'

const policy: DecisionApproval = {
  kind: 'dispatch_policy', actionId: '', running: 0, max: 0,
  facts: [{ code: 'tierChange', params: { name: '设计与排障', from: 'Claude Code · Opus · 中', to: 'Claude Code · Opus · 深' } }],
}
const update: DecisionApproval = {
  kind: 'machine_update', variant: 'now', actionId: '', subject: 'MacBook', running: 0, max: 0,
  facts: [{ code: 'version', params: { from: '0.50.0', to: '0.51.0' } }, { code: 'when.now' }, { code: 'interrupts', params: { n: 2 }, tone: 'warn' }],
}

function pending(id: string, approval: DecisionApproval): DecisionView {
  return {
    id, status: 'pending', question: '', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'],
    asker: { kind: 'session', name: '主持 · 应用' }, createdAt: iso(-3), expiresAt: iso(117), approval,
  } as DecisionView
}
function settled(d: DecisionView, outcome: NonNullable<DecisionApproval['outcome']>, over: Partial<DecisionView> = {}): DecisionView {
  return { ...d, status: 'answered', answeredBy: 'user', answeredAt: iso(0), answer: '同意', answerCode: 'approval.approve', approval: { ...d.approval!, outcome }, ...over }
}

// 每个 case 一张卡；脚本决定服务端怎么回。
function install(card: DecisionView, script: Script) {
  return () => {
    const store = useDecisionsStore()
    store.applyUpdate(card)
    const push = (d: DecisionView, ms: number) => setTimeout(() => store.applyUpdate(d), ms)
    const answer = mockDecisionsApi.answer.bind(mockDecisionsApi)
    mockDecisionsApi.answer = async (id: string, raw: string) => {
      if (id !== card.id) return answer(id, raw)
      if (raw === 'approval.decline') return settled(card, { status: 'declined', at: iso(0), attempt: 0 }, { answer: '不同意', answerCode: 'approval.decline' })
      const applying = settled(card, { status: 'applying', at: iso(0), attempt: 1 })
      if (script === 'success') push(settled(card, { status: 'applied', at: iso(0), attempt: 1 }), 1500)
      if (script === 'failThenRetry') push(settled(card, { status: 'failed', code: 'machine_offline', retryable: true, at: iso(0), attempt: 1 }), 1500)
      if (script === 'unknownThenRetry') push(settled(card, { status: 'unknown', at: iso(0), attempt: 1 }), 1500)
      return applying
    }
    const retry = mockDecisionsApi.retry?.bind(mockDecisionsApi)
    mockDecisionsApi.retry = async (id: string) => {
      if (id !== card.id) return retry ? retry(id) : null
      // 接口回带新尝试号的整张卡（裁定 #25），结局稍后由推送送到；一份迟到的旧尝试推送不会盖掉它。
      push(settled(card, { status: 'failed', code: 'machine_offline', retryable: true, at: iso(0), attempt: 1 }), 300)
      push(settled(card, { status: 'applied', at: iso(0), attempt: 2 }), 1500)
      return settled(card, { status: 'applying', at: iso(0), attempt: 2 })
    }
    const dismiss = mockDecisionsApi.dismiss.bind(mockDecisionsApi)
    mockDecisionsApi.dismiss = async (id: string) => {
      if (id !== card.id) return dismiss(id)
      return { ...card, status: 'withdrawn', withdrawnBy: 'user', approval: { ...card.approval!, outcome: { status: 'withdrawn', at: iso(0) } } } as DecisionView
    }
  }
}

const Frame = defineComponent({
  props: { id: { type: String, required: true }, hint: { type: String as PropType<string>, default: '' } },
  setup(props) {
    const store = useDecisionsStore()
    const d = computed(() => store.items.find((x) => x.id === props.id))
    return () =>
      h('figure', { style: 'margin:0;display:flex;flex-direction:column;gap:6px' }, [
        h('figcaption', { style: 'font-size:12px;color:var(--ink-2)' }, props.hint),
        h('div', { style: 'width:440px;height:400px;display:flex;flex-direction:column', 'data-testid': 'decision-frame' }, [
          d.value ? h(DecisionCard, { decision: d.value }) : h('p', { style: 'font-size:12px;color:var(--ink-2)', 'data-testid': 'flow-gone' }, '（卡片已收起；刷新页面再来一遍）'),
        ]),
      ])
  },
})

const a = pending('ap_flow_ok', policy)
const b = pending('ap_flow_retry', update)
const c = pending('ap_flow_unknown', policy)
const e = pending('ap_flow_dismiss', policy)

const scene: Scene = {
  component: Frame,
  cases: {
    '1-approve-success': { props: { id: a.id, hint: '点「同意」：原位显示「正在执行…」，约 1.5 秒后翻成「已生效」，点「知道了」才收起' }, seed: install(a, 'success') },
    '2-approve-fail-retry': { props: { id: b.id, hint: '点「同意」→ 电脑离线、可重试 → 点「重试」→ 正在执行 → 已生效（迟到的旧失败推送不会盖掉）' }, seed: install(b, 'failThenRetry') },
    '3-approve-unknown': { props: { id: c.id, hint: '点「同意」→ 没能确认是否生效 → 可点「重试」（先核对，不重复做）或「知道了」' }, seed: install(c, 'unknownThenRetry') },
    '4-dismiss': { props: { id: e.id, hint: '点「不需要了」：原位显示「你已撤下」，点「知道了」才收起' }, seed: install(e, 'success') },
    '5-decline': { props: { id: 'ap_flow_decline', hint: '点「不同意」：原位显示「你没有同意」，点「知道了」才收起' }, seed: install(pending('ap_flow_decline', update), 'success') },
  },
}
export default scene
