<script setup lang="ts">
// 对话页：把会话的统一对话记录、本机发出的消息、草稿、附件、停止和回答接到版面（ChatView）与输入框（ChatComposer）上。
//   · 记录只读 conv store（daemon 从智能体自己的对话记录投影出来的）；本机刚发出、记录里还没出现的消息按送达编号补在最后，
//     记录里一出现同一个送达编号就换成记录那一条，一次发送只有一个气泡。
//   · 读不到的原因按码如实说（电脑不在线 / 会话已结束 / 这个智能体只能在极客模式里用），码不外露。
//   · 网页发的话一律交给服务端的排队入口：智能体正在跑一轮就先进输入框上方的排队条（ChatStaged，服务端那一份），这一轮结束再逐条送；不忙服务端直接送。
//     忙不忙只由服务端按会话阶段判断，网页不看对话记录推断。
//   · 变更小条的数据与「这一次编辑」的差异都向会话所在那台电脑取，取不到就不画，不估算。
//   · 右下的模型 · 深度是切换入口：换模型 / 思考深度的状态只读服务端的切换槽（useSessionSwitch），标签只认会话上的 runtimeOptions。
import { computed, inject, nextTick, onBeforeUnmount, onMounted, provide, ref, watch } from 'vue'
import { routerKey } from 'vue-router'
import { kite } from '../../api/ws'
import { loadEditDiff, loadSessionChanges, loadSessionFileDiff, loadSubtaskProcess, relToRoot, inRoot } from '../../api/chatData'
import type { UploadedAttachment } from '../../api/attachments'
import { cancelMessage, type DeliveryAttachment } from '../../api/convApi'
import { useAttachments, type AttachmentItem, type AttachmentRemotePreview } from '../../composables/useAttachments'
import { DRAFT_MAX_BYTES, useSessionDraft, utf8Bytes } from '../../composables/useSessionDraft'
import { useSessionLifecycle } from '../../composables/useSessionLifecycle'
import DraftConflictDialog from '../conv/DraftConflictDialog.vue'
import { interpolate, locale, t, type MessageKey } from '../../i18n'
import { startingElapsedText } from './chatDeliveryText'
import { chatMessages } from '../../i18n/chat'
import { chatAskMessages } from '../../i18n/chatAsk'
import { chatStagedMessages } from '../../i18n/chatStaged'
import { convMessages } from '../../i18n/conv'
import { convKey, useConvStore, type ConvSource, type ConvViewport } from '../../stores/conv'
import ChatRecordBar from '../history/ChatRecordBar.vue'
import RecordDraftNote from '../history/RecordDraftNote.vue'
import { markResumeFailed, markResumeStarted, resumeFailKey, useConvPageState } from '../../composables/useConvPageState'
import { useFleetStore } from '../../stores/fleet'
import { useAgentKeyStore } from '../../stores/agentKey'
import { currentAgentKeyWords } from '../../composables/useAgentKeyWords'
import { useAgentKeyView } from '../../composables/useAgentKeyView'
import type { ConvBodyRef, ConvCommand, ConvSubtaskProcess, MachineKeyActionName, SessionMCPListing } from '../../wire/events'
import type { SubtaskQuery } from './ChatSubtaskDialog.vue'
import { useDeliveriesStore } from '../../stores/deliveries'
import { useSessionDraftsStore } from '../../stores/sessionDrafts'
import { useGoUpdateMachine } from '../../composables/useGoUpdateMachine'
import { useChatPermission } from '../../composables/useChatPermission'
import { useSessionSwitch } from '../../composables/useSessionSwitch'
import { useStagedStore } from '../../stores/staged'
import { useSessionStore } from '../../stores/session'
import { useBotsStore } from '../../stores/bots'
import { botErrorText } from '../../api/bots'
import { sessionPath } from '../../util/sessionRoute'
import ConfirmDialog from '../ConfirmDialog.vue'
import { useModeSwitch } from '../../composables/useModeSwitch'
import { chatEntriesOf, runningTurnOf, withLocalDeliveries } from '../../util/chatModel'
import { reuseById } from '../../util/keepIdentity'
import { localUploadView } from '../../util/localUploads'
import { buildLocalIndex, navHead, type NavIndex } from '../../util/chatNav'
import { useStopStuck } from '../../composables/useStopStuck'
import { deliveryUi, isInNativeQueue, type DeliveryRecord } from '../../util/deliveryModel'
import { FILE_REF_MIME, fileRefPath, parseFileRef } from '../../util/fileRefText'
import { useAgentFactsStore } from '../../stores/agentFacts'
import { snapshotText } from '../../util/modelSnapshot'
import { CONV_FEATURE_COMMAND_V1, CONV_FEATURE_SHELL_V1, CONV_FEATURE_SLASH_V1, DELIVER_REASON_WAITING_TOOL, SESSION_PURPOSE_AUTOMATION, STAGED_MAX } from '../../wire/events'
import { useMentionMachines } from '../../composables/useMentionMachines'
import { expandWireText, toWireText, wireToDisplay, type MentionRef } from './mention/mentionText'
import type { Session } from '../../wire/view'
import { asksBlockedRun, menuAnswerFailureMessage } from '../../util/menuAnswerFailure'
import ChatComposer from './ChatComposer.vue'
import SessionCommandDialog from './SessionCommandDialog.vue'
import { pluginsLink } from '../plugins/pluginsLink'
import { parseSlashCommand } from '../../util/shellCommand'
import ChatModeText from './ChatModeText.vue'
import { toast, toastError } from '../../composables/useToast'
import { useUnappliedToast } from '../../composables/useUnappliedToast'
import { useSessionActions } from '../../composables/useSessionActions'
import ChatStaged from './ChatStaged.vue'
import PermissionPop from './PermissionPop.vue'
import SwitchModelPop from './SwitchModelPop.vue'
import SwitchStatusBar from './SwitchStatusBar.vue'
import ContainerLoading from '../session/ContainerLoading.vue'
import { useContainersStore } from '../../stores/containers'
import ChatView from './ChatView.vue'
import type { FormAnswer } from './ChatQuestionCard.vue'
import { useQuestionLocalStore, WAIT_TAKE_EFFECT_MS } from '../../stores/questionLocal'
import { createChatPathSource } from './chatPathSource'
import { agentDisplayOf } from '../../util/agentDisplay'
import { chatComposerKey } from './chatComposer'
import { createRemoteImages } from './chatRemoteImages'
import { createChatVideos } from './chatVideos'
import { CONV_PERMISSION_MENU_PREFIX, type ChatEntry, type KeyFill, type WorkdirChanges } from './chatTypes'
import { secretModeLabel } from '../../util/limitDecision'
import { keyFillOf } from '../agentKey/keyFill'
import { noTerminalSession, openCodeNeedsManaged } from '../../util/conversationMount'
import { installSectionLocation } from '../../util/agentInstall'
import { fetchAgentCatalog, platformInstallable, type AgentCatalogItem } from '../../api/agentCatalog'
import { chatBlockedOf, failureShownOf } from '../../util/sessionPhase'
import { DEEPSEEK_TOPUP_URL } from '../../util/dsrLinks'
import { hostedFailureCode, type DsrAction } from '../../util/dsrFailure'
import { useSessionPhaseStore } from '../../stores/sessionPhase'
import { watchlistOf } from '../../stores/sessionWatchlist'
import { resendable } from './chatReply'

// source=record：已结束对话的只读记录——不订阅直播、不带输入框 / 暂存条 / 停止 / 在跑行 / 改动条，
// 原来输入框的位置换成记录栏（ChatRecordBar）。recordMain：这段对话是会话的主对话，记录栏才给「继续」。
const props = withDefaults(defineProps<{ session: Session; source?: ConvSource; recordMain?: boolean; recordArchiveId?: string }>(), { source: 'live', recordMain: true })
const emit = defineEmits<{ deleted: [] }>()
const isRecord = computed(() => props.source === 'record')
const words = computed(() => convMessages[locale.value])
const chatWords = computed(() => chatMessages[locale.value])
const conv = useConvStore()
const deliveries = useDeliveriesStore()
const sessionDrafts = useSessionDraftsStore()
const staged = useStagedStore()
const sessionStore = useSessionStore()
const modeSwitch = useModeSwitch()
const sid = computed(() => props.session.id)
const current = computed(() => props.session)
const { suspended, ended } = useSessionLifecycle(current)

// ── 订阅 ──
let releaseConv: (() => void) | null = null
let releaseDeliveries: (() => void) | null = null
let releaseStaged: (() => void) | null = null
function attach(id: string) {
  releaseConv?.()
  releaseDeliveries?.()
  releaseStaged?.()
  releaseConv = conv.watch(id, props.source)
  // 记录视图只读：没有送达、没有暂存。
  if (isRecord.value) return
  releaseDeliveries = deliveries.track(id)
  releaseStaged = staged.watch(id)
}
watch(sid, (id) => attach(id), { immediate: true })

