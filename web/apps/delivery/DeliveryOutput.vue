<script setup lang="ts">
// 一个对话最近的输出：高度由外面给定，只显示放得下的最后几行，自己不滚动。纯文本显示，不解析、不生成链接。
import { computed } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import step from './icons/step.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import type { DeliverySession, DeliveryVersion } from './types'
import { ago, sessionTone, stateText } from './work'

const props = defineProps<{ session?: DeliverySession; version: DeliveryVersion }>()
const emit = defineEmits<{ open: [id: string] }>()
const doing = computed(() => {
  const s = props.session
  const r = s && props.version.requirements.find((x) => s.covers.includes(x.id))
  return r ? lt(r.text) : ''
})
</script>

<template>
  <section class="lo" :data-state="session?.state" data-testid="delivery-output">
    <template v-if="session">
      <header>
        <div class="lo-who">
          <b>{{ lt(session.title) }}</b><span>{{ session.agent }} · {{ lt(session.machine) }}</span>
          <p>{{ doing && `${t('delivery.center.doing')}${t('delivery.colon')}${doing}` }}</p>
        </div>
        <KTag class="lo-state" :tone="sessionTone[session.state]"><i v-if="session.state === 'running'" class="lo-pulse" aria-hidden="true"></i>{{ stateText(session) }}<span class="lo-ago">{{ ago(session.minutes) }}</span></KTag>
        <KButton size="sm" data-testid="delivery-open" @click="emit('open', session.id)">{{ t('delivery.act.openSession') }}</KButton>
      </header>
      <p v-if="!session.lines?.length" class="lo-none">{{ t(session.lines ? 'delivery.out.none' : 'delivery.out.unreadable') }}</p>
      <ol v-else data-testid="delivery-lines">
        <li v-for="x in session.lines" :key="`${session.id}/${x.seq}`" :data-kind="x.kind"><i v-if="x.kind === 'do'" class="k-ico" :style="iconSrc(step)" aria-hidden="true"></i><span>{{ lt(x.text) }}</span></li>
      </ol>
    </template>
    <p v-else class="lo-none">{{ t('delivery.center.stageNone') }}</p>
  </section>
</template>

<style scoped>
.lo { display: flex; flex-direction: column; min-width: 0; min-height: 0; overflow: hidden; background: var(--k-bg); }
.lo header { flex: none; display: flex; align-items: flex-start; gap: 10px; padding: 12px 14px 8px 18px; }
.lo-who { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.lo-who b { font-size: 14px; font-weight: 600; }
.lo-who span { margin-left: 10px; color: var(--k-text-3); font-size: 12px; }
.lo-who p { height: 20px; margin: 0; overflow: hidden; color: var(--k-text-2); font-size: 12.5px; line-height: 20px; text-overflow: ellipsis; }
.lo-state { flex: none; gap: 6px; height: 26px; }
.lo-ago { opacity: .75; font-variant-numeric: tabular-nums; }
.lo-pulse { width: 7px; height: 7px; border-radius: 50%; background: currentColor; animation: lo-pulse 1.6s ease-in-out infinite; }
@keyframes lo-pulse { 50% { opacity: .25; } }
.lo ol { flex: 1 1 0; display: flex; flex-direction: column; justify-content: flex-end; gap: 6px; min-height: 0; margin: 0; padding: 0 18px 14px; overflow: hidden; list-style: none; -webkit-mask-image: linear-gradient(transparent, #000 34px); mask-image: linear-gradient(transparent, #000 34px); }
.lo li { flex: none; display: flex; gap: 6px; color: var(--k-text); font-size: 13.5px; line-height: 21px; animation: lo-in .4s ease-out; }
.lo li span { min-width: 0; overflow-wrap: anywhere; }
.lo li[data-kind='do'] { color: var(--k-text-3); font-size: 12.5px; }
.lo li .k-ico { width: 11px; height: 11px; margin-top: 5px; }
.lo li[data-kind='ask'] { margin-top: 2px; padding: 7px 11px; border-left: 3px solid var(--k-warn-solid); border-radius: 0 8px 8px 0; background: var(--k-warn-bg); }
@keyframes lo-in { from { opacity: 0; } }
.lo-none { flex: 1; display: grid; place-items: center; margin: 0; padding: 12px; color: var(--k-text-3); font-size: 13px; text-align: center; }
@media (prefers-reduced-motion: reduce) { .lo li, .lo-pulse { animation: none; } }
@media (max-width: 680px) {
  .lo header { padding: 8px 12px 6px; }
  .lo-who b { display: none; }
  .lo-who span { margin: 0; }
  .lo-ago { display: none; }
  .lo ol { gap: 5px; padding: 0 12px 10px; }
  .lo li { font-size: 13px; line-height: 20px; }
}
</style>
