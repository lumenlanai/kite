<script setup lang="ts">
// 产品交付，一层只回答一层的问题：首页是总体情况和要我管的事；点入口看正在做、要求、交付物或验收；再点一条看它的来龙去脉。
// 宽屏整页高度固定，里层只有表格体滚动；窄屏整页滚动。新建与编辑都在弹框里；结果用浮层提示。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { KMain, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KSelect, KShell, KToast } from '../../packages/kite-app-ui/src'
import icon from './icons/delivery.svg'
import back from './icons/back.svg'
import moreIcon from './icons/more.svg'
import plus from './icons/plus.svg'
import refresh from './icons/refresh.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { narrow } from './narrow'
import { ENTRY, MOOD, homeOf, unfold, type Entry } from './home'
import type { DeliveryAct, DeliveryChoices, DeliveryDependency, DeliveryOpen, DeliveryProduct, DeliveryRound, DeliverySave, ItemStatus } from './types'
import DeliveryCandidateDialog from './DeliveryCandidateDialog.vue'
import DeliveryCenter from './DeliveryCenter.vue'
import DeliveryDependencies from './DeliveryDependencies.vue'
import DeliveryDetail from './DeliveryDetail.vue'
import DeliveryEnvironmentDialog from './DeliveryEnvironmentDialog.vue'
import DeliveryFixesDialog from './DeliveryFixesDialog.vue'
import DeliveryHome from './DeliveryHome.vue'
import DeliveryProductDialog from './DeliveryProductDialog.vue'
import DeliveryRoundDialog from './DeliveryRoundDialog.vue'
import DeliverySessionsDialog from './DeliverySessionsDialog.vue'
import DeliveryTable, { type Kind, type Tab } from './DeliveryTable.vue'
import DeliveryWaitingDialog from './DeliveryWaitingDialog.vue'
import { byRole, count, lost, moveOf, type Waiting } from './work'
import './delivery.css'

const props = defineProps<{
  products: DeliveryProduct[]
  choices: DeliveryChoices
  /** 有必需的依赖没就绪时给出：内容区换成依赖清单。 */
  dependencies?: DeliveryDependency[]
  /** 当前打开的地址能不能连接账号。 */
  canConnect?: boolean
  busy?: boolean
  /** 首页的版式 */
  layout: 'ring' | 'steps'
}>()
const emit = defineEmits<{ act: [act: DeliveryAct]; save: [value: DeliverySave]; open: [x: DeliveryOpen]; dependency: [id: string]; refresh: [] }>()
const productId = defineModel<string>('product', { default: '' })
const version = defineModel<string>('version', { default: '' })

const cur = computed(() => props.products.find((p) => p.id === productId.value) ?? props.products[0])
const ver = computed(() => cur.value?.versions.find((v) => v.version === version.value) ?? cur.value?.versions[0])
const facts = computed(() => {
  const v = ver.value
  if (!v) return ''
  if (v.superseded) return t('delivery.head.superseded')
  if (v.releasedAt) return t('delivery.head.released', { at: lt(v.releasedAt) })
  return v.candidate ? t('delivery.head.candidate', { c: v.candidate, at: lt(v.candidateAt) }) : t('delivery.head.noCandidate')
})
const homes = computed(() => new Map(props.products.map((p) => [p.id, homeOf(p.versions[0])])))
const move = computed(() => ver.value && moveOf(ver.value))
const todos = computed(() => (ver.value ? homeOf(ver.value).todos : []))