const entry = computed(() => conv.entries[convKey(sid.value, props.source)])
// 阶段（relay 状态机）：本轮失败时进程还在，输入框照常可发；只有真结束或电脑离线才挡。
const phaseStore = useSessionPhaseStore()
const phase = computed(() => phaseStore.phases[sid.value])
// 补不上最新内容之后，阶段一变（新一轮开始、结束）就再试一次；补齐没卡住时这里什么都不做。
watch(() => phase.value?.phase, () => conv.retrySync(convKey(sid.value, props.source)))
// 对话页的状态（加载中 / 恢复中 / 空 / 读取失败 / 恢复失败 / 超时）只由这一个函数算（useConvPageState）。
const page = useConvPageState({ source: () => props.source, sid, phase: () => phase.value?.phase, entry, resumeFailure: () => props.session.resumeFailure })
// 占住对话区的整块说明（其余态交给 ChatView 或照常画对话）：记录还在整理 / 读不出来 / 已删除、续接超时。
// 续接失败与记录为空不占整块：失败说明作为一行放在对话上方（草稿与记录栏要留着），空记录由 ChatView 写「这个对话还没有内容」。
const pageBlock = computed<'' | 'pending' | 'failed' | 'gone' | 'resumeSlow'>(() => {
  const s = page.state.value
  if (s === 'resumeSlow') return 'resumeSlow'
  if (!isRecord.value) return ''
  if (s === 'loadFailed') return 'failed'
  if (s === 'gone') return 'gone'
  return entry.value?.unavailable === 'record_pending' ? 'pending' : ''
})
const resumeFailedNote = computed(() => (page.state.value === 'resumeFailed' ? t('history.resume.failed', { reason: t(resumeFailKey(page.failCode.value)) }) : ''))
// 「再试一次」与记录栏的「继续」走同一条续接；失败原因由 relay 经会话上的 resumeFailure 回来。
async function onRetryResume() {
  markResumeStarted(sid.value)
  try {
    await sessionActions.resume(props.session)
  } catch {
    markResumeFailed(sid.value, 'other')
  }
}
// 首开与切回唯一的取数入口：对话还在启动（阶段 preparing）时不取，阶段一离开启动中就取一次；已有内容 / 已经失败的不再取（失败走「重试」）。
watch(
  [sid, () => phase.value?.phase, () => entry.value?.hydrated],
  () => {
    const e = entry.value
    if (!e || e.hydrated || e.loadFailed) return
    if (!isRecord.value && phase.value?.phase === 'preparing') return
    conv.ensureLoaded(sid.value, props.source)
  },
  { immediate: true },
)
// 记录栏现查的结果（能继续 / 接不上）：「没发出去的内容」块据此写说明。
const recordCanContinue = ref<boolean | null>(null)
watch(sid, () => (recordCanContinue.value = null))
const recordNote = computed<'' | 'partial' | 'textOnly'>(() => {
  const r = entry.value?.record
  if (!r) return ''
  if (r.source === 'legacy_text') return 'textOnly'
  return r.complete ? '' : 'partial'
})
const load = computed<'ready' | 'loading' | 'failed' | 'offline' | 'gone' | 'resuming'>(() => {
  const e = entry.value
  if (page.state.value === 'resuming') return 'resuming'
  if (e?.hydrated) return 'ready'
  if (e?.unavailable === 'machine_offline') return 'offline'
  if (e?.unavailable === 'session_gone') return 'gone'
  if (e?.loadFailed) return 'failed'
  return 'loading'
})
const fleet = useFleetStore()
const agentFacts = useAgentFactsStore()
const deliveredOn = computed(() => fleet.machines.find((m) => m.id === props.session.machineId)?.agents?.find((a) => a.name === props.session.agent)?.deliveredOn)
// 没有终端的智能体（看 daemon 上报的能力，不看厂商名）：极客模式里也只有这个对话页，「换成极客模式」解决不了，界面改说更新这台电脑上的云鸢。
const geekless = computed(() => noTerminalSession(props.session, fleet.machines.find((m) => m.id === props.session.machineId)))
// 这个智能体 / 版本对话页处理不了：daemon 如实回答「不支持」，或服务端说这个会话没有对话能力。
// OpenCode 1.x（对话能力原因码 version_unsupported）：这台电脑能在设备页「编码工具」改用云鸢维护的版本时，只显示终端的那一块多说一句、给「去设备页」；
// 安装表里没有这台电脑的系统、电脑离线等够不着这个办法时，仍是「这个智能体只能在{mode}里使用」。安装表只在用得着时才读。
const versionUnsupported = computed(() => !!entry.value?.hydrated && entry.value.support?.supported === false && entry.value.support.reason === 'version_unsupported')
const installCatalog = ref<AgentCatalogItem[] | null>(null)
watch(versionUnsupported, (v) => {
  if (v && !installCatalog.value) void fetchAgentCatalog().then((c) => (installCatalog.value = c))
}, { immediate: true })
const needsManaged = computed(() => {
  if (!versionUnsupported.value) return false
  const m = fleet.machines.find((x) => x.id === props.session.machineId)
  const vendor = m?.supportedAgents?.find((a) => a.name === props.session.agent)?.vendor ?? props.session.agent
  const installable = !!installCatalog.value?.some((it) => it.vendor === vendor && platformInstallable(it, m?.os))
  return openCodeNeedsManaged(m, props.session.agent, installable, entry.value?.support?.reason)
})
const router = inject(routerKey, null)
// 自动化每次运行留下的会话：只读打开，输入框换成一行说明 + 「接着问」（接着问把它交给你：接回这条会话，或新开一条带上要求与结果）。
const isAutomationSession = computed(() => current.value.purpose === SESSION_PURPOSE_AUTOMATION)
const bots = useBotsStore()
const followingUp = ref(false)
async function followUpFromSession() {
  const run = bots.runBySession(sid.value)
  if (!run) {
    void router?.push('/automations')
    return
  }
  if (followingUp.value) return
  followingUp.value = true
  try {
    const bot = bots.get(run.botId)
    const out = await bots.followUp(run.botId, run.runId)
    toast(t(out.resumed ? 'automations.toast.followUpResume' : 'automations.toast.followUp', { machine: bot ? bots.machineName(bot.machineId) : '', agent: bot ? bots.agentLabel(bot.machineId, bot.agent) : '' }))
    void router?.push(sessionPath(out.sessionId))
  } catch (e) {
    toastError(botErrorText(e, { name: bots.get(run.botId)?.name }))
  } finally {
    followingUp.value = false
  }
}
function onOpenTools() {
  if (machineId.value) void router?.push(installSectionLocation(machineId.value))
}
const availability = computed<'ok' | 'terminalOnly' | 'degraded' | 'managedVersion'>(() => {
  const e = entry.value
  if (e?.unavailable === 'conversation_unsupported') return 'terminalOnly'
  if (e?.hydrated && e.support && !e.support.supported) {
    if (e.support.reason === 'version_unverified') return 'degraded'
    return needsManaged.value ? 'managedVersion' : 'terminalOnly'
  }
  return 'ok'
})

// ── 条目：记录 + 本机刚发出的 ──
const now = ref(Date.now())
const clock = setInterval(() => (now.value = Date.now()), 5000)
// 「正在启动 · 已等 X」每秒走一次：只在显示这一行的时候才转。
const startClock = ref(Date.now())
const startSeen = Date.now()
let startTimer: ReturnType<typeof setInterval> | undefined
function stopStartClock() {
  if (startTimer !== undefined) clearInterval(startTimer)
  startTimer = undefined
}
// 发送者本页还留着本地文件时给卡片一个预览地址（按文件在那台电脑上的绝对路径认）；别处没有就只画类型图标。
const previews = new Map<string, string>()
const previewOf = (path: string) => previews.get(path)
// 本地气泡里的首条截图：同一个本地文件全程只建一个对象地址——传到电脑前按 held: 键、传到后按绝对路径登记的都是它，
// 记录到达后图片卡的地址也不变（不闪、不重取）。几个键共用一个地址，卸载时去重后统一 revoke。
const heldUrls = new WeakMap<File, string>()
const heldPreview = (key: string, file: File) => {
  let url = previews.get(key)
  if (!url) {
    url = heldUrls.get(file) ?? URL.createObjectURL(file)
    heldUrls.set(file, url)
    previews.set(key, url)
  }
  return url
}
// 对话和终端对不上了（会话级 syncState / 旧版电脑上报的 legacyDetached，与对话缓存「离开尾部」的 entry.detached 是两回事）：网页停止同步，之后不会再有送达回音，在途的消息不能一直写「正在送达」，改说没能确认。
const syncPaused = computed(() => !isRecord.value && (props.session.syncState === 'paused' || sessionStore.legacyDetachedOf(sid.value)))
type SyncBar = 'idle' | 'reloading' | 'reload_failed' | 'still'
const syncBar = ref<SyncBar>('idle')
async function onReloadConversation() {
  if (syncBar.value === 'reloading') return
  syncBar.value = 'reloading'
  const id = sid.value
  const [r] = await Promise.all([conv.reload(id), deliveries.load(id)])
  if (id !== sid.value) return
  if (r === 'failed') {
    syncBar.value = 'reload_failed'
    return
  }
  sessionStore.clearLegacyDetached(id)
  syncBar.value = props.session.syncState === 'paused' ? 'still' : 'idle'
}
watch(syncPaused, (v) => {
  if (!v) syncBar.value = 'idle'
})
watch(sid, () => {
  syncBar.value = 'idle'
})
const syncText = computed(() => {
  const w = chatWords.value
  return syncBar.value === 'still' ? w.syncStill : w.syncPaused
})
// 输入框里 ! 开头的话能不能当命令运行：由这个对话自己声明（features），读到之前不下结论。
const shellMode = computed<'ready' | 'off' | undefined>(() => {
  const e = entry.value
  if (!e?.hydrated) return undefined
  return e.support?.features?.includes(CONV_FEATURE_SHELL_V1) ? 'ready' : 'off'
})
// 对话声明会按命令执行的斜杠命令：只影响输入框浮层里的一句说明（不在清单里的照样可发）。旧版没有声明 = 空。
const slashCommands = computed<string[]>(() => {
  const s = entry.value?.support
  return s?.features?.includes(CONV_FEATURE_SLASH_V1) ? (s.slashCommands ?? []) : []
})
// 对话声明的对话命令（conv.command.v1，目前只有 DeepSeek 对话的 /mcp）：由会话所在电脑就地执行，不经过排队与送达。没声明 = 空，斜杠形正文照旧当普通消息。
const sessionCommands = computed<ConvCommand[]>(() => {
  const s = entry.value?.support
  return s?.features?.includes(CONV_FEATURE_COMMAND_V1) ? (s.commands ?? []) : []
})
// 按回车后被拦下的、不在清单里的命令（浮层说明可用命令，再回车 / 点「作为消息发送」才当消息发）；正文一改动就清掉。
const unknownCommand = ref<{ name: string; text: string } | null>(null)
const commandOpen = ref(false)
const commandListing = ref<SessionMCPListing | null>(null)
// 每次重算出的条目按 id 与上一次对齐：内容没变的换回上一次的同一个对象，全部没变时数组也是上一次的本身（I1），
// 这样 ChatView 与行组件只对真正变化的那一项重渲染。prevEntries 是非响应式变量，只在这个计算属性里更新。
let prevEntries: ReadonlyMap<string, ChatEntry> = new Map()
const entries = computed<ChatEntry[]>(() => {
  const kept = reuseById(prevEntries, freshEntries(), (e) => e.id)
  prevEntries = kept.byKey
  return kept.list
})
function freshEntries(): ChatEntry[] {
  if (isRecord.value) return chatEntriesOf(entry.value?.items ?? [], previewOf, null)
  const all = withModeSwitches(withLocalDeliveries(chatEntriesOf(entry.value?.items ?? [], previewOf, entry.value?.detached ? null : entry.value?.live), deliveries.list(sid.value).map((r) => localUploadView(r, deliveries.firstFilesOf(sid.value, r.deliveryId), heldPreview)), now.value, previewOf, deliveredOn.value, shellMode.value === 'ready'))
  return syncPaused.value ? all.map((e) => (e.kind === 'user' && e.delivery === 'unread' ? { ...e, delivery: 'not_confirmed' as const } : e)) : all
}
// 本页看到的换模式成功：在对话里按发生时刻插一条分隔行（与换模型的分隔行同样式）。
function withModeSwitches(list: ChatEntry[]): ChatEntry[] {
  const done = sessionStore.modeSwitched[sid.value]
  if (!done?.length) return list
  const caps = agentFacts.bySession(props.session).info?.caps
  const out = list.slice()
  for (const f of done) {
    const found = out.findIndex((e) => (e.at ?? 0) > f.at)
    const at = found < 0 ? out.length : found
    const prev = out[at - 1]
    out.splice(at, 0, { kind: 'switched', id: `psw:${f.switchId}`, seq: prev?.seq ?? 0, turn: prev?.turn ?? 0, at: f.at, model: '', permissionMode: secretModeLabel(caps, f.mode) })
  }
  return out
}
const switchingMode = computed(() => {
  const sw = isRecord.value ? undefined : sessionStore.permissionSwitchOf(props.session)
  return sw ? secretModeLabel(agentFacts.bySession(props.session).info?.caps, sw.mode) : undefined
})
// 刻度条的数据：有整段索引就用它，再把本页还没进记录的本机发送放在末尾（total 处）；
// 旧版没有能力位、或索引还没到：用已加载的条目自己算（只覆盖已加载部分）。
const navView = computed<NavIndex | null>(() => {
  const e = entry.value
  if (!e || !e.hydrated) return null
  const base = e.navState === 'ready' && e.nav ? e.nav : buildLocalIndex(e.items)
  const locals = entries.value.filter((x): x is Extract<ChatEntry, { kind: 'user' }> => x.kind === 'user' && x.id.startsWith('local:') && x.sender.kind === 'user')
  if (!locals.length) return base
  const extra = locals.map((l) => {
    const h = navHead(l.text)
    return { seq: l.seq, id: l.id, off: base.total, head: h.head, ...(h.cut ? { cut: true } : {}), ...(l.attachments.length ? { att: l.attachments[0]!.name, atts: l.attachments.length } : {}) }
  })
  return { ...base, entries: [...base.entries, ...extra] }
})
const runningTurn = computed(() => runningTurnOf(entries.value))
const agentName = computed(() => agentFacts.bySession(props.session).display)

