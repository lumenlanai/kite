<script setup lang="ts">
// 思考深度滑块：新建会话弹框与对话中途换深度共用这一个组件（不留第二套）。
// 只画这台电脑上这个智能体报上来的档位，往右越来越深；新建时最左一枚是「默认」= 不指定深度（withDefault），
// 对话中途换深度没有「默认」（要换就换成一个具体的档位）。取值原样交回，档名走 util/modelLabel 的 effortLevelName（与「模型 · 深度」标签同一份），表外取值用原名，不编造。
// 交互：拖动吸附到档位、点圆点、←/↓ 低一档、→/↑ 高一档、Home 最低、End 最高；屏读读出「思考深度：高，共 4 档」。
// 标题行写当前档名：档位越高颜色越强，最高一档用渐变加星点闪光（减少动效时只留静态渐变）。
// update:modelValue 随拖动即时更新；commit 只在「定下来」时发一次（松手、点圆点、键盘停手或回车、失焦），
// 对话中途换深度只听 commit，免得拖过的每一档都发一次切换。
// 没有档位清单就不画轨道，只留一行说明（屏读仍读到「不能选」）。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { effortLevelName, sortEffortChoices } from '../util/modelLabel'
import { t } from '../i18n'

const props = withDefaults(defineProps<{
  /** 这台电脑上这个智能体报上来的档位（原样取值，顺序不限，这里按高低排）。 */
  options: readonly string[]
  /** 当前取值，'' = 默认（不传深度）。 */
  modelValue: string
  /** 智能体自己的默认档（报上来才有）：在对应档位下画一个小点。 */
  defaultValue?: string
  /** 清单还没读回来：先画一条禁用的轨道，不急着说「不能选」。 */
  pending?: boolean
  /** 没有档位清单时代替默认说明的那一行，保证不能选时只有一行字。 */
  note?: string
  /** 最左是否有「默认」一格（新建会话有，对话中途换深度没有）。 */
  withDefault?: boolean
  /** 暂时不能改（例如正在换）：轨道照画、置灰、不接操作。 */
  disabled?: boolean
}>(), { withDefault: true })
const emit = defineEmits<{ 'update:modelValue': [value: string]; commit: [value: string] }>()

const levels = computed(() => sortEffortChoices(props.options))
const stops = computed(() => (props.withDefault ? ['', ...levels.value] : levels.value))
const empty = computed(() => levels.value.length === 0)
const locked = computed(() => empty.value || !!props.disabled)
// 不能选又不在等清单：不画轨道，只留一行字。
const bare = computed(() => empty.value && !props.pending)
const noneText = computed(() => props.note || t('newSession.effort.none'))
// 本地跟着 modelValue 走，但自己先改：同一拍里连按几下（父组件还没回写）也一格一格走。
const local = ref(props.modelValue)
watch(() => props.modelValue, (v) => { local.value = v })
const index = computed(() => {
  const i = stops.value.indexOf(local.value)
  return i < 0 ? 0 : i
})
const labelOf = (value: string) => (value ? effortLevelName(value) : t('newSession.effort.default'))
const currentValue = computed(() => stops.value[index.value] ?? '')
const current = computed(() => labelOf(currentValue.value))
const valueText = computed(() =>
  currentValue.value
    ? t('newSession.effort.valueText', { value: current.value, n: levels.value.length })
    : t('newSession.effort.valueTextDefault', { n: levels.value.length }),
)
// 强度 0..1：只在具体档位之间算（「默认」不算一档，画成中性色）。
const strength = computed(() => {
  const i = levels.value.indexOf(currentValue.value)
  if (i < 0) return -1
  return levels.value.length < 2 ? 1 : i / (levels.value.length - 1)
})
const peak = computed(() => levels.value.length >= 2 && currentValue.value !== '' && currentValue.value === levels.value[levels.value.length - 1])
// 格子等宽，点落在格子中心。
const at = (i: number) => `${((i + 0.5) / stops.value.length) * 100}%`
const thumbLeft = computed(() => at(index.value))
const defaultIndex = computed(() => {
  const i = props.defaultValue ? levels.value.indexOf(props.defaultValue) : -1
  return i < 0 ? -1 : i + (props.withDefault ? 1 : 0)
})
// 最高档的星点：位置固定（同一档每次画出来都一样），只在填充段里闪。
const SPARKS = [
  { x: 8, y: 30, d: 0 }, { x: 17, y: 68, d: 0.9 }, { x: 26, y: 40, d: 0.4 }, { x: 35, y: 72, d: 1.6 },
  { x: 44, y: 28, d: 1.1 }, { x: 53, y: 60, d: 0.2 }, { x: 62, y: 36, d: 1.9 }, { x: 71, y: 70, d: 0.7 },
  { x: 80, y: 42, d: 1.4 }, { x: 89, y: 64, d: 0.5 },
]

