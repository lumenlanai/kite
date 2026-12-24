<script setup lang="ts">
// 输入框上方的暂存列表：智能体在跑一轮时发的话先存在这里，按发出先后排；这一轮结束从队首送出一条。
// 每条可立即发送（把这一条送进终端排队，不打断这一轮）、编辑、删除；可以挑两条以上合成一条（先看合并后的样子，合完可撤销一步）。
// 停止之后不自动送，由人定；会话结束时没送出的如实标「没送到」，只能复制。多于 3 条时只露前 3 条，其余收成「还有 n 条」。
// 列表的状态全在服务端（stores/staged.ts 只缓存整份），这里只呈现、只发出操作；被拒的原因由 notice 说。
import { computed, ref, watch } from 'vue'
import InlineConfirm from '../ui/InlineConfirm.vue'
import { interpolate, locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { chatStagedMessages } from '../../i18n/chatStaged'
import type { StagedItem, StagedList } from '../../wire/events'
import { formatDateTime } from '../../util/datetime'
import { formatSize, iconFor } from '../../util/attachmentKind'
import { mentionSegments, shiftRefs, toWireText, wireToDisplay, type MentionRef } from './mention/mentionText'
import { baseName } from './chatTypes'
import { shellCommandText } from '../../util/shellCommand'

const props = defineProps<{
  vendor?: string
  list: StagedList
  /** 这个对话能直接运行命令：用户本人排的单行 `!命令` 画成命令样式。 */
  shellReady?: boolean
  /** 本页正在编辑的那一条（别处在编辑只在列表里标出来，本页不开编辑框）。 */
  editingId?: string
  /** 一个改动在路上：按钮先停住，免得连点两次。 */
  busy?: boolean
  /** 被拒的原因，已经是人话。 */
  notice?: string
  /** 合并前取「合并后的样子」；取不到（列表刚被改过）回 null，本组件退回选择态。 */
  loadPreview: (ids: string[]) => Promise<StagedItem | null>
}>()
const emit = defineEmits<{
  insert: [id: string]
  edit: [id: string]
  save: [id: string, text: string]
  cancel: [id: string]
  remove: [id: string]
  removeAll: []
  merge: [ids: string[]]
  resume: []
}>()
const insertHint = computed(() => {
  switch (props.list.sendNowMode) {
    case 'join': return words.value.insertHintJoin
    case 'turn_end': return props.list.sendNowInTurn ? words.value.insertHintInTurn : words.value.insertHintTurnEnd
    default: return words.value.insertHint
  }
})
const words = computed(() => chatStagedMessages[locale.value])
const shellWords = computed(() => chatMessages[locale.value])
const chatMessagesFrom = computed(() => chatMessages[locale.value].fromSession)
const SHOW = 3

const expanded = ref(false)
const picking = ref(false)
const previewing = ref<StagedItem | null>(null)
const picked = ref<string[]>([])
const draft = ref('')
// 编辑框里的「@电脑」：存储形态里的占位在编辑时显示成「@名字」，改字时按位置平移，保存时再写回占位。
const draftRefs = ref<MentionRef[]>([])
let lastDraft = ''
const open = ref<Record<string, boolean>>({})
const copied = ref('')

const items = computed(() => props.list.items)
const mode = computed(() => props.list.mode)
const all = computed(() => expanded.value || picking.value)
const shown = computed(() => (all.value ? items.value : items.value.slice(0, SHOW)))
const hidden = computed(() => items.value.length - SHOW)
// 忙与不忙、这家能不能中途收消息，都由服务端随列表给出，这里不推断。
const turnBusy = computed(() => props.list.busy)
const canInsert = computed(() => !turnBusy.value || props.list.sendNow)
const noSendNow = computed(() => mode.value === 'auto' && turnBusy.value && !props.list.sendNow)
const title = computed(() => {
  if (mode.value === 'auto' && props.list.waitFor === 'update' && props.list.updateUntil) {
    const t = formatDateTime(props.list.updateUntil, { year: undefined, month: undefined, day: undefined })
    return interpolate(words.value.headUpdate, { t, n: items.value.length })
  }
  if (mode.value === 'auto' && turnBusy.value) return `${interpolate(words.value.queued, { n: items.value.length })} · ${words.value.headBusy}`
  const k = mode.value === 'held' ? 'headHeld' : mode.value === 'ended' ? 'headEnded' : 'head'
  return interpolate(words.value[k], { n: items.value.length })
})
const pickedInOrder = computed(() => items.value.filter((x) => picked.value.includes(x.id)).map((x) => x.id))
const mergeable = computed(() => mode.value === 'auto' || mode.value === 'held')

watch(
  () => props.editingId,
  (id) => {
    if (!id) return
    const it = items.value.find((x) => x.id === id)
    const d = it ? viewOf(it) : { text: '', refs: [] as MentionRef[] }
    draftRefs.value = d.refs
    lastDraft = d.text
    draft.value = d.text
  },
  { immediate: true },
)
// 列表变了（另一个页面改过、轮结束送走一条…）：选中里已经不在的去掉；少于两条就退出合并；预览已经对不上就收起。
watch(
  () => items.value.map((x) => `${x.id}${x.editing ? '*' : ''}`).join(','),
  () => {
    picked.value = picked.value.filter((id) => items.value.some((x) => x.id === id))
    if (items.value.length < 2 || mode.value === 'ended') stopPicking()
    else if (previewing.value) previewing.value = null
  },
)

function onDraftInput() {
  draftRefs.value = shiftRefs(lastDraft, draft.value, draftRefs.value)
  lastDraft = draft.value
}
function save(id: string) {
  emit('save', id, toWireText(draft.value, draftRefs.value))
}
// 这一条里的占位有没有「提到电脑」的语义由服务端给的 expandMentions 决定（它也决定智能体最终收到什么）；
// 不按来源、也不按正文里长得像不像占位去猜。老服务端没有这一项：displayText 只在占位生效时才有，借它判断。
function expands(m: StagedItem): boolean {
  return m.expandMentions ?? m.displayText !== undefined
}
// 显示形态：占位生效的显示成「@名字」并给出引用（高亮、编辑都用）；不生效的原样一个字不改，没有引用。
function viewOf(m: StagedItem): { text: string; refs: MentionRef[] } {
  return expands(m) ? wireToDisplay(m.text) : { text: m.text, refs: [] }
}
// 列表、合并预览里的正文：提到的那一段高亮。
function segmentsOf(m: StagedItem) {
  const d = viewOf(m)
  return mentionSegments(d.text, d.refs)
}
// 排队条里的命令：用户本人（没有来源会话）排的单行 `!命令`，对话支持命令时按命令样式画。
function shellOf(m: StagedItem): string | null {
  return props.shellReady && !m.from ? shellCommandText(m.text) : null
}
function toggle(id: string) {
  picked.value = picked.value.includes(id) ? picked.value.filter((x) => x !== id) : [...picked.value, id]
}
function pickAll() {
  picked.value = items.value.filter((x) => !x.editing).map((x) => x.id)
}
function stopPicking() {
  picking.value = false
  previewing.value = null
  picked.value = []
}
async function showPreview() {
  const p = await props.loadPreview(pickedInOrder.value)
  if (p) previewing.value = p
}
function confirmMerge() {
  emit('merge', pickedInOrder.value)
  stopPicking()
}
async function copy(m: StagedItem) {
  try {
    await navigator.clipboard.writeText(viewOf(m).text)
    copied.value = m.id
  } catch (err) {
    console.warn('[chat-staged] copy', err)
  }
}
const stateOf = (m: StagedItem) => (mode.value === 'ended' ? 'not_sent' : m.editing ? 'editing' : 'waiting')
const editingHere = (m: StagedItem) => !!m.editing && props.editingId === m.id
const editingElsewhere = (m: StagedItem) => !!m.editing && props.editingId !== m.id
const attText = (n: number) => (n === 1 ? words.value.attOne : interpolate(words.value.atts, { n }))
</script>

<template>
  <section class="cst" :class="`m-${mode}`" :aria-label="words.label" data-testid="chat-staged" :data-mode="mode" :data-count="items.length" :aria-busy="busy">
    <header class="cst-head">
      <span class="cst-title" data-testid="chat-staged-title">{{ previewing ? interpolate(words.merging, { n: picked.length }) : picking ? words.pick : title }}</span>
      <div v-if="!previewing" class="cst-head-acts">
      <template v-if="picking">
        <button type="button" class="cst-link" data-testid="chat-staged-pick-all" @click="pickAll">{{ words.pickAll }}</button>
        <button type="button" class="cst-link" data-testid="chat-staged-pick-cancel" @click="stopPicking">{{ words.cancel }}</button>
      </template>
      <template v-else-if="!picking">
        <button v-if="mode === 'held'" type="button" class="cst-link" :disabled="busy" data-testid="chat-staged-resume" @click="emit('resume')">{{ words.resume }}</button>
        <button v-if="items.length >= 2 && mergeable" type="button" class="cst-link" :disabled="busy || !!editingId" data-testid="chat-staged-merge" @click="picking = true">
          <i class="wb-ico" style="--src: url(/icons/chat/merge.svg)" aria-hidden="true"></i>{{ words.merge }}
        </button>
        <InlineConfirm
          v-if="items.length >= 2"
          :label="words.deleteAll"
          :confirm-label="words.deleteAllSure"
          :cancel-label="words.deleteAllKeep"
          :aria-label="interpolate(words.deleteAllAsk, { n: items.length })"
          :disabled="busy"
          testid="chat-staged-delete-all"
          @confirm="emit('removeAll')"
        />
      </template>
      </div>
    </header>

    <p v-if="notice" class="cst-notice" role="alert" data-testid="chat-staged-notice">{{ notice }}</p>
    <p v-if="noSendNow" class="cst-note cst-nosend" data-testid="chat-staged-no-send-now">{{ words.noSendNow }}</p>

    <div v-if="previewing" class="cst-preview" data-testid="chat-staged-preview">
      <p class="cst-preview-h">{{ words.preview }}</p>
      <p class="cst-preview-t" data-testid="chat-staged-preview-text"><template v-for="(sg, i) in segmentsOf(previewing)" :key="i"><span v-if="sg.m" class="cst-mention">{{ sg.t }}</span><template v-else>{{ sg.t }}</template></template></p>
      <ul v-if="previewing.attachments?.length" class="cst-preview-atts" data-testid="chat-staged-preview-atts">
        <li v-for="a in previewing.attachments" :key="a.path">{{ a.name || baseName(a.path) }}</li>
      </ul>
      <div class="cst-preview-acts">
        <button type="button" class="cst-btn" data-testid="chat-staged-preview-back" @click="previewing = null">{{ words.back }}</button>
        <button type="button" class="cst-btn primary" :disabled="busy" data-testid="chat-staged-preview-confirm" @click="confirmMerge">{{ words.confirm }}</button>
      </div>
    </div>

    <TransitionGroup v-else tag="ol" name="cst-row" class="cst-list" :class="{ all }">
      <li
        v-for="(m, k) in shown"
        :key="m.id"
        class="cst-row"
        :class="{ editing: editingHere(m), picked: picked.includes(m.id) }"
        data-testid="chat-staged-item"
        :data-id="m.id"
        :data-state="stateOf(m)"
      >
        <label v-if="picking" class="cst-pick" :title="m.editing ? words.editFirst : undefined">
          <input
            type="checkbox"
            :checked="picked.includes(m.id)"
            :disabled="m.editing"
            :aria-label="m.editing ? words.editFirst : interpolate(words.pickOf, { i: k + 1 })"
            data-testid="chat-staged-pick"
            @change="toggle(m.id)"
          />
        </label>
        <span class="cst-n" aria-hidden="true">{{ k + 1 }}</span>
        <div class="cst-body">
          <template v-if="editingHere(m)">
            <textarea v-model="draft" class="cst-editor" rows="3" data-testid="chat-staged-editor" :aria-label="words.editorLabel" @input="onDraftInput"></textarea>
            <p v-if="list.owed && k === 0" class="cst-note" data-testid="chat-staged-owed">{{ words.editingOwed }}</p>
            <div class="cst-edit-acts">
              <button type="button" class="cst-btn" :disabled="busy" data-testid="chat-staged-cancel" @click="emit('cancel', m.id)">{{ words.cancel }}</button>
              <button type="button" class="cst-btn primary" :disabled="busy || (!draft.trim() && !m.attachments?.length)" data-testid="chat-staged-save" @click="save(m.id)">{{ words.save }}</button>
            </div>
          </template>
          <template v-else>
            <button type="button" class="cst-text" :class="{ open: open[m.id], shell: shellOf(m) !== null }" :aria-expanded="!!open[m.id]" data-testid="chat-staged-text" @click="open[m.id] = !open[m.id]"><span v-if="shellOf(m) !== null" class="cst-chip" data-testid="chat-staged-shell">{{ shellWords.shellModeChip }}</span><template v-for="(sg, i) in segmentsOf(m)" :key="i"><span v-if="sg.m" class="cst-mention" data-testid="chat-staged-mention">{{ sg.t }}</span><template v-else>{{ sg.t }}</template></template></button>
            <ul v-if="m.attachments?.length" class="cst-atts" :aria-label="attText(m.attachments.length)" data-testid="chat-staged-atts">
              <li v-for="a in m.attachments" :key="a.path" class="cst-att" :title="a.name || baseName(a.path)" data-testid="chat-staged-att">
                <i class="wb-ico" :style="{ '--src': `url(${iconFor(a.name || baseName(a.path))})` }" aria-hidden="true"></i>
                <span class="cst-att-name">{{ a.name || baseName(a.path) }}</span>
                <span v-if="a.size" class="cst-att-size">{{ formatSize(a.size) }}</span>
              </li>
            </ul>
            <p v-if="m.fromName || editingElsewhere(m)" class="cst-meta">
              <span v-if="m.fromName" class="cst-from" data-testid="chat-staged-from">{{ interpolate(chatMessagesFrom, { name: m.fromName }) }}</span>
              <span v-if="editingElsewhere(m)" class="cst-else" data-testid="chat-staged-elsewhere">{{ words.editingElsewhere }}</span>
            </p>
          </template>
        </div>
        <div v-if="!picking && !editingHere(m)" class="cst-acts">
          <template v-if="mode === 'ended'">
            <span class="cst-badge warn">{{ words.notSent }}</span>
            <button type="button" class="cst-btn quiet" data-testid="chat-staged-copy" @click="copy(m)">{{ copied === m.id ? words.copied : words.copy }}</button>
            <button type="button" class="cst-ic" :aria-label="words.delete" :title="words.delete" :disabled="busy" data-testid="chat-staged-delete" @click="emit('remove', m.id)">
              <i class="wb-ico" style="--src: url(/icons/chat/trash.svg)" aria-hidden="true"></i>
            </button>
          </template>
          <template v-else>
            <button v-if="canInsert" type="button" class="cst-btn quiet" :disabled="busy || m.editing" :title="turnBusy ? insertHint : undefined" data-testid="chat-staged-insert" @click="emit('insert', m.id)">{{ turnBusy ? words.insert : words.send }}</button>
            <button type="button" class="cst-ic" :aria-label="words.edit" :title="words.edit" :disabled="busy || !!editingId || m.editing" data-testid="chat-staged-edit" @click="emit('edit', m.id)">
              <i class="wb-ico" style="--src: url(/icons/chat/pencil.svg)" aria-hidden="true"></i>
            </button>
            <button type="button" class="cst-ic" :aria-label="words.delete" :title="words.delete" :disabled="busy || m.editing" data-testid="chat-staged-delete" @click="emit('remove', m.id)">
              <i class="wb-ico" style="--src: url(/icons/chat/trash.svg)" aria-hidden="true"></i>
            </button>
          </template>
        </div>
      </li>
    </TransitionGroup>

    <button v-if="!picking && !previewing && hidden > 0" type="button" class="cst-more" :aria-expanded="expanded" data-testid="chat-staged-more" @click="expanded = !expanded">
      {{ expanded ? words.less : interpolate(words.more, { n: hidden }) }}
    </button>
    <footer v-if="picking && !previewing" class="cst-foot">
      <button type="button" class="cst-btn primary" :disabled="busy || picked.length < 2" data-testid="chat-staged-merge-go" @click="showPreview">
        {{ interpolate(words.mergeN, { n: picked.length }) }}
      </button>
    </footer>
  </section>
</template>

<style scoped>
.cst {
  margin: 0 0 8px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2);
  box-shadow: 0 1px 3px rgba(var(--shadow-rgb), 0.06); font-size: 13px; color: var(--ink-2);
}
/* 标题按整句宽度排：与操作同排放不下就整个换行，标题独占一行、操作靠右排第二行，不会把标题挤成几行。 */
.cst-head { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 10px; min-height: 36px; padding: 5px 12px 3px; }
.cst-title { flex: 1 1 max-content; max-width: 100%; min-width: 0; font-size: 12px; color: var(--ink-faint); text-wrap: pretty; }
.cst-head-acts { display: flex; flex-wrap: wrap; align-items: center; justify-content: flex-end; gap: 2px 10px; margin-left: auto; }
.cst.m-held .cst-title, .cst.m-ended .cst-title { color: var(--ink-2); }
.cst-link {
  display: inline-flex; align-items: center; gap: 4px; flex: none; min-height: 28px; padding: 2px 6px; border: none; border-radius: 5px; background: none;
  font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer; white-space: nowrap;
}
.cst-link .wb-ico { width: 13px; height: 13px; }
.cst-link:hover:not(:disabled) { background: var(--paper-3); }
.cst-link:disabled { opacity: 0.5; cursor: default; }
.cst-link:focus-visible, .cst-btn:focus-visible, .cst-ic:focus-visible, .cst-more:focus-visible, .cst-text:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.cst-notice { margin: 0; padding: 0 12px 4px; font-size: 12px; color: var(--verm-ink); text-wrap: pretty; }
.cst-list { margin: 0; padding: 0 6px 4px; list-style: none; }
.cst-list.all { max-height: min(34vh, 300px); overflow-y: auto; overscroll-behavior: contain; }
.cst-row { display: flex; align-items: flex-start; gap: 8px; min-width: 0; padding: 6px 6px; border-radius: 8px; }
.cst-row + .cst-row { border-top: 1px solid var(--line-2); }
.cst-row.picked { background: var(--azure-wash); }
.cst-pick { flex: none; display: flex; align-items: center; height: 20px; }
.cst-pick input { width: 15px; height: 15px; margin: 0; accent-color: var(--azure); }
.cst-n { flex: none; width: 16px; padding-top: 1px; font: 11.5px/19px var(--mono); color: var(--ink-faint); text-align: right; }
.cst-body { flex: 1; min-width: 0; }
/* 单条很长：只露两行，点一下看全文。词中间不断行，末行不留孤字。 */
.cst-text {
  display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-clamp: 2; overflow: hidden;
  width: 100%; min-height: 24px; margin: 0; padding: 0; border: none; background: none; font: inherit; font-size: 13.5px; line-height: 1.5; color: var(--ink);
  text-align: left; white-space: normal; overflow-wrap: break-word; word-break: normal; text-wrap: pretty; cursor: pointer;
}
/* 收着时分段接排（合并出来的那条第二段才露得出来）；点开按原样分段。 */
.cst-text.shell { font-family: var(--mono); font-size: 12.5px; }
.cst-chip { display: inline-block; margin-right: 8px; padding: 0 7px; border-radius: 9px; background: var(--azure-wash); color: var(--azure-ink); font: 11.5px var(--sans, inherit); vertical-align: 1px; }
.cst-text.open { display: block; -webkit-line-clamp: unset; line-clamp: unset; white-space: pre-wrap; }
.cst-atts { display: flex; flex-wrap: wrap; gap: 6px; margin: 5px 0 0; padding: 0; list-style: none; }
.cst-att {
  display: inline-flex; align-items: center; gap: 5px; max-width: 100%; height: 24px; padding: 0 9px 0 7px; border: 1px solid var(--line); border-radius: 12px;
  background: var(--paper); font-size: 12px; color: var(--ink-2);
}
.cst-att .wb-ico { flex: none; width: 13px; height: 13px; }
.cst-att-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.cst-att-size { flex: none; color: var(--ink-faint); }
.cst-meta { display: flex; flex-wrap: wrap; gap: 8px; margin: 2px 0 0; font-size: 11.5px; color: var(--ink-faint); }
.cst-from { color: var(--ink-2); }
.cst-else { color: var(--azure-ink); }
.cst-acts { flex: none; display: flex; align-items: center; gap: 2px; }
.cst-btn {
  height: 26px; padding: 0 10px; border: 1px solid var(--line); border-radius: 7px; background: var(--paper-2);
  font: inherit; font-size: 12px; color: var(--ink); white-space: nowrap; cursor: pointer;
}
.cst-btn:hover:not(:disabled) { background: var(--paper-3); }
.cst-btn:disabled { opacity: 0.5; cursor: default; }
/* 行内操作与右侧图标同一层级：无边框文字；悬停或聚焦这一行时才加强，触屏上一直可见。 */
.cst-btn.quiet { border-color: transparent; background: none; color: var(--ink-2); }
.cst-row:hover .cst-btn.quiet:not(:disabled), .cst-row:focus-within .cst-btn.quiet:not(:disabled) { color: var(--azure-ink); }
.cst-btn.quiet:hover:not(:disabled) { background: var(--paper-3); color: var(--azure-ink); }
.cst-btn.primary { border-color: var(--ink); background: var(--ink); color: var(--paper-2); }
.cst-btn.primary:hover:not(:disabled) { background: var(--ink-2); }
.cst-ic {
  display: inline-flex; align-items: center; justify-content: center; width: 26px; height: 26px; padding: 0; border: none; border-radius: 7px;
  background: none; color: var(--ink-faint); cursor: pointer;
}
.cst-ic:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.cst-ic:disabled { opacity: 0.4; cursor: default; }
.cst-ic .wb-ico { width: 14px; height: 14px; }
.cst-badge { padding: 1px 8px; border-radius: 999px; background: var(--azure-wash); color: var(--azure-ink); font-size: 11.5px; white-space: nowrap; }
.cst-badge.warn { background: var(--verm-wash); color: var(--verm-ink); }
.cst-editor {
  box-sizing: border-box; width: 100%; min-height: 64px; padding: 6px 8px; border: 1px solid var(--azure-soft); border-radius: 8px;
  background: var(--paper); font: inherit; font-size: 13.5px; line-height: 1.5; color: var(--ink); resize: vertical;
}
.cst-editor:focus { outline: 2px solid var(--azure-soft); outline-offset: 0; }
.cst-note { margin: 4px 0 0; font-size: 12px; color: var(--azure-ink); text-wrap: pretty; }
/* 列表上方那句「这个智能体一轮里收不了新消息」：与标题同一左右边距。 */
.cst-note.cst-nosend { margin: 0; padding: 0 12px 4px; color: var(--ink-2); }
.cst-edit-acts, .cst-preview-acts { display: flex; justify-content: flex-end; gap: 6px; margin-top: 6px; }
.cst-more { display: block; width: 100%; padding: 4px 12px 7px 36px; border: none; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); text-align: left; cursor: pointer; }
.cst-foot { display: flex; justify-content: flex-end; padding: 2px 12px 8px; }
.cst-preview { margin: 0 8px 8px; padding: 8px 10px; border: 1px dashed var(--azure-soft); border-radius: 8px; background: var(--paper); }
.cst-preview-h { margin: 0 0 4px; font-size: 12px; color: var(--ink-faint); }
.cst-mention { color: var(--azure-ink); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.cst-preview-t { margin: 0; max-height: 180px; overflow-y: auto; font-size: 13.5px; line-height: 1.5; color: var(--ink); white-space: pre-wrap; overflow-wrap: break-word; text-wrap: pretty; }
.cst-preview-atts { display: flex; flex-wrap: wrap; gap: 5px; margin: 6px 0 0; padding: 0; list-style: none; }
.cst-preview-atts li { padding: 1px 8px; border-radius: 999px; background: var(--paper-3); font-size: 11.5px; color: var(--ink-2); }
/* 进出与变更小条同一种克制：只动透明度与一点位移；减少动态效果时只淡入淡出。 */
.cst-row-enter-active { transition: opacity 0.18s ease-out, transform 0.18s ease-out; }
.cst-row-leave-active { transition: opacity 0.15s ease-in; }
.cst-row-enter-from { opacity: 0; transform: translateY(4px); }
.cst-row-leave-to { opacity: 0; }
@media (prefers-reduced-motion: reduce) {
  .cst-row-enter-active, .cst-row-leave-active { transition: opacity 0.15s ease !important; }
  .cst-row-enter-from { transform: none; }
}
@media (max-width: 480px) {
  .cst-row { flex-wrap: wrap; }
  .cst-acts { width: 100%; justify-content: flex-end; }
}
</style>
