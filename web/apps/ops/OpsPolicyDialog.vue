<script setup lang="ts">
// 「允许智能体做什么」：每一档都是真能点的分段选择。
// 底线写死在选项里：会花钱、会删除、没标级别的操作没有「直接执行」这一项。
// 只有这家用得到的档才出现（没有删除类操作的服务不列删除）；「没标级别」一行永远在。
// 团队成员看管理员定的档，分段控件变灰、不能改。保存结果走浮层，弹框尺寸不变。
import { computed, ref, watch } from 'vue'
import { KButton, KDialog, KTag } from '../../packages/kite-app-ui/src'
import { RISK_KEY, lt, opsList } from './format'
import { t } from './i18n'
import type { OpsPolicy, OpsRisk, OpsToolView } from '../../src/wire/events'

type Mode = 'direct' | 'ask' | 'off'
const props = defineProps<{ open: boolean; name: string; tools: OpsToolView[]; policy?: OpsPolicy; editable: boolean; busy: boolean }>()
const emit = defineEmits<{ close: []; save: [policy: OpsPolicy] }>()

const DEFAULT_POLICY: OpsPolicy = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
const saved = computed<OpsPolicy>(() => props.policy ?? DEFAULT_POLICY)
const draft = ref<OpsPolicy>({ ...saved.value })
watch(() => props.open, (open) => { if (open) draft.value = { ...saved.value } })
const dirty = computed(() => JSON.stringify(draft.value) !== JSON.stringify(saved.value))

const rows = computed<OpsRisk[]>(() => [...(['read', 'write', 'cost', 'delete'] as const).filter((r) => r === 'read' || props.tools.some((x) => x.risk === r)), 'unrated'])
const CHOICES: Record<OpsRisk, Mode[]> = { read: ['direct', 'off'], write: ['direct', 'ask', 'off'], cost: ['ask', 'off'], delete: ['ask', 'off'], unrated: ['ask', 'off'] }
const modeLabel = (r: OpsRisk, m: Mode) => {
  if (m === 'direct') return t('ops.tier.run')
  if (m === 'off') return t('ops.tier.off')
  return t(r === 'cost' ? 'ops.tier.askCost' : r === 'delete' ? 'ops.tier.askDelete' : 'ops.tier.ask')
}
const sub = (r: OpsRisk) => (r === 'unrated' ? t('ops.add.unratedNote') : opsList(props.tools.filter((x) => x.risk === r).map((x) => lt(x.label))))
const tone = (r: OpsRisk): 'warn' | 'bad' | 'info' | 'neutral' => (r === 'cost' ? 'warn' : r === 'delete' ? 'bad' : r === 'write' ? 'info' : 'neutral')
function pick(r: OpsRisk, m: Mode) {
  if (props.editable) draft.value = { ...draft.value, [r]: m } as OpsPolicy
}
</script>

<template>
  <KDialog :open="open" :title="t('ops.policy.title', { name })" :close-label="t('common.close')" @close="!busy && emit('close')">
    <div data-testid="ops-policy-dialog">
      <p class="opd-note">{{ editable ? t('ops.policy.note') : t('ops.policy.noteMember') }}</p>
      <div class="otp" :class="{ 'is-ro': !editable }" data-testid="ops-tiers">
        <div v-for="r in rows" :key="r" class="otp-row" :data-r="r">
          <div class="otp-l">
            <KTag small :tone="tone(r)">{{ t(RISK_KEY[r]) }}</KTag>
            <small>{{ sub(r) }}</small>
          </div>
          <div class="otp-seg" role="radiogroup" :aria-label="t(RISK_KEY[r])" :data-testid="`ops-tier-${r}`">
            <button
              v-for="m in CHOICES[r]" :key="m" type="button" role="radio" class="otp-opt" :class="{ 'is-on': draft[r] === m, 'is-off': m === 'off' }" :data-m="m"
              :aria-checked="draft[r] === m" :disabled="!editable" @click="pick(r, m)"
            >{{ modeLabel(r, m) }}</button>
          </div>
        </div>
        <p class="otp-foot">{{ t('ops.tier.foot') }}</p>
      </div>
    </div>
    <template #footer>
      <template v-if="!editable"><KButton @click="emit('close')">{{ t('common.close') }}</KButton></template>
      <template v-else>
        <KButton :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</KButton>
        <KButton variant="primary" :disabled="!dirty || busy" data-testid="ops-policy-save" @click="emit('save', draft)">{{ t('common.save') }}</KButton>
      </template>
    </template>
  </KDialog>
</template>

<style scoped>
.opd-note { margin: 0 0 10px; color: var(--k-text-3); font-size: 12px; }
.otp { display: flex; flex-direction: column; gap: 6px; }
.otp-row { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 12px; min-height: 48px; padding: 6px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-bg); }
.otp-l { display: flex; flex-direction: column; align-items: flex-start; gap: 3px; min-width: 0; }
.otp-l small { max-width: 100%; overflow: hidden; color: var(--k-text-3); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
.otp-seg { display: inline-flex; padding: 2px; border: var(--k-bw) solid var(--k-line); border-radius: 9px; background: var(--k-surface); }
.otp-opt { min-height: 28px; padding: 0 11px; border: 0; border-radius: 7px; background: none; color: var(--k-text-2); font-size: 12px; white-space: nowrap; cursor: pointer; }
.otp-opt:hover:not(:disabled):not(.is-on) { color: var(--k-text); }
.otp-opt.is-on { background: var(--k-surface-2); color: var(--k-text); font-weight: 600; }
.otp-opt.is-on.is-off { color: var(--k-bad); }
.is-ro .otp-opt { cursor: default; }
.is-ro .otp-opt:not(.is-on) { opacity: .45; }
.otp-foot { margin: 4px 2px 0; color: var(--k-text-3); font-size: 12px; line-height: 1.6; }
@media (max-width: 680px) { .otp-row { grid-template-columns: 1fr; gap: 6px; } }
</style>
