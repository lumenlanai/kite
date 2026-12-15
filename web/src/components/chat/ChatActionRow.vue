<script setup lang="ts">
// 一行动作：连续同类动作合并成一行「运行了 3 条命令」「已使用项目管理应用 4 次」，点开逐条看。
// 命令看命令原文与输出头几行；读 / 改 / 建文件看文件名与增删行数。
// 编辑 / 新建：记录里留着这一次改动的，文件名可点、打开「这一次编辑」（chatEdits.ts / 设计 I48）；没留下的只是文字。
import { computed, inject, watch } from 'vue'
import { messages } from '../../i18n/messages'
import { interpolate, locale } from '../../i18n'
import { chatMessages, chatToolTitles, toolProduct, toolShortName, type ChatMessageKey } from '../../i18n/chat'
import ChatFileChip from './ChatFileChip.vue'
import { ACTION_ICON } from './chatActionIcons'
import { chatEditsKey, editOpenable, editOrdinals } from './chatEdits'
import { useExpand } from './chatExpand'
import { chatBodyKey } from './chatBody'
import { chatImageViewerKey } from './chatImages'
import { formatSize } from '../../util/attachmentKind'
import { chatPathsKey } from './chatPaths'
import { baseName, groupKey, lineCounts, sumLineCounts, type ActionEntry, type ActionKind } from './chatTypes'

// halted：这一组动作整体没成功、这一轮因此停下（chatTypes.markHalted）。只有它用提醒色，其余「其中 n 次没成功」都是次要文字。
// expandKey：行键（ac:<首条 id>）；展开状态记在对话页（chatExpand.ts），行被渲染窗卸下再挂回来照旧。
const props = defineProps<{ kind: ActionKind; server?: string; actions: ActionEntry[]; halted?: boolean; expandKey?: string }>()
const words = computed(() => chatMessages[locale.value])
const w = (k: ChatMessageKey, p: Record<string, string | number> = {}) => interpolate(words.value[k], p)
const open = useExpand(() => props.expandKey)

const n = computed(() => props.actions.length)
const failed = computed(() => props.actions.filter((a) => a.status === 'failed').length)
const rejected = computed(() => props.actions.some((a) => a.status === 'rejected'))

const SERVER: Record<string, ChatMessageKey> = { kite: 'srvKite', robin: 'srvRobin', deerlight: 'srvDeerlight', flicker: 'srvFlicker' }
const serverName = computed(() => {
  const s = props.server ?? ''
  const k = SERVER[s]
  return k ? words.value[k] : s
})

const title = computed(() => {
  const one = n.value === 1
  const a0 = props.actions[0]!
  switch (props.kind) {
    case 'command':
      return one ? w('actCommand') : w('actCommandN', { n: n.value })
    case 'read':
      return one ? w('actRead') : w('actReadN', { n: n.value })
    case 'edit': {
      const files = new Set(props.actions.map((a) => a.summary.path ?? ''))
      return files.size === 1 ? w('actEdit', { name: baseName(a0.summary.path ?? '') }) : w('actEditN', { n: files.size })
    }
    case 'write':
      return one ? w('actWrite', { name: baseName(a0.summary.path ?? '') }) : w('actEditN', { n: n.value })
    case 'delete': {
      const files = new Set(props.actions.map((a) => a.summary.path ?? ''))
      return files.size === 1 ? w('actDelete', { name: baseName(a0.summary.path ?? '') }) : w('actDeleteN', { n: files.size })
    }
    case 'search':
      return one ? w('actSearch') : w('actSearchN', { n: n.value })
    case 'image':
      return one ? w('actImage') : w('actImageN', { n: n.value })
    case 'web':
      return w('actWeb')
    case 'mcp':
      return one ? w('actMcp', { server: serverName.value }) : w('actMcpN', { server: serverName.value, n: n.value })
    case 'agent':
      return w('actAgent')
    case 'todo':
      return w('actTodo')
    default:
      return one ? w('actOther', { name: a0.tool }) : w('actOtherN', { name: a0.tool, n: n.value })
  }
})

// 合并行上的增删行数（编辑 / 新建）：有一处改动不知道行数（原生记录没给）就不写合计，明确为 0 照常写。
const delta = computed(() => sumLineCounts(props.actions.map((a) => a.change)))

// 集成调用：有显示标题用标题，没有退回原名（去掉集成前缀、下划线换空格）。
function mcpLine(server: string, tool: string): string {
  const short = toolShortName(server, tool)
  const key = `${toolProduct(server, tool)}:${short}`
  return chatToolTitles[locale.value][key] ?? messages[locale.value][`chat.tool.${key}`] ?? short.replace(/_/g, ' ')
}

