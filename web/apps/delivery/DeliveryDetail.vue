<script setup lang="ts">
// 一条要求的来龙去脉：要求 → 谁在做 → 产出 → 验收，一页看完；缺的一步写明缺什么。
import { computed } from 'vue'
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import DeliveryHead from './DeliveryHead.vue'
import { pageName } from './home'
import { lt, t } from './i18n'
import type { DeliveryOpen, DeliveryRequirement, DeliveryVersion } from './types'
import { covers, current, doing, itemTone, lost, pullTone, reqTone, saidBy, sessionTone, staleAt, stateText, statusOf, unmatched } from './work'

const props = defineProps<{ version: DeliveryVersion; requirement: DeliveryRequirement }>()
const emit = defineEmits<{ back: []; open: [x: DeliveryOpen]; session: [id: string] }>()
const id = computed(() => props.requirement.id)
const status = computed(() => statusOf(props.version, props.requirement))
const denied = computed(() => props.version.denied ?? {})
const who = computed(() => doing(props.version, id.value))
const noWho = computed(() => (props.requirement.handoff ? '—' : denied.value.sessions ? t('delivery.denied.sessions') : lost(props.version, 'kite') ? t('delivery.detail.unread') : t(unmatched(props.version) ? 'delivery.req.unmatched' : 'delivery.detail.noWho')))
const pulls = computed(() => (lost(props.version, 'github') || props.version.noRepo ? [] : props.version.pulls.filter((p) => covers(props.version, p.covers, id.value))))
const files = computed(() => (denied.value.files || lost(props.version, 'kite') ? [] : props.version.files.filter((f) => covers(props.version, f.covers, id.value))))
const link = computed(() => (/^https:\/\//.test(props.requirement.evidence ?? '') ? props.requirement.evidence : undefined))
const noMade = computed(() => (props.version.arriving ? '' : props.version.noRepo ? t('delivery.detail.noRepo') : lost(props.version, 'github') ? t('delivery.detail.unread') : pulls.value.length || files.value.length || props.requirement.evidence ? '' : t('delivery.detail.noMade')))
const items = computed(() => (lost(props.version, 'flicker') ? [] : current(props.version).filter((i) => i.requirement && covers(props.version, [i.requirement], id.value))))
const noItems = computed(() => t(lost(props.version, 'flicker') ? 'delivery.detail.unread' : current(props.version).length ? 'delivery.detail.noAccept' : 'delivery.detail.noPlan'))
</script>

<template>
  <section class="delivery-page" data-testid="delivery-detail">
    <DeliveryHead page="reqs" :title="pageName('reqs')" :stale="staleAt(version, 'robin')" @back="emit('back')" />
    <div class="ld-scroll" data-testid="detail-scroll">
      <ol>
        <li data-on="true" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.col.req') }}</h4>
          <div class="ld-req"><h3 data-testid="delivery-detail-title">{{ lt(requirement.text) }}</h3><KTag v-if="status !== 'unknown'" :tone="reqTone[status]">{{ t(`delivery.req.${status}`) }}</KTag><span v-else class="ld-none">—</span></div>
          <p v-if="requirement.handoff" class="ld-none">{{ t('delivery.detail.handoff', { name: lt(requirement.handoff) }) }}</p>
          <p v-else-if="requirement.met && requirement.at" class="ld-none">{{ t('delivery.detail.metAt', { at: lt(requirement.at) }) }}</p>
        </li>
        <li :data-on="!!who.length" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.detail.who') }}</h4>
          <button v-for="s in who" :key="s.id" type="button" class="ld-row is-tall" data-testid="detail-session" @click="emit('session', s.id)">
            <span class="ld-main"><b>{{ s.state === 'unavailable' ? t('delivery.session.unavailable') : lt(s.title) }}</b><small>{{ s.state === 'unavailable' ? '' : `${s.agent} · ${lt(s.machine)}` }}</small><span class="ld-said">{{ saidBy(s) }}</span></span>
            <KTag small :tone="sessionTone[s.state]">{{ stateText(s) }}</KTag>
          </button>
          <div v-if="!who.length || (!requirement.met && !requirement.handoff)" class="ld-foot">
            <p v-if="!who.length" class="ld-none">{{ noWho }}</p>
            <KButton v-if="denied.sessions && !requirement.handoff" size="sm" @click="emit('open', { kind: 'permissions' })">{{ t('delivery.act.allow') }}</KButton>
            <template v-else-if="!requirement.met && !requirement.handoff && !lost(version, 'kite')">
              <KButton v-if="!who.length" size="sm" variant="primary" data-testid="delivery-detail-start" @click="emit('open', { kind: 'newSession', requirement: id })">{{ t('delivery.act.startDev') }}</KButton>
              <KButton size="sm" data-testid="delivery-detail-link" @click="emit('open', { kind: 'link', requirement: id })">{{ t('delivery.link') }}</KButton>
            </template>
          </div>
        </li>
        <li :data-on="!!(pulls.length || files.length || requirement.evidence)" data-testid="delivery-detail-step">
          <h4>{{ t('delivery.detail.made') }}</h4>
          <button v-for="p in pulls" :key="p.id" type="button" class="ld-row" @click="emit('open', { kind: 'pull', id: p.id })"><span class="ld-cut">{{ lt(p.title) }}</span><small>{{ lt(p.at) }}</small><KTag small :tone="pullTone[p.state]">{{ t(`delivery.pull.${p.state}`) }}</KTag></button>
          <button v-for="f in files" :key="f.id" type="button" class="ld-row" data-testid="delivery-detail-file" @click="emit('open', { kind: 'file', file: f })"><span class="ld-cut">{{ f.name }}</span><small>{{ lt(f.at) }}</small><small>{{ f.size }}</small></button>
          <button v-if="link" type="button" class="ld-row" @click="emit('open', { kind: 'evidence', url: link })"><span class="ld-cut">{{ link }}</span><small>{{ t('delivery.detail.evidence') }}</small></button>
          <div v-else-if="requirement.evidence" class="ld-row"><span class="ld-cut">{{ requirement.evidence }}</span><small>{{ t('delivery.detail.evidence') }}</small></div>
          <p v-if="noMade" class="ld-none">{{ noMade }}</p>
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
.ld-scroll { flex: 1 1 0; min-height: 0; padding: 8px 24px 20px 18px; overflow-y: auto; }
.ld-scroll ol { max-width: 980px; margin: 0; padding: 0; list-style: none; }
.ld-scroll li { position: relative; padding: 0 0 26px 28px; }
.ld-scroll li::before { content: ''; position: absolute; left: 1px; top: 4px; width: 11px; height: 11px; border: 2px solid var(--k-line); border-radius: 50%; background: var(--k-surface); }
.ld-scroll li[data-on='true']::before { border-color: var(--k-accent-solid); background: var(--k-accent-solid); }
.ld-scroll li:not(:last-child)::after { content: ''; position: absolute; left: 6px; top: 19px; bottom: 0; width: 2px; background: var(--k-line); }
.ld-scroll h4 { margin: 0 0 6px; color: var(--k-text-3); font-size: 12.5px; font-weight: 500; line-height: 19px; }
.ld-req { display: flex; align-items: flex-start; gap: 12px; }
.ld-req h3 { min-width: 0; margin: 0; font-size: 18px; font-weight: 600; line-height: 26px; overflow-wrap: anywhere; }
.ld-req .k-tag { flex: none; margin-top: 2px; }
.ld-req + .ld-none { margin-top: 4px; }
.ld-row { display: flex; align-items: center; gap: 12px; width: 100%; min-height: 40px; padding: 4px 12px; border: 0; border-top: var(--k-bw) solid var(--k-line-2); background: none; color: var(--k-text); font-size: 13.5px; text-align: left; }
button.ld-row { cursor: pointer; }
button.ld-row:hover { background: var(--k-surface-2); }
.ld-row small { flex: none; color: var(--k-text-3); font-size: 12px; }
.ld-row b { font-weight: 600; }
.ld-main { flex: 1 1 auto; min-width: 0; }
.ld-main small { margin-left: 10px; }
.ld-said { display: block; overflow: hidden; color: var(--k-text-2); font-size: 13px; line-height: 20px; text-overflow: ellipsis; white-space: nowrap; }
.is-tall { min-height: 58px; }
.ld-cut { flex: 1 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ld-foot { display: flex; align-items: center; gap: 8px; min-height: 28px; padding-top: 6px; }
.ld-foot .ld-none { margin-right: 6px; }
.ld-none { margin: 0; color: var(--k-text-3); font-size: 13.5px; }
@media (max-width: 680px) {
  .ld-scroll { flex: none; padding: 6px 12px 24px; overflow: visible; }
  .ld-scroll li { padding-left: 24px; }
  .ld-req { flex-direction: column; gap: 6px; }
  .ld-req h3 { font-size: 16px; line-height: 24px; }
  .ld-row { flex-wrap: wrap; gap: 2px 8px; padding: 8px 0; }
  .ld-row .ld-cut, .ld-main { flex-basis: 100%; overflow-wrap: anywhere; white-space: normal; }
  .ld-said { display: -webkit-box; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
  .ld-main small { display: block; margin: 0; }
  .ld-foot { flex-wrap: wrap; }
}
</style>
