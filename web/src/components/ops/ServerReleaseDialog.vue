<script setup lang="ts">
// 释放云服务器前的清单：先列「会一起删掉 / 会留下并继续计费 / 会留下不计费」，再确认。
// 清单来自云厂商的只读接口；确认时带上这份清单的哈希，清单在你看过之后变了就让你重新看，不会按没看过的清单执行。
// 被拒（包年包月、删除保护等）的说明占页脚那一行原位，弹框尺寸不变。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { newKey } from '../../util/idempotencyKey'
import { OpsApiError, opsApi, opsErrorText } from '../../api/ops'
import { lt, opsMoney } from '../../util/opsFormat'
import type { OpsPreviewItem, OpsReleasePreview } from '../../wire/events'
import LoadFailed from '../ui/LoadFailed.vue'

const props = defineProps<{ serverId: string; name: string }>()
const emit = defineEmits<{ close: []; released: [] }>()

const preview = ref<OpsReleasePreview | null>(null)
const failed = ref(false)
const loading = ref(false)
const alsoDisk = ref(false)
const busy = ref(false)
const note = ref('')
// 能不能选系统盘去留：第一份清单里有留下计费的磁盘才出开关；云厂商不接受这项选择（系统盘一定随删）时收起，不再出。
const diskChoice = ref(false)
let choiceRefused = false
let seq = 0

// 清单与预览哈希都由服务端按「系统盘是否同删」算：勾选变了就重新取一份，确认时带的是这一份的哈希。
async function load() {
  const mine = ++seq
  const choice = diskChoice.value ? alsoDisk.value : undefined
  failed.value = false
  loading.value = true
  try {
    const next = await opsApi.releasePreview(props.serverId, choice)
    if (mine !== seq) return
    preview.value = next
    if (choice === undefined && !choiceRefused) diskChoice.value = (next.keepsBilled ?? []).some(isDisk)
  } catch (e) {
    if (mine !== seq) return
    if (choice !== undefined && e instanceof OpsApiError && e.code === 'invalid_arguments') {
      choiceRefused = true
      diskChoice.value = false
      alsoDisk.value = false
      return load()
    }
    failed.value = true
  } finally {
    if (mine === seq) loading.value = false
  }
}
const isDisk = (i: OpsPreviewItem) => i.kind === 'disk'
const deletes = computed(() => preview.value?.deletes ?? [])
const keepsBilled = computed(() => preview.value?.keepsBilled ?? [])
watch(alsoDisk, () => {
  if (diskChoice.value) void load()
})
const keepsFree = computed(() => preview.value?.keepsFree ?? [])
const costText = (i: OpsPreviewItem) => (i.cost ? opsMoney(i.cost, i.costPer) : '')

