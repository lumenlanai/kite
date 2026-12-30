<script setup lang="ts">
// 派活分档：首屏只读档位（不带选项），选项等弹框打开再读。切走即卸载，所以只有看得见时才跟着电脑变化重读。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { KButton, KDialog, KEmpty, KFailed, KTag, toast, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { errorCode, readTool, ToolError } from '../api'
import { availability, effortName, modelName, RECOMMENDED, tierDesc, tierName, type Policy, type Tier, type TierReference, type TierValues } from '../dispatch'
import { locale, t } from '../i18n'
import grip from '../icons/grip.svg'
import more from '../icons/more.svg'
import TierDialog from './TierDialog.vue'

const props = defineProps<{ app: KiteApp }>()
const emit = defineEmits<{ openSettings: [] }>()

const policy = ref<Policy | null>(null)
const failed = ref(false)
const denied = ref(false)
const busy = ref(false)
const editing = ref<{ tier: Tier; saved: boolean } | null>(null)
const deleting = ref<Tier | null>(null)
const inUse = ref<TierReference[] | null>(null)
const showRecommended = ref(false)
const root = ref<HTMLElement>()
let seq = 0
let stale = false

const tiers = computed(() => policy.value?.tiers ?? [])
const maxTiers = computed(() => policy.value?.maxTiers || 20)
const atLimit = computed(() => tiers.value.length >= maxTiers.value)
const recommended = computed(() => RECOMMENDED.filter((key) => !tiers.value.some((x) => x.key === key)))
const blank = (key = ''): Tier => ({ key, label: '', description: '', agent: '', model: '', effort: '' })

async function load() {
  const mine = ++seq
  failed.value = false
  try {
    const next = await readTool<Policy>(props.app, 'kite_get_dispatch_policy', { includeOptions: false })
    if (mine !== seq) return
    policy.value = next
    denied.value = false
  } catch (error) {
    if (mine !== seq) return
    if (errorCode(error) === 'app_permission_required') denied.value = true
    else if (!policy.value) failed.value = true
  }
}
// 弹框开着或正在保存时先记下，免得版本号被悄悄换新、盖掉别处的改动。
function refresh() {
  stale = busy.value || !!editing.value || !!deleting.value
  if (!stale) void load()
}
const settle = () => { if (stale) refresh() }
onMounted(load)
onBeforeUnmount(props.app.onChange('fleet', refresh))
onBeforeUnmount(() => { seq++; closeMenu() })

/** 整份写回。冲突时先换成最新的再报错，调用方决定弹框关不关。 */
async function save(change: (draft: { tiers: TierValues[]; defaultTier: string }) => void, done: string): Promise<unknown> {
  if (busy.value || !policy.value) return 'busy'
  busy.value = true
  seq++
  const draft = {
    tiers: tiers.value.map(({ key, label, description, agent, model, effort }) => ({ key, label, description, agent, model, effort })),
    defaultTier: policy.value.defaultTier ?? '',
  }
  change(draft)
  try {
    const next = await readTool<Policy>(props.app, 'kite_update_dispatch_policy', { policy: draft, expectedRevision: policy.value.revision })
    if (next.tiers) policy.value = next
    else await load()
    toast(done)
    return undefined
  } catch (error) {
    const code = errorCode(error)
    if (code === 'conflict') {
      const current = error instanceof ToolError ? error.data?.current as Policy | undefined : undefined
      if (current?.tiers) policy.value = current
      else await load()
      toast(t('dispatch.err.conflict'), { tone: 'warn' })
    } else if (code === 'app_permission_required') toast(t('dispatch.permission'), { tone: 'warn', action: { label: t('dispatch.allow'), run: () => emit('openSettings') } })
    else if (code !== 'tier_in_use') toast(t(/^invalid_/.test(code) ? 'dispatch.err.invalid' : 'dispatch.err.failed'), { tone: 'bad' })
    return error
  } finally {
    busy.value = false
  }
}

