<script setup lang="ts">
import { computed } from 'vue'
import { t } from '../i18n'
import { agentText } from '../util/agentAuthText'
import { useFleetStore } from '../stores/fleet'
import KSelect from './ui/KSelect.vue'
const props = defineProps<{ requested: readonly string[] }>()
const scopes = defineModel<string[]>('scopes', { required: true })
const machines = defineModel<string[]>('machines', { required: true })
const days = defineModel<number>('days', { required: true })
const limited = defineModel<boolean>('limited', { required: true })
const fleet = useFleetStore()
// KSelect 的值是字符串：布尔、天数在这里转换，模型类型不变。
const limitedValue = computed({ get: () => String(limited.value), set: (v: string) => (limited.value = v === 'true') })
const daysValue = computed({ get: () => String(days.value), set: (v: string) => (days.value = Number(v)) })
const limitedOptions = computed(() => [
  { value: 'false', label: t('agentAuth.all') },
  { value: 'true', label: t('agentAuth.choose') },
])
const daysOptions = computed(() => [7, 30, 90].map((n) => ({ value: String(n), label: t('agentAuth.days', { n }) })))
const showMachines = computed(() => scopes.value.includes('remote.exec') || scopes.value.includes('sessions.write'))
</script>
<template>
  <fieldset><legend>{{ t('agentAuth.permissions') }}</legend>
    <label v-for="scope in props.requested" :key="scope" class="grant-option"><input v-model="scopes" type="checkbox" :value="scope"><span>{{ agentText(`scope.${scope}`) }}<small v-if="agentText(`note.${scope}`)">{{ agentText(`note.${scope}`) }}</small></span></label>
  </fieldset>
  <fieldset v-if="showMachines"><legend>{{ t('agentAuth.machines') }}</legend>
    <KSelect v-model="limitedValue" :options="limitedOptions" :label="t('agentAuth.machines')" testid="grant-limited" />
    <template v-if="limited"><label v-for="machine in fleet.machines" :key="machine.id" class="grant-option"><input v-model="machines" type="checkbox" :value="machine.id">{{ machine.displayName || machine.hostname || machine.id }} · {{ machine.online ? t('topbar.online', { n: 1 }) : t('common.dash') }}</label></template>
  </fieldset>
  <label>{{ t('agentAuth.expiry') }} <KSelect v-model="daysValue" :options="daysOptions" :label="t('agentAuth.expiry')" testid="grant-days" /></label>
</template>
<style scoped>
fieldset{border:0;padding:0;margin:20px 0}legend{font-weight:600;margin-bottom:10px}.grant-option{display:flex;gap:10px;align-items:flex-start;margin:12px 0}.grant-option input{margin-top:4px}small{display:block;opacity:.7;margin-top:5px}
</style>
