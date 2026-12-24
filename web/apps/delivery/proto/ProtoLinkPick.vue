<script setup lang="ts">
// 关联对话：正式版由云鸢自己提供，这里照应用界面的弹框画。勾选对话或行动；已选的对话可以再选它在做哪几条要求，不选也能保存。
// 从某条要求打开时，勾上的对话直接对应到那条要求。
import { computed, ref, watch } from 'vue'
import { KButton, KDialog, KTag } from '../../../packages/kite-app-ui/src'
import back from '../icons/back.svg'
import search from '../icons/search.svg'
import { iconSrc } from '../icon'
import { locale, lt, t } from '../i18n'
import DeliverySaveFoot from '../DeliverySaveFoot.vue'
import type { DeliveryRequirement } from '../types'
import { sessionTone } from '../work'
import type { Seed } from './sessions'

export interface Row { id: string; title: Seed['title']; seed?: Seed; count?: number }
const props = defineProps<{ open: boolean; rows: Row[]; requirements: DeliveryRequirement[]; links: Record<string, string[]>; requirement?: string; save: (links: Record<string, string[]>) => Promise<string> }>()
const emit = defineEmits<{ close: [] }>()
const busy = ref(false)
const failed = ref('')
async function submit() {
  if (busy.value) return
  failed.value = ''
  if (Object.keys(draft.value).length > 40) { failed.value = s.value.many; return }
  busy.value = true
  failed.value = await props.save(draft.value)
  busy.value = false
  if (!failed.value) emit('close')
}
const L = {
  zh: { done: '保存', action: '行动', n: (n: number) => `${n} 个对话`, find: '查找', none: '没有找到', many: '这一版关联的对话太多了，把它们放进一个行动再关联', pickReq: '在做哪几条（可不选）', on: (n: number) => `在做 ${n} 条`, back: '选好了', which: (s: string) => `「${s}」在做哪几条` },
  en: { done: 'Save', action: 'Action', n: (n: number) => `${n} sessions`, find: 'Find', none: 'Nothing found', many: 'Too many sessions on this version. Group them into an action and link that', pickReq: 'Requirements (optional)', on: (n: number) => `On ${n}`, back: 'Done', which: (s: string) => `What “${s}” is working on` },
}
const s = computed(() => L[locale.value])
const draft = ref<Record<string, string[]>>({})
const deep = ref<Row>()
const find = ref('')
watch(() => props.open, (o) => {
  if (!o) return
  draft.value = Object.fromEntries(Object.entries(props.links).map(([k, v]) => [k, [...v]]))
  deep.value = undefined
  find.value = ''
  busy.value = false
  failed.value = ''
}, { immediate: true })
watch(deep, () => { find.value = '' })
const has = (text: string) => text.toLowerCase().includes(find.value.trim().toLowerCase())
const shown = computed(() => props.rows.filter((r) => has(lt(r.title))))
const reqs = computed(() => props.requirements.filter((r) => !r.handoff && has(lt(r.text))))
/** 从要求打开时，勾的是「在做这条」；否则勾的是「属于这一版」。 */
const on = (id: string) => (props.requirement ? !!draft.value[id]?.includes(props.requirement) : id in draft.value)
function toggle(id: string) {
  const d = { ...draft.value }
  if (props.requirement) d[id] = on(id) ? d[id].filter((x) => x !== props.requirement) : [...(d[id] ?? []), props.requirement]
  else if (id in d) delete d[id]
  else d[id] = [...(props.links[id] ?? [])]
  draft.value = d
}
function cover(req: string) {
  const id = deep.value!.id
  const now = draft.value[id]
  draft.value = { ...draft.value, [id]: now.includes(req) ? now.filter((x) => x !== req) : [...now, req] }
}
</script>

<template>
  <KDialog class="delivery-mid pl" :open="open" :title="deep ? s.which(lt(deep.title)) : t('delivery.link')" :close-label="t('common.close')" @close="!busy && emit('close')">
    <div class="pl-find">
      <button v-if="deep" type="button" class="delivery-icon" :aria-label="t('delivery.back')" @click="deep = undefined"><i class="k-ico" :style="iconSrc(back)"></i></button>
      <label><i class="k-ico" :style="iconSrc(search)" aria-hidden="true"></i><input v-model="find" class="delivery-input" :aria-label="s.find" /></label>
    </div>
    <ul v-if="!deep" class="delivery-rows" data-testid="link-rows">
      <li v-for="r in shown" :key="r.id">
        <label class="pl-row"><input type="checkbox" :checked="on(r.id)" :disabled="!!requirement && !r.seed" @change="toggle(r.id)" />
          <span class="delivery-pickrow"><b>{{ lt(r.title) }}</b><small>{{ r.seed ? `${r.seed.agent} · ${lt(r.seed.machine)}` : s.n(r.count ?? 0) }}</small></span></label>
        <button v-if="r.seed && !requirement" type="button" class="k-link pl-on" :class="{ 'is-off': !on(r.id) }" :disabled="!on(r.id)" data-testid="link-covers" @click="deep = r">{{ draft[r.id]?.length ? s.on(draft[r.id].length) : s.pickReq }}</button>
        <span class="pl-tag"><KTag small :tone="r.seed ? sessionTone[r.seed.state] : 'neutral'">{{ r.seed ? t(`delivery.session.${r.seed.state}`) : s.action }}</KTag></span>
      </li>
    </ul>
    <ul v-else class="delivery-rows" data-testid="link-reqs">
      <li v-for="r in reqs" :key="r.id" class="pl-req"><label class="pl-row"><input type="checkbox" :checked="draft[deep.id].includes(r.id)" @change="cover(r.id)" /><span>{{ lt(r.text) }}</span></label></li>
    </ul>
    <p v-if="!(deep ? reqs : shown).length" class="pl-none">{{ s.none }}</p>
    <template #footer>
      <KButton v-if="deep" variant="primary" @click="deep = undefined">{{ s.back }}</KButton>
      <DeliverySaveFoot v-else :label="s.done" :busy="busy" :failed="failed" @cancel="emit('close')" @save="submit" />
    </template>
  </KDialog>
</template>

<style scoped>
.pl :deep(.k-dialog) { height: min(640px, 100%); }
.pl-find { position: sticky; top: -4px; z-index: 1; display: flex; gap: 6px; padding: 4px 0 10px; background: var(--k-surface); }
.pl-find label { position: relative; flex: 1; }
.pl-find label .k-ico { position: absolute; left: 10px; top: 10px; color: var(--k-text-3); }
.pl-find input { padding-left: 32px; }
.pl-none { margin: 40px 0; color: var(--k-text-3); text-align: center; }
.pl-row { flex: 1 1 auto; display: flex; align-items: center; gap: 8px; min-width: 0; cursor: pointer; }
.pl-row input { flex: none; width: 16px; height: 16px; margin: 0 0 0 2px; accent-color: var(--k-accent-solid); }
.pl-on { flex: none; font-size: 12.5px; white-space: nowrap; }
.pl-on.is-off { visibility: hidden; }
.pl-tag { flex: none; width: 74px; text-align: right; }
.pl-req { min-height: 40px !important; }
@media (max-width: 680px) { .pl :deep(.delivery-rows li) { flex-wrap: wrap; gap: 0 10px; padding: 6px 0; } .pl-row { flex-basis: 60%; } .pl-on { order: 3; margin-left: 32px; } }
@media (max-width: 680px) { .pl :deep(.delivery-fail) { min-height: 34px; } }
</style>
