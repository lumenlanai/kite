<script setup lang="ts">
// 机器行上的一行重启进度：正在重启… → 已重新连上；2 分钟还没回来就改成去这台电脑上看。
import { computed, ref } from 'vue'
import { useMachineRestartStore } from '../stores/machineRestart'
import { listTime } from '../views/actionCenter/timeText'
import { t } from '../i18n'

const props = defineProps<{ machineId: string }>()
const emit = defineEmits<{ how: [] }>()
const store = useMachineRestartStore()
const run = computed(() => store.runs[props.machineId])
const cancelling = ref(false)
const cancelError = ref('')

const backText = computed(() => {
  const r = run.value
  if (!r || r.phase !== 'back') return ''
  const v = r.backVersion ? r.backVersion.replace(/^v/, '').replace(/[-+].*$/, '') : ''
  const time = listTime(r.backStartedAt)
  if (v && time) return t('restart.line.backDetail', { v, time })
  return t('restart.line.back')
})

// 被拒绝的原因按码说用户话；没见过的码不露出来，走通用说法。
const failText = computed(() => {
  switch (run.value?.failCode) {
    case 'restart_busy': return t('restart.line.failedBusy')
    case 'upgrade_busy': return t('restart.line.failedUpgrading')
    case 'preview_stale': return t('restart.line.failedChanged')
    default: return t('restart.line.failed')
  }
})

async function cancelDrain() {
  cancelling.value = true
  cancelError.value = ''
  try {
    await store.cancelDrain(props.machineId)
  } catch (e) {
    cancelError.value = (e as Error).message
  } finally {
    cancelling.value = false
  }
}
</script>

<template>
  <p v-if="run" class="rl" :data-phase="run.phase" role="status" data-testid="restart-line">
    <template v-if="run.phase === 'restarting'"><i class="rl-spin" aria-hidden="true"></i>{{ t('restart.line.restarting') }}</template>
    <template v-else-if="run.phase === 'draining'">
      <i class="rl-spin" aria-hidden="true"></i>{{ t('restart.line.draining') }}
      <button type="button" class="rl-link" :disabled="cancelling" data-testid="restart-line-cancel" @click="cancelDrain">{{ t('restart.line.cancelDrain') }}</button>
    </template>
    <template v-else-if="run.phase === 'back'">
      <span data-testid="restart-line-back">{{ backText }}</span>
      <button type="button" class="rl-link" data-testid="restart-line-dismiss" @click="store.dismiss(machineId)">{{ t('restart.line.dismiss') }}</button>
    </template>
    <template v-else-if="run.phase === 'timeout'">
      {{ t('restart.line.timeout') }}<button type="button" class="rl-link" data-testid="restart-line-how" @click="emit('how')">{{ t('restart.line.how') }}</button>
    </template>
    <template v-else-if="run.phase === 'failed'">
      {{ failText }}<button type="button" class="rl-link" data-testid="restart-line-dismiss" @click="store.dismiss(machineId)">{{ t('restart.line.dismiss') }}</button>
    </template>
    <template v-else>
      {{ t('restart.line.unconfirmed') }}<button type="button" class="rl-link" data-testid="restart-line-dismiss" @click="store.dismiss(machineId)">{{ t('restart.line.dismiss') }}</button>
    </template>
    <span v-if="cancelError" class="rl-err" role="alert" data-testid="restart-line-error">{{ cancelError }}</span>
  </p>
</template>

<style scoped>
.rl { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 8px; margin: 0; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); overflow-wrap: anywhere; }
.rl[data-phase='back'] { color: var(--teal); }
.rl[data-phase='timeout'], .rl[data-phase='failed'], .rl[data-phase='unconfirmed'] { color: var(--gold); }
.rl-spin { flex: none; width: 10px; height: 10px; box-sizing: border-box; border: 1.5px solid var(--line); border-top-color: var(--azure); border-radius: 50%; animation: rl-turn .9s linear infinite; }
.rl-link { padding: 0; font: inherit; color: var(--azure); background: none; border: 0; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
.rl-link:disabled { opacity: .58; cursor: default; }
.rl-err { color: var(--vermilion); }
@keyframes rl-turn { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .rl-spin { animation: none; } }
</style>
