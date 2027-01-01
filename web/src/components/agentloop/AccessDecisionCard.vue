<script setup lang="ts">
// 授权类卡。
// 尺寸与别的决策卡一样由牌位定死：头部写谁发起，标题写要做什么、在哪台电脑上；下面三行一眼看懂——发起方、允许一次能放行多久、
// 还剩多久可以处理；中间一块放原文（可见转义、最多 8 行、块内滚动、「看全文」）和需要你留意的提示，范围说明与「其中一条请求」默认收起；
// 底部钉住三个按钮。
//
// 安全约定（设计 6.4.4，SR-8）：
//   - 按钮直接调原端点（store.answerAccess），门、归属、操作密码一字不改；提交期间卡留在原位、三个按钮都禁用；
//   - 这张卡翻到顶上后要过冷却（至少 600 毫秒，且换牌动效结束）按钮才可点；每次点击先核对按钮绑定的编号就是眼前这张卡、
//     这张卡已过冷却、不在换牌动效里，任何一项不对就忽略这次点击；
//   - 按钮不自动聚焦、不绑定回车、不响应牌堆快捷键；Tab 仍能聚焦。点完清掉焦点。
//   - 原文没读到之前「允许」不可点（拒绝随时可点）。
// 范围说明一律按服务端给的范围码取文案，网页不自己推断范围。
// 管理员操作卡（sub=admin）：在一台电脑上以管理员身份执行一项操作。卡的各个节点在每个状态下都在原位，状态变化只改状态胶囊的文字与按钮的可用性；
// 「拒绝」取消这一项，「确认并执行」打开授权终端弹框，在弹框里输入那台电脑的登录密码。
import { computed, defineAsyncComponent, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { splitTail } from '../../util/cjkText'
import { messages } from '../../i18n/messages'
import { interpolate, locale, t, type TParams } from '../../i18n'
import { accessDecisionMessages, type AccessMessageKey } from '../../i18n/accessDecision'
import { hiddenCharNameZh, scriptNameZh } from '../../i18n/hiddenCharNames'
import { vFullText } from '../../directives/fullText'
import { codePointLabel, codePointName, revealInline, revealText, type RevealMark } from '../../util/revealText'
import type { AccessAnswer } from '../../api/accessDecisions'
import type { DecisionAccessField, DecisionView } from '../../wire/events'
import { useFleetStore } from '../../stores/fleet'
import { ADMIN_TERMINAL_STATES, adminStatePill } from '../../api/adminRuns'
import AccessRevealedText from './AccessRevealedText.vue'
import AccessTextViewer from './AccessTextViewer.vue'
import ReloginButton from '../ReloginButton.vue'
import { useAuthStore } from '../../stores/auth'

// 授权终端弹框带着终端模拟器，点了「确认并执行」才加载。
const AdminTerminalDialog = defineAsyncComponent(() => import('../AdminTerminalDialog.vue'))
const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const auth = useAuthStore()

/** 换到这张卡之后至少等这么久按钮才可点（设计 6.4.4）。 */
const COOLDOWN_MS = 600
/** 原文块最多显示几行，多的在块内滚动。 */
const MAX_LINES = 8

const d = computed(() => props.decision)
const acc = computed(() => d.value.access!)
const isAttach = computed(() => acc.value.sub === 'attach')
/** 一台电脑请求接入你的账号：卡上没有原文、范围与「以后都允许」，只有电脑信息与「同意接入 / 拒绝」。 */
const isEnroll = computed(() => acc.value.sub === 'enroll')
/** 管理员操作卡：内容都在 admin 里，没有原文、范围与「以后都允许」。 */
const isAdmin = computed(() => acc.value.sub === 'admin' && !!acc.value.admin)
const words = computed(() => accessDecisionMessages[locale.value])
function w(key: AccessMessageKey, params?: TParams): string {
  return interpolate(words.value[key], params)
}
/** 末尾一个分句不拆行，末行不会只剩一两个字。 */
function tail(text: string): [string, string] {
  return splitTail(text)
}

// ── 谁、在哪 ──
const name = (s: string | undefined, fallback: string) => (s && s.trim() ? revealInline(s) : fallback)
const origin = computed(() => name(acc.value.origin?.name, w(acc.value.origin?.kind === 'agent' ? 'fallbackAgent' : 'fallbackMachine')))
const target = computed(() => name(acc.value.target?.name, w('fallbackMachine')))
const who = computed(() => {
  const a = acc.value
  if (isAttach.value) return w('whoAttach', { origin: origin.value })
  if (a.origin?.kind === 'agent') return w('whoExternal', { name: name(a.asker?.name || a.origin.name, w('fallbackAgent')) })
  const asker = a.asker?.name?.trim()
  return asker ? w('whoDaemon', { origin: origin.value, name: revealInline(asker) }) : w('whoDaemonAnon', { origin: origin.value })
})
const selfClaimed = computed(() => !isAttach.value && acc.value.origin?.kind !== 'agent' && !!acc.value.asker?.selfClaimed)
const QUESTIONS: Record<string, AccessMessageKey> = {
  remote_exec: 'q.remote_exec',
  remote_agent: 'q.remote_agent',
  remote_file_put: 'q.remote_file_put',
  remote_file_read: 'q.remote_file_read',
  remote_debug_page: 'q.remote_debug_page',
}
const question = computed(() => (isEnroll.value ? w('enroll.title') : w(isAttach.value ? 'q.attach' : QUESTIONS[acc.value.action ?? ''] ?? 'q.other', { target: target.value })))

// ── 接入卡上的几行事实（电脑名称、系统、发起的对话、网络地址）：都是对方报上来的，先把看不见的字符显出来 ──
const enrollRows = computed(() => {
  const e = acc.value.enroll
  const rows: { key: string; label: string; value: string }[] = [
    { key: 'host', label: w('enroll.fieldHost'), value: name(e?.hostname || acc.value.target?.name, w('fallbackMachine')) },
  ]
  const sys = [e?.os, e?.platform].filter((x): x is string => !!x && !!x.trim()).map((x) => revealInline(x)).join(' · ')
  if (sys) rows.push({ key: 'os', label: w('enroll.fieldOs'), value: sys })
  rows.push({ key: 'from', label: w('enroll.fieldFrom'), value: name(acc.value.origin?.name, w('enroll.fallbackFrom')) })
  if (e?.networkAddr?.trim()) rows.push({ key: 'addr', label: w('enroll.fieldAddr'), value: revealInline(e.networkAddr) })
  return rows
})
const enrollCodeKey = (code: string | undefined): AccessMessageKey => ((`enroll.code.${code ?? ''}` as AccessMessageKey) in words.value ? (`enroll.code.${code}` as AccessMessageKey) : 'enroll.code.unavailable')
/** 点过「同意接入」、这次没批成（卡留在原位）：按钮换成「重试」，原因按码说。 */
const enrollRetry = computed(() => isEnroll.value && (acc.value.cardStatus === 'approving' || !!acc.value.enroll?.code))
const enrollCode = computed(() => (isEnroll.value && live.value && acc.value.enroll?.code ? messages[locale.value][`access.enroll.code.${acc.value.enroll.code}`] ?? w(enrollCodeKey(acc.value.enroll.code)) : ''))
const asked = computed(() => agoText(d.value.createdAt))

// ── 时间：到期那一刻按钮立刻置灰（服务端同样会拒）──
const now = ref(Date.now())
const tick = setInterval(() => (now.value = Date.now()), 15_000)
const expiresMs = computed(() => Date.parse(d.value.expiresAt || ''))
const expiredLocally = computed(() => d.value.status === 'pending' && !Number.isNaN(expiresMs.value) && expiresMs.value <= now.value)
const live = computed(() => d.value.status === 'pending' && !expiredLocally.value)
const onceMinutes = computed(() => Math.max(1, Math.round((acc.value.onceSeconds || (isAttach.value ? 900 : 300)) / 60)))
const onceText = computed(() => w(isAttach.value ? 'onceAttach' : 'onceCommand', { n: onceMinutes.value }))
const dueText = computed(() => {
  if (!live.value || Number.isNaN(expiresMs.value)) return ''
  const left = expiresMs.value - now.value
  return left < 60_000 ? w('dueSoon') : w('dueLeft', { n: Math.ceil(left / 60_000) })
})
let expireTimer: ReturnType<typeof setTimeout> | undefined
function scheduleExpire() {
  clearTimeout(expireTimer)
  const left = expiresMs.value - Date.now()
  if (d.value.status === 'pending' && left > 0 && left < 2 ** 31 - 1) expireTimer = setTimeout(() => (now.value = Date.now()), left + 30)
}

// ── 原文 ──
const raw = computed(() => (isAttach.value || isEnroll.value ? undefined : acc.value.text))
const loaded = computed(() => (isEnroll.value || isAdmin.value ? true : isAttach.value ? acc.value.reason !== undefined : raw.value !== undefined))
const revealed = computed(() => (raw.value === undefined ? null : revealText(raw.value)))
const lineCount = computed(() => revealed.value?.lines.length ?? 0)
const extraLines = computed(() => Math.max(0, lineCount.value - MAX_LINES))
const marks = computed(() => revealed.value?.marks ?? [])
const mixed = computed(() => revealed.value?.mixed ?? [])
const hiddenTotal = computed(() => marks.value.length)
const showMarks = ref(false)
const showMixed = ref(false)
function spacesLabel(n: number) {
  return w('markSpaces', { n })
}
const SPACES_KEY = { lead: 'hiddenSpacesLead', tail: 'hiddenSpacesTail', run: 'hiddenSpacesRun' } as const
// 中文界面说人话（表外的叫「不可见字符」），英文界面用 Unicode 名称；码位标记另行显示。
function markName(m: RevealMark): string {
  if (m.kind === 'spaces') return w(SPACES_KEY[m.where ?? 'run'], { n: m.count })
  if (locale.value === 'zh') return hiddenCharNameZh(m.cp)
  return codePointName(m.cp) || w('unassigned')
}
function scriptName(script: string): string {
  return locale.value === 'zh' ? scriptNameZh(script) : script
}
function markTitle(m: RevealMark): string {
  return `${w('hiddenAt', { line: m.line, col: m.col })} · ${m.kind === 'spaces' ? '' : codePointLabel(m.cp) + ' · '}${markName(m)}`
}
const viewing = ref(false)
// 原文过了 3 秒还没读到：说一句，给一个再试一次。
const slow = ref(false)
let slowTimer: ReturnType<typeof setTimeout> | undefined
function retryLoad() {
  slow.value = false
  void decisions.refreshAccess(d.value.id)
  clearTimeout(slowTimer)
  slowTimer = setTimeout(() => (slow.value = !loaded.value), 3000)
}
const reason = computed(() => (isAttach.value && acc.value.reason?.trim() ? revealText(acc.value.reason) : null))

// ── 默认智能体（只在智能体动作、没指定智能体时）──
const defaultAgentLines = computed<string[]>(() => {
  const da = acc.value.defaultAgent
  if (!da || isAttach.value) return []
  const head = da.value.trim() ? w('defaultAgent', { agent: revealInline(da.value.trim()) }) : w('defaultAgentNone')
  return acc.value.scope === 'command.daemon_text' ? [head, w('defaultAgentDaemon')] : [head]
})

// ── 允许的范围与「其中一条请求」（默认收起）──
const showScope = ref(false)
const onceScope = computed(() => {
  const p = { origin: origin.value, target: target.value, n: onceMinutes.value }
  if (isAttach.value) return w('once.attach', p)
  const s = acc.value.scope ?? ''
  if (s === 'command.daemon_text') return w('once.command.daemon_text', p)
  if (s === 'command.mcp_params') return w('once.command.mcp_params', p)
  return w('once.command.other', p)
})
/** 「以后都允许」放行的是哪台电脑、哪类操作、有效多久：直接写在卡片正面，不用展开。 */
const alwaysScope = computed(() => {
  const s = acc.value.scope ?? ''
  const op = `op.${acc.value.action}` as AccessMessageKey
  const p = { origin: origin.value, target: target.value, op: w(op in words.value ? op : 'op.other') }
  if (isAttach.value) return w('always.attach.route', p)
  if (s === 'command.daemon_text') return w('always.command.daemon_text', p)
  if (s === 'command.mcp_params') return w('always.command.mcp_params', p)
  return w('always.command.other', p)
})
function fieldText(f: DecisionAccessField | undefined, resolved?: DecisionAccessField): string {
  if (!f || !f.recorded) return w('notRecorded')
  if (f.value.trim()) return revealInline(f.value)
  if (resolved?.recorded && resolved.value.trim()) return w('resolvedAs', { dir: revealInline(resolved.value) })
  return w('notSpecified')
}
const exampleRows = computed(() => {
  const a = acc.value
  const rows: { key: string; label: string; value: string }[] = []
  if (isAttach.value) {
    const how = [a.mode ? w(a.mode === 'observe' ? 'mode.observe' : 'mode.tool') : '', a.kind ? w(a.kind === 'agent' ? 'kind.agent' : 'kind.shell') : ''].filter(Boolean)
    if (how.length) rows.push({ key: 'mode', label: w('fieldMode'), value: how.join(' · ') })
  }
  if (a.path) rows.push({ key: 'path', label: w('fieldPath'), value: fieldText(a.path) })
  if (a.workdir || a.resolvedWorkdir) rows.push({ key: 'workdir', label: w('fieldWorkdir'), value: fieldText(a.workdir, a.resolvedWorkdir) })
  if (a.agent && (isAttach.value || a.action === 'remote_agent')) rows.push({ key: 'agent', label: w('fieldAgent'), value: fieldText(a.agent) })
  return rows
})

// ── 结果（终态在原位显示）──
const outcome = computed(() => {
  const a = acc.value
  const st = expiredLocally.value ? 'expired' : a.cardStatus
  if (d.value.status === 'pending' && !expiredLocally.value) return null
  const p = { origin: origin.value, target: target.value, n: onceMinutes.value }
  if (isEnroll.value) {
    switch (st) {
      case 'approved':
        return { tone: 'done', text: w('enroll.out.approved') }
      case 'enrolled':
        return { tone: 'done', text: w('enroll.out.enrolled') }
      case 'rejected':
        return { tone: 'muted', text: w('enroll.out.rejected') }
      case 'gone':
        return { tone: 'muted', text: w('out.gone') }
      case 'failed':
        return { tone: 'warn', text: w(enrollCodeKey(acc.value.enroll?.code)) }
    }
    return { tone: 'warn', text: w('enroll.out.expired') }
  }
  switch (st) {
    case 'allow_once':
      return { tone: 'done', text: isAttach.value ? w('out.allow_once.attach', p) : w('out.allow_once') }
    case 'always':
      return { tone: 'done', text: isAttach.value ? w('out.always.attach', p) : w('out.always') }
    case 'rejected':
      return { tone: 'muted', text: w('out.rejected') }
    case 'covered':
      return { tone: 'done', text: w('out.covered', p) }
    case 'gone':
      return { tone: 'muted', text: w('out.gone') }
  }
  return { tone: 'warn', text: w('out.expired') }
})
/** 在这里点出来、正在原位停留的结果：不给「知道了」，稍后自己离场。 */
const settlingHere = computed(() => decisions.accessSettling.includes(d.value.id))

// ── 管理员操作卡 ──
const fleet = useFleetStore()
const adm = computed(() => acc.value.admin!)
const admMachine = computed(() => {
  const id = acc.value.target?.id || d.value.machineId
  return id ? fleet.machines.find((m) => m.id === id) : undefined
})
/** 电脑不在线：「确认并执行」置灰，胶囊写「电脑离线」。查不到这台电脑时不下结论。 */
const admOffline = computed(() => admMachine.value?.online === false)
const admPill = computed(() => adminStatePill(adm.value, { offline: admOffline.value, expired: expiredLocally.value }))
const admEnded = computed(() => ADMIN_TERMINAL_STATES.includes(adm.value.state) || d.value.status !== 'pending' || expiredLocally.value)
const admQuestion = computed(() => t('adminRun.card.question', { machine: target.value }))
const admBy = computed(() => (adm.value.initiatorKind === 'agent' ? t('adminRun.card.byAgent', { who: name(adm.value.initiator?.name, w('fallbackAgent')) }) : t('adminRun.card.byUser')))
const admValid = computed(() => {
  if (admEnded.value || adm.value.state !== 'requested' || Number.isNaN(expiresMs.value)) return ''
  return t('adminRun.card.validFor', { minutes: Math.max(1, Math.ceil((expiresMs.value - now.value) / 60_000)) })
})
const admSummary = computed(() => adm.value.summary?.[locale.value] ?? adm.value.summary?.zh ?? adm.value.summary?.en ?? '')
/** 还能处理的状态才有按钮：等你处理、正在输入密码。执行中与终态的按钮位留空（节点在、不可见）。 */
const admActionable = computed(() => !admEnded.value && (adm.value.state === 'requested' || adm.value.state === 'awaiting_password'))
const admShowCommand = ref(false)
const admDialog = ref(false)
function openAdmin(e: MouseEvent) {
  const btn = e.currentTarget as HTMLElement | null
  if (!btn || btn.dataset.source !== acc.value.sourceId || !ready.value || busy.value || !admActionable.value || admOffline.value) return
  btn.blur()
  admDialog.value = true
}

// ── 按钮与防连点 ──
const busy = computed(() => decisions.isBusy(d.value.id))
const acting = computed(() => decisions.accessActing[d.value.id] ?? '')
const ready = ref(false)
let readyTimer: ReturnType<typeof setTimeout> | undefined
const canAllow = computed(() => live.value && ready.value && !busy.value && loaded.value)
const canReject = computed(() => live.value && ready.value && !busy.value)
const alwaysLabel = computed(() => w(isAttach.value ? 'alwaysAttach' : 'alwaysCommand'))
const root = ref<HTMLElement | null>(null)

function act(how: AccessAnswer, e: MouseEvent) {
  const btn = e.currentTarget as HTMLElement | null
  // 一项不对就当没点：编号不是眼前这张卡、还在冷却、正在换牌、已在提交、已经不在等你。
  if (!btn || btn.dataset.source !== acc.value.sourceId || !ready.value || busy.value || !live.value) return
  if (how !== 'reject' && !loaded.value) return
  const slot = root.value?.closest('.wd-slot') as HTMLElement | null
  if (slot && /(enter|leave)-active/.test(slot.className)) return
  btn.blur()
  void decisions.answerAccess(d.value.id, how).finally(() => {
    const el = document.activeElement as HTMLElement | null
    if (el && root.value?.contains(el)) el.blur()
  })
}
function ack() {
  decisions.acknowledgeAccess(d.value.id)
}

// 同一个组件实例换成另一张卡（换号、换牌复用）时，当成一张新卡：重新冷却，展开的内容一并收起，计时器重排。
function arm() {
  ready.value = false
  clearTimeout(readyTimer)
  readyTimer = setTimeout(() => (ready.value = true), COOLDOWN_MS)
  scheduleExpire()
  slow.value = false
  clearTimeout(slowTimer)
  if (!loaded.value && live.value) slowTimer = setTimeout(() => (slow.value = !loaded.value), 3000)
}
watch(
  () => [d.value.id, acc.value.sourceId] as const,
  (cur, prev) => {
    if (cur[0] === prev[0] && cur[1] === prev[1]) return
    viewing.value = false
    admShowCommand.value = false
    admDialog.value = false
    showScope.value = false
    showMarks.value = false
    showMixed.value = false
    now.value = Date.now()
    arm()
  },
)
watch(() => d.value.expiresAt, () => scheduleExpire())

onMounted(arm)
onBeforeUnmount(() => {
  clearInterval(tick)
  clearTimeout(readyTimer)
  clearTimeout(expireTimer)
  clearTimeout(slowTimer)
})
</script>

<template>
  <article
    ref="root"
    class="dc ac dc-flow"
    :class="{ 'dc-settled': !live }"
    data-testid="decision-access"
    :data-sub="acc.sub"
    :data-card-status="expiredLocally ? 'expired' : acc.cardStatus"
    :data-admin-state="isAdmin ? (expiredLocally ? 'expired' : adm.state) : undefined"
    :data-ready="ready ? '1' : '0'"
    :aria-busy="busy || undefined"
  >
    <!-- 管理员操作卡：每个状态下节点都在原位，只改状态胶囊的文字与按钮的可用性，不在卡片外或卡片内插提示条。 -->
    <template v-if="isAdmin">
      <div class="dc-meta">
        <span v-full-text="admBy" class="dc-asker" data-testid="admin-by">{{ admBy }}</span>
        <span class="dc-ago" data-testid="admin-valid">{{ admValid }}</span>
      </div>
      <p v-full-text="admQuestion" class="dc-question" tabindex="0" data-testid="access-question">{{ admQuestion }}</p>
      <p class="am-pill" :data-tone="admPill.tone" role="status" data-testid="admin-pill"><i class="am-dot" aria-hidden="true"></i><span>{{ t(admPill.key, admPill.params) }}</span></p>
      <div class="ac-body am-body" tabindex="-1" data-testid="access-body">
        <p class="ac-hint" data-testid="admin-summary">{{ admSummary }}</p>
        <div class="ac-scope">
          <button type="button" class="ac-toggle" :aria-expanded="admShowCommand" data-testid="admin-cmd-toggle" @click="admShowCommand = !admShowCommand">
            <span class="ac-caret" :class="{ open: admShowCommand }" aria-hidden="true">›</span>{{ t('adminRun.card.showCommand') }}
          </button>
          <div v-show="admShowCommand" class="ac-scope-body am-cmd" data-testid="admin-cmd-body">
            <p class="ac-example-h">{{ t('adminRun.card.command') }}</p>
            <pre class="am-pre" data-testid="admin-command">{{ adm.command }}</pre>
            <p class="ac-example-h">{{ t('adminRun.card.full') }}</p>
            <pre class="am-pre" data-testid="admin-full">{{ adm.full }}</pre>
          </div>
        </div>
      </div>
      <div class="ac-foot am-foot" role="group">
        <button type="button" class="ac-btn ac-reject" :class="{ 'am-off': !admActionable }" :disabled="!admActionable || !canReject" :tabindex="admActionable ? 0 : -1" :data-source="acc.sourceId" data-testid="access-reject" @click="act('reject', $event)">
          {{ acting === 'reject' ? w('working') : t('adminRun.card.reject') }}
        </button>
        <span class="ac-gap"></span>
        <button v-if="!admEnded" type="button" class="ac-btn ac-yes" :class="{ 'am-off': !admActionable }" :disabled="!admActionable || !ready || busy || admOffline" :tabindex="admActionable ? 0 : -1" :data-source="acc.sourceId" data-testid="admin-run" @click="openAdmin">
          {{ t('adminRun.card.run') }}
        </button>
        <button v-else type="button" class="ac-btn ac-yes" :class="{ 'am-off': settlingHere }" :disabled="settlingHere" :tabindex="settlingHere ? -1 : 0" data-testid="access-ack" @click="ack">
          {{ w('ack') }}
        </button>
      </div>
      <AdminTerminalDialog v-if="admDialog" :machine-name="target" :admin="adm" @close="admDialog = false" />
    </template>
    <template v-else>
    <div class="dc-meta">
      <span v-if="!isEnroll" v-full-text="who" class="dc-asker" data-testid="access-who">{{ who }}</span>
      <span v-if="selfClaimed" class="ac-claim" data-testid="access-self-claimed">{{ w('selfClaimed') }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="question" class="dc-question" tabindex="0" data-testid="access-question">{{ question }}</p>

    <!-- 有了结果的卡只留标题与结果：「允许一次」「处理期限」只对还在等你的卡有意义。 -->
    <dl v-if="live && isEnroll" class="ac-facts" data-testid="access-facts">
      <template v-for="r in enrollRows" :key="r.key">
        <dt>{{ r.label }}</dt>
        <dd :data-testid="`enroll-${r.key}`">{{ r.value }}</dd>
      </template>
      <template v-if="dueText">
        <dt>{{ w('factDue') }}</dt>
        <dd data-testid="access-due">{{ dueText }}</dd>
      </template>
    </dl>
    <dl v-else-if="live" class="ac-facts" data-testid="access-facts">
      <dt>{{ w('factOnce') }}</dt>
      <dd data-testid="access-once">{{ onceText }}</dd>
      <dt>{{ w('scopeAlwaysTitle') }}</dt>
      <dd data-testid="access-always-scope">{{ alwaysScope }}</dd>
      <template v-if="dueText">
        <dt>{{ w('factDue') }}</dt>
        <dd data-testid="access-due">{{ dueText }}</dd>
      </template>
    </dl>

    <div class="ac-body" tabindex="-1" data-testid="access-body">
      <!-- 接入请求：智能体写的理由，用引述样式与系统说明分开。 -->
      <blockquote v-if="reason" class="ac-reason" data-testid="access-reason">
        <span class="ac-reason-h">{{ w('reason') }}</span>
        <AccessRevealedText :lines="reason.lines" :spaces-label="spacesLabel" :mark-title="markTitle" />
      </blockquote>

      <!-- 单条请求：参与匹配的那段原文。 -->
      <p v-if="isEnroll && live" class="ac-hint" data-testid="enroll-note">{{ tail(w('enroll.note'))[0] }}<span class="dc-nw">{{ tail(w('enroll.note'))[1] }}</span></p>

      <section v-if="!isAttach && !isEnroll && live" class="ac-text" data-testid="access-text">
        <div class="ac-text-head">
          <span class="ac-label">{{ w('textLabel') }}</span>
          <button v-if="revealed" type="button" class="ac-link" data-testid="access-view-all" @click="viewing = true">{{ w('viewAll') }}</button>
        </div>
        <div v-if="revealed" class="ac-text-box" tabindex="0" :style="{ '--ac-lines': MAX_LINES }" data-testid="access-text-box">
          <AccessRevealedText :lines="revealed.lines" :spaces-label="spacesLabel" :mark-title="markTitle" />
        </div>
        <p v-if="revealed && extraLines" class="ac-more" data-testid="access-text-more">{{ w('textMore', { n: extraLines }) }}</p>
        <div v-if="!revealed && !slow" class="ac-skel" aria-hidden="true"><i></i><i></i></div>
        <p v-if="!revealed" class="ac-hint" role="status" data-testid="access-text-loading">
          {{ slow ? w('textUnavailable') : w('textLoading') }}
          <button v-if="slow" type="button" class="ac-link" data-testid="access-text-retry" @click="retryLoad">{{ w('retry') }}</button>
        </p>
      </section>

      <div v-if="live && hiddenTotal" class="ac-warn" data-testid="access-hidden">
        <p class="ac-warn-t">{{ tail(w('hiddenCount', { n: hiddenTotal }))[0] }}<span class="dc-nw">{{ tail(w('hiddenCount', { n: hiddenTotal }))[1] }}</span></p>
        <button type="button" class="ac-link" :aria-expanded="showMarks" data-testid="access-hidden-toggle" @click="showMarks = !showMarks">{{ showMarks ? w('hiddenHide') : w('hiddenShow') }}</button>
        <Transition name="ac-fold">
          <ul v-if="showMarks" class="ac-list" data-testid="access-hidden-list">
            <li v-for="(m, i) in marks" :key="i">
              <span class="ac-list-at">{{ w('hiddenAt', { line: m.line, col: m.col }) }}</span>
              <code v-if="m.kind === 'char'">{{ codePointLabel(m.cp) }}</code>
              <span class="ac-list-name">{{ markName(m) }}</span>
            </li>
          </ul>
        </Transition>
      </div>
      <div v-if="live && mixed.length" class="ac-warn" data-testid="access-mixed">
        <p class="ac-warn-t">{{ tail(w('mixed'))[0] }}<span class="dc-nw">{{ tail(w('mixed'))[1] }}</span></p>
        <button type="button" class="ac-link" :aria-expanded="showMixed" data-testid="access-mixed-toggle" @click="showMixed = !showMixed">{{ showMixed ? w('hiddenHide') : w('mixedShow') }}</button>
        <Transition name="ac-fold">
          <ul v-if="showMixed" class="ac-list" data-testid="access-mixed-list">
            <li v-for="(m, i) in mixed" :key="i" class="ac-mixed-row">
              <span class="ac-list-at">{{ w('mixedAt', { line: m.line, col: m.col }) }}</span>
              <span class="ac-chars"><bdi v-for="(c, j) in m.chars" :key="j" dir="ltr" class="ac-char" :data-script="c.script">{{ String.fromCodePoint(c.cp) }}<small>{{ codePointLabel(c.cp) }}{{ c.script ? ' · ' + scriptName(c.script) : '' }}</small></bdi></span>
            </li>
          </ul>
        </Transition>
      </div>

      <template v-if="live">
        <p v-for="(line, i) in defaultAgentLines" :key="i" class="ac-hint ac-wrap" data-testid="access-default-agent">{{ tail(line)[0] }}<span class="dc-nw">{{ tail(line)[1] }}</span></p>
      </template>

      <div v-if="live && !isEnroll" class="ac-scope">
        <button type="button" class="ac-toggle" :aria-expanded="showScope" data-testid="access-scope-toggle" @click="showScope = !showScope">
          <span class="ac-caret" :class="{ open: showScope }" aria-hidden="true">›</span>{{ w('scopeToggle') }}
        </button>
        <Transition name="ac-fold">
          <div v-if="showScope" class="ac-scope-body" data-testid="access-scope">
            <p class="ac-scope-p"><b>{{ w('scopeOnceTitle') }}</b>{{ tail(onceScope)[0] }}<span class="dc-nw">{{ tail(onceScope)[1] }}</span></p>
            <p v-if="acc.scope === 'command.mcp_params'" class="ac-scope-p"><b>{{ w('scopeAlwaysTitle') }}</b>{{ tail(w('alwaysUnset'))[0] }}<span class="dc-nw">{{ tail(w('alwaysUnset'))[1] }}</span></p>
            <div v-if="exampleRows.length" class="ac-example" data-testid="access-example">
              <p class="ac-example-h">{{ w('exampleTitle') }}</p>
              <p class="ac-example-n">{{ tail(w('exampleNote'))[0] }}<span class="dc-nw">{{ tail(w('exampleNote'))[1] }}</span></p>
              <dl class="ac-facts ac-example-rows">
                <template v-for="r in exampleRows" :key="r.key">
                  <dt>{{ r.label }}</dt>
                  <dd :data-testid="`access-example-${r.key}`">{{ r.value }}</dd>
                </template>
              </dl>
            </div>
          </div>
        </Transition>
      </div>
    </div>

    <p v-if="enrollCode" class="ac-note" data-tone="warn" role="status" data-testid="enroll-code">{{ tail(enrollCode)[0] }}<span class="dc-nw">{{ tail(enrollCode)[1] }}</span></p>
    <p v-if="outcome" class="ac-note" :data-tone="outcome.tone" role="status" data-testid="access-outcome">{{ tail(outcome.text)[0] }}<span class="dc-nw">{{ tail(outcome.text)[1] }}</span></p>

    <div v-if="live && auth.cardNeedsRelogin(d)" class="ac-foot ac-foot-end">
      <ReloginButton class="ac-btn ac-yes" :card="d.id" />
    </div>
    <div v-else-if="live && isEnroll" class="ac-foot" role="group">
      <button type="button" class="ac-btn ac-reject" :disabled="!canReject" :data-source="acc.sourceId" data-testid="access-reject" @click="act('reject', $event)">
        {{ acting === 'reject' ? w('working') : w('reject') }}
      </button>
      <span class="ac-gap"></span>
      <button type="button" class="ac-btn ac-yes" :disabled="!canAllow" :data-source="acc.sourceId" data-testid="access-once-btn" @click="act('once', $event)">
        {{ acting === 'once' ? w('enroll.working') : enrollRetry ? w('enroll.retry') : w('enroll.allow') }}
      </button>
    </div>
    <div v-else-if="live" class="ac-foot" role="group">
      <button type="button" class="ac-btn ac-reject" :disabled="!canReject" :data-source="acc.sourceId" data-testid="access-reject" @click="act('reject', $event)">
        {{ acting === 'reject' ? w('working') : w('reject') }}
      </button>
      <span class="ac-gap"></span>
      <button type="button" class="ac-btn" :disabled="!canAllow" :data-source="acc.sourceId" :title="w('alwaysHint')" data-testid="access-always" @click="act('always', $event)">
        {{ acting === 'always' ? w('working') : alwaysLabel }}
      </button>
      <button type="button" class="ac-btn ac-yes" :disabled="!canAllow" :data-source="acc.sourceId" :title="isAttach ? w('attachHint') : undefined" data-testid="access-once-btn" @click="act('once', $event)">
        {{ acting === 'once' ? w('working') : w('allowOnce') }}
      </button>
    </div>
    <div v-else-if="!settlingHere" class="ac-foot ac-foot-end">
      <button type="button" class="ac-btn ac-yes" data-testid="access-ack" @click="ack">{{ w('ack') }}</button>
    </div>

    </template>

    <AccessTextViewer
      v-if="viewing && revealed && raw !== undefined"
      :raw="raw"
      :revealed="revealed"
      :title="w('viewerTitle')"
      :labels="{ copy: w('viewerCopy'), copied: w('viewerCopied'), close: w('viewerClose'), lines: w('viewerLines', { n: lineCount }) }"
      :spaces-label="spacesLabel"
      :mark-title="markTitle"
      @close="viewing = false"
    />
  </article>
</template>

<style scoped>
/* 外壳与 DecisionCard 同一套（.dc / .dc-meta / .dc-question 在那里是 scoped，这里补齐自己用到的）。 */
.dc {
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
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-nw { white-space: nowrap; }
.dc-question {
  flex: none;
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.5;
  color: var(--ink);
  overflow-wrap: anywhere;
  text-wrap: pretty;
  line-break: strict;
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  outline: none;
}
.dc-question:focus-visible { border-radius: 4px; box-shadow: 0 0 0 2px var(--azure-soft); }
.ac .dc-asker { flex: 0 1 auto; }
.ac .dc-ago { margin-left: auto; }
.ac-claim { flex: none; padding: 0 6px; border-radius: 999px; border: 1px dashed var(--gold-line); color: var(--gold-ink); font-size: 10.5px; white-space: nowrap; }

.ac-facts { flex: none; display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 3px 12px; margin: 0; font-size: 12.5px; line-height: 1.5; }
.ac-facts dt { color: var(--ink-faint); white-space: nowrap; }
.ac-facts dd { margin: 0; min-width: 0; color: var(--ink); overflow-wrap: anywhere; }

.ac-body { flex: 0 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; display: flex; flex-direction: column; gap: 8px; outline: none; }
.ac-text { display: flex; flex-direction: column; gap: 4px; }
.ac-text-head { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; }
.ac-label { font-size: 11.5px; color: var(--ink-faint); }
.ac-text-box {
  max-height: calc(var(--ac-lines) * 1.6 * 12px + 14px);
  overflow: auto;
  overscroll-behavior: contain;
  padding: 6px 8px;
  border: 1px solid var(--line-2);
  border-left: 3px solid var(--verm-ink);
  border-radius: 8px;
  background: var(--paper);
  outline: none;
}
.ac-text-box:focus-visible { box-shadow: 0 0 0 2px var(--azure-soft); }
.ac-more { margin: 0; font-size: 11px; color: var(--ink-faint); }
.ac-skel { display: grid; gap: 6px; padding: 8px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); }
.ac-skel i { display: block; height: 10px; border-radius: 4px; background: linear-gradient(90deg, var(--paper-3), var(--line-2), var(--paper-3)); background-size: 200% 100%; animation: ac-shimmer 1.2s linear infinite; }
.ac-skel i + i { width: 62%; }
@keyframes ac-shimmer { to { background-position: -200% 0; } }

.ac-reason { margin: 0; padding: 6px 10px; border-left: 3px solid var(--line); background: var(--paper-3); border-radius: 0 8px 8px 0; font-size: 12.5px; color: var(--ink-2); }
.ac-reason-h { display: block; font-size: 11px; color: var(--ink-faint); margin-bottom: 2px; }
.ac-reason :deep(.art) { font-family: inherit; font-size: 12.5px; color: var(--ink-2); }

.ac-warn { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; padding: 6px 10px; border-radius: 8px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12px; }
.ac-warn-t { flex: 1 1 14em; margin: 0; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.ac-list { flex: 1 0 100%; margin: 4px 0 0; padding: 0; list-style: none; display: grid; gap: 3px; max-height: 9em; overflow-y: auto; color: var(--ink-2); }
.ac-list li { display: flex; flex-wrap: wrap; gap: 2px 8px; align-items: baseline; font-size: 11.5px; }
.ac-list code { font-family: var(--mono); font-size: 11px; color: var(--verm-ink); }
.ac-list-at { color: var(--ink-faint); white-space: nowrap; }
.ac-list-name { min-width: 0; overflow-wrap: anywhere; }
.ac-chars { display: flex; flex-wrap: wrap; gap: 4px; }
.ac-char { display: inline-flex; flex-direction: column; align-items: center; padding: 1px 4px; border: 1px solid var(--line-2); border-radius: 4px; background: var(--paper); font-family: var(--mono); font-size: 12px; color: var(--ink); }
.ac-char small { font-size: 9.5px; color: var(--ink-faint); }

.ac-hint { margin: 0; font-size: 12px; line-height: 1.55; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.ac-link { font: inherit; font-size: 11.5px; color: var(--azure-ink); background: none; border: 0; padding: 0; cursor: pointer; white-space: nowrap; }
.ac-link:hover { text-decoration: underline; text-underline-offset: 2px; }

.ac-scope { display: flex; flex-direction: column; gap: 6px; }
.ac-toggle { align-self: flex-start; display: inline-flex; align-items: center; gap: 4px; padding: 2px 0; font: inherit; font-size: 12px; color: var(--azure-ink); background: none; border: 0; cursor: pointer; }
.ac-caret { display: inline-block; width: 10px; transition: transform 0.18s ease; }
.ac-caret.open { transform: rotate(90deg); }
.ac-scope-body { display: flex; flex-direction: column; gap: 6px; padding: 8px 10px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); }
.ac-scope-p { margin: 0; font-size: 12px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.ac-scope-p b { margin-right: 6px; color: var(--ink); }
.ac-example { display: flex; flex-direction: column; gap: 2px; padding-top: 6px; border-top: 1px dashed var(--line-2); }
.ac-example-h { margin: 0; font-size: 12px; font-weight: 600; color: var(--ink); }
.ac-example-n { margin: 0 0 4px; font-size: 11.5px; color: var(--ink-faint); line-height: 1.5; }
.ac-example-rows { font-size: 12px; }

.ac-note { flex: none; margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.ac-note[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.ac-note[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }

.ac-foot { flex: none; display: flex; align-items: center; gap: 8px; }
.ac-foot-end { justify-content: flex-end; }
.ac-gap { flex: 1 1 auto; }
.ac-btn {
  font: inherit;
  font-size: 12.5px;
  line-height: 1.4;
  color: var(--azure-strong);
  background: var(--azure-wash);
  border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent);
  border-radius: 6px;
  padding: 7px 12px;
  cursor: pointer;
  white-space: nowrap;
  transition: background 0.15s ease, opacity 0.15s ease;
}
.ac-btn:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.ac-btn:focus-visible { outline: 2px solid var(--azure-soft); outline-offset: 1px; }
.ac-reject { color: var(--verm-ink); background: transparent; border-color: color-mix(in srgb, var(--verm-ink) 40%, transparent); }
.ac-reject:hover:not(:disabled) { background: var(--verm-wash); }
.ac-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.ac-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.ac-btn:disabled { opacity: 0.45; cursor: not-allowed; }

.ac-fold-enter-active, .ac-fold-leave-active { transition: opacity 0.18s ease, transform 0.18s ease; }
.ac-fold-enter-from, .ac-fold-leave-to { opacity: 0; transform: translateY(-4px); }
/* 管理员操作卡：状态胶囊一行高度固定（最多两行文字），正文区撑满中间、按钮钉在底部，各状态下卡内各块的位置不变。 */
.am-pill { flex: none; display: flex; align-items: flex-start; gap: 8px; box-sizing: border-box; height: calc(3em + 12px); margin: 0; padding: 6px 10px; border-radius: 8px; background: var(--paper-3); color: var(--ink-2); font-size: 12.5px; line-height: 1.5; overflow: hidden; }
.am-pill > span { min-width: 0; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; overflow-wrap: anywhere; }
.am-dot { flex: none; width: 8px; height: 8px; margin-top: 0.5em; border-radius: 50%; background: var(--azure); }
.am-pill[data-tone='done'] { background: var(--teal-wash); color: var(--teal-ink); }
.am-pill[data-tone='done'] .am-dot { background: var(--teal-ink); }
.am-pill[data-tone='warn'] { background: var(--gold-wash); color: var(--gold-ink); }
.am-pill[data-tone='warn'] .am-dot { background: var(--gold-ink); }
.am-pill[data-tone='muted'] .am-dot { background: var(--ink-faint); }
.am-body { flex: 1 1 auto; }
.am-cmd { gap: 4px; }
.am-pre { margin: 0 0 4px; font-family: var(--mono); font-size: 12px; line-height: 1.55; color: var(--ink); white-space: pre-wrap; overflow-wrap: anywhere; overflow-x: hidden; }
.am-foot .ac-btn { min-width: 10em; text-align: center; }
.am-foot .ac-yes { box-sizing: border-box; width: 12em; }
.am-off { visibility: hidden; }
@media (prefers-reduced-motion: reduce) {
  .ac-fold-enter-active, .ac-fold-leave-active, .ac-caret, .ac-btn { transition: none; }
  .ac-skel i { animation: none; }
}
@media (max-width: 560px) {
  .dc { padding: 14px 14px 14px; }
  .ac-btn { padding: 7px 10px; }
  /* 按钮放不下时整个换到下一行；单个按钮比整行还宽才在按钮里折字。 */
  .ac-foot:not(.am-foot) { flex-wrap: wrap; }
  .ac-foot:not(.am-foot) .ac-gap { display: none; }
  .ac-foot:not(.am-foot) .ac-btn { flex: 1 1 max-content; max-width: 100%; white-space: normal; }
}
</style>
