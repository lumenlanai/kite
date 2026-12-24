<script setup lang="ts">
// 产品交付：左栏是产品；右侧自上而下是进度、现在该做什么、此刻谁在干活和正在输出什么、可切换的表。点一条要求看它的来龙去脉。
// 宽屏整页高度固定，只有表格体滚动；窄屏整页滚动。新建与编辑都在弹框里；结果用浮层提示。
import { computed, nextTick, ref, watch } from 'vue'
import { KButton, KEmpty, KMain, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KSelect, KShell, KToast } from '../../packages/kite-app-ui/src'
import icon from './icons/delivery.svg'
import moreIcon from './icons/more.svg'
import plus from './icons/plus.svg'
import refresh from './icons/refresh.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { narrow } from './narrow'
import type { Phase } from './steps'
import type { DeliveryAct, DeliveryChoices, DeliveryDependency, DeliveryOpen, DeliveryProduct, DeliveryRound, DeliverySave, ItemStatus } from './types'
import DeliveryCandidateDialog from './DeliveryCandidateDialog.vue'
import DeliveryCenter from './DeliveryCenter.vue'
import DeliveryDependencies from './DeliveryDependencies.vue'
import DeliveryDetail from './DeliveryDetail.vue'
import DeliveryEnvironmentDialog from './DeliveryEnvironmentDialog.vue'
import DeliveryFixesDialog from './DeliveryFixesDialog.vue'
import DeliveryNow from './DeliveryNow.vue'
import DeliveryProductDialog from './DeliveryProductDialog.vue'
import DeliveryRoundDialog from './DeliveryRoundDialog.vue'
import DeliverySessionsDialog from './DeliverySessionsDialog.vue'
import DeliveryStages from './DeliveryStages.vue'
import DeliveryTable, { type Kind, type Tab } from './DeliveryTable.vue'
import DeliveryWaitingDialog from './DeliveryWaitingDialog.vue'
import { moveOf, waitingOf, type Waiting } from './work'
import './delivery.css'

const props = defineProps<{
  products: DeliveryProduct[]
  choices: DeliveryChoices
  /** 有必需的依赖没就绪时给出：内容区换成依赖清单。 */
  dependencies?: DeliveryDependency[]
  /** 当前打开的地址能不能连接账号。 */
  canConnect?: boolean
  busy?: boolean
}>()
const emit = defineEmits<{ act: [act: DeliveryAct]; save: [value: DeliverySave]; open: [x: DeliveryOpen]; dependency: [id: string]; refresh: [] }>()
const productId = defineModel<string>('product', { default: '' })
const version = defineModel<string>('version', { default: '' })

const cur = computed(() => props.products.find((p) => p.id === productId.value) ?? props.products[0])
const ver = computed(() => cur.value?.versions.find((v) => v.version === version.value) ?? cur.value?.versions[0])
const waits = (p: DeliveryProduct) => waitingOf(p.versions[0]).length
const facts = computed(() => {
  const v = ver.value
  if (!v) return ''
  if (v.superseded) return t('delivery.head.superseded')
  if (v.releasedAt) return t('delivery.head.released', { at: lt(v.releasedAt) })
  return v.candidate ? t('delivery.head.candidate', { c: v.candidate, at: lt(v.candidateAt) }) : t('delivery.head.noCandidate')
})

const move = computed(() => ver.value && moveOf(ver.value))
const waiting = computed(() => (ver.value ? waitingOf(ver.value) : []))
const moved = computed(() => !!waiting.value.length && !waiting.value[0].act)

