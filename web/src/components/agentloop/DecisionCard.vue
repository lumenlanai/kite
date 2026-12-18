<script setup lang="ts">
// 一件等你决定的事：问题 + 谁问的、为了什么 + 背景（默认收起）+ 可点的候选 + 自由答复 +「不需要了」。
// 答复与撤下都走 decisions store（乐观拿掉、失败放回并提示）；同一件事在会话页的评审卡由 store 一并收掉。
import { computed, ref, watch } from 'vue'
import { useOverlayHost } from '../../composables/useOverlayHost'
import { useRouter } from 'vue-router'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import { useRouteDialogsStore } from '../../stores/routeDialogs'
import { sessionLabel, sessionTreeLabel } from '../../util/format'
import { splitTail } from '../../util/cjkText'
import { agoText } from '../../util/agoText'
import { locale, t, type MessageKey } from '../../i18n'
import { vFullText } from '../../directives/fullText'
import { decisionKindOf } from '../../util/decisionKind'
import { agentDisplayOf } from '../../util/agentDisplay'
import { agentKeyDisplay } from '../../i18n/agentKey'
import ServerAccessCard from '../devices/ServerAccessCard.vue'
import OpsSwitchCard from '../devices/OpsSwitchCard.vue'
import CustomAgentDecisionCard from '../devices/CustomAgentDecisionCard.vue'
import AccessDecisionCard from './AccessDecisionCard.vue'
import AcceptancePlanCard from './AcceptancePlanCard.vue'
import MachineIdentityDecisionCard from './MachineIdentityDecisionCard.vue'
import McpChangeCard from '../mcp/McpChangeCard.vue'
import SkillChangeCard from '../mcp/SkillChangeCard.vue'
import OpsCallCard from '../ops/OpsCallCard.vue'
import AgentKeyDecisionCard from './AgentKeyDecisionCard.vue'
import DossierExpandDecisionCard from './DossierExpandDecisionCard.vue'
import MachineQuotaDecisionCard from './MachineQuotaDecisionCard.vue'
import SecretModeDecisionCard from './SecretModeDecisionCard.vue'
import InlineConfirm from '../ui/InlineConfirm.vue'
import DirPicker from '../DirPicker.vue'
import MachineSelect from '../MachineSelect.vue'
import { answerValueFor, askOptions, askText, decisionOptionLabel } from '../../util/actionAsk'
import { decisionOptionItems } from '../../util/decisionChoices'
import { BRIEF_ACCEPT_CODE, type CriteriaChangeItem, type DecisionView } from '../../wire/events'
import { WORKFLOW_WAIT_KEYS } from '../../api/workflows'
import { workflowReplyActions, workflowReplyNeedsNote } from '../../util/workflowDecision'
import { isAdminOpDecision } from '../../util/adminOpDecision'
import { approvalFailed, approvalOutcomeText } from '../../util/approvalOutcome'
import { approvalAsk, approvalFactLines, approvalState, approvalStateText, isUnifiedApproval } from '../../util/approvalCard'
import { decisionsHook, opsDeskHook, secretsHook } from '@lumenlanai/kite-web/hooks'

// local：对话视图（轻松模式）里的审批 / 提问也画成这张卡，但答复不走「等你决定」的服务端流程，
// 而是交给调用方直接点选终端里的原生选项；此时没有自由答复框与「不需要了」，只有选项按钮。
export interface LocalDecisionHooks {
  pick(opt: string, index: number): void
  busy?: boolean
  /** 各选项的补充说明（与选项按位对应），显示在按钮标题下方、次要色。 */
  hints?: (string | undefined)[]
  /** 卡头的第一句，如「Claude 在等你」。 */
  askedLabel: string
}
const props = defineProps<{ decision: DecisionView; local?: LocalDecisionHooks }>()
const decisions = useDecisionsStore()
const fleet = useFleetStore()

// 弹框挂到 body，开在模态 <dialog> 里时挂进那个 dialog：规则见 composables/useOverlayHost。
const overlayHost = useOverlayHost()

const d = computed(() => props.decision)
// 持久待决项可以比发问的会话活得久：那个会话多半已结束、不在已加载的会话列表里，按编号补取它的名字 / 行动代号 / 目的。
watch(() => d.value.sessionId, (sid) => { if (sid) void fleet.ensureSessions([sid]).catch(() => {}) }, { immediate: true })
const busy = computed(() => (props.local ? !!props.local.busy : decisions.isBusy(d.value.id)))
// 这张卡的种类：普通提问 / 主持申请改达成条件 / 这一版页面不认得的新种类（只画一张提示卡，见下面的 unknown 分支）。
// unknown 画成一张中性的提示卡：没有问题、没有作答的按钮。
const kind = computed(() => decisionKindOf(d.value))
// 清理确认与创作确认两种卡只由版本自己发起，卡面正文也由它给；没有就不进这两支。
const bodies = decisionsHook().bodies ?? {}
const extraCard = computed(() => decisionsHook().extraCards?.[kind.value]?.component)
const isCrit = computed(() => kind.value === 'criteria_change')
// 自动化的结果卡（卡号 bk_）：只读——摘要 + 「知道了」，没有自由答复框，也没有「不需要了」。
const isBotResult = computed(() => kind.value === 'bot_result')
const crit = computed(() => d.value.criteria)
// 申请卡有了结局（已生效 / 没同意 / 条件已变 / 撤回 / 过期）：原位显示结果，不再给作答的控件。
const settled = computed(() => isCrit.value && d.value.status !== 'pending')
// 已同意、但没能执行的审批：留在原位说清结局，给「重试」（能重试时）与「知道了」。
const failedApproval = computed(() => !!approval.value && approvalFailed(d.value))
const failedOutcome = computed(() => (failedApproval.value ? approvalOutcomeText(d.value.approval!.outcome!) : ''))
function retryApproval() {
  if (!busy.value) void decisions.retryApproval(d.value.id)
}
const outcomeKey = computed<MessageKey>(() => {
  const s = d.value.status
  if (s === 'withdrawn') return 'decision.criteria.outcome.withdrawn'
  if (s === 'expired') return 'decision.criteria.outcome.expired'
  const o = crit.value?.outcome
  if (o === 'applied' || o === 'rejected' || o === 'stale') return `decision.criteria.outcome.${o}` as MessageKey
  return 'decision.criteria.outcome.done'
})
// 托管行动里的提问（kind=action_ask）：云鸢自己发的问按码出话，领队 / 执行体写的问话原样显示；选项同理，点下去回码（有码时）或原文。
const isActionAsk = computed(() => kind.value === 'action_ask')
const aa = computed(() => d.value.actionAsk)
const aaPayload = computed(() => ({
  question: d.value.question,
  options: d.value.options,
  questionCode: aa.value?.questionCode,
  questionParams: aa.value?.questionParams,
  optionCodes: aa.value?.optionCodes,
}))
const aaAction = computed(() => aa.value?.projectTitle?.trim() || '')
const aaOptions = computed(() => (isActionAsk.value ? askOptions(aaPayload.value) : []))
// 提问卡的「要定的点」：有它时卡面直接列出每一点与推荐，依据按点展开；context 退为补充说明。
const brief = computed(() => (!d.value.approval && !isActionAsk.value && d.value.brief?.points?.length ? d.value.brief : null))
const briefRecommend = computed(() => (brief.value?.points.length === 1 ? brief.value.points[0].recommend.trim() : ''))
const openBasis = ref<number[]>([])
function toggleBasis(i: number) {
  openBasis.value = openBasis.value.includes(i) ? openBasis.value.filter((x) => x !== i) : [...openBasis.value, i]
}
// 按钮：label 是显示的话，value 是点下去回给服务端的值。云鸢自拟的封闭卡带 optionCodes——按码出本语言的话、回码；
// 智能体自己发的卡没有码——原文显示、回原文。托管行动里的提问另走自己的码表（actionAsk）。
const cardItems = computed(() =>
  isBotResult.value
    ? [{ label: t('automations.result.ack'), value: d.value.options?.[0] ?? t('automations.result.ack') }]
    : isActionAsk.value
    ? aaOptions.value.map((opt) => ({ label: decisionOptionLabel(opt), value: opt }))
    : brief.value && !d.value.options?.length
    ? [{ label: t(brief.value.points.length === 1 ? 'decision.brief.acceptOne' : 'decision.brief.acceptAll'), value: BRIEF_ACCEPT_CODE }]
    : decisionOptionItems(d.value).map((it, i) => ({ ...it, label: critFallbackLabel(it.label, i) })),
)
const questionText = computed(() => {
  if (isCrit.value) return t('decision.criteria.question')
  if (isActionAsk.value) return askText(aaPayload.value) || t('actionAsk.fallbackQuestion')
  return d.value.question
})
// 申请卡里：背景就是主持写的理由；选项按位置显示本界面语言的叫法，点下去原样发服务端给的那串字。
const contextText = computed(() => (isCrit.value ? crit.value?.reason || d.value.context || '' : d.value.context || ''))
// 申请卡没带 optionCodes（更早的服务端）时，仍按位置显示本界面语言的叫法。
function critFallbackLabel(label: string, i: number): string {
  if (!isCrit.value || d.value.optionCodes?.length) return label
  return i === 0 ? t('decision.criteria.agree') : i === 1 ? t('decision.criteria.disagree') : label
}