const track = ref<HTMLElement | null>(null)
const dragging = ref(false)
let startValue = ''
let keyTimer: ReturnType<typeof setTimeout> | undefined
let lastCommitted: string | null = null

function pick(i: number) {
  const next = stops.value[Math.max(0, Math.min(stops.value.length - 1, i))] ?? ''
  if (next !== local.value) {
    local.value = next
    emit('update:modelValue', next)
  }
  return next
}
function commit(value: string) {
  clearTimeout(keyTimer)
  keyTimer = undefined
  if (value === lastCommitted) return
  lastCommitted = value
  emit('commit', value)
}
function indexAt(clientX: number): number {
  const rect = track.value?.getBoundingClientRect()
  if (!rect || rect.width <= 0) return index.value
  const ratio = (clientX - rect.left) / rect.width
  return Math.max(0, Math.min(stops.value.length - 1, Math.floor(ratio * stops.value.length)))
}
let dragValue = ''
function onPointerDown(ev: PointerEvent) {
  if (locked.value || ev.button !== 0) return // 右键 / 中键不动滑块
  // 键盘那串改动还没定下来就动手拖：先把它定下来，免得被这一拖吞掉。
  if (keyTimer !== undefined) commit(local.value)
  dragging.value = true
  startValue = local.value
  lastCommitted = startValue
  ;(ev.currentTarget as HTMLElement).setPointerCapture?.(ev.pointerId)
  dragValue = pick(indexAt(ev.clientX))
}
function onPointerMove(ev: PointerEvent) {
  if (dragging.value) dragValue = pick(indexAt(ev.clientX))
}
function onPointerUp(ev: PointerEvent) {
  if (!dragging.value) return
  dragging.value = false
  ;(ev.currentTarget as HTMLElement).releasePointerCapture?.(ev.pointerId)
  if (dragValue !== startValue) commit(dragValue)
}
// 系统打断了这次拖动（来电、手势接管等）：不算用户定下的值，退回按下之前，也不提交。
function onPointerCancel(ev: PointerEvent) {
  if (!dragging.value) return
  dragging.value = false
  ;(ev.currentTarget as HTMLElement).releasePointerCapture?.(ev.pointerId)
  const back = stops.value.indexOf(startValue)
  if (back >= 0) pick(back)
}
function onKeydown(ev: KeyboardEvent) {
  if (locked.value) return
  if (ev.key === 'Enter') {
    if (keyTimer !== undefined) commit(local.value)
    return
  }
  // 这一串按键开始之前的值：只按一下也要能 commit，所以得在改值之前记下来。
  const before = local.value
  const step = ev.key === 'ArrowLeft' || ev.key === 'ArrowDown' ? -1 : ev.key === 'ArrowRight' || ev.key === 'ArrowUp' ? 1 : 0
  let next: string
  if (step) next = pick(index.value + step)
  else if (ev.key === 'Home') next = pick(0)
  else if (ev.key === 'End') next = pick(stops.value.length - 1)
  else return
  ev.preventDefault()
  if (keyTimer === undefined) lastCommitted = before
  clearTimeout(keyTimer)
  // 连按几下才停：停手 600ms 才算定下来，中途经过的档位不发 commit。
  keyTimer = setTimeout(() => commit(next), 600)
}
function onBlur() {
  if (keyTimer !== undefined) commit(local.value)
}
onBeforeUnmount(() => {
  if (keyTimer !== undefined) commit(local.value)
})
</script>

