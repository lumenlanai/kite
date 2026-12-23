// 对话中换权限的预览场景：对话页（盾牌、浮层、确认框、结果提示）与申请卡，给几何门 ui18 量。
// 状态由页面上的 window.__KITE_MOCK_PERMISSION__(场景) 现场切换（见 api/mockPermission.ts）。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, type PropType } from 'vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import ChatPane from '../../components/chat/ChatPane.vue'
import ToastHost from '../../components/ToastHost.vue'
import { mockLatency, mockReady, mockSnapshot, setMockConvSink } from '../../api/mockChat'
import { seedPermission } from '../../api/mockPermission'
import { locale } from '../../i18n'
import { useAuthStore } from '../../stores/auth'
import { useConvStore } from '../../stores/conv'
import { useFleetStore } from '../../stores/fleet'
import type { Scene } from '../main'
import type { DecisionView } from '../../wire/events'
import type { Machine, Session } from '../../wire/view'

const SID = 's_lead'

function seed(state: 'none' | 'idle') {
  useAuthStore().user = { id: 'u_demo' } as never
  const fleet = useFleetStore()
  fleet.machines = [{
    id: 'PC-B', displayName: '工作站', online: true, pending: 0, owned: true,
    agents: [{ name: 'claude', vendor: 'claude-code', state: 'run' }],
  } as unknown as Machine]
  fleet.sessions = [{
    id: SID, machineId: 'PC-B', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true,
    title: 'claude · 登录页改版', workspace: '~/work/myrepo', model: 'claude-sonnet-5-5', switchModel: { available: true },
    startedAt: new Date(Date.now() - 600_000).toISOString(), updatedAt: new Date().toISOString(),
  } as unknown as Session]
  const conv = useConvStore()
  setMockConvSink({ event: (ev) => conv.onEvent(ev), snapshot: (snap) => conv.onSnapshot(snap) })
  conv.setTransport({
    watch: () => {},
    requestSnapshot: (sessionId, requestId, window = {}) => {
      void mockReady().then(() => setTimeout(() => conv.onSnapshot(mockSnapshot(sessionId, requestId, window)), mockLatency()))
    },
  })
  seedPermission(state)
}

function ask(): DecisionView {
  const en = locale.value === 'en'
  return {
    id: 'ps_gate', kind: 'permission_switch', status: 'pending', question: '', options: ['approve', 'decline'], sessionId: SID, sessionTitle: '',
    asker: { kind: 'session', name: en ? 'The host' : '主持' }, createdAt: new Date().toISOString(),
    context: JSON.stringify({ from: 'auto', mode: 'acceptEdits', when: 'after_turn', needs: [], reason: en ? 'A dozen copy files to edit; confirming each one is slow' : '要连续改十几个文案文件，逐个确认太慢', snapshot: 'h1' }),
  }
}

const Frame = defineComponent({
  props: { view: { type: String as PropType<'chat' | 'card'>, required: true } },
  setup(props) {
    const fleet = useFleetStore()
    return () => {
      if (props.view === 'card') {
        return h('div', { style: 'width:min(440px,calc(100vw - 48px));height:400px;display:flex;flex-direction:column', 'data-testid': 'permission-card' }, [h(DecisionCard, { decision: ask() })])
      }
      const session = fleet.sessions.find((x) => x.id === SID)!
      return h('div', { style: 'position:fixed;inset:0;display:flex;flex-direction:column;background:var(--paper)' }, [h(ChatPane, { session }), h(ToastHost)])
    }
  },
})

const scene: Scene = {
  component: Frame,
  cases: {
    chat: { props: { view: 'chat' }, seed: () => seed('none') },
    card: { props: { view: 'card' }, seed: () => seed('idle') },
  },
}
export default scene
