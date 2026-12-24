<script setup lang="ts">
// 一条要求的来龙去脉：要求 → 谁在做 → 产出了什么 → 验收结果，一页看完；缺的一步写明没有。
import { computed } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import back from './icons/back.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import type { DeliveryOpen, DeliveryRequirement, DeliveryVersion } from './types'
import { byRole, doing, itemTone, lastLine, lost, pullTone, reqTone, sessionTone, stateText, statusOf } from './work'

const props = defineProps<{ version: DeliveryVersion; requirement: DeliveryRequirement }>()
const emit = defineEmits<{ back: []; open: [x: DeliveryOpen] }>()
const id = computed(() => props.requirement.id)
const status = computed(() => statusOf(props.version, props.requirement))
const cant = (s: 'kite' | 'github' | 'flicker') => t('delivery.cant', { source: t(`delivery.source.${s}`) })
const who = computed(() => (lost(props.version, 'kite') ? [] : doing(props.version, id.value)))
const noWho = computed(() => (lost(props.version, 'kite') ? cant('kite') : t(byRole(props.version, 'dev').length ? 'delivery.req.unmatched' : 'delivery.detail.noWho')))
const pulls = computed(() => (lost(props.version, 'github') || props.version.noRepo ? [] : props.version.pulls.filter((p) => p.covers.includes(id.value))))
const files = computed(() => props.version.files.filter((f) => f.covers.includes(id.value)))
const noMade = computed(() => (lost(props.version, 'github') ? cant('github') : t('delivery.detail.noMade')))
const items = computed(() => (lost(props.version, 'flicker') ? [] : props.version.items.filter((i) => i.requirement === id.value)))
const noItems = computed(() => (lost(props.version, 'flicker') ? cant('flicker') : t('delivery.detail.noAccept')))
</script>

<template>
  <section class="ld" data-testid="delivery-detail">
    <header>
      <button type="button" class="ld-back" data-testid="delivery-back" @click="emit('back')"><i class="k-ico" :style="iconSrc(back)" aria-hidden="true"></i>{{ t('delivery.back') }}</button>
    </header>
    <div class="ld-scroll">
      <ol>
        <li class="ld-first" data-on="true">
          <h4>{{ t('delivery.col.req') }}</h4>
          <div class="ld-req"><h3 data-testid="delivery-detail-title">{{ lt(requirement.text) }}</h3><KTag :tone="reqTone[status]">{{ t(`delivery.req.${status}`) }}</KTag></div>
          <p v-if="requirement.handoff" class="ld-none">{{ t('delivery.detail.handoff', { name: lt(requirement.handoff) }) }}</p>
        </li>
        <li :data-on="!!who.length" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.detail.who') }}</h4>
          <div v-for="s in who" :key="s.id" class="ld-row is-tall">
            <div><b>{{ lt(s.title) }}</b><span class="ld-by">{{ s.agent }} · {{ lt(s.machine) }}</span><p>{{ lastLine(s) || t(s.lines ? 'delivery.out.none' : 'delivery.out.unreadable') }}</p></div>
            <KTag small :tone="sessionTone[s.state]">{{ stateText(s) }}</KTag>
            <KButton size="sm" @click="emit('open', { kind: 'session', id: s.id })">{{ t('delivery.act.openSession') }}</KButton>
          </div>
          <div class="ld-foot">
            <p v-if="!who.length" class="ld-none">{{ noWho }}</p>
            <template v-if="!requirement.met && !requirement.handoff">
              <KButton v-if="!who.length" size="sm" variant="primary" data-testid="delivery-detail-start" @click="emit('open', { kind: 'newSession', requirement: id })">{{ t('delivery.act.startDev') }}</KButton>
              <KButton size="sm" data-testid="delivery-detail-link" @click="emit('open', { kind: 'link', requirement: id })">{{ t('delivery.link') }}</KButton>
            </template>
          </div>
        </li>
        <li :data-on="!!(pulls.length || files.length)" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.detail.made') }}</h4>
          <button v-for="p in pulls" :key="p.id" type="button" class="ld-row" @click="emit('open', { kind: 'pull', id: p.id })"><span class="ld-cut">{{ lt(p.title) }}</span><small>{{ lt(p.at) }}</small><KTag small :tone="pullTone[p.state]">{{ t(`delivery.pull.${p.state}`) }}</KTag></button>
          <button v-for="f in files" :key="f.id" type="button" class="ld-row" data-testid="delivery-detail-file" @click="emit('open', { kind: 'file', file: f })"><span class="ld-cut">{{ f.name }}</span><small>{{ lt(f.at) }}</small><small class="ld-size">{{ f.size }}</small></button>
          <p v-if="!pulls.length && (!files.length || lost(version, 'github'))" class="ld-none">{{ noMade }}</p>
        </li>
        <li :data-on="!!items.length" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.detail.accept') }}</h4>
          <button v-for="i in items" :key="i.id" type="button" class="ld-row" @click="emit('open', { kind: 'item', id: i.id })">
            <span class="ld-cut">{{ lt(i.title) }}</span><KTag v-if="i.redline" small tone="bad">{{ t('delivery.redline') }}</KTag>
            <small>{{ i.materials ? `${t('delivery.materials', { n: i.materials })} · ` : '' }}{{ t('delivery.viewIn', { name: t('delivery.source.flicker') }) }}</small>
            <KTag small :tone="itemTone[i.status]">{{ t(`delivery.item.${i.status}`) }}</KTag>
          </button>
          <p v-if="!items.length" class="ld-none">{{ noItems }}</p>
        </li>
      </ol>
    </div>
  </section>