<template>
  <div
    class="es"
    :class="{ 'es-off': locked, 'es-bare': bare, dragging, 'es-peak': peak, 'es-neutral': strength < 0 }"
    :style="{ '--es-mix': `${Math.round(45 + 55 * Math.max(0, strength))}%`, '--es-mix-ink': `${Math.round(55 + 45 * Math.max(0, strength))}%` }"
    data-testid="effort-slider"
  >
    <div v-if="!empty" class="es-head" aria-hidden="true">
      <span class="es-label">{{ t('newSession.effort.label') }}</span>
      <span class="es-level" data-testid="effort-current" :data-peak="peak || undefined">{{ current }}</span>
    </div>
    <div
      ref="track"
      class="es-track"
      role="slider"
      :tabindex="locked ? -1 : 0"
      :aria-label="t('newSession.effort.label')"
      aria-orientation="horizontal"
      :aria-disabled="locked || undefined"
      :aria-valuemin="0"
      :aria-valuemax="empty ? 0 : stops.length - 1"
      :aria-valuenow="empty ? 0 : index"
      :aria-valuetext="empty ? (pending ? undefined : noneText) : valueText"
      data-testid="effort-slider-track"
      @pointerdown="onPointerDown"
      @pointermove="onPointerMove"
      @pointerup="onPointerUp"
      @pointercancel="onPointerCancel"
      @keydown="onKeydown"
      @blur="onBlur"
    >
      <span class="es-rail" aria-hidden="true"></span>
      <template v-if="!empty">
        <span class="es-fill" :style="{ width: `calc(${thumbLeft} + 11px)` }" aria-hidden="true">
          <template v-if="peak">
            <span v-for="(s, k) in SPARKS" :key="k" class="es-spark" :style="{ left: `${s.x}%`, top: `${s.y}%`, animationDelay: `${s.d}s` }"></span>
          </template>
        </span>
        <span
          v-for="(stop, i) in stops"
          :key="stop || 'default'"
          class="es-dot"
          :class="{ passed: i < index, first: withDefault && i === 0 }"
          :style="{ left: at(i) }"
          :data-stop="stop"
          data-testid="effort-dot"
          aria-hidden="true"
        ></span>
        <span
          v-if="defaultIndex >= 0"
          class="es-default-mark"
          :style="{ left: at(defaultIndex) }"
          :title="t('newSession.effort.defaultDot', { value: labelOf(stops[defaultIndex] ?? '') })"
          data-testid="effort-default-mark"
          aria-hidden="true"
        ></span>
        <span class="es-thumb" :style="{ left: thumbLeft }" aria-hidden="true"></span>
      </template>
    </div>
    <p v-if="empty && !pending" class="es-note" data-testid="effort-slider-none">{{ noneText }}</p>
  </div>
</template>

