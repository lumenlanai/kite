// 对话同步浮层预览场景：性能门 J5 的两种尾巴状态（压住 / 回正忙失败），原来的 ?chatTailHold 开关改写成这里。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, type PropType } from 'vue'
import ChatPane from '../../components/chat/ChatPane.vue'
import { configureMockChatPreview, mockLatency, mockReady, mockSnapshot, mockTailGate, setMockConvSink } from '../../api/mockChat'
import { useConvStore } from '../../stores/conv'
import type { Scene } from '../main'
import type { Session } from '../../wire/view'

type Mode = 'pending' | 'failed'
const sidOf = (mode: Mode) => (mode === 'failed' ? 's_sync_failed' : 's_sync_pending')
const sessionOf = (mode: Mode) => ({
  id: sidOf(mode), machineId: 'PC-B', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true,
  title: 'claude · 登录页改版', workspace: '~/work/myrepo', model: 'claude-sonnet-5-5',
  startedAt: new Date(Date.now() - 600_000).toISOString(), updatedAt: new Date().toISOString(),
}) as unknown as Session

function install(mode: Mode) {
  const sid = sidOf(mode)
  configureMockChatPreview(sid, { tailHold: mode === 'failed' ? 'fail' : '1' })
  const conv = useConvStore()
  setMockConvSink({ event: (ev) => conv.onEvent(ev), snapshot: (snap) => conv.onSnapshot(snap) })
  conv.setTransport({
    watch: () => {},
    requestSnapshot: (sessionId, requestId, window = {}) => {
      void mockReady().then(() => {
        const gate = mockTailGate(sessionId, requestId, window)
        if (gate === 'hold') return
        if (gate === 'busy') return void setTimeout(() => conv.onSnapshotDenied({ sessionId, requestId, reason: 'mock_tail_pending' }), mockLatency())
        setTimeout(() => conv.onSnapshot(mockSnapshot(sessionId, requestId, window)), mockLatency())
      })
    },
  })
}

const Frame = defineComponent({
  props: { mode: { type: String as PropType<Mode>, required: true } },
  setup(props) {
    const session = sessionOf(props.mode)
    return () => h('div', { style: 'width:1366px;height:860px;display:flex;flex-direction:column' }, [h(ChatPane, { session })])
  },
})

const scene: Scene = {
  component: Frame,
  cases: {
    pending: { props: { mode: 'pending' }, seed: () => install('pending') },
    failed: { props: { mode: 'failed' }, seed: () => install('failed') },
  },
}
export default scene
