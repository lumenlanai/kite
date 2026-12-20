// 长对话预览场景：性能门 J6 的两种长度（可滚动 / 内容不够滚），原来的 ?chatMockItems 与 ?chatHiddenHead 开关改写成这里。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, type PropType } from 'vue'
import ChatPane from '../../components/chat/ChatPane.vue'
import { configureMockChatPreview, mockLatency, mockReady, mockSnapshot, mockTailGate, setMockConvSink } from '../../api/mockChat'
import { useConvStore } from '../../stores/conv'
import type { Scene } from '../main'
import type { Session } from '../../wire/view'

type Kind = 'scrollable' | 'fits'
const CONFIG: Record<Kind, { sid: string; items: number; hiddenHead: number }> = {
  scrollable: { sid: 's_long_scroll', items: 2100, hiddenHead: 1900 },
  fits: { sid: 's_long_fits', items: 1700, hiddenHead: 1690 },
}
const sessionOf = (kind: Kind) => ({
  id: CONFIG[kind].sid, machineId: 'PC-B', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true,
  title: 'claude · 登录页改版', workspace: '~/work/myrepo', model: 'claude-sonnet-5-5',
  startedAt: new Date(Date.now() - 600_000).toISOString(), updatedAt: new Date().toISOString(),
}) as unknown as Session

function install(kind: Kind) {
  const cfg = CONFIG[kind]
  configureMockChatPreview(cfg.sid, { items: cfg.items, hiddenHead: cfg.hiddenHead })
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
  props: { kind: { type: String as PropType<Kind>, required: true } },
  setup(props) {
    const session = sessionOf(props.kind)
    return () => h('div', { style: 'width:1366px;height:860px;display:flex;flex-direction:column' }, [h(ChatPane, { session })])
  },
})

const scene: Scene = {
  component: Frame,
  cases: {
    scrollable: { props: { kind: 'scrollable' }, seed: () => install('scrollable') },
    fits: { props: { kind: 'fits' }, seed: () => install('fits') },
  },
}
export default scene