interface ChangeRow {
  op: CriteriaChangeItem['op']
  oldTitle?: string
  newTitle?: string
  oldDetail?: string
  newDetail?: string
}
// 改动清单的一行：新增只有新文；去掉只有旧文；改为把变了的字段旧文划掉、新文放在下面；调整顺序只写条目名。
const changeRows = computed<ChangeRow[]>(() =>
  (crit.value?.changes ?? []).map((c) => {
    const from = c.from
    const to = c.to
    if (c.op === 'add') return { op: c.op, newTitle: to?.title, newDetail: to?.detail || undefined }
    if (c.op === 'remove') return { op: c.op, oldTitle: from?.title }
    if (c.op === 'reorder') return { op: c.op, newTitle: to?.title || from?.title }
    const titleChanged = !!from && !!to && from.title !== to.title
    const detailChanged = !!from && !!to && (from.detail ?? '') !== (to.detail ?? '')
    return {
      op: c.op,
      oldTitle: titleChanged ? from?.title : undefined,
      newTitle: to?.title || from?.title,
      oldDetail: detailChanged ? from?.detail || undefined : undefined,
      newDetail: detailChanged || to?.detail ? to?.detail || undefined : undefined,
    }
  }),
)
function reloadPage() {
  location.reload()
}

// 会话发问时 relay 可能拿会话标题当名字（形如「claude · repo」）：与机群树同样去掉冗余的工具名前缀。
const askerName = computed(() => {
  if (d.value.asker?.kind === 'product' && d.value.release?.product === 'kite') return t('notifyCenter.product.kite')
  const raw = d.value.asker?.name?.trim()
  if (!raw) return t('decision.fallbackAsker')
  return d.value.asker.kind === 'session' ? sessionTreeLabel({ id: '', title: raw }) : raw
})
// 发问的会话：优先用机群里它此刻的名字（可能被改过名），其次用待决项里带的标题；都没有就不显示这一行。
const sessionName = computed(() => {
  if (isCrit.value) return ''
  const sid = d.value.sessionId
  const live = sid ? fleet.sessions.find((x) => x.id === sid) : undefined
  if (live?.title?.trim()) return sessionTreeLabel(live)
  const title = d.value.sessionTitle?.trim()
  return title ? sessionTreeLabel({ id: '', title }) : ''
})
// 带代号的行动里发的问题：卡片头部注明来自哪条行动（牵线 J4）。
const actionCodename = computed(() => {
  if (isCrit.value) return crit.value?.codename?.trim() || ''
  const sid = d.value.sessionId
  return (sid ? fleet.sessions.find((x) => x.id === sid)?.task?.codename?.trim() : '') || ''
})
// 主持会话的标题就是行动代号时，卡头已写「来自「<代号>」」，不再重复一行。
const showSession = computed(() => !!sessionName.value && !approval.value && sessionName.value !== actionCodename.value)
const goal = computed(() => {
  if (isCrit.value) return ''
  const own = d.value.goal?.trim()
  if (own) return own
  const sid = d.value.sessionId
  return (sid ? fleet.sessions.find((x) => x.id === sid)?.goal?.trim() : '') || ''
})
const asked = computed(() => agoText(d.value.createdAt))
// 申请卡由本行动的主持会话发起时，卡头已写「来自「<代号>」」，这里只说是主持的申请，不再重复一遍会话名。
const askedLabel = computed(() => {
  if (props.local) return props.local.askedLabel
  if (isBotResult.value) return t('automations.result.decideNote')
  if (isCrit.value && d.value.asker?.kind === 'session') return t('decision.criteria.askedByHost')
  // 托管行动：卡头已写「行动「…」」，这里只说是谁问的（领队 / 这一步的执行智能体）。
  if (isActionAsk.value) return t(aa.value?.fromWorker ? 'actionAsk.askedByWorker' : 'actionAsk.askedByLead')
  return t('decision.askedBy', { name: askerName.value })
})
const remain = computed(() => {
  // 申请默认 7 天到期：按分钟倒数没有意义，申请卡不显示。
  if (isCrit.value) return ''
  // 已经有结局的卡不再倒数。
  if (d.value.status !== 'pending') return ''
  const iso = d.value.expiresAt
  if (!iso) return ''
  const ms = Date.parse(iso)
  if (Number.isNaN(ms)) return ''
  const left = ms - Date.now()
  if (left <= 0) return ''
  return t('decision.expiresIn', { m: Math.max(1, Math.ceil(left / 60000)) })
})