async function onSave(values: TierValues) {
  const failure = await save((draft) => {
    const at = values.key ? draft.tiers.findIndex((x) => x.key === values.key) : -1
    if (at >= 0) draft.tiers[at] = values
    // 编辑期间这一档在别处被删了：自定义档当新的一档存。
    else draft.tiers.push(RECOMMENDED.includes(values.key) ? values : { ...values, key: '' })
    if (!values.agent && draft.defaultTier === values.key) draft.defaultTier = ''
  }, t('dispatch.saved'))
  if (!failure) closeEdit()
}
function closeEdit() {
  editing.value = null
  settle()
}
const toggleDefault = (key: string) => save((draft) => { draft.defaultTier = draft.defaultTier === key ? '' : key }, t('dispatch.saved'))

async function onDelete() {
  const tier = deleting.value
  if (!tier) return
  const failure = await save((draft) => {
    draft.tiers = draft.tiers.filter((x) => x.key !== tier.key)
    if (draft.defaultTier === tier.key) draft.defaultTier = ''
  }, t('dispatch.deleted', { name: tierName(tier) }))
  if (failure && errorCode(failure) === 'tier_in_use') {
    const refs = failure instanceof ToolError ? failure.data?.references : undefined
    inUse.value = Array.isArray(refs) ? refs as TierReference[] : []
  } else closeDelete()
}
function closeDelete() {
  if (busy.value) return
  deleting.value = null
  inUse.value = null
  settle()
}
const inUseText = computed(() => {
  const names = [...new Set((inUse.value ?? []).map((ref) => ref.name?.trim()).filter(Boolean))]
  return names.length ? t('dispatch.inUse', { names: names.join(locale.value === 'en' ? ', ' : '、') }) : t('dispatch.inUseUnnamed')
})

// ── 每行的 ⋯ ──
const menu = ref<{ tier: Tier; style: Record<string, string> } | null>(null)
let opener: HTMLElement | null = null
const menuItems = computed(() => {
  const tier = menu.value?.tier
  if (!tier) return []
  return [
    { id: 'edit', label: t('dispatch.edit'), run: () => { editing.value = { tier, saved: true } } },
    ...(tier.agent ? [{ id: 'default', label: t(policy.value?.defaultTier === tier.key ? 'dispatch.unsetDefault' : 'dispatch.setDefault'), run: () => { void toggleDefault(tier.key) } }] : []),
    { id: 'delete', label: t('dispatch.delete'), run: () => { deleting.value = tier } },
  ]
})
const outside = (event: Event) => { if (!(event.target as HTMLElement).closest?.('.dp-menu, .dp-more')) closeMenu() }
function closeMenu() {
  menu.value = null
  removeEventListener('pointerdown', outside, true)
  removeEventListener('scroll', closeMenu, true)
  removeEventListener('resize', closeMenu)
}
async function openMenu(event: MouseEvent, tier: Tier) {
  if (menu.value) return closeMenu()
  opener = event.currentTarget as HTMLElement
  const box = opener.getBoundingClientRect()
  const up = innerHeight - box.bottom < 130
  menu.value = { tier, style: { right: `${document.documentElement.clientWidth - box.right}px`, ...(up ? { bottom: `${innerHeight - box.top + 4}px` } : { top: `${box.bottom + 4}px` }) } }
  addEventListener('pointerdown', outside, true)
  addEventListener('scroll', closeMenu, true)
  addEventListener('resize', closeMenu)
  await nextTick()
  root.value?.querySelector<HTMLElement>('.dp-menu button')?.focus()
}
function choose(run: () => void) {
  closeMenu()
  opener?.focus()
  run()
}
function onMenuKey(event: KeyboardEvent) {
  const items = [...(event.currentTarget as HTMLElement).querySelectorAll('button')]
  const step = { ArrowDown: 1, ArrowUp: -1 }[event.key]
  if (step) items[(items.indexOf(document.activeElement as HTMLButtonElement) + step + items.length) % items.length].focus()
  else if (event.key === 'Escape') { closeMenu(); opener?.focus() } else if (event.key === 'Tab') return closeMenu()
  else return
  event.preventDefault()
}