// 当前在用的模型与深度：创建时写死的快照，只认会话上的 runtimeOptions（启动值与每一次切换回显落在这里，relay 是唯一真相）。
// 不再拿会话上回报的 model / effort 兜底，也不看最近一轮记录里自报的：读不到就写「模型未知」并带原因，按钮不留空白。
// 名字表与换模型小卡同一份（就绪清单的名字，会话自报的 choices 名字优先），按钮、时间线与小卡写法一致。
const sessionModelLabels = computed(() => sw.modelLabels.value)
const modelSnap = computed(() => snapshotText(props.session, sessionModelLabels.value))
const modelLabel = computed(() => modelSnap.value.label)

// ── 草稿 ──
const draft = useSessionDraft(sid, {
  deliveryStatus: (id) => {
    // 还在暂存列表里的这一条：话已经发出去了，只是在等这一轮结束，刷新后也不把它放回输入框。
    if (staged.has(sid.value, id)) return 'open'
    const rec = deliveries.find(sid.value, id)
    if (!rec) return null
    const ui = deliveryUi(rec)
    return ui === 'failed' || ui === 'canceled' ? 'failed' : ui === 'delivered' ? 'delivered' : 'open'
  },
})
const composer = ref<InstanceType<typeof ChatComposer> | null>(null)
// 正文里「建议下一步」小签：追加进输入框（有字时先换行）并聚焦，不发送。
provide(chatComposerKey, {
  fill(text: string) {
    draft.text.value = draft.text.value ? `${draft.text.value}\n${text}` : text
    void nextTick(() => composer.value?.focus())
  },
})

// ── 输入框里「@ 提到电脑」能列出的电脑（与新建页同一份口径）；这个对话所在的那台排最前 ──
const mentionMachines = useMentionMachines(() => props.session.machineId)
onMounted(async () => {
  if (isRecord.value) return
  await deliveries.load(sid.value)
  await draft.load()
})
watch(sid, async () => {
  if (isRecord.value) return
  await deliveries.load(sid.value)
})
watch(
  () => draft.text.value,
  (text) => {
    draft.onInput()
    staged.clearNotice(sid.value)
    if (unknownCommand.value && unknownCommand.value.text !== text) unknownCommand.value = null
    // 会话卡片上的「草稿」小标：本机打字 / 清空时直接更新，不等服务端的帧。
    if (!isRecord.value) sessionDrafts.setTyped(sid.value, text.trim() !== '')
  },
)

// ── 附件与发送 ──
// 对话页有会话可传：文件一加进来就开始传，全部传完才能发（输入框那头据此拦着）。
// DeepSeek 对话里读回这个对话发不了图片时，图片不进附件（粘贴 / 拖入 / 选文件都一样），用浮层说明；见下面的 imageBlock。
const att = useAttachments({ session: () => sid.value, rejectImages: () => imageBlock.value, onRejected: () => toast(imageNotice('add'), IMAGE_TOAST_MS) })
const sending = ref(false)
// 输入框里有没发的话或附件：未确认气泡的「放回输入框」据此置灰。
const inputHasContent = computed(() => !!draft.text.value.trim() || att.items.value.length > 0)
watch(
  () => att.items.value.length > 0,
  (any) => {
    if (!isRecord.value) sessionDrafts.setFiles(sid.value, any)
  },
)
// 太长的正文不直接发：作为文件附上，消息里只留一句话。同一份重试时沿用第一次上传的结果，送达编号才能复用。
const draftTextOf = new Map<string, { text: string; mentions: MentionRef[] }>()
// 没送到的话被放回输入框时，草稿记下它来自哪条失败记录（draft.restoredFrom，按送达编号关联，不比文字，随草稿存在服务端）：
// 从输入框重发时带上 replaces，服务端受理的同一刻让那条旧记录让位；点旧气泡的重试成功后输入框里放回的那份清掉。两边都只会送达一次。

function cleanText(s: string): string {
  // 消息里不能带回车 / 转义 / 空字符；换行和制表符保留。
  return s.replace(/[\u0000-\u0008\u000B-\u001F\u007F]/g, '').replace(/\r/g, '')
}

