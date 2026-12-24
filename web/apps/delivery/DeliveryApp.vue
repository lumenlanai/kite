<script setup lang="ts">
// 产品交付：左栏是产品，右侧是选中产品的当前版本——走到哪一段、下一步谁做、点哪里。
// 整页高度固定，只有表格体滚动；新建与编辑都在弹框里；结果用浮层提示，不往页面里插条幅。
import { computed, ref, watch } from 'vue'
import { KButton, KEmpty, KMain, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KSelect, KShell, KToast } from '../../packages/kite-app-ui/src'
import icon from './icons/delivery.svg'
import plus from './icons/plus.svg'
import refresh from './icons/refresh.svg'
import settings from './icons/settings.svg'
import { iconSrc } from './icon'
import { lt, t } from './i18n'
import { stepOf, PHASES, type Who } from './steps'
import type { DeliveryAct, DeliveryChoices, DeliveryDependency, DeliveryProduct, DeliverySave } from './types'
import DeliveryCandidateDialog from './DeliveryCandidateDialog.vue'
import DeliveryDependencies from './DeliveryDependencies.vue'
import DeliveryEnvironmentDialog from './DeliveryEnvironmentDialog.vue'
import DeliveryFixesDialog from './DeliveryFixesDialog.vue'
import DeliveryProductDialog from './DeliveryProductDialog.vue'
import DeliveryProgress from './DeliveryProgress.vue'
import DeliveryTable from './DeliveryTable.vue'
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
const emit = defineEmits<{ act: [act: DeliveryAct]; save: [value: DeliverySave]; dependency: [id: string]; refresh: [] }>()
const productId = defineModel<string>('product', { default: '' })
const version = defineModel<string>('version', { default: '' })

const cur = computed(() => props.products.find((p) => p.id === productId.value) ?? props.products[0])
const ver = computed(() => cur.value?.versions.find((v) => v.version === version.value) ?? cur.value?.versions[0])
const TONE: Record<Who, 'warn' | 'info' | 'ok' | 'bad'> = { you: 'warn', agent: 'info', done: 'ok', failed: 'bad' }
const railTag = (p: DeliveryProduct) => t(`delivery.who.${stepOf(p.versions[0]).who}`)
const railTone = (p: DeliveryProduct) => TONE[stepOf(p.versions[0]).who]
/** 读不到来源时只写版本，不猜它在哪一段。 */
const railMeta = (p: DeliveryProduct) => {
  const v = p.versions[0]
  return v.step === 'unreachable' ? v.version : `${v.version} · ${t(`delivery.phase.${PHASES[stepOf(v).phase]}`)}`
}
const facts = computed(() => {
  const v = ver.value
  if (!v) return ''
  if (v.superseded) return t('delivery.head.superseded')
  if (v.releasedAt) return t('delivery.head.released', { at: lt(v.releasedAt) })
  return v.candidate ? t('delivery.head.candidate', { c: v.candidate, at: lt(v.candidateAt) }) : t('delivery.head.noCandidate')
})

type Dialog = '' | 'add' | 'edit' | 'candidate' | 'environment' | 'fixes'
const dialog = ref<Dialog>('')
const DIALOG: Partial<Record<DeliveryAct, Dialog>> = { mapProjects: 'edit', enterCandidate: 'candidate', enterEnvironment: 'environment', recordFixes: 'fixes', createFix: 'fixes' }
function run(act: DeliveryAct) {
  const d = DIALOG[act]
  if (d) dialog.value = d
  else emit('act', act)
}
function save(value: DeliverySave) {
  dialog.value = ''
  emit('save', value)
}
watch(() => [cur.value?.id, ver.value?.version, props.dependencies], () => { dialog.value = '' })
</script>

<template>
  <div class="delivery-root" data-testid="delivery-page">
    <KShell>
      <KRail :model-value="dependencies ? '' : cur?.id" :label="t('delivery.rail.products')" @update:model-value="productId = $event">
        <KRailHead :title="t('delivery.name')" :icon="icon" />
        <KRailGroup :label="t('delivery.rail.products')" :count="products.length" />
        <KRailItem
          v-for="p in products" :key="p.id" :value="p.id" :selectable="!dependencies" :tag="dependencies ? undefined : railTag(p)" :tone="railTone(p)" :meta="railMeta(p)"
        >{{ lt(p.name) }}</KRailItem>
        <button type="button" class="delivery-add" :disabled="!!dependencies" data-testid="delivery-add" @click="dialog = 'add'">
          <span class="k-ico" :style="iconSrc(plus)" aria-hidden="true"></span>{{ t('delivery.add') }}
        </button>
      </KRail>

      <KMain>
        <DeliveryDependencies v-if="dependencies" :items="dependencies" :can-connect="canConnect !== false" @act="emit('dependency', $event)" />
        <KEmpty v-else-if="!cur || !ver" :title="t('delivery.empty.title')" data-testid="delivery-empty">
          <template #actions><KButton variant="primary" @click="dialog = 'add'">{{ t('delivery.add') }}</KButton></template>
        </KEmpty>
        <template v-else>
          <KMainHead :title="lt(cur.name)">
            <span class="delivery-pick">
              <KSelect :model-value="cur.id" :options="products.map((p) => ({ value: p.id, label: lt(p.name) }))" :label="t('delivery.product')" @update:model-value="productId = $event" />
            </span>
            <KSelect :model-value="ver.version" :options="cur.versions.map((v) => ({ value: v.version, label: v.version }))" :label="t('delivery.version')" data-testid="delivery-version" @update:model-value="version = $event" />
            <span class="delivery-facts" data-testid="delivery-facts">{{ facts }}</span>
            <template #actions>
              <button type="button" class="delivery-icon" :title="t('delivery.refresh')" :aria-label="t('delivery.refresh')" data-testid="delivery-refresh" @click="emit('refresh')">
                <span class="k-ico" :style="iconSrc(refresh)" aria-hidden="true"></span>
              </button>
              <KButton size="sm" class="delivery-edit" data-testid="delivery-settings" @click="dialog = 'edit'">{{ t('delivery.settings') }}</KButton>
              <button type="button" class="delivery-icon delivery-sm" :title="t('delivery.settings')" :aria-label="t('delivery.settings')" @click="dialog = 'edit'">
                <span class="k-ico" :style="iconSrc(settings)" aria-hidden="true"></span>
              </button>
              <button type="button" class="delivery-icon delivery-sm" :title="t('delivery.add')" :aria-label="t('delivery.add')" @click="dialog = 'add'">
                <span class="k-ico" :style="iconSrc(plus)" aria-hidden="true"></span>
              </button>
            </template>
          </KMainHead>
          <DeliveryProgress :version="ver" :environment="cur.environmentUrl" :busy="busy" @act="run" />
          <DeliveryTable :key="`${cur.id}/${ver.version}`" :version="ver" />
        </template>
      </KMain>
    </KShell>

    <DeliveryProductDialog :open="dialog === 'add' || dialog === 'edit'" :product="dialog === 'edit' ? cur : undefined" :choices="choices" @close="dialog = ''" @save="save" />
    <template v-if="ver && cur">
      <DeliveryCandidateDialog :open="dialog === 'candidate'" :version="ver.version" @close="dialog = ''" @save="save" />
      <DeliveryEnvironmentDialog :open="dialog === 'environment'" :url="cur.environmentUrl" @close="dialog = ''" @save="save" />
      <DeliveryFixesDialog :open="dialog === 'fixes'" :version="ver" @close="dialog = ''" @save="save" />
    </template>
    <KToast />
  </div>
</template>
