<script setup lang="ts">
// 输入框上方的子任务条（KS 设计 v1，取代 D6 的 I1–I3）：条只在「现在有在跑的子任务」时出现，最后一个结束条立即消失；回看页没有条。
// 子任务的记录在正文派出它的位置（ChatSubtaskLine，在跑时也在），已结束的从那里回看，点开是同一个弹窗。
// 只有 1 个子任务：条就是它本身，点了直接打开它的弹窗；2 个起：点了向上展开列表，列表里每行一个子任务，点一行开它的弹窗。
// 列表浮在正文之上（不挤正文、不盖输入框）、自己滚动；按状态分组（v2），已完成 / 已关闭默认收起（v3），见下。
// 现状文字与弹窗头部同一份（useSubtaskText，经 ChatSubtaskLine）。
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages, type ChatMessageKey } from '../../i18n/chat'
import { formatDateTime } from '../../util/datetime'
import { pushLayer } from '../../util/layerStack'
import ChatSubtaskLine from './ChatSubtaskLine.vue'
import { useSubtaskText } from './subtaskText'
import type { ActionEntry, ChatEntry } from './chatTypes'
import { useChatClock } from './chatClock'

const props = defineProps<{ entries: ChatEntry[]; /** 回看已结束的对话：不画条。 */ record?: boolean }>()
const emit = defineEmits<{ open: [id: string, event: MouseEvent] }>()
const clock = useChatClock()
const words = computed(() => chatMessages[locale.value])
const w = (k: ChatMessageKey, p: Record<string, string | number> = {}) => interpolate(words.value[k], p)

const subs = computed(() => props.entries.filter((e): e is ActionEntry => e.kind === 'action' && !!e.subtask))
const isRunning = (a: ActionEntry) => a.subtask!.state === 'running'
const running = computed(() => subs.value.filter(isRunning))
// 「这一批」：最近一轮派出的，加上更早轮次里还在跑的（后台子任务可以比派出它的那一轮活得久）。收起态只数这一批。
const lastTurn = computed(() => subs.value.reduce<number | null>((t, a) => (t === null || a.turn > t ? a.turn : t), null))
const batch = computed(() => subs.value.filter((a) => a.turn === lastTurn.value || isRunning(a)))
const batchEnded = computed(() => batch.value.filter((a) => !isRunning(a)).length)
const active = computed(() => !props.record && running.value.length > 0)
const single = computed(() => (subs.value.length === 1 ? subs.value[0]! : null))
const one = useSubtaskText(() => single.value ?? subs.value[0]!, clock)

const label = computed(() => {
  if (single.value) return single.value.subtask!.title
  return running.value.length === 1 ? w('subtaskBarRunningOne') : w('subtaskBarRunning', { n: running.value.length })
})
// 「· N 个已结束」是二级信息：同一行、淡色。
const minorPart = computed(() => (!single.value && batchEnded.value ? w('subtaskBarEndedPart', { n: batchEnded.value }) : ''))
const fullLabel = computed(() => (minorPart.value ? `${label.value} · ${minorPart.value}` : label.value))
// 读屏只在个数变了时播报（不播报走动的用时）。
const announce = computed(() => (single.value ? `${single.value.subtask!.title} · ${one.stateText.value}` : fullLabel.value))