function toDeliveryAttachments(files: UploadedAttachment[], sources: AttachmentItem[]): DeliveryAttachment[] {
  return files.map((u, i) => {
    const src = sources[i]
    const mime = src?.mime || undefined
    const path = inRoot(u.root, u.path)
    if (src?.file && !previews.has(path) && /^(image|video)\//.test(src.mime)) previews.set(path, URL.createObjectURL(src.file))
    return { kind: mime?.startsWith('image/') ? 'image' : 'file', path, name: u.name, mime, size: src?.size || undefined }
  })
}

// DeepSeek 对话里，连接一侧读回「这个对话现在发不了图片」（runtimeOptions.imageConn === false）：只认服务端快照里的读回，不在网页写死模型名单。
// 发不了图时图片不进附件列表；只要附件里有图片，它就是会发出去的图片。
const imageBlock = computed(() => geekless.value && props.session.runtimeOptions?.imageConn === false)
const IMAGE_TOAST_MS = 4000
// 页面亲眼看到「能发 → 不能发」的翻转（换了模型）才说「换回原来的模型就可以发」；其余情形一律说新开对话，它在任何情况下都成立。
const imageFlipped = ref(false)
function imageNotice(kind: 'add' | 'removed'): string {
  const w = chatWords.value
  if (kind === 'removed') return w.imageRemovedAfterSwitch
  return imageFlipped.value ? w.imageBlockedAfterSwitch : w.imageNotAdded
}
watch(
  () => props.session.runtimeOptions?.imageConn,
  (now, before) => {
    if (now !== false) {
      imageFlipped.value = false
      return
    }
    if (before !== true) return
    imageFlipped.value = true
    const images = att.items.value.filter((x) => x.mime.startsWith('image/'))
    if (!images.length) return
    for (const x of images) att.remove(x.id)
    toast(imageNotice('removed'), IMAGE_TOAST_MS)
  },
)
watch(sid, () => {
  imageFlipped.value = false
})

async function composeFinal(): Promise<{ text: string; attachments: DeliveryAttachment[] } | null> {
  // 显示形态（「@名字」）用来判断长短与整段当文件附上；送出的形态把每处提到写成占位，由服务端展开。
  let body = cleanText(draft.text.value).trim()
  let wire = cleanText(toWireText(draft.text.value, draft.mentions.value)).trim()
  const sources = [...att.items.value]
  const uploaded = att.items.value.length ? await att.uploadAll(sid.value) : []
  if (!uploaded) return null
  const attachments = toDeliveryAttachments(uploaded, sources)
  if (utf8Bytes(body) > DRAFT_MAX_BYTES) {
    const done = await att.uploadText(sid.value, 'message.txt', body)
    attachments.push({ kind: 'file', path: inRoot(done.root, done.path), name: done.name, mime: 'text/plain', size: utf8Bytes(body) })
    body = words.value.longAsFile
    wire = body
  }
  return { text: wire, attachments }
}

// 斜杠形正文且本对话声明了对话命令、没带附件：按命令处理（判定只用 wire 同一份切词）。
function commandIntent(): { name: string; text: string } | null {
  if (!sessionCommands.value.length || att.items.value.length) return null
  const p = parseSlashCommand(draft.text.value)
  return p ? { name: p.name, text: draft.text.value } : null
}

async function runCommand(text: string) {
  const from = sid.value
  const r = await kite.runSessionCommand(from, text)
  const name = parseSlashCommand(text)?.name ?? ''
  if (r.state === 'ok') {
    if (sid.value === from) draft.text.value = ''
    if (r.mcp) {
      commandListing.value = r.mcp
      commandOpen.value = true
    }
    return
  }
  if (r.state === 'unknown_command') {
    unknownCommand.value = { name, text }
    return
  }
  toastError(r.reason === 'not_running' ? chatWords.value.commandNotRunning.replace('{name}', () => name) : chatWords.value.commandTimeout)
}
function onCommandGo() {
  commandOpen.value = false
  // 留在这个对话上打开「设置 · 插件」。
  if (router) void router.push(pluginsLink({}, router.currentRoute.value))
}

async function onSend() {
  if (sending.value) return
  sending.value = true
  // 发送是异步的，用户可能已经切到别的会话：清附件只清发送时的这一个。
  const sentFrom = sid.value
  try {
    // 对话命令分流：只在 sending 保护之内、composeFinal 与 draft.beginSend 之前；命令不进排队 / 立即发送 / 强制送达，也不开模型轮次。
    const cmd = commandIntent()
    if (cmd) {
      if (sessionCommands.value.some((c) => c.name === cmd.name)) {
        await runCommand(cmd.text)
        return
      }
      // 不在清单：先拦一次说明；原样再发一次（再按回车 / 点「作为消息发送」）才当普通消息。
      if (unknownCommand.value?.text !== cmd.text) {
        unknownCommand.value = cmd
        return
      }
    }
    unknownCommand.value = null
    let final: { text: string; attachments: DeliveryAttachment[] } | null
    try {
      final = await composeFinal()
    } catch {
      final = null
    }
    if (!final) {
      att.note.value = words.value.attachFailed
      return
    }
    if (!final.text.trim() && !final.attachments.length) return
    // 启动中连点：同一条话已经在等待启动，不再入队第二份（输入框里的话清掉，气泡上已经写着「等待启动」）。
    if (starting.value && !final.attachments.length && deliveries.list(sid.value).some((d) => deliveryUi(d) !== 'failed' && deliveryUi(d) !== 'canceled' && d.text === expandWireText(final.text))) {
      draft.text.value = ''
      return
    }
    const { deliveryId } = await draft.beginSend()
    draftTextOf.set(deliveryId, { text: draft.text.value, mentions: draft.mentions.value })
    // 一律走排队入口：忙就进排队条，不忙服务端直接送（回包带送达记录，让气泡跟上）。
    const r = await staged.stage(sid.value, { id: deliveryId, text: final.text, attachments: final.attachments.map(({ path, name, mime, size }) => ({ path, name, mime, size })) })
    if (r.ok) {
      // 回包带着这条的送达记录：先记进本机，之后即使服务端行不带正文，气泡也有原文可画。
      if (r.result === 'sent') {
        deliveries.adopt(sentFrom, r.delivery)
        void deliveries.load(sid.value)
      }
      // 排队的话稍后才变成送达，带不了 replaces：旧的失败记录这里直接丢弃（服务端清掉正文），免得再点重试送两遍。
      const from = draft.restoredFrom.value
      draft.sendAccepted(deliveryId)
      att.clear(sentFrom)
      if (from) void deliveries.discard(sid.value, from)
    }
    // 没收下（满了 / 会话结束 / 没连上…）：原因写在排队条上方，输入框里的话还在。
  } finally {
    sending.value = false
  }
}

async function onRetry(deliveryId: string) {
  // 没能确认的那种重发不动输入框与附件：用户这会儿可能已经在写别的。
  const kept = deliveries.find(sid.value, deliveryId)?.outcome === 'not_confirmed'
  const ok = await deliveries.retry(sid.value, deliveryId)
  if (ok && kept) return
  if (ok) {
    draft.sendAccepted(deliveryId)
    // 没送到的那句若已被放回输入框，重试成功后不能再留着，免得再点一次发送就成了两条。
    if (draft.restoredFrom.value === deliveryId) {
      draft.text.value = ''
      draft.onInput()
    }
    att.clear()
  }
}

// 撤回一条还没送到的消息：服务端读回确认已撤回后，正文与附件放回输入框（气泡随记录变成已撤回而消失）；撤不回就什么也不放。
// ── 强制送达（对话级）：idle → requesting（请求在路上）→ idle ──
// 出现在已交出、还没读的消息（智能体自己排队的，或钩子待取的，气泡都写「未读」）上：向终端发 ESC，消息原地留在排队里，由智能体收下后马上处理；不撤回、不放回排队条。
// 界面不自己假设这一轮已停、也不自己推进状态：发出之后气泡与排队条一律等服务端推来的状态（智能体真收下了才变成已送达）。
const forceState = ref<'idle' | 'requesting'>('idle')
const liveQueue = computed(() => (entry.value?.detached ? null : entry.value?.live?.queue))
const hasNativeQueuedBubble = computed(() => entries.value.some((e) => e.kind === 'user' && e.delivery === 'native_queued'))
// 强制送达也挂在钩子待取的消息上（waiting_tool）；撤回排队只管智能体自己排队的那一整队。
const hasQueuedBubble = computed(() => hasNativeQueuedBubble.value || entries.value.some((e) => e.kind === 'user' && e.delivery === 'unread' && e.deliveryReason === DELIVER_REASON_WAITING_TOOL))
const forceView = computed<'none' | 'available' | 'busy'>(() => {
  if (!hasQueuedBubble.value) return 'none'
  return forceState.value !== 'idle' ? 'busy' : 'available'
})
const managedQueue = computed(() => (stagedList.value?.sendNowMode ?? props.session.runtimeOptions?.sendNowMode) === 'turn_end')
const withdrawingQueue = ref(false)
const queueWithdrawView = computed<'none' | 'available' | 'busy'>(() => {
  if (!hasNativeQueuedBubble.value || (!managedQueue.value && !liveQueue.value?.count)) return 'none'
  return withdrawingQueue.value || forceState.value !== 'idle' ? 'busy' : 'available'
})
const QUEUE_WITHDRAW_NOTE: Record<string, 'delQueueWithdrawInputBusy' | 'delQueueWithdrawAsking' | 'delQueueWithdrawOffline' | 'delQueueWithdrawNeedsUpdate'> = {
  withdraw_input_busy: 'delQueueWithdrawInputBusy',
  withdraw_asking: 'delQueueWithdrawAsking',
  machine_offline: 'delQueueWithdrawOffline',
  withdraw_unsupported: 'delQueueWithdrawNeedsUpdate',
}
async function withdrawQueue(id: string, deliveryId: string) {
  if (withdrawingQueue.value) return
  withdrawingQueue.value = true
  try {
    const r = await deliveries.cancel(id, deliveryId)
    if (id !== sid.value || typeof r !== 'object') return // 退回了待发送（列表里看得到），或已被收走：不另提示
    toastError(chatWords.value[QUEUE_WITHDRAW_NOTE[r.refused] ?? 'delQueueWithdrawUnconfirmed']) // 浮层提示：不在气泡下另起一行
  } finally {
    withdrawingQueue.value = false
  }
}
const FORCE_NOTE: Record<string, 'delForceOffline' | 'delForceClaudeUpgrade'> = {
  machine_offline: 'delForceOffline',
  claude_send_now_upgrade_required: 'delForceClaudeUpgrade',
}
async function onForceQueued() {
  if (forceState.value !== 'idle' || withdrawingQueue.value) return
  const id = sid.value
  forceState.value = 'requesting'
  const r = await deliveries.forceQueue(id)
  forceState.value = 'idle'
  if (id !== sid.value || r.ok) return
  // 已经没有排队的了（说明刚送达）：不提示。其余按码查文案，认不出的用兜底，界面上不出现码本身。
  if (r.code === 'nothing_queued') return
  toastError(chatWords.value[FORCE_NOTE[r.code] ?? 'delForceUnavailable'])
}
watch(sid, () => {
  forceState.value = 'idle'
})
// 空闲时在压缩上下文（没有一轮开着）：对话级标记；有一轮开着时压缩挂在那一轮上，由 ChatView 读条目。
const idleCompactingSince = computed(() => {
  const c = entry.value?.detached ? null : entry.value?.compacting
  const at = c ? Date.parse(c.since) : NaN
  return Number.isFinite(at) ? at : undefined
})

// 刷新前后走同一条路：正文取发送时记下的草稿原文，没有就取记录里的 mentionText / text；附件一律取记录里的 attachments，
// 它们早已传到会话里，按已上传条目放回（不重新上传，缩略图向会话所在电脑取）。
// 取记录里的原文与附件，放回输入框（撤回与「放回输入框」共用）。
function restoreDraftFrom(rec: DeliveryRecord, deliveryId: string) {
  const original = draftTextOf.get(deliveryId)
  const shown = original ? { text: original.text, refs: original.mentions } : (() => { const w = wireToDisplay(rec.mentionText ?? rec.text); return { text: w.text, refs: w.refs } })()
  // 太长的话发送时被转成了 message.txt：本页还有原文就放回原文，不再把那份文件也放回来。
  const longAsFile = !!original && utf8Bytes(original.text) > DRAFT_MAX_BYTES
  const atts = (rec.attachments ?? []).filter((a, i, all) => !(longAsFile && a.name === 'message.txt' && i === all.map((x) => x.name).lastIndexOf('message.txt')))
  composer.value?.restore(shown.text, shown.refs)
  att.restore(atts)
}

async function onWithdraw(deliveryId: string) {
  const id = sid.value
  const rec = deliveries.find(id, deliveryId)
  if (!rec) return
  // 停在 Claude 排队里的：退回待发送，不往输入框里放。
  if (queueWithdrawView.value !== 'none' && isInNativeQueue(rec)) return withdrawQueue(id, deliveryId)
  const r = await deliveries.cancel(id, deliveryId)
  if (id !== sid.value) return
  if (typeof r === 'object' && r.refused === 'withdraw_unconfirmed') toastError(chatWords.value.delWithdrawUnconfirmed)
  if (r !== 'withdrawn') return
  restoreDraftFrom(rec, deliveryId)
}

// 未确认的消息：输入框是空的才放回原文与附件，并丢弃这条旧记录（服务端清掉正文）；不空时按钮已置灰，这里再拦一次。
async function onPutBack(deliveryId: string) {
  const id = sid.value
  const rec = deliveries.find(id, deliveryId)
  if (!rec || inputHasContent.value) return
  restoreDraftFrom(rec, deliveryId)
  await deliveries.discard(id, deliveryId)
}

// 服务端确认没送到的消息：把当时的草稿放回输入框（输入框是空的才放）；再发是一次新的发送，换新的送达编号。
const restored = new Set<string>()
watch(
  () => deliveries.list(sid.value).map((d) => `${d.deliveryId}:${deliveryUi(d)}:${d.localError ? 1 : 0}`),
  () => {
    for (const d of deliveries.list(sid.value)) {
      if (deliveryUi(d) !== 'failed' || d.localError || restored.has(d.deliveryId)) continue
      restored.add(d.deliveryId)
      const original = draftTextOf.get(d.deliveryId)
      if (!original) continue
      draft.sendFailed(original.text, d.deliveryId, original.mentions) // 输入框是空的才会放回，并记下来自哪一条
    }
  },
)

// ── 暂存列表 ──
const stagedList = computed(() => staged.list(sid.value))
const stagedWords = computed(() => chatStagedMessages[locale.value])
const stagedNotice = computed(() => {
  const code = staged.notice[sid.value]
  if (!code) return ''
  const w = stagedWords.value as Record<string, string>
  return interpolate(w[code] ?? w.stagedFallback ?? '', { n: STAGED_MAX })
})
const stagedBusy = computed(() => !!staged.pending[sid.value])
async function onStagedInsert(id: string) {
  const r = await staged.insertNow(sid.value, id)
  if (r?.ok) void deliveries.load(sid.value)
}
async function onStagedSave(id: string, text: string) {
  const r = await staged.saveEdit(sid.value, id, text)
  if (r?.ok) void deliveries.load(sid.value) // 欠着的一次送出在保存后补上
}
async function onStagedCancel(id: string) {
  const r = await staged.cancelEdit(sid.value, id)
  if (r?.ok) void deliveries.load(sid.value)
}
const previewMerge = (ids: string[]) => staged.previewMerge(sid.value, ids)
// 合并成功：弹一条短暂提示，几秒内可以撤销；停留 / 聚焦时不收，收了就不占位。
const MERGED_HINT_MS = 6000
async function onStagedMerge(ids: string[]) {
  const id = sid.value
  const r = await staged.merge(id, ids)
  if (!r?.ok || !staged.list(id)?.undoMerged) return
  const w = stagedWords.value
  toast(w.mergedDone, MERGED_HINT_MS, 'info', { label: w.undo, run: () => void staged.undoMerge(id) })
}
async function onStagedResume() {
  await staged.resume(sid.value)
}

// 换不了模型时小卡上的主按钮：要更新云鸢就走现有的「去更新」；密钥相关的入口见 keyRow / onKeyAction。
function onResolveBlocked(code: string) {
  sw.popOpen.value = false
  if (code === 'dsh_update_required') goUpdateMachine(machineId.value)
}

// ── 密钥状态（只有这一家在这台电脑上带密钥能力时，小卡里才出现）──
// 取这台电脑当前会话智能体那一行里 relay 下发的 keySupport.agentKey；填写、更换、停止使用都走 agentKey 仓库。
const agentKey = useAgentKeyStore()
const keyRow = computed(() => {
  const row = agentFacts.bySession(props.session).row
  return row?.keySupport ? row : null
})
const keyView = useAgentKeyView(() => keyRow.value, () => machineId.value)
// 缺密钥这一轮（送达回执 failed / key_missing）的下一步：按账号级能力给「填写密钥」或「更换」；
// 这台电脑上云鸢填不了（有能力信息但两样都不能做）就只说一句去哪里填；旧服务端没给能力信息时什么都不加。
// 一键使用的云电脑没有密钥可填：这一类失败统一说「托管服务这次没连上模型」，只给「再发一次」。
const keyFill = computed<KeyFill | undefined>(() => {
  if (hostedContainer.value) return { agent: props.session.agent, action: null, blocked: false, bound: false, hosted: true }
  const row = keyRow.value
  return row ? keyFillOf(row.keySupport?.agentKey, props.session.agent ?? '') : undefined
})
// 最近一条没处理成的消息：保存密钥后「再发一次刚才那条」就是它。
function lastFailedDeliveryId(): string {
  for (let i = entries.value.length - 1; i >= 0; i--) {
    const e = entries.value[i]!
    if (e.kind === 'user' && e.delivery === 'failed' && e.deliveryId) return e.deliveryId
  }
  return ''
}
function onFillKey(action: 'setup' | 'replace') {
  const failed = lastFailedDeliveryId()
  const w = currentAgentKeyWords(props.session.agent ?? '')
  const onSaved = failed ? () => toast(w.savedToast, 10_000, 'success', { label: w.resendLast, run: () => void onRetry(failed) }) : undefined
  agentKey.handle(action, { agent: props.session.agent ?? '', machineId: machineId.value, support: keyRow.value?.keySupport, onSaved })
}
function onKeyAction(kind: MachineKeyActionName) {
  if (kind === 'update') {
    sw.popOpen.value = false
    goUpdateMachine(machineId.value)
    return
  }
  agentKey.handle(kind, { agent: props.session.agent ?? '', machineId: machineId.value, support: keyRow.value?.keySupport })
}

// ── 停止与回答 ──
// 网页只表达「要停」，能不能停下以记录里这一轮的结局为准（已停止 / 用时 …）。
const stopLocked = ref(false)
// 发出停止 30 秒后这一轮还在跑（契约 E11）：说出「没停下来」，给一个强制结束会话的入口（不自动结束，用户 11-04 定）。
const { stuck: stopStuck, noteStop, clear: clearStopWatch } = useStopStuck(() => sid.value, () => runningTurn.value?.id ?? '')
const confirmForceEnd = ref(false)
function onStop() {
  if (stopLocked.value) return
  stopLocked.value = true
  kite.sendStop(sid.value)
  setTimeout(() => (stopLocked.value = false), 1500)
  noteStop()
}
function forceEnd() {
  confirmForceEnd.value = false
  clearStopWatch()
  kite.killSession(sid.value)
}
// 点选一张等待卡：卡面即时进入「已选择：xx」；那台电脑回「没成功」就放回可点的状态并说清原因，
// 不会点了没反应。按钮是否可点以本页记着的状态为准，同一张卡在落实之前不重复发送。
// 这些即时态按「会话 + 卡」记在 store 里（切到极客模式、切到别的对话再回来还在）；卡收起时清掉。
// 按键写进去之后卡还开着（菜单没收起）多久算「没生效」：WAIT_TAKE_EFFECT_MS。
const asks = useQuestionLocalStore()
const waitLocal = computed(() => asks.localsOf(sid.value))
const stillOpen = (menuId: string) => entries.value.some((e) => e.kind === 'waiting' && e.menuId === menuId && e.state === 'open')
// 卡已经收起（已回答 / 已结束 / 已撤回）：这张卡记着的即时态与草稿都清掉。
watch(
  () => entries.value.filter((e) => e.kind === 'waiting' && e.menuId && e.state !== 'open').map((e) => (e as Waiting).menuId!),
  (ids) => ids.forEach((id) => asks.clear(sid.value, id)),
  { immediate: true },
)
type Waiting = Extract<ChatEntry, { kind: 'waiting' }>
// 本页刚答过、由授权钩子作答的卡（菜单编号 → 会话）。它被整张撤掉、又换上了另一张确认卡，说明那一下没生效。
const answeredHook = new Map<string, string>()
watch(
  () => entries.value.filter((e): e is Waiting => e.kind === 'waiting' && !!e.menuId),
  (cards) => {
    for (const [menuId, s] of answeredHook) {
      if (s !== sid.value) continue
      const own = cards.find((c) => c.menuId === menuId)
      if (own) {
        if (own.state !== 'open') answeredHook.delete(menuId)
        continue
      }
      asks.drop(s, menuId)
      if (!cards.some((c) => c.state === 'open' && c.waitKind === 'approval' && !c.menuId!.startsWith(CONV_PERMISSION_MENU_PREFIX))) continue
      answeredHook.delete(menuId)
      toast(chatWords.value.waitNoEffect)
    }
  },
)
// 把一次点选送出去（审批与普通选项）。label 是卡面「已选择：…」那一行写的内容。
async function submitAnswer(w: Waiting, index: number, label: string) {
  const menuId = w.menuId
  const s = sid.value
  if (!menuId || asks.get(s, menuId)?.pending) return
  asks.set(s, menuId, { pending: label })
  const body = { answers: [{ picks: [index] }] }
  const outcome = (menuId.startsWith('acp:')
    ? await kite.sendConvAnswer(sid.value, menuId, body, answerRequestId(menuId, body))
    : await kite.sendTermMenuSelect(sid.value, menuId, index, { own: true })) ?? { result: 'applied' as const }
  // 没成功：卡放回可点，原因走浮层，不占卡下面的位置。
  const fail = (reason?: string) => {
    asks.drop(s, menuId)
    toast(reason === 'menu_changed' && asksBlockedRun(w) ? chatWords.value.waitFailPassed : menuAnswerFailureMessage(reason))
  }
  if (outcome.result === 'failed') return fail(outcome.reason)
  if (outcome.result === 'unconfirmed') {
    // 没等到回应：那一下也许已经按下去了，卡收起就是答成了；仍开着才算没成。
    if (stillOpen(menuId)) fail('no_reply')
    else asks.drop(s, menuId)
    return
  }
  // 授权钩子的卡由那台电脑按事实收：停在「已选择」，不按时长判没生效。
  if (menuId.startsWith(CONV_PERMISSION_MENU_PREFIX)) return void answeredHook.set(menuId, s)
  setTimeout(() => {
    if (asks.get(s, menuId)?.pending && stillOpen(menuId)) fail()
    else asks.drop(s, menuId)
  }, WAIT_TAKE_EFFECT_MS)
}
const goUpdateMachine = useGoUpdateMachine()
function onPick(w: Waiting, index: number) {
  return submitAnswer(w, index, w.options.find((o) => o.index === index)?.label ?? '')
}
// 提问卡的客户端请求号：一张卡 + 一份答案生成一次，同一份答案重试沿用（relay 据此认出重放，不会让那台电脑再填一遍）；
// 答案变了才换新的。只在本页记着，不落盘。
const answerRequests = new Map<string, { sig: string; id: string }>()
function answerRequestId(waitId: string, body: unknown): string {
  const sig = JSON.stringify(body)
  const kept = answerRequests.get(waitId)
  if (kept?.sig === sig) return kept.id
  const id = crypto.randomUUID()
  answerRequests.set(waitId, { sig, id })
  return id
}
// 提问卡没送成时卡下那一句：没等到回应（卡仍开着）单独讲「还没确认收到」，不让人以为要再提交一遍——那一份可能已经填进去了。
function questionFailureMessage(outcome: { result: string; reason?: string }): string {
  if (outcome.result === 'unconfirmed') return chatAskMessages[locale.value].askNotConfirmed
  return menuAnswerFailureMessage(outcome.reason)
}
// 提问卡交答案（一道或几道题一起）：卡面即时进入「已选择：xx」，那台电脑一步步替你填；没成功按码讲清原因，草稿留在卡上；
// 填到一半停手（stopped）换成请你去极客模式接着答。收卡以对话记录为准，这里不自己下结论。
async function onAnswerForm(w: Waiting, answers: FormAnswer[], label: string) {
  const waitId = w.menuId
  const s = sid.value
  if (!waitId || asks.get(s, waitId)?.pending) return
  // 重新选的那一遍（reopen）要一直留到新的答复出现，不然卡会在途中跳回上一次的失败样子。
  const reopen = asks.get(s, waitId)?.reopen ? { reopen: true } : {}
  // answer：交出去的那句答案原文，填写中、停手时卡上都照它写，卡收起才清。
  asks.set(s, waitId, { pending: label, answer: label, ...reopen })
  // 这张卡上一次答复没送到（或被自己撤回）时，这一次是它的替换：带上上一次的送达编号，relay 才认作同一张卡的下一次尝试。
  const replaces = resendable(w.reply) ? w.reply!.deliveryId : undefined
  const body = { answers, ...(replaces ? { replaces } : {}) }
  const outcome = await kite.sendConvAnswer(s, waitId, body, answerRequestId(waitId, body))
  if (outcome.result === 'applied' || outcome.result === 'forwarded') {
    lastAnswers.set(waitId, answers)
    // 交出去了：没交时的勾选不再留。
    asks.clearDraft(s, waitId)
    // 已交给那台电脑去填：卡处在「正在替你填」由服务端的状态接着画；这里的即时态到点就放掉（答案原文留着），不另报失败（记录可能晚到）。
    setTimeout(() => {
      if (asks.get(s, waitId)?.pending) asks.settle(s, waitId)
    }, WAIT_TAKE_EFFECT_MS)
    return
  }
  if (outcome.result === 'unconfirmed' && !stillOpen(waitId)) return void asks.drop(s, waitId)
  asks.set(s, waitId, outcome.reason === 'stopped' ? { stopped: true, answer: label } : { failure: questionFailureMessage(outcome), ...reopen })
}
// 提问卡答复（DeepSeek）的两个动作。答复本身是一行送达记录：撤回走现有的送达撤回，卡跟着 relay 推回来的 reply 变；
// 「再发一次」用同一份答案、带上上一次的送达编号，绝不自动重发。
// 本页记着每张卡最近一次交出去的答案；刷新或换了设备就没有了，这时「再发一次」让卡回到待答，请用户重新选一遍。
const lastAnswers = new Map<string, FormAnswer[]>()
const replyBusy = new Set<string>()
async function onReplyAction(w: Waiting, act: 'withdraw' | 'resend') {
  const waitId = w.menuId
  const reply = w.reply
  if (!waitId || !reply || replyBusy.has(waitId)) return
  replyBusy.add(waitId)
  try {
    if (act === 'withdraw') {
      if (!reply.cancellable) return
      try {
        await cancelMessage(sid.value, reply.deliveryId)
      } catch {
        toast(chatAskMessages[locale.value].askWithdrawFailed)
      }
      return
    }
    if (!resendable(reply)) return
    const answers = lastAnswers.get(waitId)
    if (!answers) {
      asks.set(sid.value, waitId, { reopen: true })
      return
    }
    const body = { answers, replaces: reply.deliveryId }
    const outcome = await kite.sendConvAnswer(sid.value, waitId, body, answerRequestId(waitId, body))
    if (outcome.result !== 'applied') toast(questionFailureMessage(outcome))
  } finally {
    replyBusy.delete(waitId)
  }
}
// 先不答、回到对话：这一组问题在终端里被放下，对话回到输入框接着说。
// DeepSeek 的提问卡本来就不挡输入（waitQueued，或已经有过答复），没什么要放下：卡原样留着，直接回到输入框；
// 服务端对它不受理「放下」这个动作，发了只会失败。
async function onChatForm(w: Waiting) {
  const waitId = w.menuId
  if (w.waitQueued || w.reply) return void nextTick(() => composer.value?.focus())
  const s = sid.value
  if (!waitId || asks.get(s, waitId)?.pending) return
  const body = { discuss: true as const }
  const outcome = await kite.sendConvAnswer(s, waitId, body, answerRequestId(waitId, body))
  if (outcome.result === 'applied') return void nextTick(() => composer.value?.focus())
  asks.set(s, waitId, { failure: questionFailureMessage(outcome) })
}
function toGeek() {
  void modeSwitch.switchTo('geek')
}

// ── 变更小条与差异 ──
const workdir = ref<WorkdirChanges>({ state: 'unavailable' })
const machineId = computed(() => props.session.machineId)
const root = computed(() => props.session.workspace ?? '')
// 路径判断与图片预览都向会话所在那台电脑问，只认会话工作目录之下的东西；没有电脑 / 目录时问不了（路径照原文）。
// 带上会话号与智能体名：电脑据此也认这场对话的智能体自己的文件夹（它生成的文件放在那里），文件小卡写「{agent} 生成的文件」。
const where = () =>
  machineId.value && root.value
    ? { machineId: machineId.value, root: root.value, sessionId: sid.value, agentName: agentDisplayOf(props.session.agent) ?? props.session.agent }
    : null
const files = createChatPathSource(where)
// 文件卡的「电脑离线」只看设备列表里这台电脑的在线状态（不靠请求失败去猜）；设备列表里还没有它时按在线算。
const sessionMachine = computed(() => fleet.machines.find((m) => m.id === props.session.machineId))
const machineOnline = computed(() => sessionMachine.value?.online ?? true)
// 这台机器是容器、且还在准备中：输入框上方出「容器准备中」提示条（只是显示，不改发送按钮的行为）。
const containerStore = useContainersStore()
// 先看会话启动时带的 containerId（停止的容器被唤醒时，会话所在的机器还没有，只能靠它）；没有再看会话所在机器在机群快照里的 containerId；两处都没有就不显示。
const sessionContainer = computed(() => containerStore.ofSession(props.session.id, props.session.machineId) ?? containerStore.get(sessionMachine.value?.containerId ?? ''))
const containerStarting = computed(() => sessionContainer.value?.state === 'starting')
const hostedContainer = computed(() => sessionContainer.value?.channel === 'platform')
const machineName = computed(() => sessionMachine.value?.displayName || sessionMachine.value?.hostname || '')
const images = createRemoteImages(() => {
  const ctx = where()
  return ctx ? { ...ctx, sessionId: sid.value } : null
})
// 对话里的视频卡：首帧与播放地址的取址中心；本页暂存的 blob: 优先，不向电脑要（暂存地址由本页回收）。
const videos = createChatVideos(where, (p) => previews.get(p), () => machineOnline.value)
// 输入框里没有本机文件的已上传图片（撤回放回来的）：本页发过的用发送时的对象地址，其余向会话所在电脑取（与对话气泡同一个来源）。
const attPreview: AttachmentRemotePreview = {
  urlOf: (path) => previews.get(path) ?? images.urlOf(path),
  want: (paths) => images.want(paths.filter((p) => !previews.has(p))),
}
let changesSeq = 0
// 单飞：同一时刻只有一次在途；在途时边界又变了，只记一笔，等在途那次回来后补取一次，不叠发。
let changesInFlight = false
let changesDirty = false
async function refreshChanges() {
  // 记录视图不读改动（要那台电脑现算）。
  if (isRecord.value || !root.value || !machineId.value) {
    workdir.value = { state: 'unavailable' }
    return
  }
  if (changesInFlight) {
    changesDirty = true
    return
  }
  changesInFlight = true
  const mine = ++changesSeq
  try {
    const next = await loadSessionChanges(sid.value, machineId.value, root.value)
    if (mine === changesSeq) workdir.value = next
  } finally {
    changesInFlight = false
    if (changesDirty) {
      changesDirty = false
      void refreshChanges()
    }
  }
}
// 一轮开始 / 结束时刷新（改动是那台电脑对比会话基线读出来的）；挂载时读一次。
// 键 =「会话 | 进行中轮 | 最新一条已结束的轮」：往前翻页补进的是更早的轮，键不变；有轮结束时才变。
function lastEndedTurnId(): string {
  for (let i = entries.value.length - 1; i >= 0; i--) {
    const e = entries.value[i]!
    if (e.kind === 'turn' && e.state !== 'running') return e.id
  }
  return ''
}
watch(() => `${sid.value}|${runningTurn.value?.id ?? ''}|${lastEndedTurnId()}`, () => void refreshChanges(), { immediate: true })
const loadDiff = (path: string) => loadSessionFileDiff(sid.value, relToRoot(root.value, path))
const loadEdit = (actionId: string, index: number, ref?: ConvBodyRef) => loadEditDiff(sid.value, actionId, index, ref)
// 子任务自己的过程：只有进行中的对话读得到；回看页（对话已结束）如实说「不在进行」。
const loadSubtask = (actionId: string, q: SubtaskQuery): Promise<ConvSubtaskProcess> =>
  isRecord.value ? Promise.resolve({ sessionId: sid.value, actionId, ok: false, reason: 'ended' }) : loadSubtaskProcess(sid.value, actionId, q)

// ── 拖入：整页都是落点 ──
// 右侧文件栏拖来的文件 / 目录（x-kite-fileref）不是上传：把路径文本放进输入框光标处；落点高亮与拖文件进来一致。
let refDepth = 0
const refDragging = ref(false)
const hasFileRef = (e: DragEvent) => !!e.dataTransfer?.types.includes(FILE_REF_MIME)
function onDragEnter(e: DragEvent) {
  if (hasFileRef(e)) {
    refDepth++
    refDragging.value = true
    return
  }
  att.onDragEnter(e)
}
function onDragLeave() {
  refDepth = Math.max(0, refDepth - 1)
  if (!refDepth) refDragging.value = false
  att.onDragLeave()
}
function onDrop(e: DragEvent) {
  refDepth = 0
  refDragging.value = false
  const raw = e.dataTransfer?.getData(FILE_REF_MIME)
  if (raw) {
    e.preventDefault()
    att.onDragLeave()
    const dragged = parseFileRef(raw)
    if (!dragged) return
    if (dragged.machineId !== machineId.value) {
      att.note.value = chatWords.value.fileRefOtherMachine
      return
    }
    att.note.value = ''
    composer.value?.insertText(fileRefPath(dragged, root.value))
    return
  }
  const items = Array.from(e.dataTransfer?.items ?? [])
  if (items.some((it) => it.webkitGetAsEntry?.()?.isDirectory)) {
    e.preventDefault()
    att.onDragLeave()
    att.note.value = chatWords.value.folder
    return
  }
  att.onDrop(e)
}

// 对话还在启动：消息先收下，启动好了自动送出；这期间输入框照常可发，但同一条话不重复入队。
const starting = computed(() => !isRecord.value && phase.value?.phase === 'preparing')
// 已等多久：起点取最早那条消息（启动时一起交出的首条）的发出时刻，没有消息就取会话开始的时刻，都读不出来就取本页第一次看到它的时刻。
const startingShown = computed(() => page.state.value === 'loading' && phase.value?.phase === 'preparing')
const startingFrom = computed(() => {
  const sent = deliveries.list(sid.value).map((d) => Date.parse(d.createdAt)).filter((n) => Number.isFinite(n))
  if (sent.length) return Math.min(...sent)
  const at = Date.parse(props.session.startedAt)
  return Number.isFinite(at) ? at : startSeen
})
const startingWaited = computed(() => interpolate(chatWords.value.startingWaited, { elapsed: startingElapsedText(locale.value, Math.max(0, startClock.value - startingFrom.value)) }))
watch(startingShown, (on) => {
  stopStartClock()
  if (!on) return
  startClock.value = Date.now()
  startTimer = setInterval(() => (startClock.value = Date.now()), 1000)
}, { immediate: true })
// 启动没成：对话已结束、还没有过任何一轮。说明原因并给「重新打开」（失败的消息各自在气泡上带重发）。
const startFailed = computed(() => !isRecord.value && phase.value?.phase === 'ended' && !!phase.value.code && !entries.value.some((e) => e.kind === 'turn'))
const sessionActions = useSessionActions()
async function onReopenStart() {
  try {
    await sessionActions.resume(props.session)
  } catch {
    toastError(chatWords.value.startFailedNotice)
  }
}
const blocked = computed<'offline' | 'ended' | undefined>(() => chatBlockedOf({ ended: ended.value, offline: suspended.value || load.value === 'offline', phase: phase.value?.phase }))
// 对话结束的那一刻：输入框里没发出去的字立刻存到服务端（页面随即换成记录版，记录页要读得到；不等 800ms 的停顿保存）。
watch(blocked, (now, was) => {
  if (now === 'ended' && was !== 'ended' && !isRecord.value) void draft.flush()
})
const lastTurnEndReason = computed(() => {
  const list = entries.value
  for (let i = list.length - 1; i >= 0; i--) {
    const e = list[i]!
    if (e.kind === 'turn') return e.endReason
  }
  return undefined
})
const turnFailure = computed(() => {
  if (runningTurn.value) return null
  // 这一轮因模型报错停下、且已读到原因：原因与下一步由对话里的停下提示说，不再叠一张「原因不明」的失败卡。
  if (lastTurnEndReason.value === 'model_error' && props.session.modelStop) return null
  const f = failureShownOf(phase.value, phaseStore.failures[sid.value], lastTurnEndReason.value)
  return f && hostedContainer.value ? { ...f, code: hostedFailureCode(f.code, true) } : f
})
type PageIntent = { intent: true }
function onOlder(o?: PageIntent) {
  conv.loadOlder(sid.value, props.source, o)
}
function onNewer(o?: PageIntent) {
  conv.loadNewer(sid.value, props.source, o)
}
function onFailureAction(a: DsrAction) {
  if (a === 'resend') {
    const failed = lastFailedDeliveryId()
    if (failed) void onRetry(failed)
  } else if (a === 'topup') window.open(DEEPSEEK_TOPUP_URL, '_blank', 'noopener,noreferrer')
  else if (a === 'fill_key') onFillKey(keyFill.value?.action ?? 'setup')
  else if (a === 'replace_key') onFillKey('replace')
  else if (a === 'update_machine') goUpdateMachine(machineId.value)
}

// ── 换模型 / 思考深度 ──
const sw = useSessionSwitch(current, {
  agentName,
  busy: computed(() => !!runningTurn.value),
  ended: computed(() => ended.value),
  offline: computed(() => suspended.value || load.value === 'offline'),
  hasQueuedMessages: computed(() => {
    const list = stagedList.value
    return list?.mode === 'auto' && list.busy && list.items.length > 0
  }),
  now: computed(() => now.value),
})

// ── 权限：输入框旁的盾牌 ──
const perm = useChatPermission(current, { agentName, busy: computed(() => !!runningTurn.value) })

// ── 没生效的设置：常驻在「模型 · 深度」小卡末尾；会话起来时、以及之后又有新的一项到达时，在角落弹一次浮层（不占位，与终端页同一处实现）。──
const { lines: unappliedText } = useUnappliedToast(() => sid.value, {
  skip: () => isRecord.value,
  // 浮层可能在对话页挂载前就弹出（进页时已有几项没生效）：小卡在点「查看」时再找，不在弹出那一刻找。
  view: () => ({
    label: t('unapplied.toastView'),
    run: () => {
      const chip = document.querySelector<HTMLElement>('[data-testid="chat-model"]')
      if (chip && !sw.popOpen.value) sw.open(chip)
    },
  }),
})

onBeforeUnmount(() => {
  clearInterval(clock)
  stopStartClock()
  images.dispose()
  videos.dispose()
  for (const u of new Set(previews.values())) URL.revokeObjectURL(u)
  releaseConv?.()
  releaseDeliveries?.()
  releaseStaged?.()
})
</script>

<template>
  <section class="cpn" data-testid="chat-pane" :data-session="sid" :data-source="source">
    <div v-if="pageBlock === 'resumeSlow'" class="cpn-block" role="status" data-testid="chat-resume-slow" data-state="resumeSlow">
      <p>{{ interpolate(words.resumingWaited, { n: page.elapsedSec.value }) }}</p>
      <p>{{ words.resumeSlow }}</p>
      <button type="button" class="wb-btn" data-testid="chat-resume-terminal" @click="toGeek">{{ words.resumeSlowTerminal }}</button>
    </div>
    <div v-else-if="pageBlock" class="cpn-block" role="status" data-testid="chat-record-blocked" :data-state="pageBlock">
      <p>{{ t(`history.record.${pageBlock}` as MessageKey) }}</p>
      <button v-if="pageBlock !== 'gone'" type="button" class="wb-btn" data-testid="chat-record-retry" @click="conv.retryLoad(sid, source)">{{ t('history.record.retry') }}</button>
    </div>
    <p v-if="!pageBlock && resumeFailedNote" class="cpn-resume-failed" role="alert" data-testid="chat-resume-failed">
      <span>{{ resumeFailedNote }}</span>
      <button type="button" class="wb-btn" data-testid="chat-resume-retry" @click="onRetryResume">{{ t('history.bar.retry') }}</button>
    </p>
    <p v-if="!pageBlock && recordNote" class="cpn-record-note" data-testid="chat-record-note" :data-note="recordNote">{{ t(`history.record.${recordNote}` as MessageKey) }}</p>
    <ChatView
      v-if="!pageBlock"
      :entries="entries"
      :agent="agentName"
      :model-labels="sessionModelLabels"
      :load="load"
      :resume-waited="page.elapsedSec.value"
      :empty-text="page.state.value === 'resumeFailed' ? '' : isRecord ? t('history.record.empty') : undefined"
      :availability="availability"
      :geekless="geekless"
      :key-fill="keyFill"
      :older-more="(entry?.olderSeq ?? 0) > 0"
      :older-held="!!entry?.prefetchHeld?.top"
      :newer-held="!!entry?.prefetchHeld?.bottom"
      :sync="entry?.sync ?? 'idle'"
      :loading-older="!!entry?.loadingOlder"
      :newer-more="(entry?.newerSeq ?? 0) > 0"
      :loading-newer="!!entry?.loadingNewer"
      :detached="!!entry?.detached"
      :tail-new="!!entry?.tailNew"
      :jump="entry?.jump ?? null"
      :nav="navView"
      :nav-state="entry?.navState ?? 'none'"
      :workdir="workdir"
      :load-diff="loadDiff"
      :load-edit-diff="loadEdit"
      :load-subtask="loadSubtask"
      :dropping="att.dragging.value || refDragging"
      :wait-local="waitLocal"
      :session-id="sid"
      :files="files"
      :machine-online="machineOnline"
      :machine-name="machineName"
      :images="images"
      :videos="videos"
      :model-stop="session.modelStop"
      :login="agentFacts.cap(agentFacts.bySession(session), 'login')"
      :record="isRecord"
      :phase="isRecord ? undefined : phase?.phase"
      :switching-mode="switchingMode"
      :background-shells="isRecord ? 0 : phaseStore.shellsOf(sid, props.session.backgroundShells)"
      :watchlist="isRecord ? undefined : watchlistOf(props.session)"
      :failure="isRecord ? null : turnFailure"
      @dragenter="onDragEnter"
      @dragover.prevent
      @dragleave="onDragLeave"
      @drop.prevent="onDrop"
      @pick="onPick"
      @answer-form="onAnswerForm"
      @chat-form="onChatForm"
      @geek="toGeek"
      @open-tools="onOpenTools"
      @retry-load="conv.retryLoad(sid, source)"
      @retry-delivery="onRetry"
      @withdraw-delivery="onWithdraw"
      @put-back-delivery="onPutBack"
      :put-back-blocked="inputHasContent"
      @force-queued="onForceQueued"
      :idle-compacting-since="idleCompactingSince"
      :force="forceView"
      :force-all="!managedQueue && (liveQueue?.count ?? 0) > 1"
      :managed-queue="managedQueue"
      :queue-withdraw="queueWithdrawView"
      @stop-turn="onStop"
      @withdraw-reply="(e: Waiting) => onReplyAction(e, 'withdraw')"
      @resend-reply="(e: Waiting) => onReplyAction(e, 'resend')"
      @update-machine="goUpdateMachine(machineId)"
      @fill-key="onFillKey"
      @failure-action="onFailureAction"
      @older="onOlder"
      @newer="onNewer"
      @retry-sync="conv.retrySync(convKey(sid, source))"
      @jump="(seq: number) => conv.jumpTo(sid, source, seq)"
      @jump-clear="conv.clearJump(sid, source)"
      @latest="conv.backToLatest(sid, source)"
      @viewport="(r: ConvViewport) => conv.setViewport(sid, source, r)"
    >
      <template v-if="isRecord" #composer>
        <RecordDraftNote :session-id="sid" :can-continue="recordCanContinue" />
        <ChatRecordBar :session="session" :can-continue="recordMain" :archive-id="recordArchiveId" @deleted="emit('deleted')" @availability="(v) => (recordCanContinue = v)" />
      </template>
      <template v-else #composer>
        <p v-if="stagedNotice && !(stagedList && stagedList.items.length)" class="cpn-notice" role="alert" data-testid="chat-staged-notice">{{ stagedNotice }}</p>
        <ChatStaged
          v-if="stagedList && stagedList.items.length"
          :list="stagedList"
          :shell-ready="shellMode === 'ready'"
          :vendor="session.vendor"
          :editing-id="staged.editing[sid]"
          :busy="stagedBusy"
          :notice="stagedNotice"
          :load-preview="previewMerge"
          @insert="onStagedInsert"
          @edit="(id) => staged.startEdit(sid, id)"
          @save="onStagedSave"
          @cancel="onStagedCancel"
          @remove="(id) => staged.remove(sid, id)"
          @remove-all="staged.removeAll(sid)"
          @merge="onStagedMerge"
          @resume="onStagedResume"
        />
        <p v-else-if="stagedNotice" class="cpn-notice" role="alert" data-testid="chat-staged-notice">{{ stagedNotice }}</p>
        <div v-if="syncPaused" class="cpn-sync" role="status" data-testid="chat-sync">
          <p class="cpn-sync-t" data-testid="chat-sync-text">
            <span>{{ syncText }}</span>
            <span v-if="syncBar === 'reload_failed'" class="nw" data-testid="chat-sync-failed">{{ chatWords.syncReloadFailed }}</span>
          </p>
          <span class="cpn-sync-acts">
            <template v-if="syncBar === 'still'">
              <button type="button" class="cpn-sync-btn" :disabled="modeSwitch.state.value === 'saving'" data-testid="chat-sync-geek" @click="toGeek">
                <template v-if="modeSwitch.state.value === 'saving'">{{ modeSwitch.note.value }}</template><ChatModeText v-else :tpl="chatWords.toGeek" />
              </button>
              <button type="button" class="cpn-sync-btn" data-testid="chat-sync-reload" @click="onReloadConversation">{{ chatWords.syncReload }}</button>
            </template>
            <template v-else>
              <button type="button" class="cpn-sync-btn" :disabled="syncBar === 'reloading'" data-testid="chat-sync-reload" @click="onReloadConversation">{{ syncBar === 'reloading' ? chatWords.syncReloading : chatWords.syncReload }}</button>
              <button v-if="syncBar === 'reload_failed'" type="button" class="cpn-sync-btn" :disabled="modeSwitch.state.value === 'saving'" data-testid="chat-sync-geek" @click="toGeek">
                <template v-if="modeSwitch.state.value === 'saving'">{{ modeSwitch.note.value }}</template><ChatModeText v-else :tpl="chatWords.toGeek" />
              </button>
            </template>
          </span>
        </div>
        <p v-if="modeSwitch.state.value === 'failed' || modeSwitch.state.value === 'conflict'" class="cpn-mode-note" role="status" data-testid="chat-mode-note">{{ modeSwitch.note.value }}</p>
        <p v-if="startingShown" class="cpn-hint" role="status" data-testid="chat-starting">{{ startingWaited }}</p>
        <p v-else-if="startFailed" class="cpn-notice" role="alert" data-testid="chat-start-failed">
          <span>{{ chatWords.startFailedNotice }}</span>
          <button type="button" class="cpn-force" data-testid="chat-start-reopen" @click="onReopenStart">{{ chatWords.startFailedReopen }}</button>
        </p>
        <p v-if="stopStuck" class="cpn-notice cpn-stuck" role="alert" data-testid="chat-stop-stuck">
          <span>{{ words.stopStuck }}</span>
          <button type="button" class="cpn-force" data-testid="chat-stop-force" @click="confirmForceEnd = true">{{ words.stopForce }}</button>
        </p>
        <ContainerLoading v-if="containerStarting" />
        <SwitchStatusBar :strip="sw.strip.value" :result="sw.result.value" @undo="sw.undo" @retry="sw.retry" @dismiss="sw.dismiss" />
        <div v-if="isAutomationSession" class="cpn-readonly" data-testid="chat-automation-readonly">
          <span>{{ t('automations.session.readonly') }}</span>
          <button type="button" class="cpn-sync-btn" :disabled="followingUp" data-testid="chat-automation-followup" @click="followUpFromSession">{{ t('automations.session.followUp') }}</button>
        </div>
        <ChatComposer
          v-else
          ref="composer"
          v-model="draft.text.value"
          v-model:mentions="draft.mentions.value"
          :machines="mentionMachines"
          :att="att"
          :model-label="modelLabel"
          :model-title="modelSnap.title"
          :shell="shellMode"
          :slash-commands="slashCommands"
          :conv-commands="sessionCommands"
          :unknown-command="unknownCommand?.name"
          :preview="attPreview"
          :switch-entry="sw.entry.value"
          :switch-title="sw.entryTitle.value"
          :switch-open="sw.popOpen.value"
          :permission="perm.chip.value"
          :permission-open="perm.pop.value.open"
          :running="!!runningTurn"
          :blocked="blocked"
          :sending="sending"
          :sync-state="draft.syncState.value"
          :unsynced-reason="draft.unsyncedReason.value"
          @send="onSend"
          @stop="onStop"
          @open-permission="perm.open"
          @open-switch="sw.open"
          @fill-command="(name: string) => { draft.text.value = `/${name}`; unknownCommand = null; composer?.focus() }"
        />
      </template>
    </ChatView>
    <PermissionPop v-if="!isRecord" v-bind="perm.pop.value" @close="perm.close" @pick="perm.pick" @undo="perm.undo" />
    <ConfirmDialog v-if="!isRecord" v-bind="perm.dialog.value" data-testid="permission-confirm" @confirm="perm.onConfirm" @cancel="perm.onCancel" />
    <SwitchModelPop
      v-if="!isRecord"
      :open="sw.popOpen.value"
      :anchor="sw.anchor.value"
      :model="sw.shownModel.value"
      :options="sw.catalog.value"
      :effort="sw.shownEffort.value"
      :efforts="sw.efforts.value"
      :effort-fixed="sw.effortFixed.value"
      :effort-pending-model="sw.effortPendingModel.value"
      :switching="sw.applying.value"
      :options-state="sw.optionsState.value"
      :fail-text="sw.failText.value"
      @reread="sw.reread"
      :blocked="sw.blocked.value"
      :key-view="keyView.view.value"
      :key-agent="props.session.agent"
      :key-stopped="keyView.stopped.value"
      :unapplied="unappliedText"
      @resolve="(code: string) => onResolveBlocked(code)"
      @key-action="onKeyAction"
      @close="sw.popOpen.value = false"
      @model="sw.chooseModel"
      @effort="sw.chooseEffort"
    />
    <ConfirmDialog
      v-if="!isRecord"
      :open="confirmForceEnd"
      :title="words.stopForceTitle"
      :message="words.stopForceBody"
      :confirm-label="words.stopForceOk"
      :cancel-label="words.stopForceCancel"
      danger
      @confirm="forceEnd"
      @cancel="confirmForceEnd = false"
    />
    <ConfirmDialog
      v-if="!isRecord"
      :open="!!sw.confirm.value"
      :title="sw.confirmTitle.value"
      :message="sw.words.value.confirmBody"
      :lines="sw.confirmLines.value"
      :confirm-label="sw.words.value.confirmGo"
      :cancel-label="sw.words.value.confirmCancel"
      @confirm="sw.onConfirm"
      @cancel="sw.cancelConfirm"
    />
    <SessionCommandDialog v-if="!isRecord && commandListing" :open="commandOpen" :listing="commandListing" @close="commandOpen = false" @closed="commandListing = null" @go="onCommandGo" />
    <!-- 挂到 body：会话页骨架 .conv-body 是尺寸容器，fixed 遮罩留在里面会被关在对话区里。 -->
    <Teleport v-if="!isRecord && draft.conflict.value" to="body">
      <DraftConflictDialog
        :mine="draft.conflict.value.mine"
        :other="draft.conflict.value.other"
        @choose="(c) => draft.resolveConflict(c)"
      />
    </Teleport>
  </section>
</template>

<style scoped>
.cpn-readonly { display: flex; align-items: center; justify-content: space-between; gap: 10px; margin: 0 14px 10px; padding: 9px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-3); font-size: 12.5px; color: var(--ink-2); }
.cpn-hint { margin: 0 0 8px; padding: 0 14px; font-size: 12px; color: var(--ink-2); text-wrap: pretty; }
.cpn-notice .nw { white-space: nowrap; }
.cpn-notice { margin: 0 0 8px; padding: 0 14px; font-size: 12px; color: var(--verm-ink); text-wrap: pretty; }
.cpn-stuck { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; }
.cpn-force { padding: 2px 10px; border: 1px solid currentColor; border-radius: 6px; background: transparent; color: inherit; font: inherit; cursor: pointer; }
.cpn-force:hover { background: color-mix(in srgb, currentColor 10%, transparent); }
.cpn-sync { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 12px; margin: 0 0 8px; padding: 0 14px; font-size: 12.5px; color: var(--ink-2); }
.cpn-sync-t { flex: 1 1 16em; min-width: 0; margin: 0; text-wrap: pretty; line-break: strict; }
.cpn-sync-t::before { content: ""; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; background: var(--gold); vertical-align: 1px; }
.cpn-sync-t .nw { white-space: nowrap; }
.cpn-sync-acts { flex: none; display: inline-flex; flex-wrap: wrap; gap: 6px; }
.cpn-mode-note { margin: 0 0 8px; padding: 0 14px; font-size: 12.5px; color: var(--ink-2); }
.cpn-mode-note::before { content: ""; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; background: var(--gold); vertical-align: 1px; }
.cpn-sync-btn { padding: 4px 12px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; cursor: pointer; }
.cpn-sync-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.cpn-sync-btn:disabled { opacity: .55; cursor: default; }
.cpn-sync-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.cpn-block { display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 10px; flex: 1 1 auto; padding: 24px; color: var(--ink-soft); font-size: 14px; text-align: center; }
.cpn-block p { margin: 0; text-wrap: pretty; line-break: strict; }
.cpn-resume-failed { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; margin: 8px 14px 0; font-size: 13px; color: var(--verm-ink); }
.cpn-resume-failed span { flex: 1 1 16em; min-width: 0; text-wrap: pretty; line-break: strict; }
.cpn-record-note { margin: 8px 14px 0; padding: 6px 10px; border-radius: 8px; background: var(--paper-2); color: var(--ink-soft); font-size: 12px; text-wrap: pretty; }
.cpn { position: relative; display: flex; flex-direction: column; flex: 1 1 auto; min-width: 0; min-height: 0; }
</style>
