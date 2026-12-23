<script setup lang="ts">
// 新对话选中 DeepSeek 时的就绪面板：缺的那一项一行——缺什么、去哪补，并给按钮。
// 全部就绪什么都不画；查不到的只压成一行提示（仍可开始）；检查中一行。每行单行显示，不挤占主区域。
// 等过检查的，结果是就绪时那一行留空不收掉，下面的输入框不会跳。
import { computed, ref, watch } from 'vue'
import { locale, t, interpolate } from '../../i18n'
import { dsrFailureView, type DsrAction } from '../../util/dsrFailure'
import type { AgentReadiness } from '../../wire/events'
import { imageSupportOf, readinessView, type ReadinessGap } from '../../util/agentReadiness'

const props = defineProps<{
  readiness: AgentReadiness | null
  checking: boolean
  /** 检查迟迟没回来，已经可以先发送。 */
  slow?: boolean
  /** 当前选中的模型（空 = 默认模型）；用于「看不了图」的提示。 */
  model?: string
  /** 输入里带了图片：此时「看不了图」是硬问题，否则只在可能看不了时淡淡提一句。 */
  hasImages?: boolean
}>()
const emit = defineEmits<{ action: [action: DsrAction, gap: ReadinessGap | null] }>()

const waiting = computed(() => props.checking && !props.readiness)
const waited = ref(false)
watch(waiting, (now) => { if (now) waited.value = true }, { immediate: true })
const view = computed(() => readinessView(props.readiness))
const failed = computed(() => view.value.gaps.filter((g) => g.state === 'failed'))
// 一份结果都没拿到（检查请求没成）按「查不到」处理：可以开始，只是提示。
const unknownOnly = computed(() => view.value.state === 'unknown' || (view.value.state === 'none' && !props.checking))

function lineOf(g: ReadinessGap): string {
  const base = dsrFailureView(g.code, locale.value).reason
  const d = g.detail
  if (g.code === 'quota_exhausted' && d?.amount) {
    const sym = d.currency === 'CNY' ? '¥' : d.currency ? `${d.currency} ` : ''
    return `${base} · ${interpolate(t('dsrUI.ready.balance'), { currency: sym, amount: d.amount })}`
  }
  return base
}
function actionOf(g: ReadinessGap): DsrAction | null {
  return dsrFailureView(g.code, locale.value).action
}
function labelOf(g: ReadinessGap): string {
  const a = actionOf(g)
  if (!a) return ''
  if (a === 'install_runtime' && g.code === 'runtime_unsupported') return t('dsrUI.act.update_runtime')
  if (a === 'fill_key' && g.code === 'key_presence_required') return t('dsrUI.act.confirm_key')
  if (a === 'manage_keytail') return t('dsrUI.act.manage_keytail')
  if (a === 'assign_key') return t('team.ready.assign')
  return t(`dsrUI.act.${a}` as never)
}

const image = computed(() => imageSupportOf(props.readiness?.catalog, props.model))
const imageNote = computed(() => (image.value === 'no' && props.hasImages ? t('dsrUI.ready.imageNo') : image.value !== 'yes' && props.hasImages ? t('dsrUI.ready.imageMaybe') : ''))
</script>

<template>
  <div v-if="waiting" class="rdp" data-testid="nwc-readiness" :data-state="slow ? 'slow' : 'checking'">
    <p class="rdp-row" role="status" data-testid="nwc-readiness-checking"><span class="rdp-text">{{ t(slow ? 'dsrUI.ready.slow' : 'dsrUI.ready.checking') }}</span></p>
  </div>
  <div v-else-if="failed.length || unknownOnly || imageNote" class="rdp" data-testid="nwc-readiness" :data-state="view.state">
    <p v-for="g in failed" :key="g.id" class="rdp-row" role="status" :data-item="g.id" data-testid="nwc-readiness-gap">
      <span class="rdp-text">{{ lineOf(g) }}</span>
      <button v-if="actionOf(g)" type="button" class="rdp-btn" data-testid="nwc-readiness-action" @click="emit('action', actionOf(g)!, g)">{{ labelOf(g) }}</button>
    </p>
    <p v-if="!failed.length && unknownOnly" class="rdp-row" role="status" data-testid="nwc-readiness-unknown">
      <span class="rdp-text">{{ t('dsrUI.ready.unknown') }}</span>
      <button type="button" class="rdp-btn" data-testid="nwc-readiness-recheck" @click="emit('action', 'recheck', null)">{{ t('dsrUI.act.recheck') }}</button>
    </p>
    <p v-if="imageNote" class="rdp-row rdp-soft" role="status" data-testid="nwc-readiness-image"><span class="rdp-text">{{ imageNote }}</span></p>
  </div>
  <div v-else-if="waited" class="rdp" data-testid="nwc-readiness" :data-state="view.state" aria-hidden="true"><p class="rdp-row"></p></div>
</template>

<style scoped>
.rdp { display: flex; flex-direction: column; gap: 4px; margin: 6px 2px 0; font-size: 13px; }
/* 有没有按钮都一样高（按钮上下内边距加边框共 8px），换内容时下面的输入框不动。 */
.rdp-row { display: flex; align-items: center; gap: 10px; min-width: 0; min-height: calc(1lh + 8px); margin: 0; color: var(--ink-2); }
.rdp-text { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 窄屏：原因写不下时换行，不再被省略号截掉；按钮留在行尾。 */
@media (max-width: 480px) {
  .rdp-row { align-items: flex-start; }
  .rdp-text { overflow: visible; text-overflow: clip; white-space: normal; }
}
.rdp-soft { color: var(--ink-faint); }
.rdp-btn { flex: none; padding: 3px 10px; border: 1px solid var(--azure-ink); border-radius: 8px; background: var(--paper-2); color: var(--azure-ink); font: inherit; font-weight: 600; cursor: pointer; }
.rdp-btn:hover { background: var(--azure-wash); }
</style>
