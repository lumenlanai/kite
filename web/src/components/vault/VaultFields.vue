<script setup lang="ts">
// 录入一份密钥：连接账号、保险箱的新增与更换、登记应用都用这一份，字段、校验和出错的样子只写在这里。
// 有哪些字段由插件清单给。值只留在本组件里：存好了、离开时清掉；没保存成（对方不认、连不上）都留着，好改一处或直接再点一次。不进本地存储、不进日志。
import { computed, ref, watch } from 'vue'
import KDate from '../ui/KDate.vue'
import { toastError } from '../../composables/useToast'
import { t } from '../../i18n'
import { lt } from '../../util/opsFormat'
import { localDay } from '../../util/datetime'
import type { OpsCredField } from '../../wire/events'

const props = withDefaults(defineProps<{
  fields: OpsCredField[]
  /** 建议的名称；不给就不出「名称」这一格（更换、登记应用）。 */
  suggested?: string
  /** 出不出「到期日」（默认出）。 */
  dated?: boolean
  disabled?: boolean
  /** 打开就把光标放到第一格。 */
  focus?: boolean
}>(), { suggested: undefined, dated: true })
const emit = defineEmits<{ submit: [] }>()

const root = ref<HTMLElement | null>(null)
const values = ref<Record<string, string>>({})
const name = ref(props.suggested ?? '')
const expiresOn = ref('')
const bad = ref(false)
const tomorrow = localDay(new Date(), 1)
const named = computed(() => props.suggested !== undefined)
watch(() => props.suggested, (now, old) => { if (now !== undefined && name.value === (old ?? '')) name.value = now })
watch(() => props.fields.map((f) => f.key).join(), () => { values.value = {}; bad.value = false })

const ready = computed(() => (!named.value || !!name.value.trim()) && props.fields.every((f) => !!values.value[f.key]?.trim()))
/** 密钥那几格里已经填了东西。 */
const touched = computed(() => Object.values(values.value).some(Boolean))
const value = () => ({ name: name.value.trim(), fields: { ...values.value }, expiresOn: expiresOn.value || undefined })
function clear() { values.value = {}; bad.value = false }
/** 对方不认：标红，已填的留着，原因走浮层，版面不动。 */
function reject(message: string) {
  bad.value = true
  toastError(message)
  root.value?.querySelector<HTMLInputElement>('input[type=password]')?.focus()
}
defineExpose({ ready, touched, value, clear, reject })
</script>

<template>
  <div ref="root" class="vf" data-testid="vault-fields">
    <label v-for="(f, i) in fields" :key="f.key" class="vf-f"><span>{{ lt(f.label) }}</span>
      <input v-model="values[f.key]" class="vf-in" :type="f.secret ? 'password' : 'text'" autocomplete="off" spellcheck="false" :disabled="disabled" :aria-invalid="bad || undefined" :autofocus="focus && i === 0" :data-testid="`vault-field-${f.key}`" @input="bad = false" @keydown.enter.prevent="ready && emit('submit')" />
    </label>
    <label v-if="named" class="vf-f vf-name"><span>{{ t('vault.new.name') }}</span>
      <input v-model="name" class="vf-in" maxlength="60" autocomplete="off" :disabled="disabled" data-testid="vault-name" @keydown.enter.prevent="ready && emit('submit')" /><small>{{ t('vault.new.nameHint') }}</small>
    </label>
    <div v-if="dated" class="vf-f"><span>{{ t('plugins.connect.expiresOn') }}</span>
      <KDate v-model="expiresOn" class="vf-date" :min="tomorrow" :label="t('plugins.connect.expiresOn')" testid="vault-expires" /><small>{{ t('plugins.connect.expiresHint') }}</small>
    </div>
  </div>
</template>

<style scoped>
/* 宽的地方两格并排（名称另起一行，总和到期日一对），窄了一格一行；弹框里没有宽度容器，始终一格一行。 */
.vf { display: grid; grid-template-columns: minmax(0, 1fr); align-items: start; gap: 12px 20px; }
@container (min-width: 620px) { .vf { grid-template-columns: repeat(2, minmax(0, 1fr)); } .vf-name { grid-column-start: 1; } }
.vf-f { display: grid; gap: 6px; min-width: 0; font-size: 12.5px; color: var(--ink-2); }
.vf-f > span:first-child { font-weight: 600; }
.vf-f small { font-size: 12px; line-height: 1.6; }
.vf-in { box-sizing: border-box; width: 100%; height: 38px; padding: 0 12px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; font-size: 13.5px; outline: none; }
.vf-in:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.vf-in[aria-invalid='true'] { border-color: var(--vermilion); }
.vf-date { --kdate-bg: var(--paper); }
</style>
