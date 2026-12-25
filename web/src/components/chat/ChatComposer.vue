<script setup lang="ts">
// 底部圆角输入框：上方一排附件卡片；左下「+」，右下当前的模型与思考深度、停止与发送。
// 附件列表、上传、粘贴 / 拖入 / 选文件都在 useAttachments（新建页同一份）；卡片是全站唯一那一张。
// 这里只管输入与按键：Enter 发送、Shift+Enter 换行，输入法组字中的 Enter 只是选字。草稿同步与发送由对话页接。
// 输入 @ 向上弹出电脑清单（MentionPopover），选中后把「@名字」写进正文；每一处提到按位置记在 mentions 里，
// 输入框底下一层高亮让它看得出是一个整体。组字期间一律不弹、不改，定字后一次算清。
import { computed, nextTick, ref, watch } from 'vue'
import AttachmentTray from '../attachments/AttachmentTray.vue'
import type { AttachmentRemotePreview, useAttachments } from '../../composables/useAttachments'
import { DRAFT_MAX_BYTES, utf8Bytes, type DraftSyncState, type DraftUnsyncedReason } from '../../composables/useSessionDraft'
import { locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { chatMentionMessages } from '../../i18n/chatMention'
import { convMessages } from '../../i18n/conv'
import { useMentionInput } from '../../composables/useMentionInput'
import type { PermissionChip } from '../../composables/useChatPermission'
import { insertSpaced } from '../../util/fileRefText'
import { shellCommandText, slashCommandHead, startsShellMode } from '../../util/shellCommand'
import type { ConvCommand } from '../../wire/events'
import {
  mentionOptionId,
  MENTION_LIST_ID,
  validRefs,
  type MentionMachine,
  type MentionRef,
} from './mention/mentionText'
import MentionPopover from './mention/MentionPopover.vue'

const props = defineProps<{
  modelValue: string
  att: ReturnType<typeof useAttachments>
  /** 这个会话正在用的模型与思考深度，已经按各家自己的叫法排好；读不到时是「模型未知」，不会是空。 */
  modelLabel: string
  /** 模型 / 深度的悬停说明（已知附原样取值，未知附原因）。 */
  modelTitle?: string
  /** 能不能在对话中途换模型 / 深度：hidden = 只显示文字；ready = 可点；offline / ended = 置灰，说明原因。 */
  switchEntry?: 'hidden' | 'ready' | 'offline' | 'ended'
  /** 入口的悬停文字与读屏说明（ready 时是「换模型或思考深度」，置灰时是原因）。 */
  switchTitle?: string
  switchOpen?: boolean
  /** 这一轮还在跑：输入框空着时，右下那一枚圆按钮是红色「停止」；写了字或带了附件就是「发送」。 */
  running?: boolean
  /** 这台电脑不在线 / 会话已结束：说一句原因，不让发。 */
  blocked?: 'offline' | 'ended'
  /** 正在把附件传过去、把消息送出去。 */
  sending?: boolean
  syncState: DraftSyncState
  unsyncedReason?: DraftUnsyncedReason
  /** 正文里每一处「@电脑」（按位置记）；没有就是空。 */
  mentions?: MentionRef[]
  /** 能提到的电脑（含离线的，离线的只显示）；空 = 机群里还没有电脑。 */
  machines?: MentionMachine[]
  /** 这个对话能不能在输入框里直接运行命令（以 ! 开头）：ready = 能；off = 不能（以 ! 开头照普通消息发，并说明一句）；缺省 = 还没读到，不提示。 */
  shell?: 'ready' | 'off'
  /** 这个对话声明会按命令执行的斜杠命令（不带 /）；缺省 = 没声明。只影响模式浮层里的一句说明，不影响能不能发。 */
  slashCommands?: string[]
  /** 这个对话声明的对话命令（conv.command.v1；目前只有 DeepSeek 对话的 /mcp）：清单里的命令回车直接执行、不发给模型；缺省 / 空 = 没声明。 */
  convCommands?: ConvCommand[]
  /** 按回车后被拦下的、不在清单里的命令名；正文一改动就由对话页清掉。 */
  unknownCommand?: string
  /** 撤回放回来的已上传图片没有本机文件：缩略图按路径向会话所在电脑取（与对话气泡里的同一个来源）。 */
  preview?: AttachmentRemotePreview
  /** 智能体现在按哪种权限做事；没有可选档或读不到就不给，不显示。 */
  permission?: PermissionChip
  permissionOpen?: boolean
}>()
const emit = defineEmits<{ 'update:modelValue': [string]; 'update:mentions': [MentionRef[]]; send: []; stop: []; 'open-permission': [anchor: HTMLElement]; 'open-switch': [anchor: HTMLElement]; 'fill-command': [name: string] }>()
const words = computed(() => chatMessages[locale.value])
const mw = computed(() => chatMentionMessages[locale.value])
const conv = computed(() => convMessages[locale.value])

const input = ref<HTMLTextAreaElement | null>(null)
// 命令模式：支持命令的对话里，正文以 ! 开头。写成一整行才发得出；附件、换行、提到电脑在这个模式里都不用。
const shellMode = computed(() => props.shell === 'ready' && startsShellMode(props.modelValue))
const shellOneLine = computed(() => shellMode.value && shellCommandText(props.modelValue.trim()) === null && /[\r\n]/.test(props.modelValue.trim()))
const shellNoAttach = computed(() => shellMode.value && props.att.items.value.length > 0)
const shellUnsupported = computed(() => props.shell === 'off' && startsShellMode(props.modelValue) && shellCommandText(props.modelValue.trim()) !== null)
const shellReady = computed(() => !shellMode.value || (shellCommandText(props.modelValue.trim()) !== null && !shellNoAttach.value && !tooLong.value))
// 斜杠模式：单行、首词是斜杠命令、没带附件。发送按钮与发送路径不受它影响——斜杠形正文和普通消息一样发，下发方式由服务端定。
const slashHead = computed(() => (shellMode.value || props.att.items.value.length > 0 ? null : slashCommandHead(props.modelValue)))
// 对话命令（conv.command.v1）：清单里的命令由对话页拦下来直接执行；不在清单里的先拦一次（浮层说明，可「作为消息发送」），所以那种斜杠形正文不进斜杠模式行。
const convNames = computed(() => (props.convCommands ?? []).map((c) => c.name))
const slashConv = computed(() => slashHead.value !== null && convNames.value.includes(slashHead.value))
const slashMode = computed(() => slashHead.value !== null && (convNames.value.length === 0 || slashConv.value))
const slashVerified = computed(() => slashHead.value !== null && !!props.slashCommands?.includes(slashHead.value))
const slashHint = computed(() => (slashConv.value ? words.value.commandRunHint.replace('{name}', () => slashHead.value ?? '') : slashVerified.value ? words.value.slashModeHint : words.value.slashModeHintRaw))
const unknownText = computed(() => words.value.commandUnknown.replace('{name}', () => props.unknownCommand ?? ''))
const picker = ref<HTMLInputElement | null>(null)

// @ 提到电脑的全部行为（弹层、插入、整段删除、组字）与新建页输入框共用 useMentionInput。
const mention = useMentionInput({
  input,
  text: () => props.modelValue,
  mentions: () => props.mentions,
  machines: () => props.machines,
  off: () => !!props.blocked || shellMode.value,
  setText: (v) => emit('update:modelValue', v),
  setMentions: (v) => emit('update:mentions', v),
  autogrow: () => autogrow(),
})
const { composing, mirror, model: text, segments, mirrored, groups, flat, active, popOpen, popEmpty, trig, onInput, onCompositionEnd, onHover, onPopClose, pick, syncScroll, refresh } = mention
const items = computed(() => props.att.items.value)
// 附件全部传完才能发（I29）：还在传的等着，没传上去的要先重试或移除；单个失败不牵连其余的。
const attachHold = computed<'uploading' | 'failed' | ''>(() => (props.att.uploading.value ? 'uploading' : props.att.failed.value ? 'failed' : ''))
const sendable = computed(
  () => !props.blocked && !props.sending && !attachHold.value && shellReady.value && (props.modelValue.trim() !== '' || items.value.length > 0),
)
// 右下只有一枚圆按钮：一轮在跑且输入框空着（无字无附件）是停止，其余都是发送；两者永不同时出现。
const hasContent = computed(() => props.modelValue.trim() !== '' || items.value.length > 0)
const stopMode = computed(() => !!props.running && !hasContent.value)
const holdText = computed(() => (attachHold.value === 'uploading' ? words.value.stillUploading : attachHold.value === 'failed' ? words.value.attachBlocked : ''))
const sendTitle = computed(() => holdText.value || words.value.send)
const blockedText = computed(() => (props.blocked === 'offline' ? words.value.offline : props.blocked === 'ended' ? words.value.ended : ''))
const tooLong = computed(() => utf8Bytes(props.modelValue) > DRAFT_MAX_BYTES)
const unsyncedTitle = computed(() => {
  if (props.unsyncedReason === 'conflict') return conv.value.draftConflictTitle
  if (props.unsyncedReason === 'tooLong') return conv.value.draftLocalOnlyTitle
  return conv.value.draftUnsyncedTitle
})

function autogrow() {
  const el = input.value
  if (!el) return
  el.style.height = 'auto'
  el.style.height = `${Math.min(el.scrollHeight, 220)}px`
}
watch(() => props.modelValue, () => void nextTick(autogrow))

const field = ref<HTMLElement | null>(null)
const root = ref<HTMLElement | null>(null)

function onKey(e: KeyboardEvent) {
  if (mention.onKey(e)) return
  if (e.key !== 'Enter' || e.ctrlKey || e.metaKey || e.altKey || mention.imeBusy(e)) return
  // 命令只有一行：命令模式里 Shift+Enter 不换行。
  if (e.shiftKey && !shellMode.value) return
  e.preventDefault()
  if (e.shiftKey) return
  if (sendable.value) emit('send')
}
// 往光标处放一段字（拖进来的路径）：输入框有焦点用光标 / 选区，没有焦点就接在末尾；经 model 写入，已有的「@电脑」跟着平移。
function insertText(piece: string) {
  const el = input.value
  const cur = props.modelValue
  const focused = !!el && document.activeElement === el
  const start = focused ? el.selectionStart : cur.length
  const end = focused ? el.selectionEnd : cur.length
  const r = insertSpaced(cur, start, end, piece)
  text.value = r.text
  void nextTick(() => {
    const box = input.value
    if (!box) return
    box.focus()
    box.setSelectionRange(r.caret, r.caret)
    autogrow()
  })
}
// 撤回的消息放回输入框：输入框是空的直接填入；已有草稿时撤回的正文在前、中间一个换行。光标停在撤回正文的末尾。
// 草稿原有的「@电脑」随正文平移，撤回正文里的「@电脑」按它自己的位置带回。
function restore(piece: string, refs: MentionRef[] = []) {
  if (!piece) return
  const cur = props.modelValue
  const next = cur ? `${piece}\n${cur}` : piece
  const off = piece.length + 1
  const kept = cur ? validRefs(next, validRefs(cur, props.mentions ?? []).map((r) => ({ ...r, start: r.start + off, end: r.end + off }))) : []
  const back = [...validRefs(piece, refs), ...kept].sort((a, b) => a.start - b.start)
  if (back.length || (props.mentions?.length ?? 0)) emit('update:mentions', back)
  emit('update:modelValue', next)
  void nextTick(() => {
    const box = input.value
    if (!box) return
    box.focus()
    box.setSelectionRange(piece.length, piece.length)
    autogrow()
  })
}
defineExpose({ focus: () => input.value?.focus(), insertText, restore })
</script>

<template>
  <div ref="root" class="ccp" :class="{ blocked: !!blocked }" data-testid="chat-composer">
    <p v-if="att.note.value" class="ccp-notice" role="alert" data-testid="chat-composer-notice">{{ att.note.value }}</p>
    <p v-if="att.keepNote.value" class="ccp-soft" role="status" data-testid="chat-composer-keep-note">{{ att.keepNote.value }}</p>
    <AttachmentTray :items="items" :remote="preview" @remove="att.remove" @retry="att.retry" />
    <p v-if="holdText && !blockedText" class="ccp-hint" role="status" data-testid="chat-composer-hold" :data-hold="attachHold">{{ holdText }}</p>
    <p v-if="blockedText" class="ccp-blocked" data-testid="chat-composer-blocked">{{ blockedText }}</p>
    <!-- 有提到时输入框的字交给底下那层高亮来画（插进去的电脑名是蓝色、带浅底）；组字期间高亮层藏起、输入框自己出字。 -->
    <div ref="field" class="ccp-field" :class="{ mirrored }">
      <div v-if="mirrored" ref="mirror" class="ccp-mirror ccp-input" aria-hidden="true" data-testid="chat-composer-mirror">
        <template v-for="(sg, i) in segments" :key="i"><span v-if="sg.m" class="ccp-mention" data-testid="chat-composer-mention">{{ sg.t }}</span><template v-else>{{ sg.t }}</template></template><template v-if="modelValue.endsWith('\n')">&#8203;</template>
      </div>
      <textarea
        ref="input"
        v-model="text"
        class="ccp-input ccp-textarea"
        rows="1"
        :placeholder="shellMode ? words.shellModePlaceholder : mw.placeholder"
        :aria-label="shellMode ? words.shellModePlaceholder : mw.placeholder"
        :class="{ shell: shellMode }"
        role="combobox"
        aria-autocomplete="list"
        :aria-expanded="popOpen"
        :aria-controls="MENTION_LIST_ID"
        :aria-activedescendant="popOpen && flat.length ? mentionOptionId(active) : undefined"
        :disabled="!!blocked"
        data-testid="chat-composer-input"
        @input="onInput"
        @paste="att.onPaste"
        @keydown="onKey"
        @keyup="mention.onKeyup"
        @click="refresh"
        @scroll="syncScroll"
        @compositionstart="composing = true"
        @compositionend="onCompositionEnd"
      ></textarea>
    </div>
    <p v-if="tooLong" class="ccp-hint" role="status" data-testid="chat-composer-too-long">{{ conv.tooLong }}</p>
    <!-- 命令 / 斜杠模式行与命令模式的三条提示：贴在输入框上沿的浮层（不进文档流），出现与消失前后输入框与对话区的位置、高度都不变。 -->
    <div v-if="shellMode || slashMode || shellOneLine || shellNoAttach || shellUnsupported || unknownCommand" class="ccp-mode" data-testid="chat-composer-float">
      <p v-if="shellMode" class="ccp-pop ccp-modeline" data-testid="chat-composer-shell-mode">
        <span class="ccp-chip"><i class="wb-ico" style="--src: url(/icons/chat/terminal.svg)" aria-hidden="true"></i>{{ words.shellModeChip }}</span>
        <span class="ccp-mode-hint">{{ words.shellModeHint }}</span>
      </p>
      <p v-else-if="slashMode" class="ccp-pop ccp-modeline" data-testid="chat-composer-slash-mode" :data-verified="slashVerified ? 'true' : 'false'">
        <span class="ccp-chip"><i class="wb-ico" style="--src: url(/icons/chat/terminal.svg)" aria-hidden="true"></i>{{ words.slashModeChip }}</span>
        <span class="ccp-mode-hint">{{ slashHint }}</span>
      </p>
      <p v-if="unknownCommand" class="ccp-pop ccp-act" role="status" data-testid="chat-composer-command-unknown">
        <span>{{ unknownText }}</span>
        <button v-for="n in convNames" :key="n" type="button" class="ccp-cmd" data-testid="chat-composer-command-chip" @click="emit('fill-command', n)">/{{ n }}</button>
        <span v-if="!convNames.length">{{ words.commandNone }}</span>
        <button type="button" class="ccp-cmd main" data-testid="chat-composer-command-send" :disabled="!sendable" @click="emit('send')">{{ words.commandSendAsMessage }}</button>
      </p>
      <p v-if="shellOneLine" class="ccp-pop" role="status" data-testid="chat-composer-shell-one-line">{{ words.shellOneLine }}</p>
      <p v-if="shellNoAttach" class="ccp-pop" role="status" data-testid="chat-composer-shell-no-attach">{{ words.shellNoAttach }}</p>
      <p v-if="shellUnsupported" class="ccp-pop" role="status" data-testid="chat-composer-shell-unsupported">{{ words.shellUnsupportedHint }}</p>
    </div>
    <div class="ccp-bar">
      <button
        type="button"
        class="ccp-icon"
        :aria-label="words.attach"
        :title="words.attach"
        :disabled="!!blocked || shellMode"
        data-testid="chat-composer-attach"
        @click="picker?.click()"
      >
        <i class="wb-ico" style="--src: url(/icons/chat/plus.svg)" aria-hidden="true"></i>
      </button>
      <input ref="picker" type="file" multiple hidden data-testid="chat-composer-file" @change="att.onPick" />
      <component
        :is="permission.clickable ? 'button' : 'span'"
        v-if="permission"
        :type="permission.clickable ? 'button' : undefined"
        class="ccp-perm"
        :class="[`st-${permission.state}`, { pick: permission.clickable }]"
        :title="permission.title"
        :role="permission.clickable ? undefined : 'img'"
        :aria-label="permission.title"
        :aria-haspopup="permission.clickable ? 'dialog' : undefined"
        :aria-expanded="permission.clickable ? !!permissionOpen : undefined"
        data-testid="chat-permission"
        :data-state="permission.state"
        @click="permission.clickable && emit('open-permission', $event.currentTarget as HTMLElement)"
      >
        <i class="wb-ico" :style="{ '--src': permission.state === 'applying' ? 'url(/icons/wb/reload.svg)' : 'url(/icons/wb/shield.svg)' }" aria-hidden="true"></i>
        <span class="ccp-perm-t"><span v-if="permission.prefix" class="ccp-perm-p">{{ permission.prefix }}</span>{{ permission.label }}</span>
        <i v-if="permission.state === 'queued'" class="ccp-perm-dot" aria-hidden="true"></i>
      </component>
      <span
        v-if="syncState === 'unsynced'"
        class="ccp-unsynced"
        :title="unsyncedTitle"
        :data-reason="unsyncedReason ?? 'offline'"
        data-testid="chat-draft-unsynced"
      >{{ unsyncedReason === 'tooLong' ? conv.draftLocalOnly : conv.draftUnsynced }}</span>
      <span class="ccp-gap"></span>
      <button
        v-if="modelLabel && switchEntry && switchEntry !== 'hidden'"
        type="button"
        class="ccp-model ccp-model-btn"
        :class="{ off: switchEntry !== 'ready' }"
        :disabled="switchEntry !== 'ready'"
        :aria-haspopup="switchEntry === 'ready' ? 'dialog' : undefined"
        :aria-expanded="switchEntry === 'ready' ? !!switchOpen : undefined"
        :aria-description="switchEntry !== 'ready' ? switchTitle : undefined"
        :title="[switchTitle, modelTitle].filter(Boolean).join('\n')"
        data-testid="chat-model"
        @click="emit('open-switch', $event.currentTarget as HTMLElement)"
      >
        <span class="ccp-model-t">{{ modelLabel }}</span>
        <i class="wb-ico ccp-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
      </button>
      <span v-else-if="modelLabel" class="ccp-model" :title="modelTitle || words.model" data-testid="chat-model">{{ modelLabel }}</span>
      <button
        type="button"
        class="ccp-round"
        :class="stopMode ? 'stop' : 'send'"
        :disabled="stopMode ? false : !sendable"
        :aria-busy="stopMode ? undefined : sending"
        :aria-label="stopMode ? words.stop : sendTitle"
        :title="stopMode ? words.stop : sendTitle"
        :data-testid="stopMode ? 'chat-stop' : 'chat-send'"
        @click="stopMode ? emit('stop') : emit('send')"
      >
        <i class="wb-ico" :style="{ '--src': stopMode ? 'url(/icons/chat/stop.svg)' : 'url(/icons/chat/send.svg)' }" aria-hidden="true"></i>
      </button>
    </div>
    <MentionPopover
      :open="popOpen"
      :anchor="root"
      :groups="groups"
      :query="trig?.query ?? ''"
      :active="active"
      :empty="popEmpty"
      @pick="pick"
      @hover="onHover"
      @close="onPopClose"
    />
  </div>
</template>

<style scoped>
.ccp {
  position: relative; display: flex; flex-direction: column; gap: 6px; padding: 10px 10px 8px 14px; border: 1px solid var(--line);
  border-radius: 22px; background: var(--paper-2); box-shadow: 0 4px 18px rgba(var(--shadow-rgb), .07);
  transition: border-color .15s, box-shadow .15s;
}
.ccp:focus-within { border-color: var(--azure-soft); }
:global(.chat-dropping) .ccp { border-color: var(--azure); box-shadow: 0 0 0 3px var(--azure-wash); }
.ccp-notice { margin: 0; font-size: 12px; color: var(--verm-ink); }
/* 提醒不是失败：次要字色 + 前置琥珀小点（与「没成功」的提示同一方案）。 */
.ccp-soft { margin: 0; font-size: 12px; color: var(--ink-2); }
.ccp-soft::before { content: ""; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; background: var(--gold); vertical-align: 1px; }
.ccp-blocked, .ccp-hint { margin: 0; font-size: 12.5px; color: var(--ink-2); }
/* 浮层气泡：绝对定位在输入框上沿之上，不占文档流。 */
.ccp-mode { position: absolute; left: 12px; right: 12px; bottom: calc(100% + 6px); z-index: 5; display: flex; flex-direction: column; align-items: flex-start; gap: 4px; pointer-events: none; }
.ccp-pop { margin: 0; max-width: 100%; padding: 6px 12px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); box-shadow: 0 4px 18px rgba(var(--shadow-rgb), .12); font-size: 12.5px; line-height: 1.45; color: var(--ink-2); overflow-wrap: anywhere; }
.ccp-act { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; pointer-events: auto; }
.ccp-cmd { padding: 1px 10px; font: inherit; font-size: 12px; color: var(--azure-ink); background: var(--azure-wash); border: 0; border-radius: 10px; cursor: pointer; }
.ccp-cmd.main { color: var(--paper-2); background: var(--ink); }
.ccp-cmd:disabled { opacity: .5; cursor: not-allowed; }
.ccp-cmd:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.ccp-input {
  width: 100%; min-height: 26px; max-height: 220px; padding: 2px 4px 0 0; border: none; outline: none; resize: none;
  background: transparent; font: inherit; font-size: 14.5px; line-height: 1.55; color: var(--ink);
}
.ccp-input::placeholder { color: var(--ink-faint); }
/* 命令模式：正文等宽，上面一行小签 + 一句说明（不靠颜色一个维度区分，签里有字有图标）。 */
.ccp-textarea.shell { font-family: var(--mono); font-size: 13.5px; }
.ccp-chip { display: inline-flex; align-items: center; gap: 5px; padding: 1px 9px 1px 7px; border-radius: 10px; background: var(--azure-wash); color: var(--azure-ink); font-size: 12px; }
.ccp-chip .wb-ico { width: 13px; height: 13px; }
.ccp-modeline { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; }
.ccp-mode-hint { min-width: 0; overflow-wrap: anywhere; }
/* 输入框与底下那层高亮叠在一起：字由高亮层画，输入框只出光标与选中的那一段。 */
.ccp-field { position: relative; display: grid; }
.ccp-field > * { grid-area: 1 / 1; }
/* 长到出滚动条时两层的可用宽度要一样，折行才对得上：高亮层同样留滚动条（和输入框的叠在一起，位置随 syncScroll 同步）。 */
.ccp-mirror { overflow-x: hidden; overflow-y: auto; white-space: pre-wrap; overflow-wrap: anywhere; pointer-events: none; height: auto; max-height: 220px; }
.ccp-textarea { overflow-wrap: anywhere; }
.ccp-field.mirrored .ccp-textarea { color: transparent; caret-color: var(--ink); }
/* 选中反色：字由输入框自己画，实底盖住底下那层。留 1% 透明：不透明的选中底色会被 Chrome 自动调成半透明。 */
.ccp-textarea::selection { color: var(--paper-2); background: color-mix(in srgb, var(--ink) 99%, transparent); }
.ccp-mention { color: var(--azure-ink); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.ccp-bar { display: flex; align-items: center; gap: 6px; min-width: 0; margin-left: -6px; }
.ccp-gap { flex: 1; min-width: 4px; }
.ccp-icon, .ccp-round {
  flex: none; display: inline-flex; align-items: center; justify-content: center; width: 32px; height: 32px; padding: 0;
  border: none; border-radius: 50%; background: transparent; color: var(--ink-2); cursor: pointer;
}
.ccp-icon .wb-ico { width: 18px; height: 18px; }
.ccp-icon:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.ccp-icon:disabled { opacity: .5; cursor: not-allowed; }
/* 权限：类名不带 btn，全站按钮样式会把它撑高、输入框跟着变高。窄屏只截断档名，盾牌与发送按钮不动。 */
.ccp-perm { display: inline-flex; align-items: center; gap: 5px; min-width: 28px; height: 28px; padding: 0 8px; border: 0; border-radius: 14px; background: transparent; font: inherit; font-size: 12.5px; color: var(--ink-2); white-space: nowrap; overflow: hidden; flex: 0 1 auto; }
.ccp-perm .wb-ico { flex: none; width: 14px; height: 14px; }
.ccp-perm.pick { cursor: pointer; }
.ccp-perm.pick:hover, .ccp-perm[aria-expanded='true'] { background: var(--paper-3); color: var(--ink); }
.ccp-perm:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.ccp-perm-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.ccp-perm-p { white-space: pre; color: var(--ink-faint); }
.ccp-perm-dot { flex: none; width: 6px; height: 6px; border-radius: 50%; background: var(--gold); }
.ccp-perm.st-applying .wb-ico { animation: ccp-spin 1.2s linear infinite; }
.ccp-perm.st-blocked { opacity: .65; }
@keyframes ccp-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .ccp-perm.st-applying .wb-ico { animation: none; } }
.ccp-bar { container-type: inline-size; }
@container (max-width: 420px) { .ccp-perm { flex-shrink: 0; max-width: 42cqw; padding: 0 6px; } .ccp-perm ~ .ccp-model { max-width: 40cqw; } }
.ccp-model { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; padding: 0 6px; font-size: 12.5px; color: var(--ink-2); }
.ccp-model-btn { display: inline-flex; align-items: center; gap: 4px; height: 28px; border: 0; border-radius: 14px; background: transparent; font: inherit; font-size: 12.5px; color: var(--ink-2); cursor: pointer; }
.ccp-model-btn:hover:not(:disabled), .ccp-model-btn[aria-expanded='true'] { background: var(--paper-3); color: var(--ink); }
.ccp-model-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.ccp-model-btn.off { cursor: not-allowed; opacity: .6; }
.ccp-model-t { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ccp-caret { flex: none; width: 12px; height: 12px; }
.ccp-unsynced { flex: none; padding: 0 8px; font-size: 12px; color: var(--gold-ink); }
.ccp-round.send { background: var(--ink); color: var(--paper-2); }
.ccp-round.send:disabled { background: var(--line); color: var(--paper-2); cursor: not-allowed; }
.ccp-round.send .wb-ico, .ccp-round.stop .wb-ico { width: 17px; height: 17px; }
.ccp-round { transition: background-color .12s, color .12s; }
/* 停止是警示动作：用站内现有的朱红（--vermilion），不新造色；位置、大小与发送同一枚，切换不跳位。 */
.ccp-round.stop { background: var(--vermilion); color: #fff; }
.ccp-round.stop:hover { background: color-mix(in srgb, var(--vermilion) 85%, #000); }
@media (prefers-reduced-motion: reduce) { .ccp-round { transition: none; } }
:root[data-theme='dark'] .ccp { box-shadow: none; }
</style>