// ── 分组（v2，用户 11-17）：按状态分三组，顺序固定「正在进行 → 已完成 → 已关闭」；空组不画，只剩一组时不画组头。
// 认不出的状态与「已停止」「没成功」同归「已关闭」（与 S7 一致：不当成完成）。组内按派出先后（seq）。
// 正在进行是主信息：原行样式；已完成、已关闭是二级信息：紧凑行、淡色、不写步数与用量（已完成也不写「已完成」三个字）。
// 换组不让人点错：指针在列表上、或焦点在列表里时，列表的组成（哪些行、各在哪组）冻结，行内的现状照常走；
// 指针离开且焦点不在列表里（从列表打开的弹窗里也算在）时一次性换组。整张列表是一个按编号排的扁平列表，换组时行元素被移动而不是重建，焦点跟着那一行走。
type GroupKey = 'running' | 'done' | 'closed'
const groupOf = (a: ActionEntry): GroupKey => (a.subtask!.state === 'running' ? 'running' : a.subtask!.state === 'done' ? 'done' : 'closed')
const ORDER: GroupKey[] = ['running', 'done', 'closed']
const hovering = ref(false)
const focusInside = ref(false)
const frozen = computed(() => hovering.value || focusInside.value)
const placement = ref<{ id: string; group: GroupKey }[]>([])
function place() {
  placement.value = ORDER.flatMap((g) => subs.value.filter((a) => groupOf(a) === g).sort((a, b) => a.seq - b.seq).map((a) => ({ id: a.id, group: g })))
}
watch([() => subs.value.map((a) => `${a.id}:${groupOf(a)}`).join(','), frozen], () => !frozen.value && place(), { immediate: true })
const byId = computed(() => new Map(subs.value.map((a) => [a.id, a])))
const timeOf = (at: number) => {
  const same = new Date(at).toDateString() === new Date(clock()).toDateString()
  return formatDateTime(at, same ? { year: undefined, month: undefined, day: undefined } : { year: undefined })
}
// ── 二级组（v3 默认收起；v4 改为普通折叠，用户 11-17）：已完成、已关闭默认只露组头（组名 + 个数 + 箭头），
// 组头在上、子项在组头下方，点组头向下展开 / 收起；正在进行整组列出、不画组头。只有一组时不画组头、直接列出。
// 列表收起后展开状态不记住。
type SecKey = Exclude<GroupKey, 'running'>
const opened = ref<Partial<Record<SecKey, boolean>>>({})
type Row = { key: string; group: GroupKey; action: ActionEntry; when: string }
type Group = { group: SecKey; n: number; head: boolean; open: boolean; sep: boolean; rows: Row[] }
const rows = computed<Row[]>(() =>
  placement.value.flatMap((p) => {
    const a = byId.value.get(p.id)
    // 更早轮次派出的：行内补一个淡色的派出时间（轮次只作次要字样，不做组头）。
    return a ? [{ key: a.id, group: p.group, action: a, when: a.turn === lastTurn.value ? '' : timeOf(a.subtask!.startedAt) }] : []
  }),
)
const runRows = computed(() => rows.value.filter((r) => r.group === 'running'))
const groups = computed<Group[]>(() => {
  const sec = (['done', 'closed'] as SecKey[]).filter((g) => rows.value.some((r) => r.group === g))
  const head = sec.length + (runRows.value.length ? 1 : 0) > 1
  return sec.map((g, i) => {
    const open = !head || !!opened.value[g]
    // 分隔线：正在进行与第一组之间；两组之间只在上一组展开时画（两个收起的组头紧挨着时不画）。
    const sep = i === 0 ? runRows.value.length > 0 : !head || !!opened.value[sec[i - 1]!]
    return { group: g, n: rows.value.filter((r) => r.group === g).length, head, open, sep, rows: rows.value.filter((r) => r.group === g) }
  })
})
const GROUP_KEY: Record<SecKey, ChatMessageKey> = { done: 'subtaskGroupDone', closed: 'subtaskGroupClosed' }

// 二级组沉底（v5）：列表高度只等于当前内容，不预留空白；已完成、已关闭的组头始终在列表最底部。
// 展开仍是向下（子项在组头下方）；列表贴着条向上长，所以被点的组头会随列表上移。
// 超过高度上限时在列表里自滚：尽量让组头和它的子项都可见，组头不移出可视区。
const expanded = ref(false)
const listEl = ref<HTMLElement | null>(null)
async function toggleGroup(g: SecKey, e: MouseEvent) {
  const head = e.currentTarget as HTMLElement
  const opening = !opened.value[g]
  opened.value = { ...opened.value, [g]: opening }
  await nextTick()
  const el = listEl.value
  if (!el) return
  const view = el.getBoundingClientRect()
  const top = view.top + 6
  const bottom = view.bottom - 6
  if (opening) {
    const over = (head.nextElementSibling as HTMLElement).getBoundingClientRect().bottom - bottom
    if (over > 0) el.scrollTop += Math.min(over, Math.max(0, head.getBoundingClientRect().top - top))
  }
  const h = head.getBoundingClientRect()
  if (h.top < top) el.scrollTop -= top - h.top
  else if (h.bottom > bottom) el.scrollTop += h.bottom - bottom
}
function onFocusOut(e: FocusEvent) {
  const to = e.relatedTarget as Element | null
  // 焦点进了从列表打开的弹窗也算还在：弹窗开着时不换组，关上后焦点能回到原来那一行（那一行可能在收起的组里）。
  focusInside.value = !!to && ((e.currentTarget as HTMLElement).contains(to) || !!to.closest('[aria-modal="true"]'))
}