// 「同意才执行」的决定（开成员 / 调高同时路数）：问题与按钮都按界面语言用结构化内容拼，不显示服务端的那句话；
// 不给自由答复框——只有同意（options[0]）与不同意（options[1]）两个答案。
const approval = computed(() => d.value.approval)
const approvalAction = computed(() => approval.value?.actionTitle?.trim() || t('decision.approval.fallbackAction'))
// 统一发卡（D-UNI）的种类：问题按种类出话、下面逐条列事实；认不出的种类走下面原有的说法或服务端原文。
const unified = computed(() => isUnifiedApproval(approval.value))
const approvalFacts = computed(() => (unified.value ? approvalFactLines(approval.value?.facts) : []))
// 答复之后、不是失败的结局（执行中 / 已完成 / 没同意 / 到期 / 撤回）：在原位翻成一句话，卡片大小不变，点「知道了」才收起。
const approvalSettledText = computed(() => (approval.value && !failedApproval.value ? approvalStateText(d.value) : ''))
const approvalSettledState = computed(() => (approval.value ? approvalState(d.value) : 'pending'))
const approvalQuestion = computed(() => {
  const a = approval.value
  if (!a) return ''
  if (unified.value) return approvalAsk(a)
  if (a.kind === 'raise_concurrency') return t('decision.approval.raise', { action: approvalAction.value, from: a.max, to: a.to ?? a.max })
  if (a.kind === 'defaults_widen') {
    // 一份申请可能同时改审批方式和同时路数；路数不改时 to 为空。
    const raise = { from: a.max, to: a.to ?? a.max }
    if (!a.to) return t('decision.approval.widenAuto')
    if (a.mode === 'auto') return t('decision.approval.widenAutoMax', raise)
    if (a.mode === 'ask') return t('decision.approval.widenAskMax', raise)
    return t('decision.approval.widenMax', raise)
  }
  // 开的是容器（补版 §T3.2）：目标写「容器：<名称>」，不写电脑。
  const box = a.containerName?.trim()
  const target = box ? `${t('approval.target.container')}${locale.value === 'zh' ? '：' : ': '}${box}` : a.machine?.trim() || t('decision.approval.fallbackMachine')
  // 智能体写显示名（机群快照登记的那一份，与密钥界面同一口径）；取不到就换一句不提智能体的话，不露 deepseek 这类标识。
  const id = a.agent?.trim() || ''
  const shown = id ? agentDisplayOf(id) : undefined
  if (!shown) return t('decision.approval.start.anyAgent', { asker: approvalAction.value, machine: target })
  return t('decision.approval.start', { action: approvalAction.value, machine: target, agent: agentKeyDisplay(shown, id) })
})
// 默认设置的申请不属于某一条行动，没有「在跑几路」可说。
const approvalLoad = computed(() => (approval.value && !unified.value && approval.value.kind !== 'defaults_widen' ? t('decision.approval.load', { m: approval.value.running, n: approval.value.max }) : ''))
const approvalGoal = computed(() => (approval.value?.kind === 'start_member' ? approval.value.goal?.trim() || '' : ''))
const approveAnswer = computed(() => cardItems.value[0]?.value || '')
const declineAnswer = computed(() => cardItems.value[1]?.value || '')

const showContext = ref(false)
const draft = ref('')

function pick(opt: string, i = -1) {
  if (busy.value) return
  if (props.local) {
    props.local.pick(opt, i)
    return
  }
  // 托管行动的问：有码就回码（服务端按码判后果，不必猜界面是哪种语言），没码回原文。
  const value = isActionAsk.value ? answerValueFor(aaPayload.value, i) ?? d.value.options?.[i] ?? opt : opt
  void decisions.answer(d.value.id, value)
}

// 要选一个目录来答的问（领队定不了这一步在哪儿做）：先机器后目录，一路用选择器，不让人手填路径。
const aaWorkspace = computed(() => isActionAsk.value && aa.value?.answerKind === 'workspace')
// 机器选择器直接摆在卡上（汇流 DC-1 复审 W5）：选了机器就弹出目录选择器，关掉它就回到没选的样子，
// 不再多一层「选个目录 / 取消」的开关——那个「取消」看不出取消的是什么。
const dirMachine = ref('')
function closeDirPick() {
  dirMachine.value = ''
}
function onPickDir(path: string) {
  closeDirPick()
  if (!busy.value && path) void decisions.answer(d.value.id, path)
}
async function send() {
  if (busy.value || !draft.value.trim()) return
  const ok = await decisions.answer(d.value.id, draft.value)
  if (ok) draft.value = ''
}
function onKey(e: KeyboardEvent) {
  // 回车发送、Shift+回车换行；输入法组字中的回车不算。
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
    e.preventDefault()
    void send()
  }
}
function dismiss() {
  if (busy.value) return
  void decisions.dismiss(d.value.id)
}
function acknowledge() {
  decisions.acknowledge(d.value.id)
}

// 发布 / 退回请求（kind=release）：卡上只去发布页确认，或「不发了 / 不用退回」。
const router = useRouter()
const rel = computed(() => d.value.release)
const releaseQuestion = computed(() => {
  const r = rel.value
  if (!r) return ''
  if (r.ask === 'confirm' && d.value.asker?.kind === 'product') {
    const name = r.product === 'kite' ? askerName.value : r.displayName
    return t('release.readyToConfirm', { name, v: r.version })
  }
  return r.ask === 'rollback'
    ? t('decision.release.rollbackQ', { name: r.displayName, v: r.rollbackPoint ?? '' })
    : t('decision.release.confirmQ', { name: r.displayName, v: r.version })
})
function openRelease() {
  const r = rel.value
  if (r) void router.push({ path: '/release', query: { run: r.runId } })
}

// 智能体请你粘贴一个密钥（kind=secret，卡号即密钥请求号）：卡上只说清谁想要什么、用来做什么，粘贴本身在密钥保管应用的输入框里完成——
// 点「去粘贴」先收起牌堆、再开粘贴框（任何时刻只有一个 modal），粘贴完或取消后回到牌堆（见 SecretRequestHost.vue）。
const dialogs = useRouteDialogsStore()
const sec = computed(() => d.value.secret)
const secWho = computed(() => {
  const s = sec.value?.source
  if (!s) return t('decision.secret.who.fallback')
  if (s.externalAgentName?.trim()) return t('decision.secret.who.external', { name: s.externalAgentName.trim() })
  const sid = d.value.sessionId
  const live = sid ? fleet.sessions.find((x) => x.id === sid) : undefined
  // 来源行：在线会话用会话标签（成员显示「代号 · 分路」），数据来自前端已有的会话列表；
  // 离线时回落到请求里的会话名。
  if (live) return sessionLabel(live)
  const raw = (s.sessionName || d.value.asker?.name || '').trim()
  return raw ? sessionTreeLabel({ id: '', title: raw }) : t('decision.secret.who.fallback')
})
const secQuestion = computed(() => {
  const s = sec.value
  if (!s) return ''
  // 使用已存的条目：问句是 C1，不说「想要一个密钥」，也不说 rotate / edit 一类的内部动作。
  if (s.usesSaved) return t('decision.secret.q.use', { who: secWho.value, name: s.name })
  return t(`decision.secret.q.${s.kind}` as MessageKey, { who: secWho.value, name: s.name })
})
const ENV_LABEL: Record<string, MessageKey> = { prod: 'keys.env.prod', test: 'keys.env.test', dev: 'keys.env.dev' }
const secWhere = computed(() => {
  const s = sec.value
  if (!s) return ''
  const env = s.environment ? ENV_LABEL[s.environment] : undefined
  return [s.source.machine, env ? t('decision.secret.env', { env: t(env) }) : ''].filter(Boolean).join(' · ')
})
// 一句话讲清粘贴之后会怎样：新密钥 / 换值看交不交给会话；修改 / 删除是提议，要你确认。
const secNote = computed<[string, string]>(() => {
  const s = sec.value
  if (!s) return ['', '']
  if (s.kind === 'edit' || s.kind === 'delete') return splitTail(t('decision.secret.confirmChange'))
  if (s.usesSaved) return splitTail(t('decision.secret.useSaved'))
  return splitTail(t(s.deliver ? 'decision.secret.deliver' : 'decision.secret.saveOnly'))
})
const secSameName = computed(() => splitTail(t(sec.value?.usesSaved ? 'decision.secret.sameNameUse' : 'decision.secret.sameName')))
// 主按钮：要粘贴新值 =「去粘贴」；修改 / 删除 / 使用已存的密钥都只是确认 =「去确认」。
const secOpenLabel = computed(() => t(sec.value && (sec.value.kind === 'edit' || sec.value.kind === 'delete' || sec.value.usesSaved) ? 'decision.secret.review' : 'decision.secret.paste'))
const secExpired = computed(() => d.value.status === 'expired' || (d.value.status === 'pending' && decisions.isExpired(d.value)))
const secSettled = computed(() => d.value.status !== 'pending' || secExpired.value)
const secRemain = computed(() => (secSettled.value ? '' : remain.value))
// 「知道了」：已过期的卡收起来（服务端还没来得及翻成过期、但时间已到的，本地也一并收起）。
function ackSecret() {
  if (d.value.status === 'pending') decisions.forget(d.value.id)
  else decisions.acknowledge(d.value.id)
}
// 粘贴框由版本给（公网）；没有时不出「去粘贴」。
const secrets = secretsHook()
function openPaste() {
  const s = sec.value
  if (!s || secSettled.value) return
  dialogs.close()
  secrets?.openRequest({ id: d.value.id, kind: s.kind, name: s.name, usesSaved: !!s.usesSaved }, { fromDeck: true })
}

