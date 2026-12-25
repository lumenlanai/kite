<script setup lang="ts">
// 产品交付，一层只回答一层的问题：首页是总体情况和要我管的事；点入口看正在做、要求、交付物或验收；再点一条看细节。
// 停在哪一层由外面写进地址。宽屏整页高度固定，里层只有清单滚动；窄屏整页滚动。新建与编辑都在弹框里；结果用浮层提示。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { KButton, KMain, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KSelect, KShell, KToast } from '../../packages/kite-app-ui/src'
import icon from './icons/delivery.svg'
import road from './icons/journey.svg'
import moreIcon from './icons/more.svg'
import plus from './icons/plus.svg'
import refresh from './icons/refresh.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { stopsOf } from './journey'
import { narrow } from './narrow'
import { homeOf, moodIcon, still, unfold, type HomeTodo } from './home'
import type { DeliveryAct, DeliveryChoices, DeliveryOpen, DeliveryPlace, DeliveryProduct, Place, SaveDelivery } from './types'
import DeliveryBlank from './DeliveryBlank.vue'
import DeliveryCandidateDialog from './DeliveryCandidateDialog.vue'
import DeliveryDetail from './DeliveryDetail.vue'
import DeliveryEnvironmentDialog from './DeliveryEnvironmentDialog.vue'
import DeliveryFixesDialog from './DeliveryFixesDialog.vue'
import DeliveryHome from './DeliveryHome.vue'
import DeliveryJourney from './DeliveryJourney.vue'
import DeliveryProductDialog from './DeliveryProductDialog.vue'
import DeliveryRemoveDialog from './DeliveryRemoveDialog.vue'
import DeliveryRoundPage from './DeliveryRoundPage.vue'
import DeliverySessionPage from './DeliverySessionPage.vue'
import DeliverySessions from './DeliverySessions.vue'
import DeliveryTable from './DeliveryTable.vue'
import DeliveryTrail from './DeliveryTrail.vue'
import DeliveryWaitingDialog from './DeliveryWaitingDialog.vue'
import { forget } from './scroll'
import './delivery.css'

const props = defineProps<{
  products: DeliveryProduct[]
  choices: DeliveryChoices
  /** 还不知道有哪些产品：正在读，或没读到 */
  state?: 'loading' | 'failed'
  busy?: boolean
  /** 现在停在哪里；由外面写进地址 */
  place: DeliveryPlace
  save: SaveDelivery
}>()
const emit = defineEmits<{
  act: [act: DeliveryAct]; open: [x: DeliveryOpen]; refresh: []; /** 打开了产品设置：要给出可选的项目 */ pick: []
  /** 往里走一步（可以后退）；原地换页签、筛选；退回上一处，没有上一处时去给出的这一处 */
  go: [p: DeliveryPlace]; swap: [p: DeliveryPlace]; back: [p: DeliveryPlace]
}>()

const cur = computed(() => props.products.find((p) => p.id === props.place.product) ?? props.products[0])
const ver = computed(() => cur.value?.versions.find((v) => v.version === props.place.version) ?? cur.value?.versions[0])
const homes = computed(() => new Map(props.products.map((p) => [p.id, homeOf(p.versions[0])])))
const todos = computed(() => (ver.value ? homeOf(ver.value).todos : []))

// ── 停在哪一层 ──
const at = computed<DeliveryPlace>(() => ({ ...props.place, product: cur.value?.id ?? '', version: ver.value?.version ?? '' }))
const page = computed(() => props.place.page)
const home = computed<DeliveryPlace>(() => ({ product: at.value.product, version: at.value.version }))
const enter = (p: Place, id?: string) => emit('go', { ...home.value, page: p, id })
const pick = (id: string) => emit('go', { ...at.value, id })
const swap = (p: Partial<DeliveryPlace>) => emit('swap', { ...at.value, ...p })
const requirement = computed(() => (page.value === 'reqs' ? ver.value?.requirements.find((r) => r.id === props.place.id) : undefined))
const session = computed(() => (page.value === 'sessions' && !ver.value?.denied?.sessions && ver.value?.failed?.kite !== true ? ver.value?.sessions.find((s) => s.id === props.place.id) : undefined))
const round = computed(() => (page.value === 'accept' && ver.value?.failed?.flicker !== true ? ver.value?.history.find((r) => r.id === props.place.id) : undefined))
const stops = computed(() => (cur.value ? stopsOf(cur.value) : []))
/** 只有一个版本时不画来时路；还没取到时先占着位置 */
const trail = computed(() => !!cur.value && (stops.value.length > 1 || !!cur.value.journey.loading || !!cur.value.journey.failed))
const latest = computed(() => cur.value?.versions[0].version ?? '')
const openVersion = (version: string) => emit('go', { product: at.value.product, version })
const leave = () => emit('back', home.value)
const up = () => emit('back', { ...at.value, id: undefined })