async function confirm() {
  const p = preview.value
  if (!p || busy.value) return
  busy.value = true
  note.value = ''
  try {
    await opsApi.release(props.serverId, { previewHash: p.previewHash, ...(diskChoice.value ? { deleteDisks: alsoDisk.value } : {}), idempotencyKey: newKey() })
    toast(t('srv.release.toast', { name: props.name }))
    emit('released')
    emit('close')
  } catch (e) {
    busy.value = false
    note.value = opsErrorText(e)
    // 清单变了：重新取一份给你看。
    if (e instanceof OpsApiError && e.code === 'ops_preview_stale') await load()
  }
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && !busy.value) emit('close')
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  void load()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <div class="srd-mask" data-testid="srv-release-dialog" @click.self="!busy && emit('close')">
      <div class="srd" role="dialog" aria-modal="true" :aria-label="t('srv.release.title', { name })">
        <header class="srd-h"><h2>{{ t('srv.release.title', { name }) }}</h2><button type="button" class="srd-x" :aria-label="t('ops.add.close')" :disabled="busy" @click="emit('close')">×</button></header>
        <div class="srd-b">
          <LoadFailed v-if="failed" :message="t('srv.release.loadFailed')" :retry-label="t('ops.retry')" @retry="load" />
          <p v-else-if="!preview" class="srd-lead" role="status">{{ t('ops.loading') }}</p>
          <template v-else>
            <p class="srd-lead">{{ t('srv.release.lead', { provider: lt(preview.provider) }) }}</p>
            <section data-testid="srv-release-deletes">
              <h3 class="del">{{ t('srv.release.deletes') }}</h3>
              <ul><li v-for="i in deletes" :key="`${i.kind}-${i.name}`"><b>{{ i.name }}</b> {{ lt(i.detail) }}<span v-if="lt(i.note)">{{ lt(i.note) }}</span></li></ul>
            </section>
            <section data-testid="srv-release-keeps">
              <h3 class="keep">{{ t('srv.release.keepsBilled') }}</h3>
              <ul v-if="keepsBilled.length"><li v-for="i in keepsBilled" :key="`${i.kind}-${i.name}`"><b>{{ i.name }}</b> {{ lt(i.detail) }} {{ costText(i) }}<span v-if="lt(i.note)">{{ lt(i.note) }}</span></li></ul>
              <p v-else class="srd-none">{{ t('srv.release.none') }}</p>
              <label v-if="diskChoice" class="srd-opt"><input v-model="alsoDisk" type="checkbox" :disabled="busy" data-testid="srv-release-disk"> {{ t('srv.release.alsoDisk') }}</label>
            </section>
            <section v-if="keepsFree.length">
              <h3>{{ t('srv.release.keepsFree') }}</h3>
              <ul><li v-for="i in keepsFree" :key="`${i.kind}-${i.name}`"><b>{{ i.name }}</b> {{ lt(i.detail) }}<span v-if="lt(i.note)">{{ lt(i.note) }}</span></li></ul>
            </section>
            <section class="srd-money">
              <h3>{{ t('srv.release.cost') }}</h3>
              <p>{{ t('srv.release.costBody') }}<template v-if="preview.monthToDate"> {{ t('srv.release.costSoFar', { amount: opsMoney(preview.monthToDate) }) }}</template></p>
            </section>
          </template>
        </div>
        <footer class="srd-f">
          <span class="srd-fn" :class="{ bad: !!note }" role="status">{{ note || t('srv.release.recorded') }}</span>
          <button type="button" class="srd-btn" :disabled="busy" @click="emit('close')">{{ t('common.cancel') }}</button>
          <button type="button" class="srd-btn danger" :disabled="busy || loading || !preview" data-testid="srv-release-confirm" @click="confirm">{{ busy ? t('srv.release.busy') : t('srv.release.go') }}</button>
        </footer>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.srd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: grid; place-items: center; padding: 20px 16px; background: rgba(var(--mask-rgb), .4); }
.srd { width: min(600px, 100%); height: min(560px, calc(100dvh - 40px)); display: flex; flex-direction: column; border: 1px solid var(--line); border-radius: 14px; background: var(--paper-2); color: var(--ink); box-shadow: 0 18px 40px -22px rgba(0, 0, 0, .45); }
.srd-h { display: flex; align-items: center; padding: 16px 20px 12px; border-bottom: 1px solid var(--line); }
.srd-h h2 { flex: 1; margin: 0; font-size: 17px; }
.srd-x { border: 0; background: none; font-size: 22px; cursor: pointer; color: var(--ink-2); width: 28px; height: 28px; border-radius: 8px; }
.srd-b { flex: 1; min-height: 0; overflow-y: auto; padding: 14px 20px; display: flex; flex-direction: column; gap: 14px; }
.srd-lead { margin: 0; font-size: 13px; color: var(--ink-2); }
.srd-none { margin: 0; font-size: 13px; color: var(--ink-faint); }
.srd-b h3 { margin: 0 0 6px; font-size: 13px; color: var(--ink-2); }
.srd-b h3.del { color: var(--verm-ink); }
.srd-b h3.keep { color: var(--gold-ink); }
.srd-b ul { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 6px; }
.srd-b li { font-size: 13px; padding: 8px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); display: flex; flex-wrap: wrap; gap: 4px 8px; }
.srd-b li span { flex-basis: 100%; font-size: 12px; color: var(--ink-faint); }
.srd-opt { display: flex; gap: 6px; align-items: center; font-size: 13px; margin-top: 8px; }
.srd-money p { margin: 0; font-size: 13px; color: var(--ink-2); line-height: 1.6; }
.srd-f { display: flex; align-items: center; justify-content: flex-end; gap: 8px; padding: 12px 20px 16px; border-top: 1px solid var(--line); }
.srd-fn { margin-right: auto; min-width: 0; font-size: 12px; color: var(--ink-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.srd-fn.bad { color: var(--verm-ink); }
.srd-btn { font: inherit; font-size: 13px; min-height: 32px; padding: 4px 14px; border-radius: 8px; border: 1px solid var(--line); background: var(--paper-2); color: var(--ink); cursor: pointer; }
.srd-btn.danger { background: var(--vermilion); border-color: var(--vermilion); color: var(--on-accent); }
.srd-btn:disabled { opacity: .55; cursor: default; }
@media (max-width: 600px) { .srd-mask { padding: 0; place-items: end stretch; } .srd { width: 100%; border-radius: 18px 18px 0 0; height: 92dvh; } }
</style>
