<script setup lang="ts">
// 可复用的弹框进出场壳（S2-8）。
//
// 用法：把弹框面板放进默认插槽，`open` 随开合态变；壳负责遮罩 + 居中 + 动效 + 焦点进出：
//   <DialogMotion :open="x.open" :origin="x.origin" :return-focus="x.trigger" @closed="x.settle()">
//     <div role="dialog" aria-modal="true">…</div>
//   </DialogMotion>
// 调用方在 `closed` 之前要把本组件继续挂着（先 open=false，等 closed 再卸），否则收回动画没机会播。
//
// 弹出：面板从 `origin`（触发它的按钮中心）长出来，遮罩同时淡入；没有 origin（深链等没有按钮的入口）
//   就从屏幕中央轻轻升起。
// 收回：反向收回到 origin / 中央淡出。离场期间遮罩与面板都不接收指针，点齿轮能直接重新打开。
//
// 为什么不用 <Transition> + v-if：离场中途再打开，Vue 会把正在收回的那一份立刻摘掉、再新挂一份重新长，
// 画面上就是「闪两下」，面板里填了一半的表单也跟着丢。这里始终是同一份 DOM，只切 data-state，
// CSS transition 从当前画面位置原路折返，不卡不闪。
//
// 动画只用 transform / opacity（遮罩的淡入淡出也是伪元素的 opacity），不触发布局。
import { nextTick, onBeforeUnmount, onMounted, ref, watch, computed } from 'vue'
import { useReducedMotion } from '../composables/useReducedMotion'
import {
  DIALOG_ENTER_MS,
  DIALOG_LEAVE_MS,
  DIALOG_REDUCED_MS,
  DIALOG_SETTLE_MS,
  type DialogOrigin,
} from '../lib/dialogMotion'

const props = defineProps<{
  open: boolean
  // 触发按钮中心的视口坐标；缺省 = 屏幕中央。
  origin?: DialogOrigin | null
  // 关闭后把焦点还给谁；缺省 = 打开那一刻持有焦点的元素。
  returnFocus?: HTMLElement | null
}>()
const emit = defineEmits<{ closed: [] }>()

const reduced = useReducedMotion()
const root = ref<HTMLElement | null>(null)
const panel = ref<HTMLElement | null>(null)
// 画面上是否处于「打开」姿态。与 props.open 分开：挂载那一帧要先以收起姿态上屏，再翻到打开，才有入场过渡。
const shown = ref(false)

const enterMs = computed(() => (reduced.value ? DIALOG_REDUCED_MS : DIALOG_ENTER_MS))
const leaveMs = computed(() => (reduced.value ? DIALOG_REDUCED_MS : DIALOG_LEAVE_MS))
const styleVars = computed(() => ({
  '--kd-enter': `${enterMs.value}ms`,
  '--kd-leave': `${leaveMs.value}ms`,
}))

let settleTimer: ReturnType<typeof setTimeout> | undefined
let prevFocus: HTMLElement | null = null

function clearSettle() {
  if (settleTimer !== undefined) clearTimeout(settleTimer)
  settleTimer = undefined
}

// 缩放原点 = 触发按钮相对面板左上角的位置。offsetLeft/Top 是布局位置，不受 transform 影响，
// 动画进行中读也是准的（getBoundingClientRect 会读到被缩放后的盒子）。
function placeOrigin() {
  const p = panel.value
  if (!p) return
  const o = props.origin
  p.style.transformOrigin = o ? `${o.x - p.offsetLeft}px ${o.y - p.offsetTop}px` : '50% 50%'
}

// 进入时先记下谁拿着焦点（关闭后好还），再把焦点送进面板。送焦点要等 inert 摘掉之后，所以拆成两步。
function rememberFocus() {
  const a = document.activeElement
  prevFocus = a instanceof HTMLElement && a !== document.body ? a : null
}
function focusIn() {
  const p = panel.value
  if (!p) return
  const target = p.querySelector<HTMLElement>('[role="dialog"], [role="alertdialog"]') ?? p
  if (!target.hasAttribute('tabindex')) target.setAttribute('tabindex', '-1')
  target.focus({ preventScroll: true })
}

