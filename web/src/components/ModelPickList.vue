<script setup lang="ts">
// 模型清单：新建对话的「模型 · 深度」浮卡与对话中的换模型小卡共用这一份，是**一张单列表**：所有可选模型一眼可见，点一下就选中。
// 分组只按契约字段（relay 给的目录视图：group → providerLabel；没有就是不带标题的默认组）：有多个组时以组名作小标题，只有一个组不显示小标题；
// 组与组按首次出现的顺序，组内按上报顺序。界面不认识任何具体智能体或模型：新出现、认不出的取值进默认组、原样显示、照常可选。
// 「协作模式」这类项带规划模型（planner，取自上报）时，在该项下以副行写出。点一个模型交出去的永远是完整规范键。
// 本组件不发请求：只把用户的选择 emit 出去，由外面决定要不要先弹提醒。
// 键盘：↑ / ↓ 在行间移动，回车就是点击（行本身是按钮）。
import { computed, ref } from 'vue'
import { t } from '../i18n'
import type { ModelCatalogOption } from '../wire/modelKey'
import { pickSections } from '../util/modelPick'

const props = defineProps<{
  /** 当前模型的规范键，'' = 智能体默认。 */
  model: string
  /** 清单（目录项）：分组、厂商、显示名、规划模型都在项上。 */
  options: readonly ModelCatalogOption[]
  /** 第一行给「智能体默认」（新建时有，对话中途换模型没有这一格）。 */
  withDefault?: boolean
  /** 团队版：「默认」行写出实际模型（「默认（DeepSeek Flash）」），缺省仍是「智能体默认」。 */
  defaultText?: string
  /** 默认行的副行（默认模型对这位成员不可用时写「改用这个」的说明）。 */
  defaultNote?: string
  /** 当前项的标记：check = 对勾（新建浮卡），tag = 「当前」小标签（换模型小卡）。 */
  mark?: 'check' | 'tag'
  /** 正在换：整张清单只读。 */
  disabled?: boolean
  /** 模型行的 testid（对话中途换模型小卡原有的 switch-pop-model）。 */
  rowTestid?: string
}>()
const emit = defineEmits<{ pick: [value: string] }>()

const marked = computed(() => props.mark ?? 'check')
const sections = computed(() => pickSections(props.options))
const root = ref<HTMLElement | null>(null)
const defaultRowText = computed(() => props.defaultText || t('nwc.modelDefault'))

function pick(value: string) {
  if (props.disabled) return
  emit('pick', value)
}

function onKey(e: KeyboardEvent) {
  if (e.isComposing) return
  if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return
  const rows = [...(root.value?.querySelectorAll<HTMLElement>('[data-mpl-row]') ?? [])]
  if (!rows.length) return
  e.preventDefault()
  const i = rows.indexOf(document.activeElement as HTMLElement)
  const next = e.key === 'ArrowDown' ? i + 1 : i - 1
  rows[(next + rows.length) % rows.length]?.focus()
}
</script>

<template>
  <div ref="root" class="mpl" role="group" :aria-label="t('model.pick.title')" data-testid="model-pick-list" @keydown="onKey">
    <div class="mpl-scroll" data-testid="model-pick-scroll">
      <button v-if="withDefault" type="button" class="mpl-row mpl-def" :class="{ on: !model }" data-mpl-row data-testid="model-pick-default" :disabled="disabled" @click="pick('')">
        <span class="mpl-t">{{ defaultRowText }}<small v-if="defaultNote" class="mpl-note" data-testid="model-pick-default-note">{{ defaultNote }}</small></span>
        <i v-if="!model" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
      </button>
      <template v-for="sec in sections" :key="sec.id">
        <p v-if="sec.title" class="mpl-group" :title="sec.title" data-testid="model-pick-group-name">{{ sec.title }}</p>
        <button
          v-for="r in sec.rows"
          :key="r.key"
          type="button"
          class="mpl-row"
          :class="{ on: model === r.key }"
          :aria-pressed="model === r.key"
          :title="r.name"
          :data-model="r.key"
          data-mpl-row
          :data-testid="rowTestid || 'model-pick-model'"
          :disabled="disabled"
          @click="pick(r.key)"
        >
          <span class="mpl-t">{{ r.name }}<small v-if="r.planner" class="mpl-note" data-testid="model-pick-planner">{{ t('model.pick.planner', { planner: r.planner }) }}</small></span>
          <i v-if="model === r.key && marked === 'check'" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
          <span v-else-if="model === r.key" class="mpl-cur">{{ t('model.pick.current') }}</span>
        </button>
      </template>
    </div>
  </div>
</template>

<style scoped>
.mpl { --mpl-azure: color-mix(in srgb, var(--azure-ink) 62%, var(--ink)); }
.mpl-scroll { max-height: 220px; overflow: auto; overscroll-behavior: contain; }
.mpl-row { display: flex; align-items: center; gap: 8px; width: 100%; min-height: 32px; padding: 6px 8px; font: inherit; font-size: 13px; text-align: left; color: var(--ink); background: transparent; border: 0; border-radius: 7px; cursor: pointer; }
.mpl-row:hover { background: var(--paper-3); }
.mpl-row:focus-visible { outline: 2px solid var(--azure); outline-offset: -2px; }
.mpl-row.on { color: var(--mpl-azure); font-weight: 600; }
.mpl-row:disabled { color: var(--ink-faint); cursor: default; }
.mpl-row:disabled:hover { background: transparent; }
.mpl-t { min-width: 0; flex: 1; overflow-wrap: anywhere; }
.mpl-cur { flex: none; padding: 1px 7px; border-radius: 999px; font-size: 11px; font-weight: 500; color: var(--mpl-azure); background: var(--azure-wash); white-space: nowrap; }
.mpl-note { display: block; margin-top: 2px; font-size: 12px; font-weight: 400; color: var(--ink-2); }
.mpl-check { flex: none; width: 12px; height: 12px; color: var(--azure); }
.mpl-group { margin: 6px 0 2px; padding: 4px 8px 2px; font-size: 12px; font-weight: 600; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mpl-group:first-child { margin-top: 0; }
/* 窄屏：行高不低于 40px，好点。 */
@media (max-width: 680px) {
  .mpl-row { min-height: 40px; }
}
</style>
