<script setup lang="ts">
// 会话行首的智能体标识：一个 14×14 的 logo，状态靠它自己的动作、出错时的红圈与灰度表达（行首不另加状态点）。
// logo 文件、单色与否、深色版、动作都来自 /agents/supported 的登记表（agentLookOf），这里不出现任何厂商名。
// 出错的红圈画在图标盒外，zzZ 绝对定位在右上角与图标和名字之间的空隙里；答完了还在等东西时，zzZ 换成右下角的等待角标。都不占行宽、不改行高。
import { computed, ref, watch } from 'vue'
import { agentLookOf } from '../../util/agentDisplay'
import { agentWorkTip, type AgentWorkStatus } from '../../stores/agentWork'
import type { Session } from '../../wire/view'
import type { HoldKind } from '../../util/watchHolds'
import HoldMark from './HoldMark.vue'

const props = defineProps<{ session: Session; status: AgentWorkStatus; hold?: HoldKind | null; holdText?: string }>()
const look = computed(() => agentLookOf(props.session.vendor))
const lg = ref<HTMLElement>()
const handing = ref(false)

// 每行错开循环起点：同屏十几路一起动也不齐步。取会话编号的哈希落在 0–1 之间，样式里乘上各动作的周期。
const phase = computed(() => {
  let h = 0
  for (const c of props.session.id) h = (h * 31 + c.charCodeAt(0)) >>> 0
  return (h % 1000) / 1000
})

const reduced = () => !!window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
const token = (k: string) => (lg.value ? getComputedStyle(lg.value).getPropertyValue(k).trim() : '')
const ms = (v: string) => (v.endsWith('ms') ? parseFloat(v) : parseFloat(v) * 1000)
const looping = (st: AgentWorkStatus | undefined) => st === 'working' || st === 'background'
const failing = (st: AgentWorkStatus | undefined) => st === 'failed' || st === 'stopped'

// 离开循环先交回静止：切换前记下 logo 此刻的 transform，切换后用 --km-dur-settle 过渡到新状态的静止姿态，新状态的循环在交接结束后才起步。
let from: string | null = null
watch(
  () => props.status,
  (now, old) => {
    from = null
    if (!lg.value || reduced() || !looping(old) || looping(now)) return
    from = getComputedStyle(lg.value).transform
  },
  { flush: 'pre' },
)
watch(
  () => props.status,
  (now, old) => {
    const el = lg.value
    const start = from
    from = null
    if (!el || reduced() || typeof el.animate !== 'function') return
    if (start !== null) {
      const duration = ms(token('--km-dur-settle'))
      const to = getComputedStyle(el).transform
      if (Number.isFinite(duration) && duration > 0 && start !== to) {
        handing.value = true
        const a = el.animate([{ transform: start }, { transform: to }], { duration, easing: token('--km-ease-out') || 'ease-out' })
        const done = () => { handing.value = false }
        a.addEventListener('finish', done)
        a.addEventListener('cancel', done)
      }
    }
    // 状态变成出错 / 停下的那一刻横抖一次；挂载、换行动、刷新都不抖。
    if (failing(now) && !failing(old)) {
      el.animate(
        [{ transform: 'translateX(0)' }, { transform: 'translateX(-1.5px)' }, { transform: 'translateX(1.5px)' }, { transform: 'translateX(-1.5px)' }, { transform: 'translateX(1.5px)' }, { transform: 'translateX(0)' }],
        { duration: 450, easing: 'ease-in-out' },
      )
    }
  },
  { flush: 'post' },
)
</script>

<template>
  <span
    class="amk"
    :class="{ mono: look.mono }"
    :data-status="status"
    :data-mo="look.motion"
    :data-src="look.src"
    :data-handoff="handing ? '' : undefined"
    :style="{ '--f': phase }"
    data-testid="agent-mark"
  >
    <i v-if="look.mono" ref="lg" class="lg" :style="{ '--src': `url(${look.src})` }" aria-hidden="true"></i>
    <img v-else ref="lg" class="lg" :src="look.src" alt="" draggable="false" />
    <i v-if="look.motion === 'bloom'" class="bl" aria-hidden="true"></i>
    <span v-if="status === 'roundDone' && hold" class="al" :title="holdText"><HoldMark :key="session.id" class="al-i" :kind="hold" /></span>
    <span v-else-if="status === 'roundDone'" class="zz" aria-hidden="true"><i>z</i><i>z</i><i>Z</i></span>
    <span class="sr">{{ agentWorkTip(status) }}<template v-if="status === 'roundDone' && holdText"> · {{ holdText }}</template></span>
  </span>
</template>

