<script setup lang="ts">
// 「允许智能体做什么」：每一档都是真能点的分段选择，添加服务弹框与运维页单家视图的「权限」共用这一个。
// 底线写死在选项里：会花钱、会删除、没标级别的操作没有「直接执行」这一项（服务端同样不收）。
// 只有这家用得到的档才出现（没有删除类操作的服务不列删除）；「没标级别」一行永远在。
// readonly：团队成员看管理员定的档，分段控件变灰、不能改。
import { computed } from 'vue'
import { t, type MessageKey } from '../../i18n'
import { RISK_KEY, lt, opsList } from '../../util/opsFormat'
import type { OpsPolicy, OpsRisk, OpsToolView } from '../../wire/events'

const props = defineProps<{ tools: OpsToolView[]; readonly?: boolean }>()
const policy = defineModel<OpsPolicy>({ required: true })

type Mode = 'direct' | 'ask' | 'off'
const rows = computed<OpsRisk[]>(() => [...(['read', 'write', 'cost', 'delete'] as const).filter((r) => r === 'read' || props.tools.some((x) => x.risk === r)), 'unrated'])
const CHOICES: Record<OpsRisk, Mode[]> = { read: ['direct', 'off'], write: ['direct', 'ask', 'off'], cost: ['ask', 'off'], delete: ['ask', 'off'], unrated: ['ask', 'off'] }
const modeLabel = (r: OpsRisk, m: Mode) => {
  if (m === 'direct') return t('ops.tier.run')
  if (m === 'off') return t('ops.tier.off')
  return t(r === 'cost' ? 'ops.tier.askCost' : r === 'delete' ? 'ops.tier.askDelete' : 'ops.tier.ask')
}
const sub = (r: OpsRisk) => (r === 'unrated' ? t('ops.add.unratedNote') : opsList(props.tools.filter((x) => x.risk === r).map((x) => lt(x.label))))
function pick(r: OpsRisk, m: Mode) {
  if (props.readonly) return
  policy.value = { ...policy.value, [r]: m } as OpsPolicy
}
</script>

<template>
  <div class="otp" data-testid="ops-tiers" :class="{ ro: readonly }">
    <div v-for="r in rows" :key="r" class="otp-row" :data-r="r">
      <div class="otp-l">
        <span class="otp-risk" :data-r="r">{{ t(RISK_KEY[r] as MessageKey) }}</span>
        <small>{{ sub(r) }}</small>
      </div>
      <div class="otp-seg" role="radiogroup" :aria-label="t(RISK_KEY[r] as MessageKey)" :data-testid="`ops-tier-${r}`">
        <button
          v-for="m in CHOICES[r]" :key="m" type="button" role="radio" class="otp-opt" :data-m="m"
          :class="{ on: policy[r] === m }" :aria-checked="policy[r] === m" :disabled="readonly" @click="pick(r, m)"
        >{{ modeLabel(r, m) }}</button>
      </div>
    </div>
    <p class="otp-foot">{{ t('ops.tier.foot') }}</p>
  </div>
</template>

<style scoped>
.otp { display: flex; flex-direction: column; gap: 6px; }
.otp-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 12px; min-height: 48px; padding: 6px 10px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.otp-l { min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.otp-l small { font-size: 12px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.otp-risk { align-self: flex-start; padding: 1px 8px; border-radius: 999px; font-size: 12px; font-weight: 600; background: var(--paper-3); color: var(--ink-2); }
.otp-risk[data-r='write'] { background: var(--azure-wash); color: var(--azure-ink); }
.otp-risk[data-r='cost'] { background: var(--gold-wash); color: var(--gold-ink); }
.otp-risk[data-r='delete'] { background: var(--verm-wash); color: var(--verm-ink); }
.otp-seg { display: inline-flex; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); }
.otp-opt { height: 28px; padding: 0 11px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.otp-opt:hover:not(:disabled):not(.on) { color: var(--ink); }
.otp-opt.on { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .12); }
.otp-opt.on[data-m='off'] { color: var(--vermilion); }
.otp.ro .otp-opt { cursor: default; }
.otp.ro .otp-opt:not(.on) { opacity: .45; }
.otp-foot { margin: 4px 2px 0; font-size: 12px; line-height: 1.6; color: var(--ink-faint); }
@media (max-width: 680px) {
  .otp-row { grid-template-columns: 1fr; gap: 6px; }
  .otp-seg { justify-self: start; flex-wrap: wrap; }
}
</style>
