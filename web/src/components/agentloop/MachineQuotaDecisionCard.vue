<script setup lang="ts">
// 一台电脑因名额已满（或会员到期）没能接入的那张卡（kind=machine_quota）。
// 它只是提示，不是授权：点哪个按钮都不会让那台电脑接入；那台电脑之后接入成功，卡自己撤回。
// 「管理电脑」去设备页；「升级套餐」打开已有的升级弹框（没有升级入口的版本不出这个按钮）；「忽略」收起这张卡。
import { computed } from 'vue'
import { useRouter } from 'vue-router'
import { useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useDecisionsStore } from '../../stores/decisions'
import { useAuthStore } from '../../stores/auth'
import { agoText } from '../../util/agoText'
import { quotaSubText } from '../../util/limitDecision'
import { vFullText } from '../../directives/fullText'
import { t } from '../../i18n'
import ReloginButton from '../ReloginButton.vue'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()
const auth = useAuthStore()
const router = useRouter()
const gate = useUsageGate()

const d = computed(() => props.decision)
const q = computed(() => d.value.machineQuota!)
const busy = computed(() => decisions.isBusy(d.value.id))
const asked = computed(() => agoText(d.value.createdAt))
const sub = computed(() => quotaSubText(q.value))
// 上限为 0 = 团队版授权还没生效：不写「0 / 0 台」，换成请管理员处理的一句。
const count = computed(() => (q.value.maxMachines > 0 ? t('mq.count', { current: q.value.currentMachines, max: q.value.maxMachines }) : t('mq.license')))
const canUpgrade = computed(() => q.value.upgradable && typeof gate.presentLimit === 'function')

function manage() {
  void router.push('/devices')
}
function upgrade() {
  gate.presentLimit?.({ reason: q.value.reason, maxMachines: q.value.maxMachines, currentMachines: q.value.currentMachines })
}
function dismiss() {
  if (!busy.value) void decisions.dismiss(d.value.id)
}
</script>

<template>
  <article class="dc mqc" data-testid="decision-card" data-kind="machine_quota" :data-status="d.status" :aria-busy="busy || undefined">
    <div class="dc-meta">
      <span class="dc-asker"></span>
      <span v-if="asked" class="dc-ago">{{ asked }}</span>
    </div>
    <p v-full-text="t('mq.title')" class="dc-question" data-testid="mqc-title">{{ t('mq.title') }}</p>
    <p v-full-text="sub" class="mqc-line" data-testid="mqc-sub">{{ sub }}</p>
    <p class="mqc-line" data-testid="mqc-count">{{ count }}</p>
    <div class="mqc-foot">
      <button type="button" class="dc-opt dc-yes" data-testid="mqc-manage" @click="manage">{{ t('mq.manage') }}</button>
      <ReloginButton v-if="auth.cardNeedsRelogin(d)" class="dc-opt" :card="d.id" />
      <template v-else>
      <button v-if="canUpgrade" type="button" class="dc-opt" data-testid="mqc-upgrade" @click="upgrade">{{ t('mq.upgrade') }}</button>
      <button type="button" class="dc-opt" :disabled="busy" data-testid="mqc-dismiss" @click="dismiss">{{ t('mq.dismiss') }}</button>
      </template>
    </div>
  </article>
</template>

<style scoped>
/* 与 DecisionCard / DossierExpandDecisionCard 共用 .dc 的样子（各自 scoped，这里补齐用到的）。 */
.dc { box-sizing: border-box; display: flex; flex-direction: column; gap: 8px; height: 100%; padding: 16px 18px; border: 1px solid var(--ask-frame); border-radius: 14px; background: var(--paper-2); min-width: 0; }
.dc-meta { display: flex; align-items: baseline; gap: 6px; min-width: 0; font-size: 11px; color: var(--ink-faint); }
.dc-asker { flex: 1 1 auto; min-width: 0; }
.dc-ago { flex: none; }
.dc-question { flex: none; margin: 0; font-size: 15px; font-weight: 600; line-height: 1.55; color: var(--ink); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; overflow: hidden; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; }
.mqc-line { flex: none; margin: 0; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.mqc-foot { flex: none; display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-top: auto; }
.dc-opt { font: inherit; font-size: 12.5px; line-height: 1.4; color: var(--azure-strong); background: var(--azure-wash); border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent); border-radius: 6px; padding: 7px 14px; cursor: pointer; white-space: nowrap; }
.dc-opt:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash)); }
.dc-yes { color: var(--on-accent); background: var(--azure); border-color: var(--azure); font-weight: 600; }
.dc-yes:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 88%, black); }
.dc-opt:disabled { opacity: 0.5; cursor: not-allowed; }
</style>