// 展开后每条的那一行：命令原文、文件名、搜索词、工具标题、网址。
function lineOf(a: ActionEntry): string {
  const s = a.summary
  if (a.actionKind === 'command') return (s.command ?? '').split('\n')[0] ?? ''
  if (a.actionKind === 'search') return s.pattern ?? ''
  if (a.actionKind === 'mcp') return mcpLine(s.server ?? '', s.tool ?? '')
  if (a.actionKind === 'web') return s.url ?? ''
  if (s.path) return baseName(s.path)
  return a.tool
}
const expandable = computed(() => props.kind !== 'todo')
const edits = inject(chatEditsKey, null)
const nth = computed(() => editOrdinals(props.actions))

// 看过的图片：展开后每张给一枚缩略图，点开看大图（这一行里的几张是一组）；图片向会话所在那台电脑取，展开时才取。
const viewer = inject(chatImageViewerKey, null)
const imageOf = (a: ActionEntry) => (a.actionKind === 'image' && a.summary.path ? viewer?.urlOf(a.summary.path) : undefined)
const imageActions = computed(() => props.actions.filter((a) => a.actionKind === 'image' && a.summary.path))
// 展开着被卸下、再挂回来时也要取图：立即执行一次。
watch(open, (o) => {
  if (o && viewer) viewer.want(imageActions.value.map((a) => a.summary.path!))
}, { immediate: true })
const images = computed(() => props.actions.filter((a) => imageOf(a)).map((a) => ({ url: imageOf(a)!, name: baseName(a.summary.path!) })))
function viewImage(a: ActionEntry, e: MouseEvent) {
  const url = imageOf(a)
  const i = images.value.findIndex((x) => x.url === url)
  if (viewer && i >= 0) viewer.open(images.value, i, e)
}
// 读过 / 改过的文件：在会话目录下就是文件小卡，点开是文件预览；不在、没有判断来源就只是文字。
const paths = inject(chatPathsKey, null)
const fileOf = (a: ActionEntry) => (a.summary.path ? (paths?.locate?.(a.summary.path) ?? null) : null)
const isEdit = (a: ActionEntry) => a.actionKind === 'edit' || a.actionKind === 'write' || a.actionKind === 'delete'
// 命令改的文件：文件名下面一行小字写那条命令的第一行。
const cmdOf = (a: ActionEntry) => (isEdit(a) ? (a.summary.command ?? '').split('\n')[0] ?? '' : '')
// 输出太长、全文另存时：预览下方给「查看完整输出」，点开是只读的预览弹框。
const body = inject(chatBodyKey, null)
const bodyLabel = (a: ActionEntry) => w('bodyView', { size: formatSize(a.result?.ref?.bytes) })
const outputOf = (a: ActionEntry) => (a.actionKind === 'command' ? (a.result?.preview ?? '').split('\n').slice(0, 6).join('\n') : '')
</script>

<template>
  <div class="car" :class="{ open }" data-testid="chat-action-row" :data-kind="kind" :data-group="groupKey(actions[0]!)" :data-count="n">
    <button type="button" class="car-head" :aria-expanded="expandable ? open : undefined" :disabled="!expandable" @click="open = !open">
      <i class="wb-ico car-ic" :style="{ '--src': `url(${ACTION_ICON[kind]})` }" aria-hidden="true"></i>
      <span class="car-title">{{ title }}</span>
      <span v-if="delta" class="car-delta"><b class="add">+{{ delta.added }}</b><b class="rem">−{{ delta.removed }}</b></span>
      <span v-if="rejected" class="car-state" :class="{ warn: halted }">{{ words.actRejected }}</span>
      <span v-else-if="failed" class="car-state" :class="{ warn: halted }">{{ w('actFailed', { n: failed }) }}</span>
      <i v-if="expandable" class="wb-ico car-chev" style="--src: url(/icons/chat/chev-right.svg)" aria-hidden="true"></i>
    </button>
    <ul v-if="open" class="car-list">
      <li v-for="a in actions" :key="a.id" class="car-item" :class="a.status">
        <div class="car-line">
          <template v-if="isEdit(a)">
            <button
              v-if="edits && editOpenable(a)"
              type="button"
              class="car-file"
              :title="a.summary.path"
              :aria-label="w('editOpen', { name: lineOf(a) })"
              data-testid="chat-action-edit-open"
              :data-action="a.id"
              @click="(e) => edits!.open(a, nth.get(a.id) ?? null, e)"
            >{{ lineOf(a) }}</button>
            <code v-else :title="a.summary.path" data-testid="chat-action-edit-plain" :data-action="a.id">{{ lineOf(a) }}</code>
            <span v-if="nth.get(a.id)" class="car-nth">{{ w('editNth', { i: nth.get(a.id)!.i }) }}</span>
          </template>
            <ChatFileChip
              v-else-if="fileOf(a) && a.actionKind !== 'image'"
              :name="fileOf(a)!.name"
              :dir-label="fileOf(a)!.dirLabel"
              :title="a.summary.path"
              :aria-label="w('fileOpen', { name: lineOf(a) })"
              data-testid="chat-action-file"
              @click="(e: MouseEvent) => paths!.open(fileOf(a)!, e)"
            />
            <code v-else :title="a.summary.path ?? a.summary.url">{{ lineOf(a) }}</code>
            <span v-if="lineCounts(a.change)" class="car-delta small"><b class="add">+{{ lineCounts(a.change)!.added }}</b><b class="rem">−{{ lineCounts(a.change)!.removed }}</b></span>
            <span v-if="a.status === 'failed'" class="car-dot" :aria-label="words.actFailed.replace('{n}', '1')"></span>
        </div>
        <code v-if="cmdOf(a)" class="car-cmd" :title="a.summary.command" data-testid="chat-action-cmd">{{ cmdOf(a) }}</code>
        <button
          v-if="imageOf(a)"
          type="button"
          class="car-img-btn"
          :aria-label="w('imageOpen', { name: lineOf(a) })"
          data-testid="chat-action-image"
          @click="(e) => viewImage(a, e)"
        >
          <img class="car-img" :src="imageOf(a)" :alt="lineOf(a)" loading="lazy" />
        </button>
        <pre v-if="outputOf(a)" class="car-out">{{ outputOf(a) }}</pre>
        <button v-if="body && a.result?.ref" type="button" class="car-body" data-testid="chat-action-body" @click="body.open(a.result.ref, words.bodyTitle)">{{ bodyLabel(a) }}</button>
      </li>
    </ul>
  </div>