<style scoped>
.amk {
  position: relative;
  flex: none;
  width: 14px;
  height: 14px;
  border-radius: 4px;
  --amp: 2px;
  --rot: 8deg;
  --k: 1;
}
.amk[data-status='background'] {
  --amp: 1px;
  --rot: 4deg;
  --k: 2;
}
.bl {
  display: none;
  position: absolute;
  left: 0;
  top: 0;
  width: 14px;
  height: 14px;
  pointer-events: none;
  background: url('../../assets/agent-motion/claude-bloom.svg') 0 0 / 84px 14px no-repeat;
}
.lg {
  display: block;
  width: 14px;
  height: 14px;
  transform-origin: 50% 100%;
}
/* 单色品牌标志（黑色图形）用遮罩上色，深浅主题都看得清；彩色标志用原图。 */
.amk.mono .lg {
  background: var(--ink);
  -webkit-mask: var(--src) center / contain no-repeat;
  mask: var(--src) center / contain no-repeat;
}
/* 读屏替身：状态文字不靠颜色和动作。 */
.sr {
  position: absolute;
  width: 1px;
  height: 1px;
  overflow: hidden;
  clip: rect(0 0 0 0);
  white-space: nowrap;
}

/* 工作中：logo 在动。六种动作，登记表按 logo 形状给每家指配一种。幅度：位移 ≤2px、摆角 ≤8°、缩放 0.88–1.06；周期 0.9–2.4s。只动 transform（bloom 例外：逐帧换雪碧图，见下）。 */
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='hop'] .lg {
  animation: km-hop calc(1.2s * var(--k)) calc(var(--f) * -1.2s * var(--k)) infinite;
}
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='spin'] .lg {
  transform-origin: 50% 50%;
  animation: km-spin calc(2.4s * var(--k)) linear calc(var(--f) * -2.4s * var(--k)) infinite;
}
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='sway'] .lg {
  animation: km-sway calc(1.6s * var(--k)) ease-in-out calc(var(--f) * -1.6s * var(--k)) infinite;
}
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='waddle'] .lg {
  animation: km-waddle calc(0.9s * var(--k)) linear calc(var(--f) * -0.9s * var(--k)) infinite;
}
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='twinkle'] .lg {
  transform-origin: 50% 50%;
  animation: km-twinkle calc(1.6s * var(--k)) ease-in-out calc(var(--f) * -1.6s * var(--k)) infinite;
}
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='bloom'] .lg { visibility: hidden; }
/* 绽放收起：Claude 在 working / background 下，用逐帧星形雪碧图（6 帧 · ✢ ✳ ✶ ✻ ✽，每帧 14×14）盖住原图标；其余状态不渲染，仍是原图标。
   每帧 120ms，来回 10 帧共 1.2s（后台 --k:2 减半）；起点按 --f 错开，进入时先停在「·」。 */
.amk:is([data-status='working'], [data-status='background']):not([data-handoff])[data-mo='bloom'] .bl {
  display: block;
  animation: km-bloom calc(1.2s * var(--k)) steps(1, end) calc(var(--f) * 1.2s * var(--k)) infinite;
}
@keyframes km-hop {
  0%, 100% { transform: translateY(0) scaleY(1); }
  12% { transform: translateY(0) scaleY(0.9); }
  42% { transform: translateY(calc(var(--amp) * -1)) scaleY(1.04); }
  70% { transform: translateY(0) scaleY(1); }
  80% { transform: translateY(0) scaleY(0.94); }
}
@keyframes km-spin { to { transform: rotate(360deg); } }
@keyframes km-sway { 0%, 100% { transform: rotate(calc(var(--rot) * -1)); } 50% { transform: rotate(var(--rot)); } }
@keyframes km-waddle {
  0%, 100% { transform: rotate(calc(var(--rot) * -0.75)) translateY(0); }
  25% { transform: rotate(0) translateY(calc(var(--amp) * -0.5)); }
  50% { transform: rotate(calc(var(--rot) * 0.75)) translateY(0); }
  75% { transform: rotate(0) translateY(calc(var(--amp) * -0.5)); }
}
@keyframes km-twinkle { 0%, 100% { transform: scale(0.88) rotate(0); } 50% { transform: scale(1.06) rotate(20deg); } }
/* 逐帧：每 10% 换一格雪碧图，· ✢ ✳ ✶ ✻ ✽ ✻ ✶ ✳ ✢ 来回。 */
@keyframes km-bloom {
  0%, 100% { background-position: 0 0; }
  10% { background-position: -14px 0; }
  20% { background-position: -28px 0; }
  30% { background-position: -42px 0; }
  40% { background-position: -56px 0; }
  50% { background-position: -70px 0; }
  60% { background-position: -56px 0; }
  70% { background-position: -42px 0; }
  80% { background-position: -28px 0; }
  90% { background-position: -14px 0; }
}

/* 正在启动：不动位置，只是慢慢亮起（像在预热）。 */
.amk[data-status='starting'] .lg { animation: km-warm 1.4s ease-in-out infinite; }
@keyframes km-warm { 0%, 100% { opacity: 0.35; } 50% { opacity: 1; } }