const root = ref<HTMLElement>()
const body = ref<HTMLElement>()
const tile = (e?: Place) => root.value?.querySelector<HTMLElement>(`[data-entry='${e}']`)
// 进出里层：从入口那一块展开，回来时收回去；用后退键也一样
watch(page, async (now, was) => {
  const from = (was ? body.value : tile(now))?.getBoundingClientRect()
  const under = was ? undefined : still(root.value?.querySelector<HTMLElement>('.dh'))
  if (!now) forget()
  await nextTick()
  if (!now && narrow.value) scrollTo(0, 0)
  const el = now ? body.value : tile(was)
  if (from && root.value && el && !!now !== !!was) unfold(root.value, from, el.getBoundingClientRect(), under)
  if (!now) el?.focus({ preventScroll: true })
})
watch([page, () => props.place.id], async ([p], [was]) => {
  // 历程里换一站只换选中的内容，焦点留在原处
  if (p === 'journey' && was === 'journey') return
  await nextTick()
  if (p) root.value?.querySelector<HTMLElement>('[data-testid=layer-back]')?.focus({ preventScroll: true })
  if (narrow.value && (requirement.value || round.value || p === 'journey')) scrollTo(0, 0)
})
const away = ref(false)
const glance = () => { away.value = document.hidden }
onMounted(() => document.addEventListener('visibilitychange', glance))
onBeforeUnmount(() => document.removeEventListener('visibilitychange', glance))

type Dialog = '' | 'add' | 'edit' | 'candidate' | 'environment' | 'fixes' | 'waiting' | 'remove'
const dialog = ref<Dialog>('')
const menu = ref(false)
const DIALOG: Partial<Record<DeliveryAct, Dialog>> = { mapProjects: 'edit', connectRepo: 'edit', enterCandidate: 'candidate', enterEnvironment: 'environment', recordFixes: 'fixes', createFix: 'fixes' }
watch(dialog, (d) => { if (d === 'add' || d === 'edit') emit('pick') })
function run(act: DeliveryAct) {
  const d = DIALOG[act]
  if (d) dialog.value = d
  else emit('act', act)
}
function handle(x: HomeTodo) {
  dialog.value = ''
  if (x.go) enter(x.go.page, x.go.id)
  else if (x.act) run(x.act)
  else if (x.label) emit('open', x.sessionId ? { kind: 'session', id: x.sessionId } : { kind: 'todo', id: x.id })
}
function open(x: DeliveryOpen) {
  dialog.value = ''
  menu.value = false
  emit('open', x)
}
// 逐项比较：同一版只是内容更新时，不关掉打开着的弹框
watch([() => cur.value?.id, () => ver.value?.version], () => { dialog.value = '' })
</script>

