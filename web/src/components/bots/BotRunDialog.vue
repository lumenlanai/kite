<script setup lang="ts">
// 一次运行的详情（弹框）：因为什么、用时、花费、结果短答 + 全文、交给了谁、等你确认的事、被拦下的事、这次没按设置来的地方。
// 交到群聊的，附「在群聊里的样子」：自动化以成员身份发言，头像是自动化标识、名字旁一枚「自动化」小标。
// 页脚：看这次的会话（每次运行是一条会话的家）、接着问（会话家接着这条会话，其余家新开一条带上要求与结果）、关闭。
import { computed, ref } from 'vue'
import GroupModal from '../groups/GroupModal.vue'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import { botAt } from './botTime'
import { b, blockedText, deliveredText, durText, filesText, notAppliedLines, reasonText, runStateText, sourceText } from './botText'
import { locale } from '../../i18n'
import { botErrorText, botsApi } from '../../api/bots'
import { useBotsStore } from '../../stores/bots'
import { useFleetStore } from '../../stores/fleet'
import { useOpenSession } from '../../composables/useOpenSession'
import { toast, toastError } from '../../composables/useToast'
import type { BotRunView, BotView } from '../../wire/events'

const props = defineProps<{ run: BotRunView | null; bot: BotView | null }>()
const emit = defineEmits<{ (e: 'close'): void }>()
const st = useBotsStore()
const fleet = useFleetStore()
const openSession = useOpenSession()
const machine = computed(() => (props.bot ? st.machineName(props.bot.machineId) : ''))
const agent = computed(() => (props.bot ? st.agentLabel(props.bot.machineId, props.bot.agent) : ''))

const busy = ref(false)
function viewSession() {
  if (!props.run?.sessionId) return
  toast(b('automations.toast.openSession'))
  openSession(props.run.sessionId)
  emit('close')
}
async function followUp() {
  const r = props.run
  if (!r || !props.bot || busy.value) return
  busy.value = true
  try {
    const out = await st.followUp(r.botId, r.runId)
    toast(b(out.resumed ? 'automations.toast.followUpResume' : 'automations.toast.followUp', { machine: machine.value, agent: agent.value }))
    emit('close')
    openSession(out.sessionId)
  } catch (e) {
    toastError(botErrorText(e, { name: props.bot.name }))
  } finally {
    busy.value = false
  }
}
/** 全文：长内容存成了文件，取回正文在新标签页打开。 */
async function openFull() {
  const r = props.run
  if (!r) return
  try {
    const text = await botsApi.result(r.botId, r.runId)
    window.open(URL.createObjectURL(new Blob([text], { type: 'text/markdown;charset=utf-8' })), '_blank', 'noopener')
  } catch (e) {
    toastError(botErrorText(e))
  }
}

const at = computed(() => (props.run ? botAt(props.run.startedAt ?? props.run.createdAt, locale.value) : ''))
const cost = computed(() => {
  const c = props.run?.costUsdMicros
  if (c === undefined) return props.bot && !props.bot.costReported ? b('automations.run.costNoneHint') : '—'
  return `$${(c / 1e6).toFixed(2)}`
})
const source = computed(() => (props.run ? sourceText(props.run, props.bot ?? undefined, st) : ''))
const result = computed(() => {
  const r = props.run
  if (!r) return ''
  const head = runStateText(r.state)
  const reason = reasonText(r.reason, props.bot ?? undefined, st)
  if (r.state === 'retrying') return `${head} · ${reason} · ${b('automations.run.retryIn', { min: r.retryAt ? Math.max(1, Math.round((Date.parse(r.retryAt) - Date.now()) / 60_000)) : 1, n: r.attempt + 1, max: r.maxAttempts })}`
  if (r.state === 'done' && r.quiet) return `${head} · ${b('automations.run.quiet')}`
  if (r.state === 'done' && r.attempt > 1 && !reason) return `${head} · ${b('automations.run.attempt', { n: r.attempt })}`
  return reason ? `${head} · ${reason}` : head
})
const deliveredTo = computed(() => (props.run ? deliveredText(props.run, props.bot ?? undefined, st) : ''))
const notApplied = computed(() => (props.run ? notAppliedLines(props.run, props.bot ?? undefined, st) : []))
const fileName = computed(() => { const x = props.run?.resultRef ?? ''; return x.startsWith('/v1/') ? '' : x.split('/').pop() ?? '' })
// 等你确认的事：运维调用的 done / rejected / expired 各有一句话；没办成（failed）的不写结论。
const CONFIRM_TEXT: Record<string, string> = { pending: 'pending', done: 'approved', rejected: 'rejected', expired: 'expired' }
const followedUp = computed(() => { const id = props.run?.followUpSessionId; return id ? b('automations.run.followedUp', { session: fleet.sessions.find((x) => x.id === id)?.title || id }) : '' })
const inGroup = computed(() => !!props.run?.summary && !!props.run.delivered?.some((d) => d.target === 'group' && !d.error))
</script>