</template>

<style scoped>
.ld { flex: 1 1 0; display: flex; flex-direction: column; min-height: 0; }
.ld header { flex: none; padding: 8px 12px 0; }
.ld-back { display: inline-flex; align-items: center; gap: 4px; min-height: 30px; padding: 0 10px 0 4px; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); font-size: 13px; cursor: pointer; }
.ld-back:hover { background: var(--k-surface-2); color: var(--k-text); }
.ld-scroll { flex: 1 1 0; min-height: 0; padding: 8px 24px 20px; overflow-y: auto; }
.ld ol { max-width: 980px; margin: 0; padding: 0; list-style: none; }
.ld li { position: relative; padding: 0 0 22px 28px; }
.ld li::before { content: ''; position: absolute; left: 1px; top: 4px; width: 11px; height: 11px; border: 2px solid var(--k-line); border-radius: 50%; background: var(--k-surface); }
.ld li[data-on='true']::before { border-color: var(--k-accent-solid); background: var(--k-accent-solid); }
.ld li:not(:last-child)::after { content: ''; position: absolute; left: 6px; top: 19px; bottom: 0; width: 2px; background: var(--k-line); }
.ld h4 { margin: 0 0 6px; color: var(--k-text-3); font-size: 12.5px; font-weight: 500; line-height: 19px; }
.ld-req { display: flex; align-items: flex-start; gap: 12px; }
.ld-req h3 { margin: 0; font-size: 18px; font-weight: 600; line-height: 26px; }
.ld-req .k-tag { flex: none; margin-top: 2px; }
.ld-row { display: flex; align-items: center; gap: 12px; width: 100%; min-height: 40px; padding: 4px 12px; border: 0; border-top: var(--k-bw) solid var(--k-line-2); background: none; color: var(--k-text); font-size: 13.5px; text-align: left; }
button.ld-row { cursor: pointer; }
button.ld-row:hover { background: var(--k-surface-2); }
.ld-row small { flex: none; color: var(--k-text-3); font-size: 12px; }
.ld-row > div { flex: 1 1 auto; min-width: 0; }
.ld-row b { font-weight: 600; }
.ld-by { margin-left: 10px; color: var(--k-text-3); font-size: 12px; }
.ld-row p { margin: 0; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; text-overflow: ellipsis; white-space: nowrap; }
.is-tall { min-height: 58px; }
.ld-cut { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ld-foot { display: flex; align-items: center; gap: 8px; min-height: 28px; padding-top: 6px; }
.ld-foot .ld-none { margin-right: 6px; }
.ld-none { margin: 0; color: var(--k-text-3); font-size: 13.5px; }
@media (max-width: 680px) {
  .ld, .ld-scroll { flex: none; overflow: visible; }
  .ld-scroll { padding: 6px 12px 24px; }
  .ld-req { flex-direction: column; gap: 6px; }
  .ld-req h3 { font-size: 16px; }
  .ld-row { flex-wrap: wrap; gap: 2px 8px; padding: 8px 0; }
  .ld-row .ld-cut, .ld-row > div { flex-basis: 100%; white-space: normal; }
  .ld-row p { display: -webkit-box; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
  .ld-by { display: block; margin: 0; }
  .ld-foot { flex-wrap: wrap; }
}
</style>
