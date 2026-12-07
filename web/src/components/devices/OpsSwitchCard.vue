<script setup lang="ts">
// 决策卡：运营开关的改动，等你本人确认（「确认 / 取消」）；确认之后才生效。
// 开关的名字取显示名（一键使用（平台模型）），不显示内部键。
import { computed } from 'vue'
import { t } from '../../i18n'
import type { OpsSwitchAsk } from '../../wire/events'

const props = defineProps<{ ask: OpsSwitchAsk; busy?: boolean }>()
const emit = defineEmits<{ answer: [choice: 'approve' | 'reject'] }>()
const body = computed(() => t(props.ask.value ? 'decision.opsSwitch.body.on' : 'decision.opsSwitch.body.off', { name: t('adminOps.switch.containerPlatform') }))
</script>

<template>
  <article class="osc-card" data-testid="ops-switch-card">
    <h4 class="osc-h">{{ t('decision.opsSwitch.title') }}</h4>
    <p class="osc-body" data-testid="ops-switch-card-body">{{ body }}</p>
    <div class="osc-acts">
      <button type="button" class="wb-btn primary" :disabled="busy" data-testid="ops-switch-approve" @click="emit('answer', 'approve')">{{ t('decision.opsSwitch.approve') }}</button>
      <button type="button" class="wb-btn" :disabled="busy" data-testid="ops-switch-reject" @click="emit('answer', 'reject')">{{ t('decision.opsSwitch.reject') }}</button>
    </div>
  </article>
</template>

<style scoped>
.osc-card { display: flex; flex-direction: column; gap: 10px; min-width: 0; padding: 14px 16px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.osc-h { margin: 0; font-size: 14px; font-weight: 600; overflow-wrap: anywhere; }
.osc-body { margin: 0; font-size: 13px; line-height: 1.6; color: var(--ink); overflow-wrap: anywhere; }
.osc-acts { display: flex; flex-wrap: wrap; gap: 8px; }
.osc-acts .wb-btn { min-height: 40px; justify-content: center; }
</style>