<template>
  <GroupModal :open="!!run" :title="bot ? `${bot.name} · ${b('automations.runDlg.title')}` : b('automations.runDlg.title')" wide @close="emit('close')">
    <div v-if="run" class="rd" data-testid="bot-run-dialog">
      <dl class="rd-kv">
        <dt>{{ b('automations.runDlg.source') }}</dt><dd>{{ source }}</dd>
        <dt>{{ b('automations.runDlg.at') }}</dt><dd>{{ at }}</dd>
        <dt>{{ b('automations.runDlg.dur') }}</dt><dd>{{ durText(run.durationMs) }}</dd>
        <dt>{{ b('automations.runDlg.cost') }}</dt><dd>{{ cost }}</dd>
        <dt>{{ b('automations.runDlg.result') }}</dt><dd :class="{ 'wb-bad': run.state === 'failed' }">{{ result }}</dd>
        <template v-if="filesText(run)"><dt>{{ b('automations.form.files') }}</dt><dd data-testid="bot-run-files">{{ filesText(run) }}</dd></template>
        <template v-if="deliveredTo"><dt>{{ b('automations.runDlg.deliveredTo') }}</dt><dd>{{ deliveredTo }}</dd></template>
      </dl>
      <MarkdownRenderer v-if="run.summary" class="rd-summary" :text="run.summary" data-testid="bot-run-summary" />
      <button v-if="run.followUpSessionId" type="button" class="rd-link" data-testid="bot-run-followed" @click="openSession(run.followUpSessionId); emit('close')">{{ followedUp }}</button>
      <p v-if="run.mergedCount" class="rd-note" data-testid="bot-run-merged">{{ b('automations.run.merged', { n: run.mergedCount }) }}</p>
      <p v-if="run.resultRef" class="rd-file">
        <span class="wb-ico" style="--src: url(/icons/wb/doc.svg)" aria-hidden="true"></span>{{ b('automations.runDlg.file') }}{{ fileName ? `：${fileName}` : '' }}
        <button type="button" class="wb-btn" data-testid="bot-run-open-file" @click="openFull">{{ b('automations.runDlg.openFile') }}</button>
      </p>
      <section v-if="run.confirms?.length" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.confirms') }}</p>
        <ul class="rd-list">
          <li v-for="c in run.confirms" :key="c.confirmId">
            <span>{{ c.summary }}</span>
            <span v-if="CONFIRM_TEXT[c.state]" class="wb-tag" :class="{ warn: c.state === 'pending', ok: c.state === 'done' }">{{ b(`automations.runDlg.confirm.${CONFIRM_TEXT[c.state]}`) }}</span>
          </li>
        </ul>
      </section>
      <section v-if="run.blocked?.length" class="rd-sec" data-testid="bot-run-blocked">
        <p class="rd-h">{{ b('automations.run.blocked') }}</p>
        <p class="rd-note">{{ b('automations.run.blockedNote') }}</p>
        <ul class="rd-list rd-plain"><li v-for="(x, i) in run.blocked" :key="i">{{ blockedText(x) }}</li></ul>
      </section>
      <section v-if="notApplied.length" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.notApplied') }}</p>
        <ul class="rd-list rd-plain"><li v-for="(x, i) in notApplied" :key="i">{{ x }}</li></ul>
      </section>
      <section v-if="inGroup" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.inGroup') }}</p>
        <div class="rd-msg">
          <span class="rd-ava"><span class="wb-ico" style="--src: url(/icons/wb/bot.svg)" aria-hidden="true"></span></span>
          <div class="rd-bubble">
            <p class="rd-who"><b>{{ bot?.name }}</b><span class="rd-badge">{{ b('automations.runDlg.badge') }}</span><span>{{ machine }}</span></p>
            <p class="rd-text">{{ run.summaryText || run.summary }}<template v-if="run.resultRef && fileName"><br /><a href="#" @click.prevent="openFull">{{ fileName }}</a></template></p>
          </div>
        </div>
      </section>
    </div>
    <template #actions>
      <button v-if="run?.carrier === 'acp' && run.sessionId" type="button" class="wb-btn" data-testid="bot-run-session" @click="viewSession">{{ b('automations.runDlg.openSession') }}</button>
      <button type="button" class="wb-btn" data-testid="bot-run-followup" :disabled="busy" @click="followUp">{{ b('automations.runDlg.followUp') }}</button>
      <button type="button" class="wb-btn" @click="emit('close')">{{ b('automations.runDlg.close') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.rd { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 12px; padding-bottom: 6px; }
.rd-kv { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 6px 16px; margin: 0; font-size: 13px; }
.rd-kv dt { color: var(--ink-2); }
.rd-kv dd { margin: 0; color: var(--ink); overflow-wrap: anywhere; }
.rd-summary { flex: none; margin: 0; padding: 10px 12px; border-radius: 9px; background: var(--paper-3); font-size: 13px; line-height: 1.6; color: var(--ink); }
.rd-file { display: flex; align-items: center; gap: 8px; margin: 0; font-size: 13px; color: var(--ink); }
.rd-file .wb-btn { margin-left: auto; }
.rd-link { align-self: flex-start; border: 0; background: none; padding: 0; color: var(--azure-strong); font: inherit; font-size: 12.5px; cursor: pointer; }
.rd-link:hover { text-decoration: underline; }
.rd-note { margin: 0; font-size: 12.5px; color: var(--ink-2); }
.rd-sec { display: flex; flex-direction: column; gap: 6px; padding-top: 10px; border-top: 1px solid var(--line-2); }
.rd-h { margin: 0; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.rd-list { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 6px; font-size: 13px; }
.rd-list li { display: flex; align-items: center; justify-content: space-between; gap: 10px; }
.rd-plain li { display: list-item; list-style: disc inside; color: var(--ink); }
.rd-msg { display: flex; gap: 10px; align-items: flex-start; }
.rd-ava { display: inline-flex; align-items: center; justify-content: center; width: 30px; height: 30px; border-radius: 50%; background: var(--azure-wash); color: var(--ink); flex: none; }
.rd-ava .wb-ico { width: 18px; height: 18px; }
.rd-bubble { min-width: 0; max-width: 78%; }
.rd-who { display: flex; align-items: center; gap: 6px; margin: 0 0 4px; font-size: 12px; color: var(--ink-2); }
.rd-who b { color: var(--ink); font-weight: 600; }
.rd-badge { padding: 0 6px; border-radius: 4px; border: 1px solid var(--line); font-size: 11px; color: var(--ink-2); }
.rd-text { margin: 0; padding: 9px 12px; border-radius: 4px 14px 14px 14px; background: var(--paper-3); font-size: 13px; line-height: 1.6; color: var(--ink); white-space: pre-line; overflow-wrap: anywhere; }
.rd-text a { color: var(--ink); text-decoration: underline; }
</style>
