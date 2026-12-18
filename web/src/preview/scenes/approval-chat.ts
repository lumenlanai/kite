// 统一发卡（D-UNI）在发起方对话里的样子：智能体发起之后，用户在「等你决定」里答复，云鸢把结局作为一条提醒送回发起的对话
// （默认只露一句摘要，点开看全文；带一枚指向那张决定的引用）。这里列出各结局送回的原文。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, type PropType } from 'vue'
import ChatNotice from '../../components/chat/ChatNotice.vue'
import type { Scene } from '../main'

const Frame = defineComponent({
  props: { text: { type: String, required: true }, label: { type: String as PropType<string>, required: true } },
  setup: (props) => () => h('div', { style: 'width:560px' }, [
    h(ChatNotice, {
      text: props.text,
      sender: { kind: 'system', name: '云鸢', class: 'notice' },
      refs: [{ kind: 'decision', id: 'ap_demo', label: props.label }],
    }),
  ]),
})

const what = '启动会话「统一发卡」'
const scene: Scene = {
  component: Frame,
  cases: {
    'a-done': { props: { label: what, text: `用户同意了，云鸢已经执行：${what}。只执行了这一次，不要重复提交；执行结果已附在这条决定里。` } },
    'b-failed-retryable': { props: { label: '更新「MacBook」上的云鸢', text: '用户同意了，但这次没能执行（那台电脑现在不在线）。用户可以在卡上点重试；你也可以在它上线后重试这条决定，不要重新发起。' } },
    'c-stale': { props: { label: '修改派活分档', text: '用户同意了，但在用户同意之前情况已经变了（派活分档已被改过），这次没有执行。需要的话重新读取现状、重新发起一次。' } },
    'd-declined': { props: { label: what, text: '用户没有同意，这次没有执行；不要换个说法重复提交。' } },
    'e-expired': { props: { label: what, text: '两小时内用户没有答复，这次没有执行。这不是拒绝；还需要的话等用户回来再发起一次。' } },
    'f-withdrawn-by-user': { props: { label: what, text: '用户撤下了这个请求，这次没有执行；不要换个说法重复提交。' } },
  },
}
export default scene