// 受控工作流行动停下来等你（kind=workflow，汇流 DC-2）：在等什么按码出一句话，领队写的问题原样引在下面；
// 按钮与这一次能给的回应一一对应（批计划：批准 / 打回重写 / 终止；其余：继续或回答 / 终止），终止要在卡内再点一次确认。
// 账号运营发来、要你本人确认的事（kind=admin_op，汇流 DC-3）：卡上只有登记里的操作标题、提出与到期时间和「去确认」；
// 确认在确认页上由本人完成，处理好、撤回或过期时卡自己离场（store 跟着通知状态流走）。「稍后」就是翻到下一张。
const ao = computed(() => (isAdminOpDecision(d.value) ? d.value.adminOp : null))
// 标题是账号侧登记里的原文，目前每项操作只有中文名：中文以外的界面遇到含中文的标题就用兜底叫法，
// 界面里不混进别的语言；是哪一项操作，在确认页上看。
const aoTitle = computed(() => {
  const title = d.value.question.trim()
  if (!title || (locale.value !== 'zh' && /[\u3400-\u9fff]/.test(title))) return t('adminOps.untitled')
  return title
})
// 到期时刻：今天只写时刻，其它日子带上月日（跨年再带年）。
const aoExpires = computed(() => {
  const at = d.value.expiresAt ? new Date(d.value.expiresAt) : null
  if (!at || Number.isNaN(at.getTime())) return ''
  const now = new Date()
  const lang = locale.value === 'zh' ? 'zh-CN' : 'en-US'
  const time: Intl.DateTimeFormatOptions = { hour: '2-digit', minute: '2-digit', hour12: locale.value !== 'zh' }
  if (at.toDateString() === now.toDateString()) return new Intl.DateTimeFormat(lang, time).format(at)
  const date: Intl.DateTimeFormatOptions = { month: 'short', day: 'numeric', ...(at.getFullYear() !== now.getFullYear() ? { year: 'numeric' } : {}) }
  return new Intl.DateTimeFormat(lang, { ...date, ...time }).format(at)
})
const aoBody = computed(() => splitTail(t('adminOpCard.body')))
function aoGo() {
  if (ao.value) opsDeskHook()?.go(ao.value.requestId)
}

const wf = computed(() => d.value.workflow)
const wfKind = computed(() => wf.value?.pendingKind ?? '')
const wfActions = computed(() => (wf.value?.actions?.length ? wf.value.actions : workflowReplyActions(wfKind.value)))
const wfNeedsNote = (action: string) => (wf.value?.noteRequired ? wf.value.noteRequired.includes(action) : workflowReplyNeedsNote(wfKind.value, action))
const wfFrom = computed(() => (wf.value?.runTitle?.trim() ? t('actionAsk.from', { name: wf.value.runTitle.trim() }) : t('actionAsk.fromFallback')))
const wfBy = computed(() => {
  if (wfKind.value === 'approve_plan') return t('workflowCard.byPlan')
  if (wfKind.value === 'ask_user' || wfKind.value === 'plan_blocked') return t('actionAsk.askedByLead')
  return t('workflowCard.paused')
})
const wfText = computed(() => t(WORKFLOW_WAIT_KEYS[wfKind.value] ?? 'workflow.wait.generic', { task: String(wf.value?.taskSeq ?? '') }))
const wfTask = computed(() => {
  const x = wf.value
  return x?.taskSeq && x.taskTitle?.trim() ? t('workflowCard.task', { n: x.taskSeq, title: x.taskTitle.trim() }) : ''
})
const wfSteps = computed(() => (wfKind.value === 'approve_plan' ? (wf.value?.planSteps ?? []).filter((x) => x.trim()) : []))
// 回答领队的问题：主按钮叫「回答」；其余等待叫「继续」。
const wfAnswer = computed(() => wfNeedsNote('continue'))
const wfPlaceholder = computed(() => {
  if (wfKind.value === 'approve_plan') return t('workflow.panel.notePlanPlaceholder')
  return wfAnswer.value ? t('workflow.panel.noteAnswerPlaceholder') : t('workflow.panel.notePlaceholder')
})
const wfNote = ref('')
const wfNoteMissing = ref(false)
const wfNoteEl = ref<HTMLTextAreaElement | null>(null)
// 终止不带说明：转去确认终止时，「写一句再发送」那句提示就不该再挂着。
function wfAskAbort() {
  wfNoteMissing.value = false
}
function wfReply(action: string) {
  if (busy.value) return
  if (wfNeedsNote(action) && !wfNote.value.trim()) {
    wfNoteMissing.value = true
    wfNoteEl.value?.focus()
    return
  }
  wfNoteMissing.value = false
  void decisions.answerWorkflow(d.value.id, action, action === 'abort' ? '' : wfNote.value).then((ok) => {
    if (ok) wfNote.value = ''
  })
}
</script>