<style scoped>
.es {
  position: relative; display: grid; gap: 8px; min-width: 0;
  --es-h: 22px;
  /* 最高档渐变的另一端（只在这个组件里用）：浅色用够深的紫（白底上 ≥ 4.5:1），暗色提亮。 */
  --es-violet: #6D4AEB;
  --es-fill: color-mix(in srgb, var(--azure) var(--es-mix, 100%), var(--azure-soft));
  /* 站点的 azure-ink 在白底上只有 4.4:1，档名是正文字号，这里略掺深一点到 4.5:1 以上。 */
  --es-azure-text: color-mix(in srgb, var(--azure-ink) 88%, var(--ink));
  --es-ink: color-mix(in srgb, var(--es-azure-text) var(--es-mix-ink, 100%), var(--ink-2));
}
:global(:root[data-theme='dark'] .es) { --es-violet: #9C8AFF; }
@media (prefers-color-scheme: dark) {
  :global(:root:not([data-theme='light']) .es) { --es-violet: #9C8AFF; }
}
.es.es-neutral { --es-fill: var(--ink-faint); --es-ink: var(--ink-2); }
.es-head { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; min-width: 0; }
.es-label { font-size: 12px; color: var(--ink-faint); }
.es-level { min-width: 0; font-size: 14px; font-weight: 650; color: var(--es-ink); overflow-wrap: anywhere; transition: color 160ms ease-out; }
.es.es-peak .es-level {
  background: linear-gradient(90deg, var(--es-azure-text), var(--es-violet));
  -webkit-background-clip: text; background-clip: text; color: transparent;
}
.es-track {
  position: relative; height: var(--es-h);
  cursor: pointer; touch-action: none; outline: none; border-radius: 999px;
}
.es.es-off .es-track { cursor: not-allowed; opacity: 0.55; }
/* 不能选时不画一条空轨道：只留给屏读（仍是 aria-disabled 的滑块），界面上只有下面那一行字。 */
.es.es-bare .es-track { position: absolute; width: 1px; height: 1px; margin: -1px; overflow: hidden; clip: rect(0 0 0 0); opacity: 0; pointer-events: none; }
.es-track:focus-visible { outline: 2px solid var(--azure-ghost); outline-offset: 3px; }
.es-rail { position: absolute; inset: 0; border-radius: 999px; background: var(--paper-3); box-shadow: inset 0 0 0 1px var(--line-2); }
.es-fill {
  position: absolute; left: 0; top: 0; bottom: 0; max-width: 100%; overflow: hidden;
  border-radius: 999px; background: var(--es-fill);
  transition: width 140ms ease-out, background-color 160ms ease-out;
}
.es.es-peak .es-fill { background: linear-gradient(90deg, var(--azure) 0%, color-mix(in srgb, var(--azure), var(--es-violet)) 55%, var(--es-violet) 100%); }
.es-spark {
  position: absolute; width: 3px; height: 3px; border-radius: 50%;
  background: var(--on-accent); box-shadow: 0 0 4px 1px rgba(255, 255, 255, 0.75);
  transform: translate(-50%, -50%); opacity: 0.25;
  animation: es-twinkle 2.2s ease-in-out infinite;
}
@keyframes es-twinkle {
  0%, 100% { opacity: 0.15; transform: translate(-50%, -50%) scale(0.6); }
  50% { opacity: 1; transform: translate(-50%, -50%) scale(1.15); }
}
.es-dot {
  position: absolute; top: 50%; width: 5px; height: 5px; border-radius: 50%;
  background: var(--ink-faint); opacity: 0.55; transform: translate(-50%, -50%);
}
.es-dot.passed { background: var(--on-accent); opacity: 0.8; }
.es-dot.first:not(.passed) { background: transparent; box-shadow: inset 0 0 0 1px var(--ink-faint); }
.es-default-mark {
  position: absolute; top: calc(100% + 3px); width: 4px; height: 4px; border-radius: 50%;
  background: var(--ink-faint); transform: translateX(-50%);
}
.es-thumb {
  position: absolute; top: 50%; width: 22px; height: 22px; border-radius: 50%;
  background: var(--on-accent); border: 1px solid var(--line);
  box-shadow: 0 1px 4px rgba(var(--mask-rgb, 24, 34, 46), 0.22);
  transform: translate(-50%, -50%); box-sizing: border-box;
  transition: left 140ms ease-out;
}
.es.dragging .es-thumb, .es.dragging .es-fill { transition: none; }
.es-note { margin: 0; color: var(--ink-faint); font-size: 12px; line-height: 1.5; }
@media (prefers-reduced-motion: reduce) {
  .es-thumb, .es-fill, .es-level { transition: none; }
  /* 减少动效：不闪，只留静态渐变。 */
  .es-spark { display: none; }
}
</style>