// ── 展开 / 收起 ──
const root = ref<HTMLElement | null>(null)
const toggle = ref<HTMLButtonElement | null>(null)
const panelId = `stb-panel-${Math.random().toString(36).slice(2, 8)}`
function onBar(e: MouseEvent) {
  if (single.value) return emit('open', single.value.id, e)
  if (expanded.value) close()
  else expanded.value = true
}
function close(focusBar = false) {
  expanded.value = false
  // 列表卸下时 pointerleave / focusout 不一定来：在这里解冻，下次打开是最新的分组。
  hovering.value = false
  focusInside.value = false
  opened.value = {}
  if (focusBar) toggle.value?.focus()
}
function onKey(e: KeyboardEvent) {
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
  const rows = [...(root.value?.querySelectorAll<HTMLButtonElement>('.stb-list [data-testid="chat-subtask-line"], .stb-list .stb-gbtn') ?? [])].filter((b) => !b.closest('[inert]'))
  if (!rows.length) return
  e.preventDefault()
  const i = rows.indexOf(document.activeElement as HTMLButtonElement)
  const next = e.key === 'ArrowDown' ? (i + 1) % rows.length : i <= 0 ? rows.length - 1 : i - 1
  rows[next]!.focus()
}
// 点在条与列表以外就收起、焦点不在条里时按 Esc 也收起：交给 util/layerStack（浮层统一的「点外面 / Esc」出口），不自己挂 document 监听。
// 点在子任务弹窗里不算「外面」；有弹窗开着时 Esc 让给弹窗（弹窗自己收，列表还在）。
let releaseLayer: (() => void) | null = null
const modalEl = () => document.querySelector<HTMLElement>('[aria-modal="true"]')
watch(expanded, (on) => {
  releaseLayer?.()
  releaseLayer = on
    ? pushLayer({
        inside: () => [root.value, modalEl()],
        close: () => {
          if (modalEl()) return
          close(!!root.value?.contains(document.activeElement)) // 焦点在条里时 Esc 把焦点送回条
        },
      })
    : null
})
onBeforeUnmount(() => releaseLayer?.())
// 子任务没了（换了对话）、条不在了（最后一个在跑的结束）就收起。
watch(() => !active.value || subs.value.length < 2, (v) => v && close())
</script>

<template>
  <div v-if="active" ref="root" class="stb-wrap" data-state="running" @keydown="onKey">
    <Transition name="stb-pop">
      <div v-if="expanded" :id="panelId" class="stb-panel" role="region" :aria-label="w('subtaskListLabel')" data-testid="chat-subtask-list">
        <ul
          ref="listEl"
          class="stb-list"
          @pointerenter="hovering = true"
          @pointerleave="hovering = false"
          @focusin="focusInside = true"
          @focusout="onFocusOut"
        >
          <li v-for="r in runRows" :key="r.key" class="stb-row g-running" data-group="running">
            <ChatSubtaskLine :action="r.action" :when="r.when" bare @open="(id, ev) => emit('open', id, ev)" />
          </li>
          <li v-for="g in groups" :key="g.group" :class="['stb-grp', `g-${g.group}`, { 'stb-sep': g.sep }]" data-testid="chat-subtask-group" :data-group="g.group">
            <button v-if="g.head" type="button" class="stb-gbtn" :aria-expanded="g.open" @click="toggleGroup(g.group, $event)">
              <span class="stb-gname">{{ w(GROUP_KEY[g.group], { n: g.n }) }}</span>
              <i class="wb-ico stb-chev stb-chev-v" :class="{ up: g.open }" style="--src: url(/icons/wb/chev-down.svg)" aria-hidden="true"></i>
            </button>
            <ul class="stb-grows" :data-open="g.open" :inert="!g.open || undefined">
              <li v-for="r in g.rows" :key="r.key" :class="['stb-row', `g-${r.group}`]" :data-group="r.group">
                <ChatSubtaskLine :action="r.action" :when="r.when" minor bare @open="(id, ev) => emit('open', id, ev)" />
              </li>
            </ul>
          </li>
        </ul>
      </div>
    </Transition>
    <button
      ref="toggle"
      type="button"
      class="stb"
      data-state="running"
      data-testid="chat-subtask-bar"
      :aria-expanded="single ? undefined : expanded"
      :aria-controls="single ? undefined : panelId"
      :aria-haspopup="single ? 'dialog' : undefined"
      :aria-label="single ? w('subtaskOpenAria', { title: single.subtask!.title }) : `${fullLabel} · ${expanded ? w('subtaskBarCollapse') : w('subtaskBarExpand')}`"
      @click="onBar"
    >
      <i class="stb-dot" :data-state="single ? one.state.value : 'running'" aria-hidden="true"></i>
      <span class="stb-text" data-testid="chat-subtask-bar-text">{{ label }}<span v-if="minorPart" class="stb-minor"> · {{ minorPart }}</span></span>
      <template v-if="single">
        <span class="stb-meta">{{ one.stateText.value }}</span>
        <span v-if="one.elapsed.value" class="stb-meta stb-time">{{ one.elapsed.value }}</span>
      </template>
      <i v-if="single" class="wb-ico stb-chev" style="--src: url(/icons/chat/chev-right.svg)" aria-hidden="true"></i>
      <i v-else class="wb-ico stb-chev stb-chev-v" :class="{ up: !expanded }" style="--src: url(/icons/wb/chev-down.svg)" aria-hidden="true"></i>
    </button>
    <span class="stb-sr" role="status" aria-live="polite">{{ announce }}</span>
  </div>
