// 输入框里「@ 提到电脑」的行为：什么时候弹、谁高亮、怎么插、怎么删、组字期间怎么办。
// 对话页输入框（ChatComposer）与新建页输入框（NewWorkComposer）共用这一份——两处的弹层、规则与文案必须一致，
// 所以行为只在这里写一次；规则本身（触发、过滤、插入、占位）在 mentionText.ts，弹层的画法在 MentionPopover.vue。
// 组字期间一律不弹、不改，定字后一次算清。
import { computed, nextTick, ref, watch, type Ref } from 'vue'
import {
  deleteMentionBefore,
  filterMachines,
  findTrigger,
  insertMention,
  mentionOptionId,
  mentionSegments,
  shiftRefs,
  validRefs,
  type MentionMachine,
  type MentionRef,
  type MentionTrigger,
} from '../components/chat/mention/mentionText'

export interface MentionInputOptions {
  /** 输入框本体。 */
  input: Ref<HTMLTextAreaElement | null>
  /** 当前正文 / 当前记着的提到（都由上层持有，这里只读）。 */
  text: () => string
  mentions: () => MentionRef[] | undefined
  /** 能提到的电脑（含离线的，离线的只显示）。 */
  machines: () => MentionMachine[] | undefined
  /** 上层不让弹（输入框被禁用、这一种发送不支持提到）。 */
  off: () => boolean
  setText: (v: string) => void
  setMentions: (v: MentionRef[]) => void
  /** 正文变了之后让输入框重新量高；固定高度的输入框不传。 */
  autogrow?: () => void
}

