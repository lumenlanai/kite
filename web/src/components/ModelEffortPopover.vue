<script setup lang="ts">
// 「模型 · 深度」浮卡：上面一行是当前模型与深度，点「›」进模型清单；下面是分段滑块选深度，
// 几档就几个点，档名用智能体自己的叫法。新建页与对话页共用这一张卡，挂在锚点浮层里：
// 点空白处、按 Esc 都收起，收起后焦点回到锚点。
// 模型清单是 ModelPickList：OpenCode 有两个以上厂商时先选厂商再选模型，其余智能体平铺。
import { computed, ref, watch } from 'vue'
import { t, locale } from '../i18n'
import { chatSwitchMessages } from '../i18n/chatSwitch'
import type { RunOptionsState } from '../util/runOptionsState'
import { groupedModelLabel, isLayeredGroups, modelDisplayName } from '../util/modelLabel'
import AnchoredPopover from './AnchoredPopover.vue'
import ModelPickList from './ModelPickList.vue'
import type { ModelGroup } from '../api/workflows'
import EffortSlider from './EffortSlider.vue'
import UnappliedRows from './UnappliedRows.vue'

const props = defineProps<{
  optionsState?: RunOptionsState
  failText?: string
  open: boolean
  anchor: HTMLElement | null
  /** 当前模型原名，'' = 智能体默认。 */
  model: string
  /** 这台电脑上这个智能体能选的模型（原名）。 */
  models: readonly string[]
  /** OpenCode 按厂商分好的清单（完整取值）；缺 = 平铺。 */
  groups?: readonly ModelGroup[]
  /** 模型的显示名（取值 → 名字）；有就用，没有的退回按取值推出的叫法。DeepSeek 只认就绪检查给的名字。 */
  labels?: Readonly<Record<string, string>>
  /** 当前深度，'' = 默认。 */
  effort: string
  /** daemon 上报的深度档位（原样）。 */
  efforts: readonly string[]
  defaultEffort?: string
  /** 清单还没读回来。 */
  pending?: boolean
  /** 深度不能选时的那一行说明。 */
  effortNote?: string
  /** 这一家 / 这个模型不提供深度选择：不画滑块（不画成置灰的可选项），有话要说时只留 hiddenNote 那一行。 */
  effortHidden?: boolean
  hiddenNote?: string
  testid?: string
  /** 团队版：没选模型时「默认」行与头一行写出实际模型，如「默认（DeepSeek Flash）」。 */
  defaultText?: string
  /** 默认模型对这位成员不可用时，默认行的副行说明。 */
  defaultNote?: string
  /** 头一行只写模型名，不带「供应商 · 」前缀（取值里的供应商是内部编号，团队版另有显示名）。 */
  plainNames?: boolean
  /** 没生效的设置（已整理成句）：常驻在浮卡末尾，没有就不出现。 */
  unapplied?: readonly string[]
}>()
const emit = defineEmits<{ close: []; reread: []; 'update:model': [value: string]; 'update:effort': [value: string] }>()

const listOpen = ref(false)
watch(() => props.open, (open) => {
  if (!open) listOpen.value = false
})
// 头一行只写模型：思考深度的档名由下面的滑块自己写一次，浮卡里同一个档名不出现两遍。
const nameOf = (m: string) => (props.plainNames ? modelDisplayName(m, props.labels) : isLayeredGroups(props.groups) ? groupedModelLabel(m, props.labels) : modelDisplayName(m, props.labels))
const headText = computed(() => nameOf(props.model) || props.defaultText || t('nwc.modelDefault'))
function pick(model: string) {
  emit('update:model', model)
  listOpen.value = false
}
</script>

<template>
  <AnchoredPopover :open="open" :anchor="anchor" placement="bottom-end" :width="300" :label="t('nwc.pickModel')" :testid="testid || 'model-effort-pop'" @close="emit('close')">
    <div class="mep">
      <button type="button" class="mep-head" :aria-expanded="listOpen" data-testid="model-effort-head" @click="listOpen = !listOpen">
        <i class="wb-ico" style="--src: url(/icons/wb/model.svg)" aria-hidden="true"></i>
        <span class="mep-t">{{ headText }}</span>
        <span class="mep-chev" :class="{ open: listOpen }" aria-hidden="true">›</span>
      </button>
      <div v-if="listOpen" class="mep-list" data-testid="model-effort-list">
        <ModelPickList :model="model" :models="models" :groups="groups" :labels="labels" :default-text="defaultText" :default-note="defaultNote" with-default mark="check" @pick="pick" />
      </div>
      <p v-if="optionsState === 'loading' || optionsState === 'updating'" class="mep-note" role="status">{{ optionsState === 'loading' ? chatSwitchMessages[locale].optionsLoading : chatSwitchMessages[locale].optionsUpdating }}</p>
      <div v-if="optionsState === 'failed'" role="status">
        <p class="mep-note">{{ failText || chatSwitchMessages[locale].optionsFailed }}</p>
        <button type="button" class="mep-head" @click="emit('reread')">{{ chatSwitchMessages[locale].optionsRetry }}</button>
      </div>
      <p v-if="effortHidden && hiddenNote" class="mep-note" data-testid="model-effort-note">{{ hiddenNote }}</p>
      <div v-if="!effortHidden && (!optionsState || optionsState === 'loading' || optionsState === 'ready' || efforts.length > 0)" class="mep-slider">
        <EffortSlider :model-value="effort" :options="efforts" :default-value="defaultEffort" :pending="pending || optionsState === 'loading'" :note="effortNote" @update:model-value="emit('update:effort', $event)" />
      </div>
      <UnappliedRows :lines="unapplied ?? []" />
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.mep { padding: 2px 4px 4px; }
.mep-head { display: flex; align-items: center; gap: 8px; width: 100%; padding: 6px 4px; font: inherit; font-size: 13.5px; font-weight: 600; color: var(--ink); background: transparent; border: 0; border-radius: 7px; cursor: pointer; text-align: left; }
.mep-head:hover { background: var(--paper-3); }
.mep-head .wb-ico { color: var(--ink-2); }
.mep-t { min-width: 0; flex: 1; overflow-wrap: anywhere; }
.mep-chev { color: var(--ink-faint); transition: transform .15s; }
.mep-chev.open { transform: rotate(90deg); }
.mep-list { margin: 2px 0 6px; padding: 4px 0; border-top: 1px solid var(--line-2); border-bottom: 1px solid var(--line-2); }
.mep-slider { padding: 8px 2px 0; }
.mep-note { margin: 6px 4px 2px; font-size: 12.5px; line-height: 1.5; color: var(--ink-2); text-wrap: balance; overflow-wrap: anywhere; }
</style>