// ── 排序：拖动手柄，或焦点在手柄上按上下键 ──
const dragging = ref('')
const drop = ref<{ key: string; after: boolean } | null>(null)
async function moveTo(key: string, index: number) {
  const from = tiers.value.findIndex((x) => x.key === key)
  if (from < 0 || index < 0 || index >= tiers.value.length || index === from) return
  const name = tierName(tiers.value[from])
  await save((draft) => { draft.tiers.splice(index, 0, ...draft.tiers.splice(from, 1)) }, t('dispatch.moved', { name, n: index + 1 }))
  await nextTick()
  root.value?.querySelector<HTMLElement>(`[data-grip="${key}"]`)?.focus()
}
function onDragStart(event: DragEvent, key: string) {
  dragging.value = key
  event.dataTransfer?.setData('text/plain', key)
}
function onDragOver(event: DragEvent, key: string) {
  if (!dragging.value) return
  event.preventDefault()
  const box = (event.currentTarget as HTMLElement).getBoundingClientRect()
  drop.value = { key, after: event.clientY > box.top + box.height / 2 }
}
function onDrop() {
  const key = dragging.value
  const to = drop.value
  dragging.value = ''
  drop.value = null
  if (!key || !to || to.key === key) return
  const rest = tiers.value.map((x) => x.key).filter((x) => x !== key)
  void moveTo(key, rest.indexOf(to.key) + (to.after ? 1 : 0))
}

defineExpose({ load })
</script>

