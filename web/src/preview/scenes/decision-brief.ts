// 提问卡的「要定的点」（D-UNI · C3）：智能体请你拍板时，卡面直接列出要定的每一点与推荐，依据按点展开，
// 自由文字只作补充说明。0-compare 是同一个问题改前（一大段背景）与改后的对照；其余各 case 一张卡，
// 放在与「等你决定」弹框同尺寸的框里：展开依据、补充说明都在卡内滚动，卡片大小不变。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, h, nextTick, onMounted, ref, type PropType } from 'vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import type { Scene } from '../main'
import type { DecisionView } from '../../wire/events'
import type { DecisionBrief } from '../../wire/decisionCard'

const now = Date.now()
const iso = (offsetMin: number) => new Date(now + offsetMin * 60000).toISOString()

// open：挂载后替用户点开的折叠（按 data-testid，取第几个），只为调试页直接看到展开后的样子。
type Open = { testid: string; nth?: number }[]

const Frame = defineComponent({
  props: {
    decision: { type: Object as PropType<DecisionView>, required: true },
    open: { type: Array as PropType<Open>, default: () => [] },
    caption: { type: String, default: '' },
  },
  setup(props) {
    const root = ref<HTMLElement | null>(null)
    onMounted(async () => {
      await nextTick()
      for (const o of props.open) {
        const el = root.value?.querySelectorAll<HTMLElement>(`[data-testid="${o.testid}"]`)[o.nth ?? 0]
        el?.click()
        await nextTick()
      }
    })
    return () =>
      h('figure', { style: 'margin:0;display:flex;flex-direction:column;gap:6px' }, [
        props.caption ? h('figcaption', { style: 'font-size:12px;color:var(--ink-2)' }, props.caption) : null,
        h('div', { ref: root, style: 'width:440px;height:400px;display:flex;flex-direction:column', 'data-testid': 'decision-frame' }, [
          h(DecisionCard, { decision: props.decision }),
        ]),
      ])
  },
})

const Compare = defineComponent({
  props: {
    before: { type: Object as PropType<DecisionView>, required: true },
    after: { type: Object as PropType<DecisionView>, required: true },
    beforeCaption: { type: String, required: true },
    afterCaption: { type: String, required: true },
  },
  setup: (props) => () =>
    h('div', { style: 'display:flex;gap:24px;align-items:flex-start;flex-wrap:wrap' }, [
      h(Frame, { decision: props.before, caption: props.beforeCaption, open: [{ testid: 'decision-context-toggle' }] }),
      h(Frame, { decision: props.after, caption: props.afterCaption }),
    ]),
})

function ask(id: string, over: Partial<DecisionView>): DecisionView {
  return {
    id, kind: 'ask', status: 'pending', question: '', asker: { kind: 'session', name: '主持 · 应用' },
    sessionTitle: '统一发卡', createdAt: iso(-4), ...over,
  } as DecisionView
}

// ── 同一个问题：改前一大段背景 ──
const legacyContext =
  '背景：统一发卡这一路的设计已经交审通过，主持审过了，交稿清单齐全。现在还有几件事需要你来定。' +
  '第一是统一发卡这次到底先上哪些工具，我们核对下来一共有 21 组工具现在是「先预览、再凭确认码执行」的两步，' +
  '如果分批上，中间会有一段时间两种确认方式同时存在，智能体可能用错；如果一次切换，改动面比较大，但旧的确认码我们会保留到 v0.53，' +
  '没升级的电脑也不受影响，所以风险可控。第二是关闭调试页要不要也走卡片，它只是收回访问，随时可以再打开，' +
  '每关一次都要你点一下卡片可能会比较烦，但也有人觉得统一更好。第三是卡片答复以后怎么显示，现在点完卡片就直接消失了，' +
  '执行最长要 40 秒，你看不到最后成没成，我们想改成在原位翻成一句结局，点「知道了」再收起，卡片大小不变，也不会挤占别的内容。' +
  '另外还有一些细节，比如英文复数、事实清单换行之类的，已经在调试页里改好了，你可以去看一下。以上三点你看怎么定，都按我们的推荐也可以。'