function focusBack() {
  const p = panel.value
  const a = document.activeElement
  // 焦点已经被用户挪到别处（比如点了别的控件）就不抢；还在面板里或掉在 body 上才归还。
  const stranded = !a || a === document.body || (p?.contains(a) ?? false)
  if (!stranded) return
  const back = props.returnFocus && props.returnFocus.isConnected ? props.returnFocus : prevFocus
  if (back && back.isConnected) back.focus({ preventScroll: true })
}

async function reveal() {
  clearSettle()
  placeOrigin()
  const wasShown = shown.value
  if (!wasShown) rememberFocus()
  shown.value = true
  if (wasShown) return
  await nextTick()
  if (props.open) focusIn()
}

function hide() {
  clearSettle()
  placeOrigin()
  focusBack()
  shown.value = false
  settleTimer = setTimeout(() => {
    settleTimer = undefined
    // 计时期间又被打开了：这次离场作废，不能卸。
    if (!props.open) emit('closed')
  }, leaveMs.value + DIALOG_SETTLE_MS)
}

onMounted(async () => {
  if (!props.open) return
  placeOrigin()
  // 先让「收起」姿态落成真实样式，再翻到打开——否则浏览器把两次样式合成一次，入场过渡就没了。
  void root.value?.offsetWidth
  await nextTick()
  if (props.open) reveal()
})

watch(
  () => props.open,
  (v) => (v ? reveal() : hide()),
)

onBeforeUnmount(clearSettle)
</script>

<template>
  <div
    ref="root"
    class="kd-mask"
    :class="{ 'kd-has-origin': !!origin }"
    :data-state="shown ? 'open' : 'closed'"
    :data-motion="reduced ? 'reduce' : 'full'"
    :inert="shown ? undefined : true"
    :style="styleVars"
  >
    <div ref="panel" class="kd-panel">
      <slot />
    </div>
  </div>
</template>

<style scoped>
/* 遮罩底色放在伪元素上做 opacity 淡入淡出：整块遮罩若自己透明，面板会被它连带淡一遍（双重透明）。 */
.kd-mask {
  position: fixed;
  inset: 0;
  z-index: var(--kd-z, var(--z-dialog));
  display: flex;
  align-items: center;
  justify-content: center;
  pointer-events: none;
}
.kd-mask::before {
  content: '';
  position: absolute;
  inset: 0;
  background: rgba(0, 0, 0, 0.32);
  opacity: 0;
  transition: opacity var(--kd-leave) ease;
}
.kd-mask[data-state='open'] {
  pointer-events: auto;
}
.kd-mask[data-state='open']::before {
  opacity: 1;
  transition-duration: var(--kd-enter);
}

/* 面板：收起 = 缩小 + 透明；打开 = 回到原位。弹出沿用 wb-pop 的回弹曲线，收回走先慢后快的加速曲线。 */
.kd-panel {
  position: relative;
  display: flex;
  max-width: 100%;
  max-height: 100%;
  opacity: 0;
  transform: translateY(10px) scale(0.96);
  transition:
    transform var(--kd-leave) cubic-bezier(0.4, 0, 0.9, 0.5),
    opacity var(--kd-leave) ease-in;
  pointer-events: none;
}
/* 有锚点：从按钮那一点长出来，缩得更多一些才看得出「长出来」；原点已经决定了位移方向，不再额外下沉。 */
.kd-has-origin .kd-panel {
  transform: scale(0.82);
}
.kd-mask[data-state='open'] .kd-panel {
  opacity: 1;
  transform: none;
  transition:
    transform var(--kd-enter) cubic-bezier(0.34, 1.56, 0.64, 1),
    opacity calc(var(--kd-enter) * 0.6) ease-out;
  pointer-events: auto;
}
.kd-panel :deep([role='dialog']:focus),
.kd-panel :deep([role='alertdialog']:focus) {
  outline: none;
}

/* 减少动态效果：不缩放不位移，只淡入淡出。站点全局（kite.css）此时还会把 transition 一律关掉，
   面板因此是直接出现 / 消失；遮罩底色在伪元素上不在那条规则范围内，仍有一小段淡入淡出。 */
.kd-mask[data-motion='reduce'] .kd-panel,
.kd-mask[data-motion='reduce'].kd-has-origin .kd-panel {
  transform: none;
  transition: opacity var(--kd-leave) linear;
}
.kd-mask[data-motion='reduce'][data-state='open'] .kd-panel {
  transition: opacity var(--kd-enter) linear;
}
</style>
