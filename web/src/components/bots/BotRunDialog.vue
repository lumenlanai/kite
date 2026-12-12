<script setup lang="ts">
// 一次运行的详情（弹框）：因为什么、用时、花费、结果短答 + 全文、交给了谁、等你确认的事、这次没按设置来的地方。
// 交到群聊的，附「在群聊里的样子」：机器人以成员身份发言，头像是机器人标识、名字旁一枚「机器人」小标。
import { computed } from 'vue'
import GroupModal from '../groups/GroupModal.vue'
import { botAt } from './botTime'
import { locale, t, type TParams } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { mockAgents, type BotRunView, type BotView } from './botsMock'
import { toast } from '../../composables/useToast'

const b = (key: string, p?: TParams) => t(key as MessageKey, p)
const props = defineProps<{ run: BotRunView | null; bot: BotView | null }>()
const emit = defineEmits<{ (e: 'close'): void }>()
// 接着问：在同一台电脑上用同一个智能体新开一条普通会话，带上这次的要求与结果（预览里只弹提示）
// 每次运行是一条会话的智能体：可只读打开这条会话；接着问 = 接着这条会话、换成有人在看
const agentRow = computed(() => mockAgents.find((a) => a.value === props.bot?.agent))
function openSession() {
  toast(b('automations.toast.openSession'))
}
function followUp() {
  if (!props.bot) return
  const key = agentRow.value?.session ? 'automations.toast.followUpResume' : 'automations.toast.followUp'
  toast(b(key, { machine: props.bot.machineName, agent: agentRow.value?.label ?? props.bot.agent }))
  emit('close')
}

const at = computed(() => (props.run ? botAt(props.run.at, locale.value) : ''))
const dur = computed(() => {
  const s = props.run?.durationSec
  if (s === undefined) return '—'
  return s >= 60 ? `${Math.floor(s / 60)}′${String(s % 60).padStart(2, '0')}″` : `${s}″`
})
const cost = computed(() => {
  const c = props.run?.costUsd
  if (c === null) return b('automations.run.costNoneHint')
  return c === undefined ? '—' : `$${c.toFixed(2)}`
})
const source = computed(() => (props.run ? (props.run.sourceDetail ? `${b(`automations.run.source.${props.run.source}`)} · ${props.run.sourceDetail}` : b(`automations.run.source.${props.run.source}`)) : ''))
const result = computed(() => {
  const r = props.run
  if (!r) return ''
  const head = b(`automations.run.state.${r.state}`)
  if (r.state === 'retrying') return `${head} · ${r.reason ?? ''} · ${b('automations.run.retryIn', { min: r.retryInMin ?? 0, n: r.attempt + 1, max: r.maxAttempts })}`
  if (r.state === 'done' && r.attempt > 1) return `${head} · ${b('automations.run.attempt', { n: r.attempt })}`
  return r.reason ? `${head} · ${r.reason}` : head
})
const inGroup = computed(() => !!props.run?.summary && !!props.bot?.deliver.group && props.run.deliveredTo?.some((x) => x.includes(props.bot!.deliver.group!)))
</script>

<template>
  <GroupModal :open="!!run" :title="bot ? `${bot.name} · ${b('automations.runDlg.title')}` : b('automations.runDlg.title')" wide @close="emit('close')">
    <div v-if="run" class="rd" data-testid="bot-run-dialog">
      <dl class="rd-kv">
        <dt>{{ b('automations.runDlg.source') }}</dt><dd>{{ source }}</dd>
        <dt>{{ b('automations.runDlg.at') }}</dt><dd>{{ at }}</dd>
        <dt>{{ b('automations.runDlg.dur') }}</dt><dd>{{ dur }}</dd>
        <dt>{{ b('automations.runDlg.cost') }}</dt><dd>{{ cost }}</dd>
        <dt>{{ b('automations.runDlg.result') }}</dt><dd :class="{ 'wb-bad': run.state === 'failed' }">{{ result }}</dd>
        <template v-if="run.deliveredTo?.length"><dt>{{ b('automations.runDlg.deliveredTo') }}</dt><dd>{{ run.deliveredTo.join(locale === 'zh' ? '、' : ', ') }}</dd></template>
      </dl>
      <p v-if="run.summary" class="rd-summary">{{ run.summary }}</p>
      <p v-if="run.file" class="rd-file">
        <span class="wb-ico" style="--src: url(/icons/wb/doc.svg)" aria-hidden="true"></span>{{ b('automations.runDlg.file') }}：{{ run.file }}
        <button type="button" class="wb-btn">{{ b('automations.runDlg.openFile') }}</button>
      </p>
      <section v-if="run.confirms?.length" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.confirms') }}</p>
        <ul class="rd-list">
          <li v-for="(c, i) in run.confirms" :key="i">
            <span>{{ c.title }}</span>
            <span class="wb-tag" :class="{ warn: c.state === 'pending', ok: c.state === 'approved' }">{{ b(`automations.runDlg.confirm.${c.state}`) }}</span>
          </li>
        </ul>
      </section>
      <section v-if="run.notApplied?.length" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.notApplied') }}</p>
        <ul class="rd-list rd-plain"><li v-for="(x, i) in run.notApplied" :key="i">{{ x }}</li></ul>
      </section>
      <section v-if="inGroup" class="rd-sec">
        <p class="rd-h">{{ b('automations.runDlg.inGroup') }}</p>
        <div class="rd-msg">
          <span class="rd-ava"><span class="wb-ico" style="--src: url(/icons/wb/bot.svg)" aria-hidden="true"></span></span>
          <div class="rd-bubble">
            <p class="rd-who"><b>{{ bot?.name }}</b><span class="rd-badge">{{ b('automations.runDlg.badge') }}</span><span>{{ bot?.machineName }}</span></p>
            <p class="rd-text">{{ run.summary }}<template v-if="run.file"><br /><a href="#" @click.prevent>{{ run.file }}</a></template></p>
          </div>
        </div>
      </section>
    </div>
    <template #actions>
      <button v-if="agentRow?.session" type="button" class="wb-btn" data-testid="bot-run-session" @click="openSession">{{ b('automations.runDlg.openSession') }}</button>
      <button type="button" class="wb-btn" data-testid="bot-run-followup" @click="followUp">{{ b('automations.runDlg.followUp') }}</button>
      <button type="button" class="wb-btn" @click="emit('close')">{{ b('automations.runDlg.close') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.rd { flex: 1 1 auto; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 12px; padding-bottom: 6px; }
.rd-kv { display: grid; grid-template-columns: max-content minmax(0, 1fr); gap: 6px 16px; margin: 0; font-size: 13px; }
.rd-kv dt { color: var(--ink-2); }
.rd-kv dd { margin: 0; color: var(--ink); overflow-wrap: anywhere; }
.rd-summary { margin: 0; padding: 10px 12px; border-radius: 9px; background: var(--paper-3); font-size: 13px; line-height: 1.6; color: var(--ink); }
.rd-file { display: flex; align-items: center; gap: 8px; margin: 0; font-size: 13px; color: var(--ink); }
.rd-file .wb-btn { margin-left: auto; }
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
.rd-text { margin: 0; padding: 9px 12px; border-radius: 4px 14px 14px 14px; background: var(--paper-3); font-size: 13px; line-height: 1.6; color: var(--ink); }
.rd-text a { color: var(--ink); text-decoration: underline; }
</style>
