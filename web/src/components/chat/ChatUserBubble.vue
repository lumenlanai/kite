<script setup lang="ts">
// 你发出的一条消息：靠右一枚气泡；附件卡片在气泡上方，与输入框里那张同一种卡，一次发送只出现一份。
// 送达状态只说用户看得见、并能采取行动的原因：等你先回答上面的问题 / 终端这会儿接收不了输入 / 没送到……（排队不说，见 chatDeliveryText.ts）
import { computed, inject, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { interpolate, locale, t } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'
import ViewerOverlay from '../ViewerOverlay.vue'
import { anchorOf, type DialogAnchor } from '../../lib/dialogMotion'
import { copyText } from '../../util/clipboard'
import AttachmentCard from '../attachments/AttachmentCard.vue'
import FileCard from './FileCard.vue'
import ChatVideoCard from './ChatVideoCard.vue'
import { chatVideoKey } from './chatVideos'
import { videoSubline } from './fileCardText'
import ChatShellBlock from './ChatShellBlock.vue'
import { fileProbeKey, type FileView } from './useFileProbe'
import { fileFormatOf } from '../../util/fileFormat'
import { FORCE_NOT_STOPPED_REASON } from '../../util/deliveryModel'
import { DELIVER_REASON_START_UNCONFIRMED, DELIVER_REASON_WAITING_TOOL } from '../../wire/events'
import { slashCommandHead } from '../../util/shellCommand'
import { chatImageViewerKey } from './chatImages'
import { deliveryStateText, deliveryTone, isHostedUnavailable } from './chatDeliveryText'
import { codexQuestionReplyText } from './codexQuestionReplyText'
import { expandWireText, hasWireToken, mentionSegments, wireToDisplay } from './mention/mentionText'
import type { ChatAttachment, ChatEntry, KeyFill } from './chatTypes'

type UserEntry = Extract<ChatEntry, { kind: 'user' }>
const props = defineProps<{
  entry: UserEntry
  showDelivered?: boolean
  keyFill?: KeyFill
  /** 强制送达按钮（只给已交出、还没读的最新一条：智能体自己排队的或钩子待取的）：available = 能点；busy = 正在强制送达（置灰）；缺省 / none = 不出现。 */
  force?: 'none' | 'available' | 'busy'
  /** 排队里不止一句：按钮写「全部强制送达」。 */
  forceAll?: boolean
  managedQueue?: boolean
  /** 撤回排队（对话级，与强制送达挂在同一条上）：available = 能点；busy = 正在撤回或正在强制送达；缺省 / none = 不出现。 */
  queueWithdraw?: 'none' | 'available' | 'busy'
  /** 输入框里有没发的话或附件：「放回输入框」置灰并说明。 */
  putBackBlocked?: boolean
  /** 这台电脑上的云鸢太旧、没有终端方式：命令块里不给「到终端查看」。 */
  geekless?: boolean
}>()
const emit = defineEmits<{ retry: []; update: []; withdraw: []; stop: []; fillKey: [action: 'setup' | 'replace']; force: []; putBack: []; geek: [] }>()
// 用户运行的命令：记录里认出来的（entry.shell）或本机刚发出的（entry.shellCommand）都画命令块，不画文字气泡。
const isShell = computed(() => !!props.entry.shell || !!props.entry.shellCommand)
// 按正文中的命令块或斜杠命令判断消息类型，避免刷新前后不一致。
const commandKind = computed<'shell' | 'slash' | undefined>(() => (isShell.value ? 'shell' : slashCommandHead(props.entry.text) !== null ? 'slash' : undefined))
const words = computed(() => chatMessages[locale.value])
// 附件卡：图片点开看大图（这一条消息里的几张图是一组，左右键在组里切换）；其它文件点开是文件预览。
// 图片的预览地址：发送者本页有对象地址就用它，否则向会话所在那台电脑取（滚进视野才取）。
const viewer = inject(chatImageViewerKey, null)
const asFile = (a: ChatAttachment) => a.deliveredAs === 'as_file'
const isImage = (a: ChatAttachment) => a.kind === 'image' && !asFile(a)
const urlOf = (a: ChatAttachment) => a.url ?? viewer?.urlOf(a.path)
const images = computed(() =>
  props.entry.attachments.filter((a) => isImage(a) && urlOf(a)).map((a) => ({ url: urlOf(a)!, name: a.name })),
)
const root = ref<HTMLElement | null>(null)
let io: IntersectionObserver | null = null
function wantImages() {
  const need = props.entry.attachments.filter((a) => isImage(a) && !a.url).map((a) => a.path)
  if (need.length) viewer?.want(need)
}
onMounted(() => {
  if (!viewer || !props.entry.attachments.some((a) => isImage(a) && !a.url)) return
  if (typeof IntersectionObserver === 'undefined' || !root.value) return wantImages()
  io = new IntersectionObserver((hits) => {
    if (!hits.some((h) => h.isIntersecting)) return
    io?.disconnect()
    io = null
    wantImages()
  })
  io.observe(root.value)
})
// 记录刷新后附件多了 / 变了（本机发送那条被记录里的换掉）：没取过的再看一眼。
watch(() => props.entry.attachments.map((a) => a.path).join('|'), () => { if (!io) wantImages() })
onBeforeUnmount(() => io?.disconnect())
function view(a: ChatAttachment, e: MouseEvent) {
  const url = urlOf(a)
  const i = images.value.findIndex((x) => x.url === url)
  if (viewer && i >= 0) viewer.open(images.value, i, e)
}
const viewable = (a: ChatAttachment) => !!viewer && !!urlOf(a)

// 其余文件是文件卡：状态、点开、下载与智能体引用的文件完全相同；整条消息进入视野时一起问。
const probe = inject(fileProbeKey, null)
const fileOf = (a: ChatAttachment) => ({ name: a.name, path: a.path, format: a.format || fileFormatOf(a.name), kind: 'file' as const })
const probeView = (a: ChatAttachment): FileView => probe?.view(a.path) ?? { state: 'unknown' }
let stopProbe: (() => void)[] = []
function watchFiles() {
  for (const stop of stopProbe) stop()
  stopProbe = []
  if (!probe || !root.value) return
  for (const a of props.entry.attachments) if (!isImage(a)) stopProbe.push(probe.observe(root.value, a.path))
}
onMounted(watchFiles)
watch(() => props.entry.attachments.map((a) => a.path).join('|'), () => void nextTick(watchFiles))
onBeforeUnmount(() => {
  for (const stop of stopProbe) stop()
})

// 视频附件画成视频卡：进入视野才取首帧，一次一个（chatVideos）；文件状态仍由上面的 probe 盯。
const videos = inject(chatVideoKey, null)
const isVideo = (a: ChatAttachment) => !isImage(a) && (fileFormatOf(a.name) === 'video' || (a.mime ?? '').startsWith('video/'))
const videoView = (a: ChatAttachment) => videos!.view(a.path)
const videoSub = (a: ChatAttachment) => videoSubline({ state: probeView(a).state, frame: videoView(a).frame, size: a.size ?? probeView(a).size })
const videoPlayable = (a: ChatAttachment) => !!videoView(a).local || probeView(a).state === 'ok'
let stopVideos: (() => void)[] = []
function watchVideos() {
  for (const stop of stopVideos) stop()
  stopVideos = []
  if (!videos || !root.value) return
  for (const a of props.entry.attachments) {
    if (!isVideo(a)) continue
    stopVideos.push(videos.observe(root.value, a.path, () => ({ name: a.name, size: a.size ?? probeView(a).size, state: probeView(a).state, onMissing: () => probe?.markMissing(a.path) })))
  }
}
onMounted(watchVideos)
// 文件状态变了（问到了 / 离线 / 上线）要重新判断取不取首帧。
watch(() => props.entry.attachments.map((a) => a.path + (isVideo(a) ? probeView(a).state : '')).join('|'), () => void nextTick(watchVideos))
onBeforeUnmount(() => {
  for (const stop of stopVideos) stop()
})

// 提到电脑的高亮只从记下来的原文（含占位）来：占位显示成「@名字」。与记录里的正文对不上（不该发生）就当普通文字，不在正文里按名字回找。
const segments = computed(() => {
  const wire = props.entry.mentionText
  if (!wire || !hasWireToken(wire) || expandWireText(wire).trim() !== props.entry.text.trim()) return null
  const shown = wireToDisplay(wire)
  return mentionSegments(shown.text, shown.refs)
})
// 气泡里显示的正文：提问卡点选后代发的作答显示成「题目 → 答案」，其余原样。
const shownText = computed(() => codexQuestionReplyText(props.entry.text))
const fullText = computed(() => segments.value ? segments.value.map((s) => s.t).join('') : shownText.value)
// 按实际换行后的高度判断；窄屏、字体和正文变化都会重新量，不拿字数猜行数。
const textEl = ref<HTMLElement | null>(null)
const overflowing = ref(false)
let textObserver: ResizeObserver | null = null
function measureText() {
  const el = textEl.value
  overflowing.value = !!el && el.scrollHeight > el.clientHeight + 1
}
onMounted(() => {
  measureText()
  if (typeof ResizeObserver !== 'undefined' && textEl.value) {
    textObserver = new ResizeObserver(measureText)
    textObserver.observe(textEl.value)
  }
})
watch(fullText, () => void nextTick(measureText))
onBeforeUnmount(() => textObserver?.disconnect())
const textOpen = ref(false)
const textAnchor = ref<DialogAnchor | null>(null)
const copied = ref<'idle' | 'ok' | 'failed'>('idle')
function openText(e: MouseEvent) {
  textAnchor.value = anchorOf(e)
  copied.value = 'idle'
  textOpen.value = true
}
async function copyFullText() {
  copied.value = await copyText(fullText.value) ? 'ok' : 'failed'
}
const state = computed(() => props.entry.delivery)
// 一键使用的云电脑：没有密钥可填，缺密钥与托管通道不可用都只给「再发一次」。
const hosted = computed(() => !!props.keyFill?.hosted && state.value === 'failed' && isHostedUnavailable(props.entry.deliveryReason))
// 命令类：记录里已经认下的命令（entry.shell）由命令块自己说状态与结果，不再写「已送达」那一行；命令类任何状态都不给「再发一次」（再发一次会再运行一遍）。
const stateText = computed(() => deliveryStateText(locale.value, state.value, { showDelivered: props.showDelivered && !props.entry.shell, fromTerminal: props.entry.source === 'terminal', reason: props.entry.deliveryReason, queuedUntil: props.entry.queuedUntil, hosted: hosted.value, command: commandKind.value }))
// 强制送达是按对话的（原生能力一次送出排队里的全部），按钮只挂在排队中的最后一条上；说明同时做 title 与 aria-describedby。
const showForce = computed(() => (state.value === 'native_queued' || (state.value === 'unread' && props.entry.deliveryReason === DELIVER_REASON_WAITING_TOOL)) && (props.force === 'available' || props.force === 'busy'))
const forceText = computed(() => (props.force === 'busy' ? words.value.delForcing : words.value.delForce))
const resendHintId = computed(() => `cub-resend-hint-${props.entry.id}`)
const hintId = computed(() => `cub-force-hint-${props.entry.id}`)
// 撤回排队：Claude 只能把排队整体弹回，所以排队里的全部退回待发送（用户 2026-11-07 定），按钮写明去向。
const showQueueWithdraw = computed(() => state.value === 'native_queued' && (props.queueWithdraw === 'available' || props.queueWithdraw === 'busy'))
const queueWithdrawText = computed(() => (props.queueWithdraw === 'busy' ? words.value.delQueueWithdrawing : props.forceAll ? words.value.delQueueWithdrawAll : words.value.delQueueWithdraw))
const queueWithdrawHint = computed(() => props.managedQueue ? words.value.delQueueWithdraw : words.value.delQueueWithdrawHint)
const withdrawHintId = computed(() => `cub-qw-hint-${props.entry.id}`)
// 会话发来的消息只说来源会话的名称或角色（主持 / 成员）；没有可读名称就按角色说，绝不显示账号编号，
// 角色也不明（系统发的）就不挂这一行。
const fromText = computed(() => {
  const { kind, name, role } = props.entry.sender
  if (kind !== 'session') return ''
  const n = name.trim()
  if (role === 'host') return words.value.fromHost
  if (n) return interpolate(words.value.fromSession, { name: n })
  if (role === 'member') return words.value.fromMember
  return role === 'session' ? words.value.fromOtherSession : ''
})
const showKept = computed(() => state.value === 'not_confirmed' && !!props.entry.keptForResend && !!props.entry.deliveryId)
// 对话刚启动时没能确认的：那段话可能就停在终端的输入框里，先去终端看，不给「再发一次」。
const checkTerminal = computed(() => props.entry.deliveryReason === DELIVER_REASON_START_UNCONFIRMED)
const showKeptText = computed(() => (checkTerminal.value ? words.value.delStartUnconfirmedHint : commandKind.value === 'shell' ? words.value.delShellNotConfirmedHint : commandKind.value === 'slash' ? words.value.delSlashNotConfirmedHint : words.value.delNotConfirmedHint))
const putBackId = computed(() => `cub-putback-hint-${props.entry.id}`)
const tone = computed(() => deliveryTone(state.value))
// DeepSeek 这一轮没处理成：缺密钥 → 「填写密钥 / 更换」；其它错误 → 「再发一次」；其余没送到仍是「重试」。
const keyMissing = computed(() => state.value === 'failed' && props.entry.deliveryReason === 'key_missing' && !hosted.value)
const agentError = computed(() => state.value === 'failed' && props.entry.deliveryReason === 'agent_error')
const fillAction = computed(() => (keyMissing.value ? props.keyFill?.action ?? null : null))
// 缺密钥时「再发一次」跟「填写密钥」并排给；密钥还没填好就置灰并说明（填好之后才发得出去）。
const resendNeedsKey = computed(() => keyMissing.value && !props.keyFill?.bound)
function onFillKey() {
  if (fillAction.value) emit('fillKey', fillAction.value)
}
const keyWords = useAgentKeyWords(() => props.keyFill?.agent ?? '')
const keyActionText = computed(() => (fillAction.value === 'replace' ? keyWords.value.act.replace : keyWords.value.act.setup))
const keyBlockedText = computed(() => (keyMissing.value && props.keyFill?.blocked ? keyWords.value.rows.savedKeyUnavailable : ''))
</script>

<template>
  <div ref="root" class="cub" data-testid="chat-user" :data-delivery="state ?? ''">
    <div v-if="entry.attachments.length" class="cub-atts" data-testid="chat-user-attachments">
      <div v-for="a in entry.attachments" :key="a.path" class="cub-att">
        <AttachmentCard v-if="isImage(a)" :name="a.name" :url="urlOf(a)" :mime="a.mime" :size="a.size" :viewable="viewable(a)" @view="(e) => view(a, e)" />
        <ChatVideoCard
          v-else-if="videos && isVideo(a)"
          :name="a.name"
          :size="a.size"
          format="video"
          :subline="videoSub(a)"
          :state="probeView(a).state"
          :view="videoView(a)"
          :playable="videoPlayable(a)"
          :download-phase="probe?.downloadPhase(a.path)"
          @play="(e) => videos?.open(a.path, e)"
          @download="probe?.download(a.path)"
          @media="(ev) => videos?.report(a.path, ev)"
        />
        <FileCard
          v-else
          :file="fileOf(a)"
          layout="block"
          :state="probeView(a).state"
          :size="a.size"
          :machine-name="probe?.machineName()"
          :download-phase="probe?.downloadPhase(a.path)"
          @open="(e) => probe?.open(a.path, e)"
          @download="probe?.download(a.path)"
        />
        <span v-if="a.deliveredAs === 'as_file'" class="cub-asfile" data-testid="chat-user-as-file">{{ words.sentAsFile }}</span>
      </div>
    </div>
    <p v-if="fromText" class="cub-from" data-testid="chat-user-from">{{ fromText }}</p>
    <ChatShellBlock v-if="isShell" :shell="entry.shell" :command="entry.shellCommand" :can-open-terminal="!geekless" @open-terminal="emit('geek')" />
    <div v-else-if="entry.text" class="cub-bubble">
      <div ref="textEl" class="cub-text" data-testid="chat-user-text"><template v-if="segments"><template v-for="(sg, i) in segments" :key="i"><span v-if="sg.m" class="cub-mention" data-testid="chat-user-mention">{{ sg.t }}</span><template v-else>{{ sg.t }}</template></template></template><template v-else>{{ shownText }}</template></div>
      <button v-if="overflowing" type="button" class="cub-more" aria-haspopup="dialog" data-testid="chat-user-more" @click="openText">{{ words.userMore }}</button>
    </div>
    <ViewerOverlay :open="textOpen" :anchor="textAnchor" :label="words.userFullText" testid="chat-user-full" @close="textOpen = false">
      <section class="cub-full">
        <header class="cub-full-head"><h2>{{ words.userFullText }}</h2><button type="button" class="cub-copy" data-testid="chat-user-copy" @click="copyFullText">{{ copied === 'ok' ? t('common.copied') : t('common.copy') }}</button></header>
        <p v-if="copied === 'failed'" class="cub-copy-error" role="status">{{ t('common.copyFailed') }}</p>
        <div class="cub-full-text" tabindex="0" :aria-label="words.userFullText" data-testid="chat-user-full-text">{{ fullText }}</div>
      </section>
    </ViewerOverlay>
    <p v-if="stateText" class="cub-state" :class="tone" role="status" data-testid="chat-user-delivery">
      {{ stateText }}
      <button v-if="state === 'needs_update'" type="button" class="cub-retry" data-testid="chat-user-update" @click="emit('update')">{{ words.updateMachine }}</button>
      <button v-if="fillAction" type="button" class="cub-retry" data-testid="chat-user-fill-key" @click="onFillKey">{{ keyActionText }}</button>
      <template v-if="keyMissing">
        <button type="button" class="cub-retry" :disabled="resendNeedsKey" :aria-describedby="resendNeedsKey ? resendHintId : undefined" data-testid="chat-user-retry" @click="emit('retry')">{{ words.delSendAgain }}</button>
        <span v-if="resendNeedsKey" :id="resendHintId" class="cub-note" data-testid="chat-user-resend-needs-key">{{ words.delSendAgainNeedsKey }}</span>
      </template>
      <button v-else-if="state === 'failed' || state === 'needs_update'" type="button" class="cub-retry" data-testid="chat-user-retry" @click="emit('retry')">{{ agentError || hosted ? words.delSendAgain : words.retry }}</button>
      <!-- 每种状态至多一个动作，紧跟在那句话后面：正在送达、还在排队、或交出去满 5 分钟没回应的能撤回（撤不回时那句话改说「已经送到，撤不回了」）；交出去很久没回应的还能停这一轮。
           可能已经发出、没能确认的只说那句话：服务端还不能让这种记录给新的一次发送让位，再发一次会被当成已经重发过。 -->
      <button v-if="state === 'unread' || state === 'waiting_turn' || state === 'waiting_turn_no_interject' || state === 'waiting_previous' || (entry.writtenWithdrawable && state !== 'written_locked')" type="button" class="cub-retry" data-testid="chat-user-withdraw" @click="emit('withdraw')">{{ words.delWithdraw }}</button>
      <button v-if="state === 'written_long'" type="button" class="cub-retry" data-testid="chat-user-stop" @click="emit('stop')">{{ words.delStopTurn }}</button>
      <!-- 排队中的消息：撤回 = 排队里的全部退回待发送；强制送达 = 全部立刻送进去。两者都是对话级的，只挂在最后一条上，说明写明后果。 -->
      <template v-if="showQueueWithdraw">
        <button type="button" class="cub-retry cub-force" :disabled="queueWithdraw === 'busy'" :title="queueWithdrawHint" :aria-describedby="withdrawHintId" data-testid="chat-user-queue-withdraw" :data-busy="queueWithdraw === 'busy' ? true : undefined" @click="emit('withdraw')">{{ queueWithdrawText }}</button>
        <span :id="withdrawHintId" class="cub-hint">{{ queueWithdrawHint }}</span>
      </template>
      <template v-if="showForce">
        <button type="button" class="cub-retry cub-force" :disabled="force === 'busy'" :title="words.delForceHint" :aria-describedby="hintId" data-testid="chat-user-force" :data-busy="force === 'busy' ? true : undefined" @click="emit('force')">{{ forceText }}</button>
        <span :id="hintId" class="cub-hint">{{ words.delForceHint }}</span>
      </template>
    </p>
    <!-- 没能确认、原文还在：说清原文留着，给再发一次、放回输入框；输入框不空时放回置灰并说明（不覆盖没发的话）。 -->
    <template v-if="showKept">
      <p class="cub-state" data-testid="chat-user-kept-hint">{{ showKeptText }}</p>
      <p class="cub-state cub-kept-actions">
        <button v-if="!commandKind && !checkTerminal" type="button" class="cub-retry" data-testid="chat-user-resend" @click="emit('retry')">{{ words.delSendAgain }}</button>
        <button v-else-if="!geekless" type="button" class="cub-retry" data-testid="chat-user-open-terminal" @click="emit('geek')">{{ words.delOpenTerminal }}</button>
        <button type="button" class="cub-retry" :disabled="putBackBlocked" :aria-describedby="putBackBlocked ? putBackId : undefined" data-testid="chat-user-put-back" @click="emit('putBack')">{{ words.delPutBack }}</button>
      </p>
      <p v-if="putBackBlocked" :id="putBackId" class="cub-state" data-testid="chat-user-put-back-needs-empty">{{ words.delPutBackNeedsEmpty }}</p>
    </template>
    <p v-if="state === 'native_queued' && entry.deliveryReason === FORCE_NOT_STOPPED_REASON" class="cub-state warn" role="status" data-testid="chat-user-force-not-stopped">{{ words.delForceNotStopped }}</p>
    <p v-if="keyBlockedText" class="cub-state warn" role="status" data-testid="chat-user-key-blocked">{{ keyBlockedText }}</p>
  </div>
</template>

<style scoped>
.cub { display: flex; flex-direction: column; align-items: flex-end; gap: 6px; min-width: 0; margin: 6px 0 2px; }
.cub-atts { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 6px; max-width: 100%; }
.cub-att { display: flex; flex-direction: column; align-items: flex-end; gap: 2px; min-width: 0; max-width: 100%; }
.cub-asfile { font-size: 11.5px; color: var(--ink-faint); }
.cub-bubble {
  max-width: min(78%, 560px); padding: 9px 14px; border-radius: 16px; background: var(--paper-3); color: var(--ink);
  font-size: 14px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere;
}
.cub-text { max-height: 19.2em; overflow: hidden; }
.cub-more, .cub-copy { min-height: 32px; border: 0; background: none; color: var(--azure-ink); font: inherit; cursor: pointer; }
.cub-more { display: block; margin-top: 6px; padding: 0; font-size: 13px; }
.cub-more:focus-visible, .cub-copy:focus-visible, .cub-full-text:focus-visible { outline: 2px solid var(--azure-ink); outline-offset: 2px; }
.cub-full { display: flex; flex-direction: column; box-sizing: border-box; width: min(760px, calc(100vw - 32px)); max-height: calc(100dvh - 112px); min-height: 0; border: 1px solid var(--line); border-radius: 16px; background: var(--paper-2); color: var(--ink); box-shadow: 0 10px 40px rgba(var(--shadow-rgb), .18); }
.cub-full-head { display: flex; align-items: center; justify-content: space-between; gap: 16px; padding: 12px 18px; border-bottom: 1px solid var(--line); }
.cub-full-head h2 { margin: 0; font-size: 15px; font-weight: 600; }
.cub-full-text { min-height: 0; padding: 18px; overflow-y: auto; overscroll-behavior: contain; white-space: pre-wrap; overflow-wrap: anywhere; user-select: text; font-size: 14px; line-height: 1.6; }
.cub-copy-error { margin: 8px 18px 0; font-size: 12px; color: var(--verm-ink); }
.cub-mention { color: var(--azure-ink); background: var(--azure-wash); border-radius: 4px; box-shadow: 0 0 0 1px var(--azure-wash); }
.cub-from { margin: 0 0 -2px; font-size: 12px; color: var(--ink-faint); }
.cub-state { display: inline-flex; flex-wrap: wrap; justify-content: flex-end; align-items: center; gap: 12px 6px; margin: 0; font-size: 12px; color: var(--ink-faint); text-align: right; }
.cub-state.wait { color: var(--gold-ink); }
.cub-state.warn { color: var(--verm-ink); }
.cub-retry {
  /* 点按范围加大到指尖可点（≥28px 高），负外距让版面保持原样 */
  padding: 6px 8px; margin: -6px -8px; border: none; background: none; font: inherit; color: var(--azure-ink); text-decoration: underline;
  text-underline-offset: 3px; cursor: pointer; white-space: nowrap;
}
.cub-kept-actions { gap: 12px 16px; }
.cub-retry:disabled { color: var(--ink-faint); text-decoration: none; cursor: default; }
.cub-force { min-height: 28px; box-sizing: border-box; }
/* 撤回与强制送达并排：两边各有 8px 的点按外扩，按原负外距会叠在一起（点撤回的末尾会按到强制送达）；后一个让开到点按范围刚好相接。
   窄屏折成两行时上下各外扩 6px，所以行距取 12px（.cub-state 的 gap）。 */
.cub-hint + .cub-force { margin-left: 2px; }
.cub-force:disabled { color: var(--ink-faint); text-decoration: none; cursor: default; }
.cub-note { font-size: 12px; color: var(--ink-faint); }
.cub-hint { position: absolute; width: 1px; height: 1px; margin: -1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; }
</style>