<template>
  <AccessDecisionCard v-if="kind === 'access'" :decision="d" />
  <component :is="bodies.storage_cleanup" v-else-if="kind === 'storage_cleanup' && bodies.storage_cleanup" :decision="d" />
  <MachineIdentityDecisionCard v-else-if="kind === 'machine_identity'" :decision="d" />
  <McpChangeCard v-else-if="kind === 'mcp_change'" :decision="d" />
  <SkillChangeCard v-else-if="kind === 'skill_change'" :decision="d" />
  <OpsCallCard v-else-if="kind === 'ops_call'" :decision="d" />
  <AcceptancePlanCard v-else-if="kind === 'acceptance_plan'" :decision="d" />
  <component :is="bodies.create_confirm" v-else-if="kind === 'create_confirm' && bodies.create_confirm" :decision="d" />
  <component :is="extraCard" v-else-if="extraCard" :decision="d" />
  <AgentKeyDecisionCard v-else-if="kind === 'agent_key'" :decision="d" />
  <div v-else-if="kind === 'server_access' && d.serverAccess" class="dc-sv" data-testid="decision-card" data-kind="server_access">
    <ServerAccessCard
      :name="d.serverAccess.serverName" :session="d.sessionTitle || askerName" :command="d.serverAccess.command" :cwd="d.serverAccess.cwd" :action="d.serverAccess.action" :detail="d.serverAccess.detail"
      :busy="decisions.isBusy(d.id)" @answer="(c) => decisions.answer(d.id, c)"
    />
  </div>
  <div v-else-if="kind === 'ops_switch' && d.opsSwitch" class="dc-sv" data-testid="decision-card" data-kind="ops_switch">
    <OpsSwitchCard :ask="d.opsSwitch" :busy="decisions.isBusy(d.id)" @answer="(c) => decisions.answer(d.id, c)" />
  </div>
  <div v-else-if="kind === 'custom_agent' && d.customAgent" class="dc-sv" data-testid="decision-card" data-kind="custom_agent">
    <CustomAgentDecisionCard :decision="d" :busy="decisions.isBusy(d.id)" @answer="(c) => decisions.answer(d.id, c)" />
  </div>
  <DossierExpandDecisionCard v-else-if="kind === 'dossier_expand'" :decision="d" />
  <MachineQuotaDecisionCard v-else-if="kind === 'machine_quota'" :decision="d" />
  <SecretModeDecisionCard v-else-if="kind === 'secret_mode'" :decision="d" />
  <article v-else-if="kind === 'unknown'" class="dc dc-unknown" data-testid="decision-unknown">
    <div class="dc-meta">
      <span v-full-text="askerName" class="dc-asker">{{ t('decision.askedBy', { name: askerName }) }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p class="dc-question" data-testid="decision-unknown-title">{{ t('decision.unknown.title') }}</p>
    <p class="dc-unknown-body">{{ t('decision.unknown.body') }}</p>
    <div class="dc-actions dc-unknown-act">
      <button type="button" class="dc-send" data-testid="decision-unknown-reload" @click="reloadPage">{{ t('decision.unknown.reload') }}</button>
    </div>
  </article>
  <article v-else-if="kind === 'admin_op' && ao" class="dc dc-ao dc-flow" data-testid="decision-admin-op" :data-request="ao.requestId">
    <div class="dc-meta">
      <span class="dc-asker" data-testid="decision-admin-op-from">{{ t('adminOpCard.from') }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="aoTitle" class="dc-question" tabindex="0" data-testid="decision-admin-op-title">{{ aoTitle }}</p>
    <p class="dc-unknown-body dc-wrap" data-testid="decision-admin-op-body">{{ aoBody[0] }}<span class="dc-nw">{{ aoBody[1] }}</span></p>
    <p v-if="aoExpires" class="dc-ao-due" data-testid="decision-admin-op-due">{{ t('adminOpCard.due', { time: aoExpires }) }}</p>
    <div class="dc-actions dc-ao-act">
      <button type="button" class="dc-send dc-go" data-testid="decision-admin-op-go" :aria-label="t('adminOps.goAria', { title: aoTitle })" @click="aoGo">
        {{ t('adminOps.go') }}<span class="dc-ext" aria-hidden="true"></span>
      </button>
    </div>
  </article>
  <article v-else-if="kind === 'release'" class="dc dc-release" data-testid="decision-release" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="askerName" class="dc-asker">{{ t('decision.askedBy', { name: askerName }) }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="releaseQuestion" class="dc-question" tabindex="0">{{ releaseQuestion }}</p>
    <p class="dc-unknown-body">{{ rel?.ask === 'rollback' ? t('decision.release.rollbackBody') : t('decision.release.confirmBody') }}</p>
    <div class="dc-actions">
      <button type="button" class="dc-dismiss" :disabled="busy" data-testid="decision-release-dismiss" @click="dismiss">
        {{ rel?.ask === 'rollback' ? t('decision.release.keep') : t('decision.release.cancel') }}
      </button>
      <button type="button" class="dc-send" :disabled="busy" data-testid="decision-release-open" @click="openRelease">{{ t('decision.release.open') }}</button>
    </div>
  </article>
  <article v-else-if="kind === 'secret' && sec" class="dc dc-secret" :class="{ 'dc-settled': secSettled }" data-testid="decision-secret" :data-card-status="secExpired ? 'expired' : sec.cardStatus" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="secWho" class="dc-asker">{{ secWho }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="secQuestion" class="dc-question" tabindex="0" data-testid="decision-secret-question">{{ secQuestion }}</p>
    <div v-if="sec.purpose" v-full-text="t('decision.secret.purpose', { purpose: sec.purpose })" class="dc-line" data-testid="decision-secret-purpose">{{ t('decision.secret.purpose', { purpose: sec.purpose }) }}</div>
    <div v-if="secWhere" v-full-text="secWhere" class="dc-line" data-testid="decision-secret-where">{{ secWhere }}</div>
    <p v-if="!secSettled" class="dc-unknown-body dc-wrap" data-testid="decision-secret-note">{{ secNote[0] }}<span class="dc-nw">{{ secNote[1] }}</span></p>
    <p v-if="sec.sameNameElsewhere && !secSettled" class="dc-unknown-body dc-wrap dc-warn" data-testid="decision-secret-samename">{{ secSameName[0] }}<span class="dc-nw">{{ secSameName[1] }}</span></p>
    <div v-if="secRemain" class="dc-line dc-remain">{{ secRemain }}</div>
    <template v-if="secSettled">
      <p class="dc-outcome" data-outcome="expired" role="status" data-testid="decision-secret-expired">{{ t('decision.secret.expired') }}</p>
      <div class="dc-actions dc-settled-act">
        <button type="button" class="dc-send" data-testid="decision-secret-ack" @click="ackSecret">{{ t('decision.secret.ack') }}</button>
      </div>
    </template>
    <div v-else-if="secrets" class="dc-actions dc-secret-act">
      <button type="button" class="dc-send" :disabled="busy" data-testid="decision-secret-open" @click="openPaste">
        {{ secOpenLabel }}
      </button>
    </div>
  </article>
  <article v-else-if="kind === 'workflow' && wf" class="dc dc-wf dc-flow" data-testid="decision-workflow" :data-wait="wfKind" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="wfFrom" class="dc-action" data-testid="decision-workflow-from">{{ wfFrom }}</span>
      <span v-full-text="wfBy" class="dc-asker">{{ wfBy }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="wfText" class="dc-question" tabindex="0" data-testid="decision-workflow-question">{{ wfText }}</p>
    <div v-if="wfTask" v-full-text="wfTask" class="dc-line" data-testid="decision-workflow-task">{{ wfTask }}</div>
    <blockquote v-if="d.question" class="dc-wf-quote" tabindex="0" data-testid="decision-workflow-lead">
      <small>{{ t('workflow.panel.leadAsks') }}</small>{{ d.question }}
    </blockquote>
    <ol v-if="wfSteps.length" class="dc-wf-steps" tabindex="0" :aria-label="t('workflowCard.steps', { n: wfSteps.length })" data-testid="decision-workflow-steps">
      <li v-for="(step, i) in wfSteps" :key="i">{{ step }}</li>
    </ol>
    <div class="dc-input">
      <textarea
        ref="wfNoteEl"
        v-model="wfNote"
        rows="2"
        maxlength="4000"
        :placeholder="wfPlaceholder"
        :aria-label="wfPlaceholder"
        :aria-invalid="wfNoteMissing || undefined"
        :disabled="busy"
        data-testid="decision-workflow-note"
        @input="wfNoteMissing = false"
      ></textarea>
      <p v-if="wfNoteMissing" class="dc-wf-err" role="alert" data-testid="decision-workflow-note-missing">{{ t('workflow.error.noteRequired') }}</p>
      <div class="dc-actions">
        <InlineConfirm
          v-if="wfActions.includes('abort')" class="dc-wf-abort" :label="t('workflow.panel.abort')"
          :confirm-label="t('workflowCard.abortYes')" :cancel-label="t('workflowCard.abortKeep')" :disabled="busy"
          testid="decision-workflow-abort" @open="wfAskAbort" @confirm="wfReply('abort')"
        />
        <span class="dc-wf-main">
          <button v-if="wfActions.includes('revise')" type="button" class="dc-opt dc-wf-revise" :disabled="busy" data-testid="decision-workflow-revise" @click="wfReply('revise')">
            {{ t('workflow.panel.revise') }}
          </button>
          <button v-if="wfActions.includes('approve')" type="button" class="dc-send" :disabled="busy" data-testid="decision-workflow-approve" @click="wfReply('approve')">
            {{ t('workflow.panel.approve') }}
          </button>
          <button v-if="wfActions.includes('continue')" type="button" class="dc-send" :disabled="busy" data-testid="decision-workflow-continue" @click="wfReply('continue')">
            {{ wfAnswer ? t('workflow.panel.answer') : t('workflow.panel.continue') }}
          </button>
        </span>
      </div>
    </div>
  </article>
  <article v-else class="dc" :class="{ 'dc-crit': isCrit, 'dc-flow': isActionAsk, 'dc-settled': settled || !!approvalSettledText, 'dc-local': !!local, 'dc-has-brief': !!brief }" data-testid="decision-card" :data-kind="kind" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-if="actionCodename" class="dc-action" data-testid="decision-action">{{ t('actionCodename.decisionFrom', { name: actionCodename }) }}</span>
      <span v-else-if="isActionAsk" v-full-text="aaAction ? t('actionAsk.from', { name: aaAction }) : t('actionAsk.fromFallback')" class="dc-action" data-testid="decision-action-ask">{{ aaAction ? t('actionAsk.from', { name: aaAction }) : t('actionAsk.fromFallback') }}</span>
      <span v-full-text="askedLabel" class="dc-asker">{{ askedLabel }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-if="approval" v-full-text="approvalQuestion" class="dc-question" tabindex="0" data-testid="decision-approval-question">{{ approvalQuestion }}</p>
    <p v-else v-full-text="questionText" class="dc-question" tabindex="0">{{ questionText }}</p>
    <!-- 问题下方的附加内容（例：对话页等待卡里的命令原文，以等宽代码块显示）。 -->
    <slot name="detail" />
    <div v-if="approvalLoad" class="dc-line" data-testid="decision-approval-load">{{ approvalLoad }}</div>
    <div v-if="approvalGoal" v-full-text="t('decision.forGoal', { goal: approvalGoal })" class="dc-line" data-testid="decision-approval-goal">{{ t('decision.forGoal', { goal: approvalGoal }) }}</div>
    <ul v-if="approvalFacts.length" class="dc-facts" tabindex="0" data-testid="decision-approval-facts">
      <li v-for="(f, i) in approvalFacts" :key="i" :data-tone="f.warn ? 'warn' : undefined">{{ f.text }}</li>
    </ul>
    <ul v-if="isCrit && changeRows.length" class="dc-diff" tabindex="0" :aria-label="t('decision.criteria.changesLabel', { n: changeRows.length })" data-testid="decision-criteria-changes">
      <li v-for="(c, i) in changeRows" :key="i" :data-op="c.op">
        <span class="dc-diff-op">{{ t(`decision.criteria.${c.op}` as MessageKey) }}</span>
        <span class="dc-diff-t">
          <s v-if="c.oldTitle">{{ c.oldTitle }}</s>
          <span v-if="c.newTitle">{{ c.newTitle }}</span>
          <small v-if="c.oldDetail || c.newDetail" class="dc-diff-d"><s v-if="c.oldDetail">{{ c.oldDetail }}</s><span v-if="c.newDetail">{{ c.newDetail }}</span></small>
        </span>
      </li>
    </ul>
    <div v-if="showSession" v-full-text="t('decision.inSession', { title: sessionName })" class="dc-line" data-testid="decision-session">
      {{ t('decision.inSession', { title: sessionName }) }}
    </div>
    <div v-if="goal && !approval" v-full-text="t('decision.forGoal', { goal })" class="dc-line" data-testid="decision-goal">{{ t('decision.forGoal', { goal }) }}</div>
    <div v-if="remain" class="dc-line dc-remain">{{ remain }}</div>

    <div v-if="brief" class="dc-brief" tabindex="0" :aria-label="t('decision.brief.label')" data-testid="decision-brief">
      <ol class="dc-points" :class="{ 'dc-points-one': brief.points.length === 1 }">
        <li v-for="(p, i) in brief.points" :key="i" class="dc-point" data-testid="decision-brief-point">
          <p class="dc-pt">{{ p.point }}</p>
          <p class="dc-rec">
            <span data-testid="decision-brief-recommend">{{ t('decision.brief.recommend', { text: p.recommend }) }}</span>
            <button
              v-if="p.basis?.length"
              type="button"
              class="dc-ctx-toggle dc-basis-toggle"
              :aria-expanded="openBasis.includes(i)"
              data-testid="decision-brief-basis-toggle"
              @click="toggleBasis(i)"
            >
              <span class="dc-caret" :class="{ open: openBasis.includes(i) }" aria-hidden="true">▸</span>
              {{ openBasis.includes(i) ? t('decision.brief.basisHide') : t('decision.brief.basisShow') }}
            </button>
          </p>
          <ul v-if="openBasis.includes(i)" class="dc-basis" data-testid="decision-brief-basis">
            <li v-for="(b, j) in p.basis" :key="j">{{ b }}</li>
          </ul>
        </li>
      </ol>
      <template v-if="contextText">
        <button
          type="button"
          class="dc-ctx-toggle"
          :aria-expanded="showContext"
          data-testid="decision-context-toggle"
          @click="showContext = !showContext"
        >
          <span class="dc-caret" :class="{ open: showContext }" aria-hidden="true">▸</span>
          {{ showContext ? t('decision.brief.noteHide') : t('decision.brief.noteShow') }}
        </button>
        <div v-if="showContext" class="dc-note" data-testid="decision-context">{{ contextText }}</div>
      </template>
    </div>
    <template v-else-if="contextText && !approval">
      <button
        type="button"
        class="dc-ctx-toggle"
        :aria-expanded="showContext"
        data-testid="decision-context-toggle"
        @click="showContext = !showContext"
      >
        <span class="dc-caret" :class="{ open: showContext }" aria-hidden="true">▸</span>
        {{ showContext ? t(isCrit ? 'decision.criteria.reasonHide' : 'decision.context.hide') : t(isCrit ? 'decision.criteria.reasonShow' : 'decision.context.show') }}
      </button>
      <div v-if="showContext" class="dc-ctx" data-testid="decision-context">{{ contextText }}</div>
    </template>

    <template v-if="settled">
      <p class="dc-outcome" :data-outcome="crit?.outcome || d.status" role="status" data-testid="decision-outcome">{{ t(outcomeKey) }}</p>
      <div class="dc-actions dc-settled-act">
        <button type="button" class="dc-send" data-testid="decision-ack" @click="acknowledge">{{ t('decision.criteria.ack') }}</button>
      </div>
    </template>

    <template v-else-if="failedApproval">
      <p class="dc-outcome" data-outcome="failed" role="status" data-testid="decision-approval-outcome">{{ failedOutcome }}</p>
      <div class="dc-actions dc-settled-act">
        <button v-if="d.approval?.outcome?.retryable" type="button" class="dc-send" :disabled="busy" data-testid="decision-approval-retry" @click="retryApproval">{{ t('approval.retry') }}</button>
        <button type="button" :class="d.approval?.outcome?.retryable ? 'dc-dismiss' : 'dc-send'" data-testid="decision-approval-ack" @click="acknowledge">{{ t('approval.dismiss') }}</button>
      </div>
    </template>

    <template v-else-if="approvalSettledText">
      <p class="dc-outcome" :data-outcome="approvalSettledState" role="status" data-testid="decision-approval-state">{{ approvalSettledText }}</p>
      <div class="dc-actions dc-settled-act">
        <button type="button" class="dc-send" :disabled="approvalSettledState === 'applying'" data-testid="decision-approval-ack" @click="acknowledge">{{ t('approval.dismiss') }}</button>
      </div>
    </template>

    <div v-else-if="approval" class="dc-opts dc-approval" role="group" :aria-label="t('decision.optionsLabel')">
      <button type="button" class="dc-opt dc-yes" :disabled="busy || !approveAnswer" data-testid="decision-approve" @click="pick(approveAnswer)">{{ t('decision.approval.approve') }}</button>
      <button type="button" class="dc-opt" :disabled="busy || !declineAnswer" data-testid="decision-decline" @click="pick(declineAnswer)">{{ t('decision.approval.decline') }}</button>
    </div>
    <div v-else-if="cardItems.length" class="dc-opts" role="group" :aria-label="t('decision.optionsLabel')">
      <button
        v-for="(it, i) in cardItems"
        :key="`${i}:${it.value}`"
        type="button"
        v-full-text="it.label"
        class="dc-opt"
        :disabled="busy"
        data-testid="decision-option"
        @click="pick(it.value, i)"
      >
        {{ it.label }}
        <small v-if="briefRecommend && it.label.trim() === briefRecommend" class="dc-opt-tag" data-testid="decision-option-recommended">{{ t('decision.brief.recommendTag') }}</small>
        <small v-if="local?.hints?.[i]" class="dc-opt-hint" data-testid="decision-option-hint">{{ local.hints[i] }}</small>
      </button>
    </div>

    <slot name="foot" />

    <div v-if="aaWorkspace" class="dc-pickdir" data-testid="decision-pick-workspace">
      <label class="dc-pickdir-machine">
        <span>{{ t('actionCenter.flow.pickMachine') }}</span>
        <MachineSelect v-model="dirMachine" :disabled="busy" data-testid="decision-pick-workspace-machine" />
      </label>
      <Teleport v-if="dirMachine" :to="overlayHost()">
        <DirPicker :machine-id="dirMachine" modal @select="onPickDir" @close="closeDirPick" />
      </Teleport>
    </div>

    <div v-if="!settled && !failedApproval && !approvalSettledText && !local && !isBotResult" class="dc-input">
      <textarea
        v-if="!approval"
        v-model="draft"
        :rows="isCrit || brief ? 1 : 2"
        maxlength="16000"
        :placeholder="brief && brief.points.length > 1 ? t('decision.brief.answerHint') : t('decision.answer.placeholder')"
        :aria-label="t('decision.answer.placeholder')"
        :disabled="busy"
        data-testid="decision-input"
        @keydown="onKey"
      ></textarea>
      <div class="dc-actions">
        <button
          v-if="!isActionAsk"
          type="button"
          class="dc-dismiss"
          :title="t('decision.dismiss.hint')"
          :disabled="busy"
          data-testid="decision-dismiss"
          @click="dismiss"
        >
          {{ t('decision.dismiss') }}
        </button>
        <button
          v-if="!approval"
          type="button"
          class="dc-send"
          :disabled="busy || !draft.trim()"
          data-testid="decision-send"
          @click="send"
        >
          {{ busy ? t('decision.answer.sending') : t('decision.answer.send') }}
        </button>
      </div>
    </div>
  </article>
</template>

<style scoped>
/* 工作流卡（汇流 DC-2）：领队的原话与计划各步在各自那一块里滚动，说明框与按钮钉在卡底。 */
.dc-wf-quote { flex: 0 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; margin: 0; padding: 8px 10px; border-left: 3px solid var(--gold-line); border-radius: 0 8px 8px 0; background: var(--paper); color: var(--ink); font-size: 12.5px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-wf-quote small { display: block; margin-bottom: 2px; color: var(--ink-2); font-size: 11px; }
.dc-wf-quote:focus-visible, .dc-wf-steps:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 0; }
.dc-wf-steps { flex: 0 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; margin: 0; padding: 8px 10px 8px 30px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); display: grid; gap: 4px; font-size: 12.5px; line-height: 1.5; color: var(--ink); }
.dc-wf-steps li { overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-wf-err { margin: 0; font-size: 11.5px; color: var(--verm-ink); }
.dc-wf-main { display: inline-flex; align-items: center; gap: 8px; min-width: 0; margin-left: auto; }
.dc-wf-revise { flex: none; padding: 5px 10px; font-size: 12px; }
/* 托管行动要选目录的问：一行放「哪台机器」，选了机器就弹出目录选择器浮层。 */
.dc-pickdir { flex: none; display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.dc-pickdir-machine { display: flex; align-items: center; gap: 6px; min-width: 0; font-size: 12px; color: var(--ink-2); }
/* 密钥请求卡：说明几行折行时中文只在标点处断、末尾几个字绑在一起（不留孤字、不拆词）；主按钮靠右。 */
.dc-wrap { word-break: keep-all; overflow-wrap: anywhere; line-break: strict; text-wrap: balance; }
.dc-nw { white-space: nowrap; }
.dc-warn { color: var(--gold-ink); }
.dc .dc-secret-act { margin-top: auto; justify-content: flex-end; }
/* 申请修改达成条件：逐条列出改动；条目多时（一次最多 30 条）在卡内滚动，窄屏同样。 */
.dc-diff { flex: 1 1 auto; min-height: 96px; overflow-y: auto; overscroll-behavior: contain; margin: 0; padding: 8px 10px; list-style: none; display: grid; gap: 8px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); }
.dc-diff:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 0; }
.dc-diff li { display: grid; grid-template-columns: 4.5em minmax(0, 1fr); gap: 8px; align-items: baseline; font-size: 12.5px; line-height: 1.55; }
.dc-diff-op { justify-self: start; padding: 0 6px; border-radius: 5px; background: var(--paper-3); color: var(--ink-2); font-size: 11px; white-space: nowrap; }
.dc-diff li[data-op='add'] .dc-diff-op { background: var(--teal-wash); color: var(--teal-ink); }
.dc-diff li[data-op='remove'] .dc-diff-op { background: var(--verm-wash); color: var(--verm-ink); }
.dc-diff-t { display: flex; flex-direction: column; gap: 2px; min-width: 0; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-diff-t s { color: var(--ink-faint); }
.dc-diff-d { display: flex; flex-direction: column; gap: 1px; color: var(--ink-2); font-size: 11.5px; }
.dc-crit .dc-opts { flex: 0 0 auto; flex-direction: row; overflow: visible; }
.dc-crit .dc-opt { flex: 1 1 0; min-width: 0; text-align: center; font-weight: 600; }
.dc-crit .dc-input textarea { min-height: 34px; }
/* 只去别处处理的卡（等你确认的运营操作）：唯一的按钮靠右，带一个新开页面的记号
   （图形在 assets/icons/open-external.svg）。运营卡多一行到期时间。 */
.dc-ao-due { flex: none; margin: 0; font-size: 11.5px; color: var(--ink-faint); }
.dc-ao .dc-ao-act { justify-content: flex-end; } /* .dc-actions 写在后面（space-between），提一级权重：只有一个按钮时也靠右，与别的卡主按钮同侧。 */
.dc-go { display: inline-flex; align-items: center; gap: 5px; }
.dc-ext {
  width: 11px;
  height: 11px;
  background: currentColor;
  -webkit-mask: url('../../assets/icons/open-external.svg') center / contain no-repeat;
  mask: url('../../assets/icons/open-external.svg') center / contain no-repeat;
  opacity: 0.85;
}
/* 内容流式的卡（托管行动的问、工作流行动的等待、等你确认的运营操作、跨机授权请求；汇流 DC-1 复审 W4 / DC-2 复审 D1 / DC-3 / DC-5c）：
   答复框与按钮紧跟在内容后面，多出来的高度留在卡底，不在中间空出一大截；内容太长时照旧在各自那一块里滚动。
   这几类卡共用这一处，别各写一份。 */
.dc-flow .dc-opts { flex: 0 1 auto; }
.dc-flow .dc-input { margin-top: 0; }
.dc-outcome { flex: none; margin: 0; padding: 8px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.dc-outcome[data-outcome='applied'] { background: var(--teal-wash); color: var(--teal-ink); }
.dc-outcome[data-outcome='done'] { background: var(--teal-wash); color: var(--teal-ink); }
/* 统一发卡的事实清单：一条一项，长的换行；会打断别人、删东西这类用提醒色。整块在卡内滚动，不撑高卡片。 */
.dc-facts { flex: 0 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; margin: 0; padding: 6px 10px; list-style: none; display: flex; flex-direction: column; gap: 3px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); font-size: 12.5px; line-height: 1.55; color: var(--ink-2); outline: none; }
.dc-facts:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.dc-facts li { min-width: 0; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-facts li[data-tone='warn'] { color: var(--gold-ink); }
.dc-settled .dc-facts { opacity: 0.75; }
.dc-outcome[data-outcome='stale'], .dc-outcome[data-outcome='failed'] { background: var(--gold-wash); color: var(--gold-ink); }
.dc .dc-settled-act { margin-top: auto; justify-content: flex-end; }
.dc-unknown-body { flex: none; margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.dc .dc-unknown-act { margin-top: 6px; justify-content: flex-start; }
.dc {
  /* 卡牌：尺寸由外面的牌位定死，内容在里面排——问题、单行信息、选项各自截断，
     多出来的选项在中间那块滚动，答复框钉在底部。 */
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 8px;
  height: 100%;
  padding: 16px 18px 16px;
  border: 1px solid var(--ask-frame);
  border-radius: 14px;
  background: var(--paper-2);
  min-width: 0;
}
.dc-meta {
  display: flex;
  align-items: baseline;
  gap: 6px;
  min-width: 0;
  font-size: 11px;
  color: var(--ink-faint);
}
.dc-asker {
  flex: 1 1 auto;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  color: var(--ask-accent);
  font-weight: 600;
}
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-action { flex: none; padding: 0 8px; border-radius: 999px; background: var(--azure-wash); color: var(--azure-ink); font-size: 11.5px; font-weight: 600; white-space: nowrap; }
.dc-ago {
  flex: none;
}
.dc-question {
  flex: none;
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.55;
  color: var(--ink);
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  /* 问题是智能体写的、长短不定：让浏览器避开末行只剩一两个字。 */
  text-wrap: pretty;
  line-break: strict;
  /* 卡牌一样大：最多四行，多的省略，悬停或聚焦看全文。 */
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 4;
  -webkit-box-orient: vertical;
  outline: none;
}
.dc-question:focus-visible {
  border-radius: 4px;
  box-shadow: 0 0 0 2px var(--azure-soft);
}
.dc-line {
  flex: none;
  font-size: 11.5px;
  color: var(--ink-2);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  min-width: 0;
}
.dc-remain {
  color: var(--gold-ink);
}
.dc-ctx-toggle {
  align-self: flex-start;
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 0;
  font: inherit;
  font-size: 11.5px;
  color: var(--azure-ink);
  background: none;
  border: 0;
  cursor: pointer;
}
.dc-caret {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 10px;
  height: 10px;
  font-size: 10px;
  line-height: 1;
  transition: transform 0.15s;
}
.dc-caret.open {
  transform: rotate(90deg);
}
.dc-ctx {
  flex: none;
  font-size: 11.5px;
  line-height: 1.55;
  color: var(--ink-2);
  background: var(--paper-3);
  border-radius: 6px;
  padding: 6px 8px;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  max-height: 7.5em;
  overflow-y: auto;
}
.dc-opts {
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  overflow-y: auto;
  overscroll-behavior: contain;
}
.dc-opt {
  text-align: left;
  font: inherit;
  font-size: 12.5px;
  line-height: 1.4;
  color: var(--azure-strong);
  background: var(--azure-wash);
  border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent);
  border-radius: 6px;
  padding: 8px 10px;
  cursor: pointer;
  flex: none;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.dc-opt:hover:not(:disabled) {
  background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash));
}
.dc-yes {
  color: var(--on-accent);
  background: var(--azure);
  border-color: var(--azure);
  font-weight: 600;
}
.dc-yes:hover:not(:disabled) {
  background: color-mix(in srgb, var(--azure) 88%, black);
}
.dc-input {
  flex: none;
  margin-top: auto;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.dc-input textarea {
  box-sizing: border-box;
  width: 100%;
  min-height: 44px;
  max-height: 88px;
  resize: none;
  font: inherit;
  font-size: 12.5px;
  line-height: 1.45;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 6px;
  padding: 5px 7px;
}
.dc-input textarea:focus-visible {
  outline: 2px solid var(--azure-soft);
  outline-offset: 0;
}
.dc-actions {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.dc-dismiss {
  font: inherit;
  font-size: 11.5px;
  color: var(--ink-2);
  background: none;
  border: 0;
  padding: 4px 0;
  cursor: pointer;
  text-decoration: underline;
  text-underline-offset: 2px;
}
.dc-send {
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  color: var(--on-accent);
  background: var(--azure);
  border: 0;
  border-radius: 6px;
  padding: 5px 12px;
  cursor: pointer;
}
.dc-send:disabled,
.dc-opt:disabled,
.dc-dismiss:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
/* 对话视图里的审批 / 提问（local）：卡跟着内容长高，命令与选项原文完整显示，不再截断成牌位大小。 */
.dc-local { height: auto; }
.dc-local .dc-question { display: block; overflow: visible; -webkit-line-clamp: unset; }
.dc-local .dc-opts { flex: none; overflow: visible; }
.dc-brief { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; display: flex; flex-direction: column; gap: 6px; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 9px; background: var(--paper); outline: none; }
.dc-brief:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.dc-points { margin: 0; padding: 0 0 0 1.4em; list-style: decimal; display: flex; flex-direction: column; gap: 8px; font-size: 12.5px; line-height: 1.55; color: var(--ink); }
.dc-points-one { list-style: none; padding-left: 0; }
.dc-has-brief .dc-opts { flex: none; }
.dc-point { min-width: 0; }
.dc-basis-toggle { display: inline-flex; margin-left: 8px; padding: 0; vertical-align: baseline; white-space: nowrap; }
.dc-point::marker { color: var(--ink-2); font-variant-numeric: tabular-nums; }
.dc-pt, .dc-rec { margin: 0; overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.dc-pt { font-weight: 600; }
.dc-rec { color: var(--azure-ink); }
.dc-basis { margin: 2px 0 0; padding: 4px 8px 4px 1.4em; border-radius: 6px; background: var(--paper-3); font-size: 11.5px; line-height: 1.55; color: var(--ink-2); }
.dc-basis li { overflow-wrap: anywhere; }
.dc-note { flex: none; font-size: 11.5px; line-height: 1.55; color: var(--ink-2); background: var(--paper-3); border-radius: 6px; padding: 6px 8px; white-space: pre-wrap; overflow-wrap: anywhere; }
.dc-opt-tag { margin-left: 6px; padding: 0 6px; border-radius: 8px; font-size: 11px; font-weight: 500; color: var(--azure-ink); background: var(--azure-soft); }
.dc-opt-hint { display: block; margin-top: 2px; font-size: 11.5px; font-weight: 400; color: var(--ink-2); }
.dc-local .dc-opt { white-space: normal; overflow-wrap: anywhere; text-overflow: clip; }
</style>
