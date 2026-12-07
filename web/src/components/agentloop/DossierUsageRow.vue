<script setup lang="ts">
// 「文件」页签里左栏底部固定的一行：档案用了多少（一行字 + 一条细进度条）。
// 快满 / 满了时右侧出「加大到 X」（点后在按钮上贴一个确认气泡，确认后顶部浮层提示），已到上限换成「已到上限」；
// 版本提供「腾出空间」时同一处再给一个按钮。行高在正常 / 快满 / 满了 / 加大前后都不变，也不往文档流里插任何提示条。
import { computed, ref } from 'vue'
import AnchoredPopover from '../AnchoredPopover.vue'
import { expandDossier } from '../../api/actionDossier'
import { TaskApiError } from '../../api/tasks'
import { toastError, toastSuccess } from '../../composables/useToast'
import { actionErrorText } from '../../util/actionCodenameError'
import { storageSize } from '../../util/storageSize'
import { t } from '../../i18n'
import type { DossierUsage } from '../../wire/events'

const props = defineProps<{ taskId: string; usage: DossierUsage; canFreeUp: boolean }>()
const emit = defineEmits<{ freeUp: []; expanded: [usage: DossierUsage] }>()

const confirming = ref(false)
const busy = ref(false)
const expandBtn = ref<HTMLElement | null>(null)

const roomy = computed(() => props.usage.state === 'ok')
const atMax = computed(() => !roomy.value && !props.usage.nextLimitBytes && props.usage.limitBytes >= props.usage.maxLimitBytes)
const next = computed(() => (props.usage.nextLimitBytes ? storageSize(props.usage.nextLimitBytes) : ''))
const line = computed(() => t('dossierUsage.line', { used: storageSize(props.usage.usedBytes), limit: storageSize(props.usage.limitBytes) }))
const pct = computed(() => (props.usage.limitBytes > 0 ? Math.min(100, Math.round((props.usage.usedBytes / props.usage.limitBytes) * 100)) : 0))
const hint = computed(() => (atMax.value ? t('dossierUsage.max') : props.usage.state === 'full' ? t('dossierUsage.full') : props.usage.state === 'near' ? t('dossierUsage.near') : ''))

async function expand() {
  const want = props.usage.nextLimitBytes
  if (!want || busy.value) return
  busy.value = true
  try {
    const res = await expandDossier(props.taskId, want)
    toastSuccess(t('dossierUsage.expandDone', { limit: storageSize(res.dossier.limitBytes) }))
    emit('expanded', res.dossier)
  } catch (e) {
    // 别处已经加过一次：用服务端回来的现状刷新，不替你再加一次。
    const fresh = e instanceof TaskApiError && e.code === 'dossier_expand_stale' ? (e.extra.dossier as DossierUsage | undefined) : undefined
    if (fresh) emit('expanded', fresh)
    else toastError(actionErrorText(e))
  } finally {
    busy.value = false
    confirming.value = false
  }
}
</script>

<template>
  <div class="dur" :data-state="usage.state" :title="hint || undefined" data-testid="dossier-usage-row">
    <div class="dur-main">
      <p class="dur-line" data-testid="dur-line">{{ line }}</p>
      <div class="dur-bar" role="progressbar" aria-valuemin="0" aria-valuemax="100" :aria-valuenow="pct" :aria-label="line"><i :style="{ width: `${pct}%` }"></i></div>
    </div>
    <div v-if="!roomy" class="dur-acts">
      <button v-if="canFreeUp" type="button" class="dur-btn" data-testid="dur-free" @click="emit('freeUp')">{{ t('dossierUsage.freeUp') }}</button>
      <button v-if="usage.nextLimitBytes" ref="expandBtn" type="button" class="dur-btn" :aria-expanded="confirming" data-testid="dur-expand" @click="confirming = true">{{ t('dossierUsage.expand', { next }) }}</button>
      <span v-else-if="atMax" class="dur-max" data-testid="dur-max">{{ t('dossierUsage.atMax') }}</span>
    </div>
    <AnchoredPopover :open="confirming" :anchor="expandBtn" placement="top-end" :width="260" initial-focus="none" :label="t('dossierUsage.expand', { next })" testid="dossier-expand-confirm" @close="confirming = false">
      <div class="dur-pop">
        <p class="dur-pop-text">{{ t('dossierUsage.expandConfirm', { next }) }}</p>
        <div class="dur-pop-acts">
          <button type="button" class="dur-btn" :disabled="busy" data-testid="dur-cancel" @click="confirming = false">{{ t('actionCodename.cancel') }}</button>
          <button type="button" class="dur-btn dur-go" :disabled="busy" data-testid="dur-confirm" @click="expand">{{ t('dossierUsage.expand', { next }) }}</button>
        </div>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
/* 固定行高：右侧最多叠两个按钮（腾出空间 + 加大），左侧是字和进度条，各状态下这一行都一样高。 */
.dur { box-sizing: border-box; flex: none; display: flex; align-items: center; gap: 8px; height: 60px; padding: 6px 4px 6px 8px; border-top: 1px solid var(--line-2); }
.dur-main { flex: 1 1 auto; min-width: 0; display: flex; flex-direction: column; gap: 6px; }
.dur-line { margin: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; line-height: 1.4; color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.dur-bar { height: 4px; border-radius: 2px; background: var(--paper-3); overflow: hidden; }
.dur-bar i { display: block; height: 100%; border-radius: 2px; background: color-mix(in srgb, var(--ink-faint) 55%, transparent); }
.dur[data-state='near'] .dur-line { color: var(--gold-ink); }
.dur[data-state='near'] .dur-bar i { background: var(--gold); }
.dur[data-state='full'] .dur-line { color: var(--verm-ink); }
.dur[data-state='full'] .dur-bar i { background: var(--vermilion); }
.dur-acts { flex: none; display: flex; flex-direction: column; align-items: stretch; gap: 4px; }
.dur-btn { box-sizing: border-box; height: 22px; padding: 0 9px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; line-height: 1; white-space: nowrap; cursor: pointer; }
.dur-btn:hover:not(:disabled) { border-color: var(--azure); color: var(--azure); }
.dur-btn:disabled { opacity: .5; cursor: progress; }
.dur-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.dur-max { font-size: 12px; color: var(--ink-faint); white-space: nowrap; }
.dur-pop { display: flex; flex-direction: column; gap: 10px; padding: 12px 14px; }
.dur-pop-text { margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.dur-pop-acts { display: flex; justify-content: flex-end; gap: 8px; }
.dur-pop .dur-btn { height: 26px; padding: 0 12px; }
.dur-go { background: var(--btn-primary-bg); border-color: var(--btn-primary-line); color: var(--btn-primary-ink); font-weight: 600; }
.dur-go:hover:not(:disabled) { color: var(--btn-primary-ink); filter: brightness(.95); }
</style>
