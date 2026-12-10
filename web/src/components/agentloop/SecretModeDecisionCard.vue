<script setup lang="ts">
// 一个对话当前的权限模式不能接收存好的密钥时的那张卡（kind=secret_mode）。
// 卡上说清是哪个对话、要哪条密钥、为什么不行，再给可换的模式（推荐的在前）与「先不用」；换模式会停掉对话正在做的这一步再继续。
// 没有可换的模式、或这个对话不能续接时只有「知道了」。点了模式后按钮区原位换成「正在切换…」，卡的大小不变；
// 成功卡离开、浮层说一句；失败卡留着，浮层按失败原因说一句。密钥本身不经这张卡。
import { computed } from 'vue'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import { agoText } from '../../util/agoText'
import { secretModeAgentDisplay, secretModeAgentName, secretModeCaps, secretModeLabel } from '../../util/limitDecision'
import { vFullText } from '../../directives/fullText'
import { t, type MessageKey } from '../../i18n'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const fleet = useFleetStore()

const d = computed(() => props.decision)
const c = computed(() => d.value.secretMode!)
const busy = computed(() => decisions.isBusy(d.value.id))
const asked = computed(() => agoText(d.value.createdAt))
const agentName = computed(() => secretModeAgentName(c.value, fleet.machines))
const agent = computed(() => secretModeAgentDisplay(agentName.value))
const caps = computed(() => secretModeCaps(c.value, fleet.machines))
const title = computed(() => t('sm.title', { session: c.value.sessionTitle?.trim() || t('sm.session.fallback') }))
const wants = computed(() => (c.value.purpose?.trim() ? t('sm.wants', { name: c.value.name, purpose: c.value.purpose.trim() }) : t('sm.wantsName', { name: c.value.name })))
// 原因句：认得的原因才写（agent 与 os 同一句）；认不得的不写，不露码。
const reason = computed(() => {
  const r = c.value.reason === 'os' ? 'agent' : c.value.reason
  const key = `sm.reason.${r}` as MessageKey
  return r && t(key) !== key ? t(key, { agent: agent.value }) : ''
})
// 选项取服务端下发的 options 里 `secret_mode.switch:<mode>` 那些，推荐档在前；换不了时只有「知道了」。
const modes = computed(() => {
  if (!c.value.resumable) return []
  const listed = (d.value.options ?? []).filter((o) => o.startsWith('secret_mode.switch:')).map((o) => o.slice('secret_mode.switch:'.length))
  const rec = c.value.recommended
  return listed.slice().sort((a, b) => (a === rec ? -1 : b === rec ? 1 : 0)).map((mode) => ({ mode, label: secretModeLabel(caps.value, mode) }))
})

function pick(mode: string) {
  if (busy.value) return
  void decisions.answer(d.value.id, `secret_mode.switch:${mode}`)
}
function dismiss() {
  if (busy.value) return
  // 「知道了」与「先不用」都只是收起这张卡：走忽略接口，答案不进任何对话。
  void decisions.dismiss(d.value.id)
}
</script>

<template>
  <article class="dc smc" data-testid="decision-card" data-kind="secret_mode" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span v-full-text="c.machineName" class="dc-asker">{{ c.machineName }}</span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="title" class="dc-question" data-testid="smc-title">{{ title }}</p>
    <p v-full-text="wants" class="smc-line" data-testid="smc-wants">{{ wants }}</p>
    <p v-if="reason || modes.length" class="smc-line" data-testid="smc-reason">
      <template v-if="reason">{{ reason }} </template><template v-if="modes.length">{{ t('sm.interrupt') }}</template>
    </p>
    <p v-if="!modes.length" class="smc-line" data-testid="smc-newconv">{{ t('sm.newConv') }}</p>
    <div class="smc-foot">
      <div class="smc-btns" :class="{ 'smc-hidden': busy }">
        <template v-if="modes.length">
          <button
            v-for="(m, i) in modes"
            :key="m.mode"
            type="button"
            class="dc-opt"
            :class="{ 'dc-yes': i === 0 }"
            :disabled="busy"
            data-testid="smc-switch"
            :data-mode="m.mode"
            @click="pick(m.mode)"
          >{{ t('sm.switchTo', { mode: m.label }) }}</button>
          <button type="button" class="dc-opt" :disabled="busy" data-testid="smc-dismiss" @click="dismiss">{{ t('sm.notNow') }}</button>
        </template>
        <button v-else type="button" class="dc-opt dc-yes" :disabled="busy" data-testid="smc-ok" @click="dismiss">{{ t('sm.ok') }}</button>
      </div>
      <span v-if="busy" class="smc-busy" role="status" data-testid="smc-busy">{{ t('sm.switching') }}</span>
    </div>
  </article>
</template>

<style scoped>
/* 与 DecisionCard / DossierExpandDecisionCard 共用 .dc 的样子（各自 scoped，这里补齐用到的）。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--ask-accent); font-weight: 600; }
.dc-asker::before { content: ''; display: inline-block; width: 6px; height: 6px; margin-right: 6px; border-radius: 50%; background: var(--ask-dot); vertical-align: 1px; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; overflow: hidden; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; }
.smc-line { flex: none; margin: 0; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.smc-foot { position: relative; flex: none; margin-top: auto; }
.smc-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; }
/* 切换中：按钮留在原位只是看不见，「正在切换…」盖在同一块区域上，卡的大小前后不变。 */
.smc-hidden { visibility: hidden; }
.smc-busy { position: absolute; inset: 0; display: flex; align-items: center; justify-content: flex-end; font-size: 12.5px; color: var(--ink-2); }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
</style>
