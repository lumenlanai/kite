<script setup lang="ts">
// 改账号时区：自动编辑框与设置页共用这一个弹框。保存前先列出哪些自动会跟着重新安排。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import GroupModal from './groups/GroupModal.vue'
import KSelect from './ui/KSelect.vue'
import { toast, toastError } from '../composables/useToast'
import { locale, t, tn } from '../i18n'
import { botErrorText, botsApi, type TimezonePreview } from '../api/bots'
import { useBotsStore } from '../stores/bots'
import { botAt, botTimeZone, zoneText } from './bots/botTime'
import { clientTimeZone, friendlyTimeZoneLabel, timeZoneChoices } from '../util/timezone'
import { pushLayer } from '../util/layerStack'

const props = defineProps<{ open: boolean; /** 打开时先选好的时区；不给就是现在的时区。 */ initial?: string }>()
const emit = defineEmits<{ close: [] }>()
const st = useBotsStore()

const here = clientTimeZone()
const pick = ref('')
const saving = ref(false)
const changed = computed(() => !!pick.value && pick.value !== botTimeZone.value)
const options = computed(() => {
  if (!props.open) return []
  const zones = timeZoneChoices()
  for (const z of [botTimeZone.value, pick.value, here]) if (z && !zones.includes(z)) zones.push(z)
  // 中英文城市名与时区原名都能搜到。
  return zones.map((z) => ({ value: z, label: zoneText(z), keywords: `${friendlyTimeZoneLabel(z, 'zh')} ${friendlyTimeZoneLabel(z, 'en')} ${z.replace(/_/g, ' ')}` }))
})

// 选了新时区就查一次影响；连着换时只认最后一次的结果。
const effect = ref<TimezonePreview | null>(null)
const effectFailed = ref(false)
let seq = 0
async function preview() {
  const mine = ++seq
  effect.value = null
  effectFailed.value = false
  if (!props.open || !changed.value) return
  try {
    const r = await botsApi.previewTimezone(pick.value)
    if (mine === seq) effect.value = r
  } catch {
    if (mine === seq) effectFailed.value = true
  }
}

// 开在自动编辑框上面：Esc 只收这一层，不连下面的弹框一起关。
let release: (() => void) | null = null
function leave() {
  release?.()
  release = null
}
watch(() => props.open, (open) => {
  leave()
  if (!open) return
  pick.value = props.initial || botTimeZone.value
  saving.value = false
  release = pushLayer({ inside: () => [], close: () => emit('close'), modal: true })
}, { immediate: true })
watch([() => props.open, pick], () => void preview(), { immediate: true })
onBeforeUnmount(leave)

// 重新安排的和不会再运行的分开说，加起来等于弹框里列的总数。
function savedText(rescheduled: number, expired: number): string {
  const zone = zoneText()
  if (!rescheduled) return expired ? tn('timezone.savedExpired', expired, { zone }) : t('timezone.savedNone', { zone })
  return tn('timezone.saved', rescheduled, { zone }) + (expired ? tn('timezone.savedAlsoExpired', expired) : '')
}
async function save() {
  if (saving.value) return
  saving.value = true
  try {
    const saved = await st.changeTimezone(pick.value)
    toast(savedText(saved.rescheduled ?? 0, saved.expired ?? 0), 4000, 'success')
    emit('close')
  } catch (e) {
    toastError(botErrorText(e))
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <GroupModal :open="open" :title="t('timezone.title')" @close="emit('close')">
    <div class="tz" data-testid="timezone-dialog">
      <KSelect :model-value="pick" :options="options" variant="field" :label="t('timezone.label')" testid="timezone-select" @update:model-value="(v) => (pick = String(v))" />
      <button type="button" class="tz-here" :disabled="here === pick" data-testid="timezone-here" @click="pick = here">{{ t('timezone.here', { zone: zoneText(here) }) }}</button>
      <div class="tz-eff" aria-live="polite" data-testid="timezone-effect">
        <p v-if="!changed">{{ t('timezone.note') }}</p>
        <p v-else-if="effectFailed">{{ t('timezone.effectFailed') }} <button type="button" class="tz-here" data-testid="timezone-effect-retry" @click="preview">{{ t('timezone.retry') }}</button></p>
        <p v-else-if="!effect">{{ t('timezone.effectLoading') }}</p>
        <p v-else-if="!effect.affectedTotal">{{ t('timezone.effectNone') }}</p>
        <template v-else>
          <p>{{ tn('timezone.effect', effect.affectedTotal) }}</p>
          <ul>
            <li v-for="x in effect.affected" :key="x.id" :class="{ warn: !x.nextAt }">
              <span class="tz-name" :title="x.name">{{ x.name }}</span>
              <span class="tz-when tnum">{{ x.nextAt ? t('timezone.next', { time: botAt(x.nextAt, locale, pick) }) : t('timezone.expired') }}</span>
            </li>
          </ul>
        </template>
      </div>
    </div>
    <template #actions>
      <button type="button" class="wb-btn" data-testid="timezone-cancel" @click="emit('close')">{{ t('timezone.cancel') }}</button>
      <button type="button" class="wb-btn primary" :disabled="!changed || !effect || saving" data-testid="timezone-save" @click="save">{{ t('timezone.save') }}</button>
    </template>
  </GroupModal>
</template>

<style scoped>
.tz { display: flex; flex-direction: column; gap: 10px; }
.tz-here { align-self: flex-start; padding: 2px 4px; border: 0; border-radius: 6px; background: none; font: inherit; font-size: 12.5px; color: var(--azure-ink); cursor: pointer; text-align: left; }
.tz-here:disabled { color: var(--ink-2); cursor: default; }
.tz-here:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
/* 说明区定高：选了新时区、换回原时区，弹框都不变高。放得下折成两行的标题加 3 个自动。 */
.tz-eff { height: 116px; overflow: hidden; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); }
.tz-eff p { margin: 0 0 4px; text-wrap: pretty; line-break: strict; }
.tz-eff ul { margin: 0; padding: 0; list-style: none; }
.tz-eff li { display: flex; justify-content: space-between; gap: 12px; padding: 2px 0; color: var(--ink); }
.tz-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tz-when { flex: none; }
.tz-eff li.warn .tz-when { color: var(--gold-ink); }
</style>
