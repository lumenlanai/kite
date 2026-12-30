<script setup lang="ts">
// 移除一台离线电脑的确认框（MI-W）：先向服务端要一份预览（对话、授权、凭据、委派各多少条），
// 列清楚再让本人确认；确认时带着预览的指纹，操作密码由全站的操作密码层来问。
// 重复删除（别处已经移除）按「已移除」处理；预览在这之间变了，请刷新后再确认。
// 在线电脑的移除不走这里（保留原来的入口与说法）。
import { computed, onMounted, ref } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import { getRemovalPreview, machineIdentityErrorText, MachineIdentityError, newIdemKey, removeOfflineMachine } from '../api/machineIdentity'
import { isOpPwCancelled } from '../api/opPassword'
import { t, tn } from '../i18n'
import { toast } from '../composables/useToast'
import type { RemovalPreview } from '../wire/machineIdentity'

const props = defineProps<{ machineId: string; name: string; note?: string }>()
const emit = defineEmits<{ close: []; done: [] }>()

const preview = ref<RemovalPreview | null>(null)
const phase = ref<'loading' | 'ready' | 'failed'>('loading')
const busy = ref(false)
const error = ref('')
// 同一份预览上的重复提交共用一把幂等键，换了预览（刷新）才换。
let idemKey = newIdemKey()
let seq = 0

async function load() {
  const mine = ++seq
  phase.value = 'loading'
  error.value = ''
  try {
    const p = await getRemovalPreview(props.machineId)
    if (mine !== seq) return
    preview.value = p
    idemKey = newIdemKey()
    phase.value = 'ready'
  } catch (e) {
    if (mine !== seq) return
    // 已经不在了：当作已移除，刷新一下就收口。
    if (e instanceof MachineIdentityError && e.code === 'target_not_found') {
      toast(t('mi.rm.gone'))
      emit('done')
      return
    }
    error.value = machineIdentityErrorText(e)
    phase.value = 'failed'
  }
}
onMounted(load)

const lines = computed<string[]>(() => {
  const p = preview.value
  if (!p || phase.value !== 'ready') return []
  const out: string[] = []
  if (p.sessions > 0) out.push(tn('mi.rm.sessions', p.sessions))
  if (p.grants > 0) out.push(tn('mi.rm.grants', p.grants))
  if (p.credentials.affected > 0) out.push(tn('mi.rm.credentials', p.credentials.affected))
  if (p.delegations > 0) out.push(tn('mi.rm.delegations', p.delegations))
  if (!out.length) out.push(t('mi.rm.none'))
  const attach = p.attachGrants ?? 0
  if (attach > 0) out.push(tn('mi.rm.attach', attach))
  if (p.credentials.willExhaust > 0) out.push(tn('mi.rm.exhaust', p.credentials.willExhaust))
  out.push(t('mi.rm.archives'))
  if (props.note) out.push(props.note)
  return out
})
const intro = computed(() => (phase.value === 'ready' ? t('mi.rm.intro', { name: props.name }) : phase.value === 'loading' ? t('mi.loading') : ''))
const lead = computed(() => (phase.value === 'ready' && lines.value.length ? t('mi.rm.lead') : ''))

async function confirm() {
  const p = preview.value
  if (!p || busy.value || phase.value !== 'ready') return
  busy.value = true
  error.value = ''
  try {
    const out = await removeOfflineMachine(props.machineId, p.previewHash, idemKey)
    toast(out.already ? t('mi.rm.gone') : t('mi.rm.done', { name: props.name }))
    emit('done')
  } catch (e) {
    if (isOpPwCancelled(e)) return
    error.value = machineIdentityErrorText(e)
    // 预览过期：不让用同一份指纹再点一次，先刷新。
    if (e instanceof MachineIdentityError && (e.code === 'preview_stale' || e.code === 'machine_online')) phase.value = 'failed'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ConfirmDialog
    :open="true"
    danger
    :title="t('mi.rm.title')"
    :message="intro"
    :confirm-label="busy ? t('mi.rm.working') : t('mi.rm.confirm')"
    :busy="busy"
    :confirm-disabled="phase !== 'ready'"
    @confirm="confirm"
    @cancel="emit('close')"
  >
    <div class="mi-body" data-testid="mi-remove">
      <p v-if="lead" class="mi-lead">{{ lead }}</p>
      <ul v-if="lines.length" class="mi-lines" data-testid="mi-lines"><li v-for="(line, i) in lines" :key="i">{{ line }}</li></ul>
      <p v-if="error" class="mi-err" role="alert" data-testid="mi-error">{{ error }}</p>
      <p v-if="phase === 'ready'" class="mi-faint" data-testid="mi-pw">{{ t('mi.pw') }}</p>
      <button v-if="phase === 'failed'" type="button" class="mi-link" data-testid="mi-reload" @click="load">{{ error && preview ? t('mi.refresh') : t('mi.retry') }}</button>
    </div>
  </ConfirmDialog>
</template>

<style scoped>
.mi-body { display: flex; flex-direction: column; gap: 8px; margin: 0 0 12px; min-width: 0; }
.mi-lines { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 6px; }
.mi-lines li { position: relative; padding-left: 16px; font-size: 13px; color: var(--ink-2); line-height: 1.6; overflow-wrap: anywhere; }
.mi-lines li::before { content: ''; position: absolute; left: 2px; top: 8px; width: 5px; height: 5px; border-radius: 50%; background: var(--ink-faint); }
.mi-lead { margin: 0; font-size: 12.5px; color: var(--ink-faint); }
.mi-err { margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--verm-wash); color: var(--verm-ink); font-size: 12.5px; line-height: 1.55; overflow-wrap: anywhere; }
.mi-faint { margin: 0; font-size: 12px; color: var(--ink-faint); }
.mi-link { align-self: flex-start; font: inherit; font-size: 12.5px; color: var(--azure-strong); background: none; border: 0; padding: 0; cursor: pointer; text-decoration: underline; }
</style>