const brief3: DecisionBrief = {
  points: [
    {
      point: '要你本人同意的那 21 组操作，一次全部改成卡片，还是分批改？',
      recommend: '一次全部改',
      basis: ['分批会有一段时间两种确认方式并存，智能体容易用错', '没升级的电脑照常能用，旧方式保留到 v0.53'],
    },
    {
      point: '关闭调试页要不要也弹卡片等你同意？',
      recommend: '不弹卡片，直接关',
      basis: ['关掉只是收回访问，随时能再打开', '每关一次都要你点一下，太打扰'],
    },
    {
      point: '卡片答复以后怎么显示？',
      recommend: '原位翻成一句结局，点「知道了」再收起',
      basis: ['执行最长要 40 秒，现在点完就消失，看不到成没成', '卡片大小不变，不挤占别的内容'],
    },
  ],
}
const note = '英文复数、事实清单换行等小问题已经在调试页改好，不用你定。'
// 有 brief 的卡上 context 是服务端拼给旧客户端的扁平全文，新卡面不读它。
const flat = (b: DecisionBrief) =>
  b.points.map((p, i) => `${i + 1}. ${p.point}\n推荐：${p.recommend}\n依据：${p.basis.join('；')}`).join('\n') + (b.note ? `\n补充：${b.note}` : '')

const question = '统一发卡还有三件事要你定，都按推荐可以吗？'

const before = ask('av_before', { question, context: legacyContext, options: ['都按推荐', '我再想想'] })
const after = ask('av_after', { question, brief: { ...brief3, note }, context: flat({ ...brief3, note }) })

const single = ask('av_single', {
  question: '这次发布先发到哪里？',
  options: ['先发测试环境', '直接发生产', '这次不发'],
  brief: {
    points: [
      {
        point: '新版本先发测试环境，还是直接发生产？',
        recommend: '先发测试环境',
        basis: ['这次改了登录流程，先在测试环境走一遍更稳', '测试环境验完到发生产大约多等半天'],
      },
    ],
  },
})

const singleNoOptions = ask('av_single2', {
  question: '报告里的截图要不要打码？',
  brief: {
    points: [{ point: '报告截图里有两位用户的手机号，要不要打码再发？', recommend: '打码后再发', basis: ['报告会发到外部群', '打码只多花几分钟'] }],
  },
})

const fourPoints: DecisionBrief = {
  points: [
    ...brief3.points,
    {
      point: '手机应用这次要不要一起改卡面？',
      recommend: '这次先不改，等下个版本',
      basis: ['手机上旧卡面仍能看到完整问题与背景', '应用要过商店审核，赶不上这次发布', '下个版本统一改，避免两次改动'],
    },
  ],
}

const scene: Scene = {
  component: Frame,
  cases: {
    '0-compare': {
      props: {} as Record<string, unknown>,
    },
    '1-after-three-points': { props: { decision: after } },
    '2-after-basis-open': { props: { decision: after, open: [{ testid: 'decision-brief-basis-toggle', nth: 1 }] } },
    '3-after-note-open': { props: { decision: after, open: [{ testid: 'decision-context-toggle' }] } },
    '4-after-all-open': {
      props: {
        decision: ask('av_four', { question: '统一发卡还有四件事要你定，都按推荐可以吗？', brief: { ...fourPoints, note }, context: flat({ ...fourPoints, note }) }),
        open: [0, 1, 2, 3].map((nth) => ({ testid: 'decision-brief-basis-toggle', nth })).concat([{ testid: 'decision-context-toggle', nth: 0 }]),
      },
    },
    '5-single-with-options': { props: { decision: single } },
    '6-single-no-options': { props: { decision: singleNoOptions } },
    '7-before-collapsed': { props: { decision: before } },
    '8-before-open': { props: { decision: before, open: [{ testid: 'decision-context-toggle' }] } },
  },
}

// 0-compare 用对照布局：左边改前（背景已点开），右边改后。
const CompareOrFrame = defineComponent({
  props: {
    decision: { type: Object as PropType<DecisionView>, default: null },
    open: { type: Array as PropType<Open>, default: () => [] },
  },
  setup: (props) => () =>
    props.decision
      ? h(Frame, { decision: props.decision, open: props.open })
      : h(Compare, { before, after, beforeCaption: '改前：一大段背景（已点开「看背景」）', afterCaption: '改后：要定的点 + 推荐，依据按点展开' }),
})
scene.component = CompareOrFrame

export default scene