</template>

<style scoped>
.stb-wrap { position: relative; margin-bottom: 6px; }
.stb {
  box-sizing: border-box; display: flex; align-items: center; gap: 8px; width: 100%; min-width: 0; height: 30px; padding: 0 12px;
  font: inherit; font-size: 12.5px; color: var(--ink-2); text-align: left; cursor: pointer;
  background: var(--paper-2); border: 1px solid var(--line-2); border-radius: 999px;
}
.stb:hover { border-color: var(--line); }
.stb:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.stb-dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--azure); }
.stb-dot[data-state='running'] { animation: stb-breathe 1.6s ease-in-out infinite; }
.stb-dot[data-state='done'] { background: var(--teal, #2a9d8f); }
.stb-dot[data-state='failed'] { background: var(--vermilion); }
.stb-dot[data-state='stopped'] { background: var(--ink-faint); }
@keyframes stb-breathe { 0%, 100% { opacity: 1; } 50% { opacity: .35; } }
@media (prefers-reduced-motion: reduce) { .stb-dot[data-state='running'] { animation: none; } }
.stb-text { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.stb-minor { color: var(--ink-faint); }
.stb-meta { flex: none; font-size: 12px; color: var(--ink-faint); white-space: nowrap; font-variant-numeric: tabular-nums; }
.stb-chev { flex: none; width: 12px; height: 12px; color: var(--ink-faint); }
.stb-chev-v { transition: transform .15s ease; }
.stb-chev-v.up { transform: rotate(180deg); }
.stb-sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; }

/* 展开的列表：浮在条的正上方，宽同输入框这一栏；不改变 chv-foot 的高度，正文不跳。 */
.stb-panel {
  position: absolute; z-index: 20; left: 0; right: 0; bottom: calc(100% + 6px);
  display: flex; flex-direction: column; max-height: min(320px, 45vh);
  background: var(--paper); border: 1px solid var(--line-2); border-radius: 12px;
  box-shadow: 0 8px 28px rgba(0, 0, 0, .12), 0 1px 3px rgba(0, 0, 0, .06);
}
.stb-list { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; padding: 6px; }
.stb-list { list-style: none; margin: 0; }
/* 组头：普通折叠，组头在上、子项在下；收起时箭头朝下，展开后朝上。收起的子项高 0、不可见、不可聚焦（inert）。 */
.stb-grows { list-style: none; margin: 0; padding: 0; }
.stb-grows[data-open='false'] { height: 0; overflow: hidden; visibility: hidden; }
.stb-sep { margin-top: 4px; padding-top: 4px; border-top: 1px solid var(--line-2); }
.stb-gbtn {
  display: flex; align-items: center; gap: 6px; width: 100%; min-height: 28px; padding: 0 8px;
  font: inherit; font-size: 12px; color: var(--ink-faint); text-align: left; cursor: pointer;
  background: none; border: 0; border-radius: 8px;
}
.stb-gbtn:hover { color: var(--ink-2); background: var(--paper-2); }
.stb-gbtn:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.stb-gname { flex: 1 1 auto; font-variant-numeric: tabular-nums; }
.stb-row :deep(.csl) { min-height: 36px; padding: 0 8px; border-radius: 8px; }
.stb-row :deep(.csl:hover) { background: var(--paper-2); }
/* 二级信息：紧凑行、淡色；已完成那组不写「已完成」（组头已经说了，点的颜色也在）。 */
.stb-row:not(.g-running) :deep(.csl) { min-height: 28px; font-size: 12.5px; }
.stb-row:not(.g-running) :deep(.csl-title) { color: var(--ink-2); }
.stb-row.g-done :deep(.csl-state) { display: none; }
.stb-pop-enter-active, .stb-pop-leave-active { transition: opacity .14s ease, transform .14s ease; }
.stb-pop-enter-from, .stb-pop-leave-to { opacity: 0; transform: translateY(4px); }
@media (prefers-reduced-motion: reduce) { .stb-pop-enter-active, .stb-pop-leave-active, .stb-chev-v { transition: none; } }
</style>
