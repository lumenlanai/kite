<script setup lang="ts">
// 行动页头两个气泡（审批方式、同时几路）底部的同一行：显示新开的行动默认是什么，一键把这条行动此刻的
// 「审批方式 + 同时几路」存成默认（插单：不用每开一条行动都调一遍）。默认只影响之后新开的行动，在跑的不变。
// 这条行动的两项取值：父组件知道哪项就传哪项，没传的这里自己读（同一份服务端状态）。
import { computed, onMounted, ref } from 'vue'
import { actionDefaultsErrorText, getActionDefaults, setActionDefaults, type ActionApprovalMode, type ActionDefaultsView } from '../../api/actionDefaults'
import { getActionGrant } from '../../api/actionGrant'
import { getActionConcurrency } from '../../api/actionConcurrency'
import { TaskApiError } from '../../api/tasks'
import { actionGrantMessages } from '../../i18n/actionGrant'
import { locale } from '../../i18n'

const props = defineProps<{ taskId: string; mode?: ActionApprovalMode; max?: number }>()

const words = computed(() => actionGrantMessages[locale.value])
const defaults = ref<ActionDefaultsView | null>(null)
const mode = ref<ActionApprovalMode | undefined>(props.mode)
const max = ref<number | undefined>(props.max)
const busy = ref(false)
const error = ref('')

onMounted(async () => {
  try {
    const [d, grant, cc] = await Promise.all([
      getActionDefaults(),
      props.mode ? Promise.resolve(undefined) : getActionGrant(props.taskId),
      props.max ? Promise.resolve(undefined) : getActionConcurrency(props.taskId),
    ])
    defaults.value = d
    if (!props.mode) mode.value = grant ? 'auto' : 'ask'
    if (!props.max && cc) max.value = cc.maxConcurrent
  } catch {
    /* 读不到就不显示这一行，不挡住气泡里的主操作 */
  }
})

const modeWord = (m: ActionApprovalMode) => (m === 'auto' ? words.value.dfModeAuto : words.value.dfModeAsk)
const nowText = computed(() =>
  defaults.value ? words.value.dfNow.replace('{mode}', modeWord(defaults.value.approvalMode)).replace('{n}', String(defaults.value.maxConcurrent)) : '',
)
const ready = computed(() => !!defaults.value && !!mode.value && !!max.value)
const same = computed(() => ready.value && defaults.value!.approvalMode === mode.value && defaults.value!.maxConcurrent === max.value)

async function save() {
  if (busy.value || !ready.value || same.value) return
  busy.value = true
  error.value = ''
  try {
    defaults.value = await setActionDefaults({ expectedRevision: defaults.value!.revision, approvalMode: mode.value, maxConcurrent: max.value })
  } catch (e) {
    error.value = actionDefaultsErrorText(e)
    if (e instanceof TaskApiError && e.code === 'defaults_conflict') defaults.value = await getActionDefaults().catch(() => defaults.value)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div v-if="ready" class="ads" data-testid="action-defaults">
    <p class="ads-now" data-testid="action-defaults-now">{{ nowText }}</p>
    <p v-if="!same && mode === 'auto'" class="ads-note">{{ words.dfAutoNote }}</p>
    <p v-if="error" class="ads-err" role="alert" data-testid="action-defaults-error">{{ error }}</p>
    <div class="ads-r">
      <span v-if="same" class="ads-done" data-testid="action-defaults-same">{{ words.dfIsDefault }}</span>
      <button v-else type="button" class="ads-link" :disabled="busy" data-testid="action-defaults-save" @click="save">
        {{ busy ? words.dfSaving : words.dfSave }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.ads { margin-top: 8px; padding-top: 8px; border-top: 1px solid var(--line-2, var(--line)); }
.ads p { margin: 0 0 6px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.ads-now { color: var(--ink-faint); font-size: 12px; }
.ads-note { color: var(--ink-2); font-size: 12px; }
.ads-err { color: var(--danger, #d24); }
.ads-r { display: flex; justify-content: flex-end; }
.ads-done { font-size: 12px; color: var(--ink-faint); padding: 2px 0; }
.ads-link { font: inherit; font-size: 12px; color: var(--azure); background: none; border: 0; padding: 2px 0; cursor: pointer; }
.ads-link:hover:not(:disabled) { text-decoration: underline; }
.ads-link:disabled { cursor: progress; opacity: 0.7; }
.ads-link:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 6px; }
</style>
