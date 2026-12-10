<script setup lang="ts">
// 运维页单家视图的「权限」：连好之后改「允许智能体做什么」。与添加服务弹框第二步是同一个选择组件；
// 团队成员看团队服务只看不改（由管理员定）。改动立即生效，已经在「等你决定」里的操作不受影响；保存结果走浮层，弹框尺寸不变。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { opsApi, opsErrorText } from '../../api/ops'
import { lt } from '../../util/opsFormat'
import type { OpsConnection, OpsPolicy, OpsToolView } from '../../wire/events'
import { OPS_DEFAULT_POLICY } from './opsEntry'
import OpsTierPicker from './OpsTierPicker.vue'

const props = defineProps<{ serviceId: string; name: string; tools: OpsToolView[]; policy?: OpsPolicy; editable: boolean }>()
const emit = defineEmits<{ close: []; saved: [conn: OpsConnection] }>()

const saved = props.policy ?? OPS_DEFAULT_POLICY()
const policy = ref<OpsPolicy>({ ...saved })
const busy = ref(false)
const dirty = () => JSON.stringify(policy.value) !== JSON.stringify(saved)
async function save() {
  if (busy.value || !dirty()) return
  busy.value = true
  try {
    const conn = await opsApi.setPolicy(props.serviceId, policy.value)
    toast(t('ops.policy.saved', { name: props.name }))
    // 服务端把某一档夹回「需确认」时附了说明：再用一条浮层告诉用户，不占页面位置。
    if (conn.policyAdjustment) toast(lt(conn.policyAdjustment.message))
    emit('saved', conn)
    emit('close')
  } catch (e) {
    toastError(opsErrorText(e))
    busy.value = false
  }
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && !busy.value) emit('close')
}
onMounted(() => window.addEventListener('keydown', onKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <div class="opd-mask" data-testid="ops-policy-dialog" @click.self="!busy && emit('close')">
      <div class="opd" role="dialog" aria-modal="true" :aria-label="t('ops.policy.title', { name })">
        <header class="opd-h">
          <div class="opd-t">
            <h2>{{ t('ops.policy.title', { name }) }}</h2>
            <span>{{ editable ? t('ops.policy.note') : t('ops.policy.noteMember') }}</span>
          </div>
          <button type="button" class="opd-x" :aria-label="t('common.close')" :disabled="busy" @click="emit('close')">×</button>
        </header>
        <div class="opd-body"><OpsTierPicker v-model="policy" :tools="tools" :readonly="!editable" /></div>
        <footer class="opd-f">
          <template v-if="!editable"><button type="button" class="opd-btn" @click="emit('close')">{{ t('common.close') }}</button></template>
          <template v-else>
            <button type="button" class="opd-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
            <button type="button" class="opd-btn pri" :disabled="!dirty() || busy" data-testid="ops-policy-save" @click="save">{{ t('common.save') }}</button>
          </template>
        </footer>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.opd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: grid; place-items: center; padding: 20px 16px; background: rgba(var(--mask-rgb), .4); }
.opd { width: min(640px, 100%); max-height: calc(100dvh - 40px); display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); color: var(--ink); box-shadow: 0 18px 40px -22px rgba(0, 0, 0, .45); }
.opd-h { display: flex; align-items: flex-start; gap: 8px; padding: 16px 20px 12px; border-bottom: 1px solid var(--line); }
.opd-t { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 3px; }
.opd-t h2 { margin: 0; font-size: 17px; }
.opd-t span { font-size: 12.5px; color: var(--ink-faint); }
.opd-x { width: 30px; height: 30px; border: 0; border-radius: 8px; background: none; color: var(--ink-2); font-size: 18px; cursor: pointer; }
.opd-x:hover { background: var(--paper-3); }
.opd-body { flex: 1; min-height: 0; overflow-y: auto; padding: 14px 20px; }
.opd-f { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 20px 16px; border-top: 1px solid var(--line); }
.opd-btn { font: inherit; font-size: 13px; min-height: 32px; padding: 4px 14px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink); cursor: pointer; }
.opd-btn.pri { background: var(--btn-primary-bg); color: var(--btn-primary-ink); border-color: var(--btn-primary-line); }
.opd-btn:disabled { opacity: .5; cursor: default; }
@media (max-width: 680px) { .opd-mask { padding: 0; place-items: end stretch; } .opd { border-radius: 14px 14px 0 0; max-height: 92dvh; } }
</style>