// ── 看哪一段、哪一页、哪个对话 ──
const view = ref<Phase>(1)
const tab = ref<Tab>('reqs')
const kind = ref<Kind>('pulls')
const status = ref('')
const picked = ref('')
const reqId = ref('')
const requirement = computed(() => ver.value?.requirements.find((r) => r.id === reqId.value))
const HOME: Tab[] = ['reqs', 'reqs', 'items', 'output']
watch(() => `${cur.value?.id}/${ver.value?.version}/${ver.value?.step}`, () => {
  view.value = move.value?.phase ?? 1
  tab.value = HOME[view.value]
  kind.value = view.value === 3 ? 'packages' : 'pulls'
  status.value = ''
  reqId.value = ''
}, { immediate: true })
watch(() => cur.value?.id, () => { picked.value = '' })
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
  view.value = 1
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
  <div class="delivery-root" data-testid="delivery-page">
    <KShell>
      <KRail :model-value="dependencies ? '' : cur?.id" :label="t('delivery.rail.products')" @update:model-value="productId = $event">
        <KRailHead :title="t('delivery.name')" :icon="icon" />
        <KRailGroup :label="t('delivery.rail.products')" :count="products.length" />
        <KRailItem v-for="p in products" :key="p.id" :value="p.id" :selectable="!dependencies">
          {{ lt(p.name) }}
          <template #meta><span :class="{ 'delivery-warn': waits(p) && !dependencies }">{{ waits(p) && !dependencies ? t('delivery.waits', { n: waits(p) }) : p.versions[0].version }}</span></template>
        </KRailItem>
        <button type="button" class="delivery-add" :disabled="!!dependencies" data-testid="delivery-add" @click="dialog = 'add'">
          <span class="k-ico" :style="iconSrc(plus)" aria-hidden="true"></span>{{ t('delivery.add') }}
        </button>
      </KRail>

      <KMain>
        <DeliveryDependencies v-if="dependencies" :items="dependencies" :can-connect="canConnect !== false" @act="emit('dependency', $event)" />
        <KEmpty v-else-if="!cur || !ver || !move" :title="t('delivery.empty.title')" data-testid="delivery-empty">
          <template #actions><KButton class="delivery-solid" @click="dialog = 'add'">{{ t('delivery.add') }}</KButton></template>
        </KEmpty>
        <template v-else>
          <KMainHead :title="lt(cur.name)">
            <span class="delivery-pick">
              <KSelect :model-value="cur.id" :options="products.map((p) => ({ value: p.id, label: lt(p.name) }))" :label="t('delivery.product')" @update:model-value="productId = $event" />
            </span>
            <KSelect :model-value="ver.version" :options="cur.versions.map((v) => ({ value: v.version, label: v.version }))" :label="t('delivery.version')" data-testid="delivery-version" @update:model-value="version = $event" />
            <span class="delivery-facts" data-testid="delivery-facts">{{ facts }}</span>
            <template #actions>
              <KButton size="sm" class="delivery-wideonly" data-testid="delivery-link" @click="open({ kind: 'link' })">{{ t('delivery.link') }}</KButton>
              <KButton size="sm" class="delivery-wideonly" data-testid="delivery-settings" @click="dialog = 'edit'">{{ t('delivery.settings') }}</KButton>
              <button type="button" class="delivery-icon delivery-wideonly" :title="t('delivery.refresh')" :aria-label="t('delivery.refresh')" data-testid="delivery-refresh" @click="emit('refresh')">
                <span class="k-ico" :style="iconSrc(refresh)" aria-hidden="true"></span>
              </button>
              <div class="delivery-menu" @keydown.esc="menu = false">
                <button type="button" class="delivery-icon" :aria-label="t('delivery.more')" :aria-expanded="menu" data-testid="delivery-menu" @click="menu = !menu"><span class="k-ico" :style="iconSrc(moreIcon)" aria-hidden="true"></span></button>
                <ul v-if="menu" @click="menu = false">
                  <li><button type="button" @click="open({ kind: 'link' })">{{ t('delivery.link') }}</button></li>
                  <li><button type="button" @click="dialog = 'edit'">{{ t('delivery.settings') }}</button></li>
                  <li><button type="button" @click="dialog = 'add'">{{ t('delivery.add') }}</button></li>
                  <li><button type="button" @click="emit('refresh')">{{ t('delivery.refresh') }}</button></li>
                </ul>
              </div>
            </template>
          </KMainHead>
          <DeliveryStages v-model:view="view" :version="ver" :phase="move.phase" @update:view="reqId = ''" />
          <DeliveryNow :move="move" :waiting="waiting" :busy="busy" :readonly="ver.superseded" @act="run" @handle="handle" @all="dialog = 'waiting'" />
          <DeliveryDetail v-if="requirement" :version="ver" :requirement="requirement" @back="show('')" @open="open" />
          <DeliveryCenter
            v-show="!requirement" v-model:picked="picked" :version="ver" :view="view" :move="move" :moved="moved" :busy="busy"
            @act="run" @open="open({ kind: 'session', id: $event })" @all="dialog = 'sessions'" @link="open({ kind: 'link' })" @status="tally"
            @packages="tab = 'output'; kind = 'packages'" @download="open({ kind: 'package', id: $event.id })"
          />
          <DeliveryTable
            v-show="!requirement" :key="`${cur.id}/${ver.version}`" v-model:tab="tab" v-model:kind="kind" v-model:status="status" :version="ver"
            @requirement="show" @round="round = $event" @open="open" @retry="run('retry')"
          />
        </template>
      </KMain>
    </KShell>

    <DeliveryProductDialog :open="dialog === 'add' || dialog === 'edit'" :product="dialog === 'edit' ? cur : undefined" :choices="choices" @close="dialog = ''" @save="save" />
    <template v-if="ver && cur">
      <DeliveryCandidateDialog :open="dialog === 'candidate'" :version="ver.version" @close="dialog = ''" @save="save" />
      <DeliveryEnvironmentDialog :open="dialog === 'environment'" :url="cur.environmentUrl" @close="dialog = ''" @save="save" />
      <DeliveryFixesDialog :open="dialog === 'fixes'" :version="ver" @close="dialog = ''" @save="save" />
      <DeliveryWaitingDialog :open="dialog === 'waiting'" :items="waiting" @close="dialog = ''" @handle="handle" />
      <DeliverySessionsDialog :open="dialog === 'sessions'" :version="ver" @close="dialog = ''" @pick="pick" @session="open({ kind: 'session', id: $event })" @link="open({ kind: 'link' })" />
      <DeliveryRoundDialog :round="round" @close="round = undefined" />
    </template>
    <KToast />
  </div>
</template>