<template>
  <div ref="root" class="delivery-root" :class="{ 'is-away': away }" data-testid="delivery-page">
    <KShell>
      <KRail :model-value="cur?.id" :label="t('delivery.rail.products')" @update:model-value="emit('go', { product: $event, version: '' })">
        <KRailHead :title="t('delivery.name')" :icon="icon" />
        <KRailGroup :label="t('delivery.rail.products')" :count="state ? undefined : products.length" />
        <KRailItem v-for="p in products" :key="p.id" :value="p.id">
          {{ lt(p.name) }}
          <template v-if="p.versions[0].loading" #trail><span class="delivery-mood"><i class="delivery-bone" aria-hidden="true"></i></span></template>
          <template v-else #trail><span class="delivery-mood" :data-mood="homes.get(p.id)!.mood"><b v-if="homes.get(p.id)!.todos.some((x) => x.title)">{{ homes.get(p.id)!.todos.length }}{{ p.versions[0].todosMore ? '+' : '' }}</b><i class="k-ico" :style="iconSrc(moodIcon(homes.get(p.id)!))" role="img" :aria-label="homes.get(p.id)!.title" :title="homes.get(p.id)!.title"></i></span></template>
        </KRailItem>
        <button type="button" class="delivery-add" :disabled="!!state" data-testid="delivery-add" @click="dialog = 'add'">
          <span class="k-ico" :style="iconSrc(plus)" aria-hidden="true"></span>{{ t('delivery.add') }}
        </button>
      </KRail>

      <KMain>
        <div v-if="state" class="delivery-body" data-testid="delivery-state"><div v-if="state === 'loading'" class="delivery-bones" aria-busy="true"><i v-for="x in 7" :key="x" class="delivery-bone"></i></div><DeliveryBlank v-else page="output" :text="t('delivery.cant', { source: t('delivery.source.settings') })"><KButton @click="emit('act', 'retry')">{{ t('delivery.act.retry') }}</KButton></DeliveryBlank></div>
        <DeliveryHome v-else-if="!cur || !ver" @add="dialog = 'add'" />
        <template v-else>
          <KMainHead :title="lt(cur.name)">
            <span class="delivery-pick">
              <KSelect :model-value="cur.id" :options="products.map((p) => ({ value: p.id, label: lt(p.name) }))" :label="t('delivery.product')" @update:model-value="emit('go', { product: $event, version: '' })" />
            </span>
            <button v-if="!ver.loading && ver.version" type="button" class="delivery-version" :aria-label="t('delivery.journey.open', { v: ver.version })" :title="t('delivery.journey')" :aria-current="page === 'journey' ? 'page' : undefined" data-entry="journey" data-testid="delivery-version" @click="page === 'journey' ? leave() : enter('journey')"><i class="k-ico" :style="iconSrc(road)" aria-hidden="true"></i>{{ ver.version }}</button>
            <i v-else-if="ver.loading" class="delivery-bone delivery-pill" aria-hidden="true"></i>
            <button v-if="!ver.loading && ver.version !== latest" type="button" class="k-link delivery-latest" :title="latest" data-testid="delivery-latest" @click="openVersion(latest)">{{ t('delivery.journey.current') }}</button>
            <template #actions>
              <button type="button" class="delivery-icon delivery-wideonly" :title="t('delivery.refresh')" :aria-label="t('delivery.refresh')" data-testid="delivery-refresh" @click="emit('refresh')">
                <span class="k-ico" :style="iconSrc(refresh)" aria-hidden="true"></span>
              </button>
              <div class="delivery-menu" @keydown.esc="menu = false">
                <button type="button" class="delivery-icon" :aria-label="t('delivery.more')" :aria-expanded="menu" data-testid="delivery-menu" @click="menu = !menu"><span class="k-ico" :style="iconSrc(moreIcon)" aria-hidden="true"></span></button>
                <ul v-if="menu" @click="menu = false">
                  <li><button type="button" @click="open({ kind: 'link' })">{{ t('delivery.link') }}</button></li>
                  <li><button type="button" data-testid="delivery-settings" @click="dialog = 'edit'">{{ t('delivery.settings') }}</button></li>
                  <li><button type="button" class="is-bad" data-testid="delivery-remove" @click="dialog = 'remove'">{{ t('delivery.remove') }}</button></li>
                  <li class="delivery-narrowonly"><button type="button" @click="dialog = 'add'">{{ t('delivery.add') }}</button></li>
                  <li class="delivery-narrowonly"><button type="button" @click="emit('refresh')">{{ t('delivery.refresh') }}</button></li>
                </ul>
              </div>
            </template>
          </KMainHead>
          <div ref="body" class="delivery-body">
            <DeliveryJourney v-if="page === 'journey'" :product="cur" :id="place.id" @back="leave" @pick="swap({ id: $event })" @open="openVersion" @retry="emit('act', 'retry')" />
            <template v-else-if="!page"><DeliveryTrail v-if="trail" :stops="cur.journey.loading || cur.journey.failed ? [] : stops" :version="ver.version" @open="openVersion" @all="enter('journey')" /><DeliveryHome :version="ver" :busy="busy" @enter="enter" @act="run" @handle="handle" @all="dialog = 'waiting'" /></template>
            <DeliverySessionPage v-else-if="session" :key="session.id" :session="session" :version="ver" @back="up" @open="open({ kind: 'session', id: $event })" @requirement="emit('go', { ...home, page: 'reqs', id: $event })" />
            <DeliveryDetail v-else-if="requirement" :key="requirement.id" :version="ver" :requirement="requirement" @back="up" @open="open" @session="enter('sessions', $event)" />
            <DeliveryRoundPage v-else-if="round" :key="round.id" :round="round" @back="up" @open="open" />
            <DeliverySessions v-else-if="page === 'sessions'" :version="ver" :busy="busy" @back="leave" @pick="pick" @act="run" @open="open" />
            <DeliveryTable v-else :key="page" :version="ver" :place="place" :page="page" :busy="busy" @back="leave" @swap="swap" @pick="pick" @go="enter" @act="run" @open="open" />
          </div>
        </template>
      </KMain>
    </KShell>

    <DeliveryProductDialog :open="dialog === 'add' || dialog === 'edit'" :product="dialog === 'edit' ? cur : undefined" :choices="choices" :save="save" @close="dialog = ''" />
    <template v-if="ver && cur">
      <DeliveryCandidateDialog :open="dialog === 'candidate'" :version="ver.version" :save="save" @close="dialog = ''" />
      <DeliveryEnvironmentDialog :open="dialog === 'environment'" :url="cur.environmentUrl" :save="save" @close="dialog = ''" />
      <DeliveryFixesDialog :open="dialog === 'fixes'" :version="ver" :save="save" @close="dialog = ''" />
      <DeliveryRemoveDialog :open="dialog === 'remove'" :product="cur" :save="save" @close="dialog = ''" />
      <DeliveryWaitingDialog :open="dialog === 'waiting'" :items="todos" :more="ver.todosMore" @close="dialog = ''" @handle="handle" />
    </template>
    <KToast />
  </div>
</template>