<template>
  <div ref="root" class="dp" data-testid="dispatch-view">
    <KEmpty v-if="denied" :title="t('dispatch.permission')" data-testid="dispatch-permission">
      <template #actions><KButton data-testid="dispatch-allow" @click="emit('openSettings')">{{ t('dispatch.allow') }}</KButton></template>
    </KEmpty>
    <KFailed v-else-if="failed" :message="t('dispatch.loadFailed')" :retry-label="t('actionInsights.retry')" @retry="load" />
    <div v-else-if="!policy" class="dp-loading">{{ t('actionInsights.loading') }}</div>
    <template v-else>
      <header class="dp-bar">
        <h3>{{ t('actionInsights.tab.dispatch') }}</h3>
        <KButton size="sm" variant="primary" :disabled="atLimit" :title="atLimit ? t('dispatch.addLimit', { n: maxTiers }) : undefined" data-testid="dispatch-add" @click="editing = { tier: blank(), saved: false }">{{ t('dispatch.add') }}</KButton>
      </header>
      <div class="dp-scroll">
        <div v-if="tiers.length" role="table" :aria-label="t('actionInsights.tab.dispatch')">
          <div class="dp-row dp-head" role="row">
            <span role="columnheader" /><span v-for="c in (['name', 'agent', 'model', 'effort', 'machines'] as const)" :key="c" role="columnheader">{{ t(`dispatch.col.${c}`) }}</span><span role="columnheader" />
          </div>
          <div
            v-for="(tier, index) in tiers" :key="tier.key" class="dp-row" role="row" data-testid="dispatch-row" :data-key="tier.key"
            :class="{ 'is-drag': dragging === tier.key, 'is-before': drop?.key === tier.key && !drop.after, 'is-after': drop?.key === tier.key && drop.after }"
            @dragover="onDragOver($event, tier.key)" @drop.prevent="onDrop"
          >
            <span role="cell" class="dp-grip-cell"><button
              type="button" class="dp-icon dp-grip" draggable="true" :data-grip="tier.key" :title="t('dispatch.reorderHint')" :aria-label="t('dispatch.reorder', { name: tierName(tier) })"
              @keydown.up.prevent="moveTo(tier.key, index - 1)" @keydown.down.prevent="moveTo(tier.key, index + 1)" @dragstart="onDragStart($event, tier.key)" @dragend="dragging = ''; drop = null"
            ><i class="k-ico" :style="{ '--src': `url(&quot;${grip}&quot;)` }" aria-hidden="true" /></button></span>
            <span role="cell" class="dp-name">
              <span><b>{{ tierName(tier) }}</b> <KTag v-if="policy.defaultTier === tier.key" tone="info" small>{{ t('dispatch.default') }}</KTag></span>
              <small :title="tierDesc(policy, tier.key, tier.description)">{{ tierDesc(policy, tier.key, tier.description) }}</small>
            </span>
            <template v-if="tier.agent">
              <span role="cell">{{ tier.agent }}</span>
              <span role="cell">{{ tier.model ? modelName(tier.model, tier.modelLabel) : '—' }}</span>
              <span role="cell">{{ effortName(tier.effort) || '—' }}</span>
              <span role="cell" class="dp-avail" :class="{ 'is-bad': availability(tier).bad }" :title="availability(tier).detail || undefined" data-testid="dispatch-avail">{{ availability(tier).text }}</span>
            </template>
            <span v-else role="cell" class="dp-unset">{{ t('dispatch.notConfigured') }}</span>
            <span role="cell" class="dp-act"><button type="button" class="dp-icon dp-more" aria-haspopup="menu" :aria-expanded="menu?.tier.key === tier.key" :aria-label="t('dispatch.more', { name: tierName(tier) })" data-testid="dispatch-more" @click="openMenu($event, tier)"><i class="k-ico" :style="{ '--src': `url(&quot;${more}&quot;)` }" aria-hidden="true" /></button></span>
          </div>
        </div>
        <KEmpty v-else class="dp-empty" :title="t('dispatch.empty')">
          <template #actions><KButton @click="editing = { tier: blank(), saved: false }">{{ t('dispatch.add') }}</KButton></template>
        </KEmpty>
        <section v-if="recommended.length" data-testid="dispatch-recommended">
          <button type="button" class="dp-fold" :aria-expanded="showRecommended || !tiers.length" @click="showRecommended = !showRecommended">{{ t('dispatch.recommended', { n: recommended.length }) }}<i aria-hidden="true">▸</i></button>
          <div v-for="key in (showRecommended || !tiers.length ? recommended : [])" :key="key" class="dp-rec">
            <span class="dp-name"><b>{{ tierName(blank(key)) }}</b><small>{{ tierDesc(policy, key) }}</small></span>
            <KButton size="sm" :disabled="atLimit" @click="editing = { tier: blank(key), saved: false }">{{ t('dispatch.pickAgent') }}</KButton>
          </div>
        </section>
      </div>
    </template>

    <div v-if="menu" class="dp-menu" role="menu" :style="menu.style" @keydown="onMenuKey">
      <button v-for="item in menuItems" :key="item.id" type="button" role="menuitem" :class="{ 'is-bad': item.id === 'delete' }" :data-testid="`dispatch-menu-${item.id}`" @click="choose(item.run)">{{ item.label }}</button>
    </div>
    <TierDialog v-if="editing && policy" :app="app" :policy="policy" :tier="editing.tier" :saved="editing.saved" :busy="busy" @close="closeEdit" @save="onSave" />
    <KDialog :open="!!deleting" :title="deleting ? t(inUse ? 'dispatch.inUseTitle' : 'dispatch.deleteTitle', { name: tierName(deleting) }) : ''" :close-label="t('dispatch.close')" @close="closeDelete">
      <p class="dp-line" data-testid="dispatch-delete-text">{{ inUse ? inUseText : t(policy?.defaultTier === deleting?.key ? 'dispatch.deleteLineDefault' : 'dispatch.deleteLine') }}</p>
      <template #footer>
        <KButton v-if="inUse" data-testid="dispatch-got-it" @click="closeDelete">{{ t('dispatch.gotIt') }}</KButton>
        <template v-else>
          <KButton :disabled="busy" @click="closeDelete">{{ t('dispatch.cancel') }}</KButton>
          <KButton variant="danger" :disabled="busy" data-testid="dispatch-delete" @click="onDelete">{{ t('dispatch.delete') }}</KButton>
        </template>
      </template>
    </KDialog>
  </div>
</template>