// ── 在首页还是哪个入口里 ──
const layer = ref<Entry>()
const TABS: Record<Entry, Tab[]> = { sessions: [], reqs: ['reqs', 'fixes'], output: ['output'], accept: ['items', 'history'] }
const tab = ref<Tab>('reqs')
const kind = ref<Kind>('pulls')
const status = ref('')
const picked = ref('')
const reqId = ref('')
const requirement = computed(() => ver.value?.requirements.find((r) => r.id === reqId.value))
const root = ref<HTMLElement>()
const body = ref<HTMLElement>()
const tile = (e: Entry) => root.value?.querySelector<HTMLElement>(`[data-entry='${e}']`)
function aim(e: Entry) {
  tab.value = TABS[e][0] ?? 'reqs'
  kind.value = ver.value?.candidate && ver.value.packages.length ? 'packages' : 'pulls'
  status.value = ''
  reqId.value = ''
  layer.value = e
}
async function enter(e: Entry) {
  const from = tile(e)?.getBoundingClientRect()
  aim(e)
  await nextTick()
  if (narrow.value) scrollTo(0, 0)
  if (from && root.value && body.value) unfold(root.value, from, body.value.getBoundingClientRect())
  root.value?.querySelector<HTMLElement>('[data-testid=layer-back]')?.focus({ preventScroll: true })
}
async function leave() {
  const e = layer.value
  const from = body.value?.getBoundingClientRect()
  layer.value = undefined
  reqId.value = ''
  await nextTick()
  if (narrow.value) scrollTo(0, 0)
  const el = e && tile(e)
  if (!el || !from || !root.value) return
  unfold(root.value, from, el.getBoundingClientRect())
  el.focus({ preventScroll: true })
}
const LAYER = { sessions: 'delivery.entry.sessions', reqs: 'delivery.tab.reqs', output: 'delivery.tab.output', accept: 'delivery.tab.items' } as const
const line = computed(() => {
  const v = ver.value
  if (!v || !layer.value) return ''
  const said = homeOf(v).entries[layer.value]
  if (layer.value === 'sessions') {
    if (lost(v, 'kite')) return ''
    const dev = byRole(v, 'dev')
    const wait = count(dev, 'waiting')
    const run = count(dev, 'running')
    return [run ? t('delivery.center.running', { n: run }) : t('delivery.center.idle'), wait ? t('delivery.center.waiting', { n: wait }) : ''].filter(Boolean).join(' · ')
  }
  if (layer.value === 'output') return facts.value
  return said === '—' ? '' : said
})
watch(() => `${cur.value?.id}/${ver.value?.version}/${ver.value?.step}`, () => { layer.value = undefined; reqId.value = '' })
watch(() => cur.value?.id, () => { picked.value = '' })
const away = ref(false)
const look = () => { away.value = document.hidden }
onMounted(() => document.addEventListener('visibilitychange', look))
onBeforeUnmount(() => document.removeEventListener('visibilitychange', look))
let scrolled = 0
async function show(id: string) {
  if (id) scrolled = scrollY
  reqId.value = id
  await nextTick()
  if (narrow.value) scrollTo(0, id ? 0 : scrolled)
}
function tally(s: ItemStatus) {
  tab.value = 'items'
  status.value = s
}

type Dialog = '' | 'add' | 'edit' | 'candidate' | 'environment' | 'fixes' | 'waiting' | 'sessions'
const dialog = ref<Dialog>('')
const round = ref<DeliveryRound>()
const menu = ref(false)
const DIALOG: Partial<Record<DeliveryAct, Dialog>> = { mapProjects: 'edit', enterCandidate: 'candidate', enterEnvironment: 'environment', recordFixes: 'fixes', createFix: 'fixes' }
function run(act: DeliveryAct) {
  const d = DIALOG[act]
  if (d) dialog.value = d
  else emit('act', act)
}
function handle(x: Waiting) {
  dialog.value = ''
  if (x.act) run(x.act)
  else emit('open', x.sessionId ? { kind: 'session', id: x.sessionId } : { kind: 'todo', id: x.id })
}
function save(value: DeliverySave) {
  dialog.value = ''
  emit('save', value)
}
function pick(id: string) {
  picked.value = id
  aim('sessions')
  dialog.value = ''
}
function open(x: DeliveryOpen) {
  dialog.value = ''
  menu.value = false
  emit('open', x)
}
watch(() => [cur.value?.id, ver.value?.version, props.dependencies], () => { dialog.value = ''; round.value = undefined })
</script>