export function useMentionInput(o: MentionInputOptions) {
  const composing = ref(false)
  const mirror = ref<HTMLElement | null>(null)
  const refs = computed(() => validRefs(o.text(), o.mentions() ?? []))
  // 每次正文变化都按编辑区平移引用（按位置记，不按名字回找）；被编辑区碰到的那一处整段作废。
  const model = computed({
    get: () => o.text(),
    set: (v: string) => {
      const next = shiftRefs(o.text(), v, refs.value)
      if (next.length || (o.mentions()?.length ?? 0)) o.setMentions(next)
      o.setText(v)
    },
  })
  const segments = computed(() => mentionSegments(o.text(), refs.value))
  // 有提到、且不在组字：输入框的字交给底下那层高亮来画，输入框只出光标与选区。
  const mirrored = computed(() => refs.value.length > 0 && !composing.value)

  const trig = ref<MentionTrigger | null>(null)
  // 按过 Esc 的那一个 @（按位置记）：光标还在它后面时不再弹，离开再回来才弹。
  const dismissedAt = ref(-1)
  // 高亮的那一台按机器编号记，不按下标记：机群快照在菜单开着时更新，列表变短、重排、高亮的那台下线，下标都会对不上。
  const activeId = ref('')
  const machineList = computed(() => o.machines() ?? [])
  const groups = computed(() => (trig.value ? filterMachines(machineList.value, trig.value.query) : { online: [], offline: [], noneOnline: false }))
  // 能用键盘走到、能插入的只有在线的；离线的只显示。
  const flat = computed(() => groups.value.online)
  // 高亮的那台已经不在了（或还没选过）就落到当时的第一项，并把它的编号记成新的高亮：之后按这台跟随，原来那台回来也不跳回去。
  // 列表空了就清掉，不留失效的编号。同步执行，保证界面、aria 与回车读到的始终是同一台。
  watch(
    [flat, activeId],
    ([list, id]) => {
      if (!list.length) activeId.value = ''
      else if (!list.some((x) => x.id === id)) activeId.value = list[0]!.id
    },
    { immediate: true, flush: 'sync' },
  )
  // 高亮项在列表里的位置。
  const active = computed(() => Math.max(0, flat.value.findIndex((x) => x.id === activeId.value)))
  // 写了字却一台都没命中（在线、离线都没有）：弹层自动收起，之后回车照常发送；删字回到能命中时会再弹出来。
  const popOpen = computed(() => {
    const t = trig.value
    if (!t || o.off()) return false
    return !t.query.trim() || groups.value.online.length > 0 || groups.value.offline.length > 0
  })
  const popEmpty = computed<'' | 'fleet' | 'allOffline'>(() => {
    if (!popOpen.value || flat.value.length) return ''
    if (!machineList.value.length) return 'fleet'
    if (groups.value.noneOnline) return 'allOffline'
    return ''
  })

  function caret(): number {
    return o.input.value?.selectionStart ?? o.text().length
  }
  // 插入时替换到选区终点：选中了一段查询词再选电脑，整段 @查询词 都换掉。
  function caretEnd(): number {
    return o.input.value?.selectionEnd ?? o.text().length
  }
  // 刚插入的那一刻光标停的位置：此时按一次退格要把提到连尾随空格一起删掉。
  const insertedCaret = ref(-1)
  function syncScroll() {
    if (mirror.value && o.input.value) mirror.value.scrollTop = o.input.value.scrollTop
  }
  function refresh() {
    if (composing.value) return
    const el = o.input.value
    const t = el ? findTrigger(el.value, caret(), refs.value) : null
    if (t && t.start === dismissedAt.value) {
      trig.value = null
      return
    }
    if (!t) dismissedAt.value = -1
    const moved = t?.query !== trig.value?.query || t?.start !== trig.value?.start
    trig.value = t
    // 先换列表再清：清掉之后由上面的 watch 落到新列表的第一项。
    if (moved) activeId.value = ''
  }
  // 输入发生后等父级把新正文递回来再看光标前有没有 @。
  function onInput() {
    insertedCaret.value = -1
    o.autogrow?.()
    if (!composing.value) void nextTick(refresh)
  }
  function onCompositionEnd() {
    composing.value = false
    onInput()
    void nextTick(syncScroll)
  }
  function pick(m: MentionMachine | undefined) {
    const t = trig.value
    if (!t || !m || !m.online) return
    const r = insertMention(o.text(), t, caretEnd(), m, refs.value)
    insertedCaret.value = r.caret
    o.setMentions(r.refs)
    o.setText(r.text)
    trig.value = null
    void nextTick(() => {
      o.input.value?.setSelectionRange(r.caret, r.caret)
      o.input.value?.focus()
      o.autogrow?.()
    })
  }
  function onHover(i: number) {
    const h = flat.value[i]
    if (h) activeId.value = h.id
  }
  function onPopClose() {
    // Esc / 点外面：这一个 @ 当普通文字。
    if (trig.value) dismissedAt.value = trig.value.start
    trig.value = null
  }
  watch(o.text, (v) => {
    if (v === '') dismissedAt.value = -1 // 按位置记的 Esc 只属于这一条草稿，发出去就清掉
    if (!v) trig.value = null
  })
  // 上层中途不让弹了（换成不支持提到的发送方式）：已经开着的弹层一并收起。
  watch(o.off, (off) => {
    if (off) trig.value = null
  })
  watch(active, () => void nextTick(() => document.getElementById(mentionOptionId(active.value))?.scrollIntoView?.({ block: 'nearest' })))

  /** 输入法组字中所有按键归输入法；Safari 在 compositionend 之后那一下 Enter 的 keyCode 仍是 229。 */
  const imeBusy = (e: KeyboardEvent) => composing.value || e.isComposing || e.keyCode === 229

  /** 弹层与退格整段删除要用的按键。返回 true = 已经处理，上层不要再当发送键处理。 */
  function onKey(e: KeyboardEvent): boolean {
    const busy = imeBusy(e)
    if (popOpen.value && !busy) {
      const n = flat.value.length
      if (e.key === 'ArrowDown' && n) {
        e.preventDefault()
        activeId.value = flat.value[(active.value + 1) % n]!.id
        return true
      }
      if (e.key === 'ArrowUp' && n) {
        e.preventDefault()
        activeId.value = flat.value[(active.value - 1 + n) % n]!.id
        return true
      }
      if ((e.key === 'Enter' || e.key === 'Tab') && !e.shiftKey && n) {
        e.preventDefault()
        pick(flat.value[active.value])
        return true
      }
      // 弹层开着却没有可插入的（空态 / 只命中离线电脑）：Enter 只收起弹层、这个 @ 当普通文字，不发送。
      if (e.key === 'Enter' && !e.shiftKey) {
        e.preventDefault()
        onPopClose()
        return true
      }
      // 没有可补全的：Tab 不补全，也不把焦点带出输入框。
      if (e.key === 'Tab' && !e.shiftKey) {
        e.preventDefault()
        return true
      }
    }
    const el = o.input.value
    if (!o.off() && e.key === 'Backspace' && !busy && el && el.selectionStart === el.selectionEnd) {
      const r = deleteMentionBefore(o.text(), caret(), refs.value, insertedCaret.value === caret())
      if (r) {
        e.preventDefault()
        o.setMentions(r.refs)
        o.setText(r.text)
        void nextTick(() => {
          o.input.value?.setSelectionRange(r.caret, r.caret)
          refresh()
        })
        return true
      }
    }
    return false
  }

  /** 方向键 / Home / End 移动光标之后重新看一眼光标前有没有 @。 */
  function onKeyup(e: KeyboardEvent) {
    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight' || e.key === 'Home' || e.key === 'End') refresh()
  }

  return {
    composing, mirror, refs, model, segments, mirrored,
    trig, groups, flat, active, popOpen, popEmpty,
    refresh, syncScroll, onInput, onCompositionEnd, onHover, onPopClose, onKey, onKeyup, pick, imeBusy,
  }
}