<style scoped>
.dp { display: flex; flex-direction: column; flex: 1 1 auto; min-height: 0; }
.dp-loading { padding: 24px 16px; color: var(--k-text-3); font-size: 13px; }
.dp-bar { display: flex; flex: none; align-items: center; justify-content: space-between; gap: 12px; padding: 12px 16px; }
.dp-bar h3 { margin: 0; font-size: 14px; font-weight: 600; }
.dp-scroll { flex: 1 1 auto; min-height: 0; overflow-y: auto; border-top: var(--k-bw) solid var(--k-line); }
.dp-row { display: grid; grid-template-columns: 28px minmax(150px, 2fr) minmax(80px, .8fr) minmax(100px, 1fr) minmax(56px, .5fr) minmax(100px, .8fr) 32px; align-items: center; gap: 10px; padding: 9px 16px 9px 8px; border-bottom: var(--k-bw) solid var(--k-line-2); font-size: 13px; }
.dp-row > span { min-width: 0; overflow-wrap: anywhere; }
.dp-row:not(.dp-head):hover { background: var(--k-surface-2); }
.dp-head { position: sticky; top: 0; z-index: 1; padding-block: 7px; background: var(--k-surface); color: var(--k-text-3); font-size: 12px; }
.dp-row.is-drag { opacity: .45; }
.dp-row.is-before { box-shadow: inset 0 2px 0 var(--k-accent-solid); }
.dp-row.is-after { box-shadow: inset 0 -2px 0 var(--k-accent-solid); }
.dp-icon { display: grid; place-items: center; width: 28px; height: 28px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--k-text-3); cursor: pointer; }
.dp-icon:hover { background: var(--k-line-2); color: var(--k-text); }
.dp-grip { cursor: grab; }
.dp-name { display: grid; gap: 1px; min-width: 0; }
.dp-name b { font-weight: 600; }
.dp-name small { overflow: hidden; color: var(--k-text-3); font-size: 12px; text-overflow: ellipsis; white-space: nowrap; }
.dp-unset { grid-column: 3 / 7; color: var(--k-warn); }
.dp-avail { color: var(--k-text-2); }
.dp-avail.is-bad { color: var(--k-warn); }
.dp-empty { padding-block: 40px 20px; }
.dp-fold { display: flex; align-items: center; gap: 6px; margin: 8px 10px; padding: 4px 6px; border: 0; background: none; color: var(--k-text-2); font-size: 13px; cursor: pointer; }
.dp-fold i { font-style: normal; transition: transform .15s; }
.dp-fold[aria-expanded='true'] i { transform: rotate(90deg); }
.dp-rec { display: grid; grid-template-columns: minmax(0, 1fr) auto; align-items: center; gap: 12px; padding: 8px 16px; font-size: 13px; }
.dp-menu { position: fixed; z-index: 5; display: grid; min-width: 120px; padding: 5px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); }
.dp-menu button { min-height: 32px; padding: 0 10px; border: 0; border-radius: 7px; background: none; font-size: 13px; text-align: left; cursor: pointer; }
.dp-menu button:hover, .dp-menu button:focus-visible { background: var(--k-accent-bg); }
.dp-menu .is-bad { color: var(--k-bad); }
.dp-line { margin: 0; line-height: 1.7; overflow-wrap: anywhere; }
@media (prefers-reduced-motion: reduce) { .dp-fold i { transition: none; } }
@media (max-width: 760px) {
  .dp-head { display: none; }
  .dp-row { grid-template-columns: 28px auto auto auto minmax(0, 1fr) 32px; gap: 3px 10px; }
  .dp-grip-cell { grid-area: 1 / 1; }
  .dp-row > .dp-name { grid-area: 1 / 2 / 2 / 6; }
  .dp-act { grid-area: 1 / 6; }
  .dp-row > span:not(.dp-grip-cell, .dp-name, .dp-act) { grid-row: 2; font-size: 12.5px; }
  .dp-row > span:nth-child(3):not(.dp-act, .dp-unset) { grid-column: 2; }
  .dp-row > span:nth-child(4):not(.dp-act, .dp-unset) { grid-column: 3; }
  .dp-row > span:nth-child(5):not(.dp-act, .dp-unset) { grid-column: 4; }
  .dp-row > span:nth-child(6):not(.dp-act, .dp-unset) { grid-column: 5; }
  .dp-row > .dp-unset { grid-column: 2 / 6; }
}
</style>