<template>
  <div ref="root" class="delivery-root" :class="{ 'is-away': away }" data-testid="delivery-page">
    <KShell>
      <KRail :model-value="dependencies ? '' : cur?.id" :label="t('delivery.rail.products')" @update:model-value="productId = $event">
        <KRailHead :title="t('delivery.name')" :icon="icon" />
        <KRailGroup :label="t('delivery.rail.products')" :count="products.length" />
        <KRailItem v-for="p in products" :key="p.id" :value="p.id" :selectable="!dependencies">
          {{ lt(p.name) }}
          <template #meta><span class="delivery-mood" :data-mood="homes.get(p.id)!.mood"><b v-if="homes.get(p.id)!.todos.length && !dependencies">{{ homes.get(p.id)!.todos.length }}</b><i class="k-ico" :style="iconSrc(MOOD[homes.get(p.id)!.mood])" role="img" :aria-label="homes.get(p.id)!.title" :title="homes.get(p.id)!.title"></i></span></template>
        </KRailItem>
        <button type="button" class="delivery-add" :disabled="!!dependencies" data-testid="delivery-add" @click="dialog = 'add'">
          <span class="k-ico" :style="iconSrc(plus)" aria-hidden="true"></span>{{ t('delivery.add') }}
        </button>
      </KRail>

      <KMain>
        <DeliveryDependencies v-if="dependencies" :items="dependencies" :can-connect="canConnect !== false" @act="emit('dependency', $event)" />
        <DeliveryHome v-else-if="!cur || !ver || !move" :layout="layout" @add="dialog = 'add'" />
        <template v-else>
          <KMainHead :title="lt(cur.name)">
            <span class="delivery-pick">
              <KSelect :model-value="cur.id" :options="products.map((p) => ({ value: p.id, label: lt(p.name) }))" :label="t('delivery.product')" @update:model-value="productId = $event" />
            </span>
            <KSelect :model-value="ver.version" :options="cur.versions.map((v) => ({ value: v.version, label: v.version }))" :label="t('delivery.version')" data-testid="delivery-version" @update:model-value="version = $event" />
            <span class="delivery-facts"></span>
            <template #actions>
              <button type="button" class="delivery-icon delivery-wideonly" :title="t('delivery.refresh')" :aria-label="t('delivery.refresh')" data-testid="delivery-refresh" @click="emit('refresh')">
                <span class="k-ico" :style="iconSrc(refresh)" aria-hidden="true"></span>
              </button>
              <div class="delivery-menu" @keydown.esc="menu = false">
                <button type="button" class="delivery-icon" :aria-label="t('delivery.more')" :aria-expanded="menu" data-testid="delivery-menu" @click="menu = !menu"><span class="k-ico" :style="iconSrc(moreIcon)" aria-hidden="true"></span></button>
                <ul v-if="menu" @click="menu = false">
                  <li><button type="button" @click="open({ kind: 'link' })">{{ t('delivery.link') }}</button></li>
                  <li><button type="button" data-testid="delivery-settings" @click="dialog = 'edit'">{{ t('delivery.settings') }}</button></li>
                  <li class="delivery-narrowonly"><button type="button" @click="dialog = 'add'">{{ t('delivery.add') }}</button></li>
                  <li class="delivery-narrowonly"><button type="button" @click="emit('refresh')">{{ t('delivery.refresh') }}</button></li>
                </ul>
              </div>
            </template>
          </KMainHead>
          <div ref="body" class="delivery-body">
            <DeliveryHome v-if="!layer" :version="ver" :layout="layout" :busy="busy" @enter="enter" @act="run" @handle="handle" @all="dialog = 'waiting'" />
            <template v-else>
              <DeliveryDetail v-if="requirement" :version="ver" :requirement="requirement" @back="show('')" @open="open" />
              <template v-else>
                <header class="delivery-layer" data-testid="delivery-layer">
                  <button type="button" class="delivery-icon" :title="t('delivery.back')" :aria-label="t('delivery.back')" data-testid="layer-back" @click="leave"><i class="k-ico" :style="iconSrc(back)" aria-hidden="true"></i></button>
                  <i class="k-ico" :style="iconSrc(ENTRY[layer])" aria-hidden="true"></i><h3>{{ t(LAYER[layer]) }}</h3><p data-testid="layer-line">{{ line }}</p>
                </header>
                <DeliveryCenter
                  v-if="layer === 'sessions' || (layer === 'accept' && ver.items.length)" v-model:picked="picked" :version="ver" :view="layer === 'accept' ? 2 : move.phase === 0 ? 0 : 1" :move="move" :moved="false" :busy="busy"
                  @act="run" @open="open({ kind: 'session', id: $event })" @all="dialog = 'sessions'" @link="open({ kind: 'link' })" @status="tally"
                />
                <DeliveryTable v-if="layer !== 'sessions'" v-model:tab="tab" v-model:kind="kind" v-model:status="status" :version="ver" :only="TABS[layer]" @requirement="show" @round="round = $event" @open="open" @retry="run('retry')" />
              </template>
            </template>
          </div>
        </template>
      </KMain>
    </KShell>

    <DeliveryProductDialog :open="dialog === 'add' || dialog === 'edit'" :product="dialog === 'edit' ? cur : undefined" :choices="choices" @close="dialog = ''" @save="save" />
    <template v-if="ver && cur">
      <DeliveryCandidateDialog :open="dialog === 'candidate'" :version="ver.version" @close="dialog = ''" @save="save" />
      <DeliveryEnvironmentDialog :open="dialog === 'environment'" :url="cur.environmentUrl" @close="dialog = ''" @save="save" />
      <DeliveryFixesDialog :open="dialog === 'fixes'" :version="ver" @close="dialog = ''" @save="save" />
      <DeliveryWaitingDialog :open="dialog === 'waiting'" :items="todos" @close="dialog = ''" @handle="handle" />
      <DeliverySessionsDialog :open="dialog === 'sessions'" :version="ver" @close="dialog = ''" @pick="pick" @session="open({ kind: 'session', id: $event })" @link="open({ kind: 'link' })" />
      <DeliveryRoundDialog :round="round" @close="round = undefined" />
    </template>
    <KToast />
  </div>
</template>
