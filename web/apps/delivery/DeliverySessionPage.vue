<script setup lang="ts">
// 一个对话最近的输出：旧的在上、最新一行在底部，停在底部时跟着新内容走。纯文本显示，不解析、不生成链接。
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import DeliveryBlank from './DeliveryBlank.vue'
import DeliveryHead from './DeliveryHead.vue'
import step from './icons/step.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { narrow } from './narrow'
import type { DeliverySession, DeliveryVersion } from './types'
import { ago, covers, sessionTone, staleAt, stateText } from './work'

const props = defineProps<{ session: DeliverySession; version: DeliveryVersion }>()
const emit = defineEmits<{ back: []; open: [id: string]; requirement: [id: string] }>()
const list = ref<HTMLElement>()
const hidden = computed(() => props.session.state === 'unavailable')
const on = computed(() => props.version.requirements.filter((r) => covers(props.version, props.session.covers, r.id)))
const why = computed(() => (hidden.value ? t('delivery.session.unavailable') : !props.session.lines ? props.session.lines === undefined ? '' : t('delivery.out.unreadable') : props.session.lines.length ? '' : t('delivery.out.none')))
let low = true
const track = () => { const e = list.value; if (e && !narrow.value) low = e.scrollTop + e.clientHeight > e.scrollHeight - 40 }
const last = computed(() => props.session.lines?.[props.session.lines.length - 1]?.seq)
async function follow() {
  if (narrow.value) low = innerHeight + scrollY > document.documentElement.scrollHeight - 80
  await nextTick()
  if (!low) return
  if (narrow.value) scrollTo(0, document.documentElement.scrollHeight)
  else if (list.value) list.value.scrollTop = list.value.scrollHeight
}
watch(last, follow)
onMounted(async () => { await nextTick(); low = true; if (narrow.value) scrollTo(0, document.documentElement.scrollHeight); else if (list.value) list.value.scrollTop = list.value.scrollHeight })
</script>

<template>
  <section class="delivery-page" data-testid="delivery-output" :data-state="session.state">
    <DeliveryHead page="sessions" :title="hidden ? t('delivery.session.unavailable') : lt(session.title)" :line="hidden ? undefined : `${session.agent} · ${lt(session.machine)}`" :stale="staleAt(version, 'kite')" @back="emit('back')">
      <template v-if="!hidden" #default><KTag class="so-state" :tone="sessionTone[session.state]"><i v-if="session.state === 'running'" class="so-pulse" aria-hidden="true"></i>{{ stateText(session) }}<span>{{ ago(session.minutes) }}</span></KTag><KButton variant="primary" data-testid="delivery-open" @click="emit('open', session.id)">{{ t('delivery.act.openSession') }}</KButton></template>
    </DeliveryHead>
    <div v-if="!hidden" class="so-on" data-testid="session-on">
      <span>{{ t('delivery.center.doing') }}</span>
      <p v-if="!on.length">{{ session.role === 'dev' ? '—' : t(`delivery.phase.${session.role}`) }}</p>
      <ul v-else><li v-for="r in on.slice(0, 3)" :key="r.id"><button type="button" class="k-link" @click="emit('requirement', r.id)">{{ lt(r.text) }}</button></li><li v-if="on.length > 3">{{ t('delivery.total.reqs', { n: on.length }) }}</li></ul>
    </div>
    <DeliveryBlank v-if="why" page="sessions" :text="why"><KButton v-if="!session.lines && !hidden" @click="emit('open', session.id)">{{ t('delivery.act.openSession') }}</KButton></DeliveryBlank>
    <div v-else-if="!session.lines" class="delivery-bones" aria-busy="true"><i v-for="x in 6" :key="x" class="delivery-bone"></i></div>
    <ol v-else ref="list" class="so-lines" tabindex="0" :aria-label="t('delivery.entry.sessions')" data-testid="delivery-lines" @scroll.passive="track">
      <li v-for="x in session.lines" :key="x.seq" :data-kind="x.kind"><i v-if="x.kind === 'do'" class="k-ico" :style="iconSrc(step)" aria-hidden="true"></i><span>{{ lt(x.text) }}</span></li>
    </ol>
  </section>
</template>

<style scoped>
.so-state { flex: none; gap: 6px; height: 28px; }
.so-state span { opacity: .75; font-variant-numeric: tabular-nums; }
.so-pulse { width: 7px; height: 7px; border-radius: 50%; background: currentColor; animation: so-pulse 1.6s ease-in-out infinite; }
@keyframes so-pulse { 50% { opacity: .25; } }
.so-on { flex: none; display: flex; gap: 12px; padding: 2px 20px 14px 18px; border-bottom: var(--k-bw) solid var(--k-line-2); font-size: 13.5px; line-height: 22px; }
.so-on > span { flex: none; color: var(--k-text-3); }
.so-on p, .so-on ul { min-width: 0; margin: 0; padding: 0; color: var(--k-text-2); list-style: none; }
.so-on button { padding: 0; overflow-wrap: anywhere; text-align: left; }
.so-lines { flex: 0 1 auto; display: flex; flex-direction: column; gap: 10px; min-height: 0; margin: 0; padding: 18px 20px 24px 18px; overflow-y: auto; list-style: none; }
.so-lines:focus-visible { outline-offset: -2px; }
.so-lines li { flex: none; display: flex; gap: 8px; max-width: 820px; font-size: 14px; line-height: 23px; animation: so-in .4s ease-out; }
.so-lines span { min-width: 0; overflow-wrap: anywhere; }
.so-lines [data-kind='do'] { color: var(--k-text-3); font-size: 13px; }
.so-lines .k-ico { flex: none; width: 11px; height: 11px; margin-top: 6px; }
.so-lines [data-kind='ask'] { padding: 10px 14px; border-left: 3px solid var(--k-warn-solid); border-radius: 0 10px 10px 0; background: var(--k-warn-bg); }
@keyframes so-in { from { opacity: 0; } }
@media (max-width: 680px) { .so-on { padding: 0 12px 12px; } .so-lines { flex: none; padding: 14px 12px 20px; overflow: visible; } .so-lines li { font-size: 13.5px; line-height: 22px; } .so-state { flex: 1 1 0; justify-content: center; height: 34px; } }
</style>