</template>

<style scoped>
.car { min-width: 0; }
.car-head {
  display: flex; align-items: center; gap: 8px; width: 100%; min-width: 0; padding: 3px 0; border: none; background: none;
  font: inherit; font-size: 13.5px; color: var(--ink-2); text-align: left; cursor: pointer;
}
.car-head:disabled { cursor: default; }
.car-head:hover:not(:disabled) .car-title { color: var(--ink); }
.car-ic { width: 15px; height: 15px; color: var(--ink-faint); }
.car-title { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.car-chev { width: 12px; height: 12px; color: var(--ink-faint); opacity: 0; transition: transform .15s, opacity .15s; }
.car-head:hover .car-chev, .car-head:focus-visible .car-chev, .car.open .car-chev { opacity: 1; }
.car.open .car-chev { transform: rotate(90deg); }
.car-delta { display: inline-flex; gap: 6px; font: 12.5px var(--mono); }
.car-delta.small { font-size: 11.5px; }
.add { color: var(--teal-ink); font-weight: 500; }
.rem { color: var(--verm-ink); font-weight: 500; }
.car-state { flex: none; font-size: 12px; color: var(--ink-2); }
/* 提醒色：牵丝金的文字色向正文色靠一点，浅色主题下对 paper-3 也够 4.5:1（ChatActionRow.test.ts 按 kite.css 色值算过）。 */
.car-state.warn { color: color-mix(in srgb, var(--gold-ink) 80%, var(--ink)); }
.car-list { margin: 2px 0 6px 23px; padding: 0 0 0 12px; list-style: none; border-left: 1px solid var(--line); }
.car-item { padding: 4px 0; min-width: 0; }
.car-line { display: flex; align-items: center; gap: 8px; min-width: 0; }
.car-line code {
  min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font: 12.5px var(--mono); color: var(--ink);
}
.car-cmd {
  display: block; min-width: 0; margin-top: 2px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  font: 11.5px var(--mono); color: var(--ink-faint);
}
.car-file {
  min-width: 0; padding: 0; border: none; background: none; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  font: 12.5px var(--mono); color: var(--azure-ink); text-align: left; cursor: pointer;
  text-decoration: underline; text-decoration-color: var(--azure-soft); text-underline-offset: 3px;
}
.car-file:hover { text-decoration-color: currentColor; }
.car-file:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
.car-img-btn { display: block; margin-top: 4px; padding: 0; border: 1px solid var(--line); border-radius: 8px; background: var(--paper-3); overflow: hidden; cursor: zoom-in; }
.car-img-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.car-img { display: block; max-width: 160px; max-height: 110px; object-fit: cover; }
.car-nth { flex: none; font-size: 11.5px; color: var(--ink-faint); }
.car-dot { flex: none; width: 6px; height: 6px; border-radius: 50%; background: var(--ink-faint); }
.car-body {
  display: block; min-height: 28px; margin-top: 2px; padding: 0 2px; border: 0; background: none; font: inherit; font-size: 12px; color: var(--azure-ink); cursor: pointer;
}
.car-body:focus-visible { outline: 2px solid var(--azure-ink); outline-offset: 2px; border-radius: 4px; }
.car-out {
  margin: 4px 0 0; padding: 6px 9px; max-height: 120px; overflow: auto; border-radius: 6px; background: var(--paper-3);
  font: 11.5px/1.45 var(--mono); color: var(--ink-2); white-space: pre-wrap; word-break: break-all;
}
</style>