/* 本轮已完成：logo 静止，右上依次亮起绿色「z z Z」。三个字母排在图标右上角与图标和名字之间的 7px 空隙里（最右到 20.7px，名字从 21px 起），
   最高处高出图标顶 3.3px，落在行的上内边距与行间隙里。节奏 3.6s：0.0s、0.6s、1.2s 依次亮起，2.7s 起一起淡出。 */
.zz { position: absolute; left: 0; top: 0; width: 0; height: 0; pointer-events: none; }
.zz i {
  position: absolute;
  font-style: normal;
  font-family: Arial, Helvetica, sans-serif;
  font-weight: 800;
  line-height: 1;
  color: var(--teal-ink);
  text-shadow: 0 0 1px var(--zz-halo, var(--paper-2)), 0 0 1px var(--zz-halo, var(--paper-2)), 0 0 2px var(--zz-halo, var(--paper-2));
  opacity: 0;
}
.zz i:nth-child(1) { left: 12px; top: 5px; font-size: 7.5px; animation: km-zz1 3.6s ease-out infinite; }
.zz i:nth-child(2) { left: 14.5px; top: 0; font-size: 8.5px; animation: km-zz2 3.6s ease-out infinite; }
.zz i:nth-child(3) { left: 16px; top: -5px; font-size: 9.5px; animation: km-zz3 3.6s ease-out infinite; }
@keyframes km-zz1 { 0% { opacity: 0; transform: translateY(1px); } 8%, 75% { opacity: 1; transform: translateY(0); } 88%, 100% { opacity: 0; transform: translateY(0); } }
@keyframes km-zz2 { 0%, 17% { opacity: 0; transform: translateY(1px); } 25%, 75% { opacity: 1; transform: translateY(0); } 88%, 100% { opacity: 0; transform: translateY(0); } }
@keyframes km-zz3 { 0%, 33% { opacity: 0; transform: translateY(1px); } 42%, 75% { opacity: 1; transform: translateY(0); } 88%, 100% { opacity: 0; transform: translateY(0); } }

/* 答完了、还在等东西：右下角一枚角标。11px 图标垫 13px 圆底，圆底与行底同色（--zz-halo 随悬停、选中换），把标志切开一圈。
   绝对定位：右缘 20.5px（名字与「主」标签从 21px 起），下缘 19.5px（落在行的下内边距里），不占行宽、不改行高。 */
.al { position: absolute; left: 7.5px; top: 6.5px; width: 13px; height: 13px; border-radius: 50%; background: var(--zz-halo, var(--paper-2)); }
.al-i { position: absolute; left: 1px; top: 1px; width: 11px; height: 11px; }

/* 等你回答 / 待批准：只在图标上每 2.6 秒「敲门」一下，不加描边、底色或外环——
   侧栏行尾的「等你」小标已经说明了状态，图标自己保持原样。 */
.amk[data-status='waiting']:not([data-handoff]) .lg { transform-origin: 50% 50%; animation: km-knock 2.6s ease-in-out infinite; }
@keyframes km-knock {
  0%, 22%, 100% { transform: rotate(0); }
  4% { transform: rotate(-12deg); }
  8% { transform: rotate(12deg); }
  12% { transform: rotate(-9deg); }
  16% { transform: rotate(6deg); }
}

/* 出错 / 停下了：朱红光圈，静止。 */
.amk:is([data-status='failed'], [data-status='stopped']) { background: var(--verm-wash); box-shadow: 0 0 0 1.5px var(--verm-ink); }

/* 机器离线 / 已结束：logo 变灰，静止。离线浅一点（还会回来），已结束更淡。 */
.amk[data-status='offline'] .lg { filter: grayscale(1); opacity: 0.6; }
.amk[data-status='ended'] .lg { filter: grayscale(1); opacity: 0.4; }
.amk.mono:is([data-status='offline'], [data-status='ended']) .lg { filter: none; background: var(--ink-faint); }

/* 减少动态效果：所有循环与一次性动画全停，换成单看就分得清的静态姿态。
   工作中：定格在「前倾离地」（上抬 1.5px、前倾 −12°）；后台在跑：只前倾 −6°；启动中：端正、半透明；已完成：端正 + 三个字母静止全显；等你：图标端正、停止敲门；出错：红圈静止。 */
@media (prefers-reduced-motion: reduce) {
  .amk .lg, .zz i, .amk .bl { animation: none !important; }
  .amk .bl { background-position: -56px 0; }
  .amk[data-status='working'] .lg { transform: translateY(-1.5px) rotate(-12deg) !important; }
  .amk[data-status='background'] .lg { transform: rotate(-6deg) !important; }
  .amk[data-status='starting'] .lg { opacity: 0.5; }
  .zz i { opacity: 1; transform: none; }
}
</style>
