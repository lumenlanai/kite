<script setup lang="ts">
// 把一台离线的旧电脑合并到新电脑的确认框（MI-W）：选新电脑 → 看预览（会转移什么、哪些重复项保留新电脑的）→ 本人确认。
// 旧电脑必须离线（在线时设备页的按钮不可用并写明原因；这里服务端也会拒）；新电脑在线、离线都行，已停用的不能当目标。
// 确认时带着预览的指纹，操作密码由全站的操作密码层来问；已经合并过按成功处理，预览过期请刷新后重试。
import { computed, onMounted, ref, watch } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import KSelect, { type KOption } from './ui/KSelect.vue'
import { getMergePreview, machineIdentityErrorText, MachineIdentityError, mergeMachine, newIdemKey } from '../api/machineIdentity'
import { isOpPwCancelled } from '../api/opPassword'
import { t, tn } from '../i18n'
import { toast } from '../composables/useToast'
import { useFleetStore } from '../stores/fleet'
import type { MergePreview } from '../wire/machineIdentity'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine }>()
const emit = defineEmits<{ close: []; done: [] }>()
const fleet = useFleetStore()

const nameOf = (m: Machine) => m.displayName || m.hostname || m.id
const fromName = computed(() => nameOf(props.machine))

// 能合并到的新电脑：自己的、不是它自己、没有停用；同名在线的排最前（多半就是重装后的那一台）。
const targets = computed<Machine[]>(() => {
  const list = fleet.machines.filter((m) => m.id !== props.machine.id && m.owned !== false && !m.retired)
  const same = (m: Machine) => Number(!!m.hostname && m.hostname === props.machine.hostname)
  return list.slice().sort((a, b) => same(b) - same(a) || Number(b.online) - Number(a.online))
})
const options = computed<KOption[]>(() => targets.value.map((m) => ({ value: m.id, label: nameOf(m) })))
const into = ref('')
const preview = ref<MergePreview | null>(null)
const phase = ref<'idle' | 'loading' | 'ready' | 'failed'>('idle')
const busy = ref(false)
const error = ref('')
let idemKey = newIdemKey()
let seq = 0

async function load() {
  if (!into.value) return
  const mine = ++seq
  phase.value = 'loading'
  error.value = ''
  preview.value = null
  try {
    const p = await getMergePreview(props.machine.id, into.value)
    if (mine !== seq) return
    preview.value = p
    idemKey = newIdemKey()
    phase.value = 'ready'
  } catch (e) {
    if (mine !== seq) return
    error.value = machineIdentityErrorText(e)
    phase.value = 'failed'
  }
}
// 赋初值会触发下面的 watch，由它取预览；这里不再手动取，免得同一份预览请求两遍。
onMounted(() => {
  into.value = targets.value[0]?.id ?? ''
})
watch(into, () => void load())

const lines = computed<string[]>(() => {
  const p = preview.value
  if (!p || phase.value !== 'ready') return []
  const out: string[] = []
  const c = p.carry
  if (c.sessions > 0) out.push(tn('mi.mg.sessions', c.sessions))
  if (c.grants > 0) out.push(tn('mi.mg.grants', c.grants))
  if (c.delegations > 0) out.push(tn('mi.mg.delegations', c.delegations))
  if (c.commandRules > 0) out.push(tn('mi.mg.rules', c.commandRules))
  if (!out.length) out.push(t('mi.mg.none'))
  return out
})
const notes = computed<string[]>(() => {
  const p = preview.value
  if (!p || phase.value !== 'ready') return []
  const out: string[] = []
  if (p.conflicts.length) out.push(tn('mi.mg.conflicts', p.conflicts.length))
  out.push(t('mi.mg.attach'), t('mi.mg.archives'))
  return out
})
const lead = computed(() => (preview.value && phase.value === 'ready' ? t('mi.mg.lead', { into: preview.value.into.name || into.value }) : ''))

async function confirm() {
  const p = preview.value
  if (!p || busy.value || phase.value !== 'ready') return
  busy.value = true
  error.value = ''
  try {
    const out = await mergeMachine(props.machine.id, into.value, p.previewHash, idemKey)
    toast(out.already ? t('mi.mg.already') : t('mi.mg.done', { into: p.into.name || into.value }))
    emit('done')
  } catch (e) {
    if (isOpPwCancelled(e)) return
    error.value = machineIdentityErrorText(e)
    if (e instanceof MachineIdentityError && (e.code === 'preview_stale' || e.code === 'machine_online' || e.code === 'merge_invalid_into')) phase.value = 'failed'
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ConfirmDialog
    :open="true"
    :title="t('mi.mg.title')"
    :message="t('mi.mg.intro', { from: fromName })"
    :confirm-label="busy ? t('mi.mg.working') : t('mi.mg.confirm')"
    :busy="busy"
    :confirm-disabled="phase !== 'ready'"
    @confirm="confirm"
    @cancel="emit('close')"
  >
    <div class="mi-body" data-testid="mi-merge">
      <p v-if="!options.length" class="mi-faint" data-testid="mi-merge-none">{{ t('mi.mg.pickNone') }}</p>
      <template v-else>
        <label class="mi-pick">
          <span class="mi-lead">{{ t('mi.mg.pick') }}</span>
          <KSelect v-model="into" :options="options" :label="t('mi.mg.pick')" testid="mi-merge-into" />
        </label>
        <p class="mi-faint">{{ t('mi.mg.pickHint') }}</p>
      </template>
      <p v-if="phase === 'loading'" class="mi-faint" data-testid="mi-merge-loading">{{ t('mi.loading') }}</p>
      <p v-if="lead" class="mi-lead">{{ lead }}</p>
      <ul v-if="lines.length" class="mi-lines" data-testid="mi-lines"><li v-for="(line, i) in lines" :key="i">{{ line }}</li></ul>
      <p v-for="(n, i) in notes" :key="`n${i}`" class="mi-faint" data-testid="mi-note">{{ n }}</p>
      <p v-if="error" class="mi-err" role="alert" data-testid="mi-error">{{ error }}</p>
      <p v-if="phase === 'ready'" class="mi-faint" data-testid="mi-pw">{{ t('mi.pw') }}</p>
      <button v-if="phase === 'failed'" type="button" class="mi-link" data-testid="mi-reload" @click="load">{{ t('mi.refresh') }}</button>
    </div>
  </ConfirmDialog>
</template>

<style scoped>
.mi-body { display: flex; flex-direction: column; gap: 8px; margin: 0 0 12px; min-width: 0; }
.mi-pick { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.mi-lines { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 6px; }
.mi-lines li { position: relative; padding-left: 16px; font-size: 13px; color: var(--ink-2); line-height: 1.6; overflow-wrap: anywhere; }
.mi-lines li::before { content: ''; position: absolute; left: 2px; top: 8px; width: 5px; height: 5px; border-radius: 50%; background: var(--ink-faint); }
.mi-lead { margin: 0; font-size: 12.5px; color: var(--ink-faint); }
.mi-err { margin: 0; padding: 7px 10px; border-radius: 8px; background: var(--verm-wash); color: var(--verm-ink); font-size: 12.5px; line-height: 1.55; overflow-wrap: anywhere; }
.mi-faint { margin: 0; font-size: 12px; color: var(--ink-faint); line-height: 1.55; }
.mi-link { align-self: flex-start; font: inherit; font-size: 12.5px; color: var(--azure-strong); background: none; border: 0; padding: 0; cursor: pointer; text-decoration: underline; }
</style>
