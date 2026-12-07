<script lang="ts">
// Esc 的归属：第二层按 Esc 只退回第一层，不关浮层；第一层按 Esc 才交给浮层（util/layerStack 在 window 上用捕获监听）。
// 同一个事件上先到的监听先跑，所以这一个监听在模块加载时就挂在 window 的捕获阶段（早于浮层打开时才挂的 layerStack），
// 有第二层开着就拦下（stopImmediatePropagation），否则什么都不做、事件照旧往下走。
const deepLayers = new Set<{ deep: () => boolean; back: () => void }>()
if (typeof window !== 'undefined') {
  window.addEventListener(
    'keydown',
    (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.isComposing) return
      for (const l of deepLayers) {
        if (!l.deep()) continue
        e.stopImmediatePropagation()
        e.preventDefault()
        l.back()
        return
      }
    },
    true,
  )
}
</script>

<script setup lang="ts">
// 模型清单：新建对话的「模型 · 深度」浮卡与对话中的换模型小卡共用这一份。
// 有两个以上厂商（relay 按厂商聚合的智能体——OpenCode、DeepSeek——报来的 modelGroups）时分两层：第一层是厂商（组名 + 「{n} 个模型」，当前所在的组标「当前」），
// 点进去是该厂商的模型（顶上「‹ 全部厂商」）；只有一个厂商、或没有 modelGroups，就是平铺的一张清单（其它智能体的现状）。分层只看 modelGroups，与是哪一家智能体无关。
// 取值按家各有形态：OpenCode 是 `厂商/模型`（按第一个斜杠分开），DeepSeek 是 JSON 数组 `["厂商","模型"]`；两级只是展示分组——点一个模型交出去的永远是完整取值。
// 组名原样用 group.provider；组内模型行优先用这台电脑模型清单里的显示名（DeepSeek），界面上不出现 JSON 原文。
// 本组件不发请求：只把用户的选择 emit 出去，由外面决定要不要先弹提醒。
// 键盘：↑ / ↓ 在行间移动；→ 或回车进组（行本身是按钮，回车就是点击）；← 回到第一层；在第二层按 Esc 只退回第一层，在第一层按 Esc 交给外面的浮层关掉。
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { t, tn } from '../i18n'
import type { ModelGroup } from '../api/workflows'
import { modelDisplayName, modelGroupLabel, modelNameInGroup } from '../util/modelLabel'

const props = defineProps<{
  /** 当前模型原名，'' = 智能体默认。 */
  model: string
  /** 这台电脑上这个智能体能选的模型（完整取值，平铺用）。 */
  models: readonly string[]
  /** 按厂商分好的清单（OpenCode / DeepSeek）；缺 / 只有一个厂商 = 平铺。 */
  groups?: readonly ModelGroup[]
  /** 模型的显示名（取值 → 名字）；平铺时优先用它。 */
  labels?: Readonly<Record<string, string>>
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
  /** 模型行的 testid（平铺与第二层都用；对话中途换模型小卡原有的 switch-pop-model）。 */
  rowTestid?: string
}>()
const emit = defineEmits<{ pick: [value: string] }>()

const marked = computed(() => props.mark ?? 'check')
// 清单的树：供应商 → 厂商 → 模型。只有一层可选就不画那一层（单供应商直接列厂商，单厂商直接列模型）。
// 旧的两层清单（OpenCode / DeepSeek 个人版）没有 families，树就是「厂商 → 模型」，行为不变。
interface PickNode {
  id: string
  label: string
  models: string[]
  children?: PickNode[]
}
const shownGroups = computed<ModelGroup[]>(() => {
  const gs: ModelGroup[] = (props.groups ?? []).map((g) => ({ provider: g.provider, models: [...g.models], ...(g.families ? { families: g.families.map((f) => ({ family: f.family, models: [...f.models] })) } : {}) }))
  const cur = props.model
  if (!cur || gs.some((g) => g.models.includes(cur))) return gs
  const provider = modelGroupLabel(cur)
  if (!provider) return gs
  const same = gs.find((g) => g.provider === provider)
  if (same) same.models.unshift(cur)
  else gs.push({ provider, models: [cur] })
  return gs
})
const roots = computed<PickNode[]>(() => {
  const nodes: PickNode[] = shownGroups.value.map((g) => {
    const fams = (g.families ?? []).filter((f) => f.models.length)
    if (fams.length > 1) return { id: `p:${g.provider}`, label: g.provider, models: g.models, children: fams.map((f) => ({ id: `f:${g.provider}/${f.family}`, label: f.family, models: f.models })) }
    return { id: `p:${g.provider}`, label: g.provider, models: g.models }
  })
  // 只有一个供应商而它下面有多个厂商：省掉供应商这一层，直接列厂商。
  return nodes.length === 1 && nodes[0]!.children ? nodes[0]!.children : nodes
})
const layered = computed(() => roots.value.length > 1)
const contains = (n: PickNode, m: string) => n.models.includes(m)
const currentGroup = computed(() => roots.value.find((n) => contains(n, props.model))?.id ?? '')

// 当前打开到哪一层：path 是从第一层往里走过的节点 id。
const path = ref<string[]>([])
const opened = computed<PickNode | null>(() => {
  let list = roots.value
  let node: PickNode | null = null
  for (const id of path.value) {
    node = list.find((n) => n.id === id) ?? null
    if (!node) return null
    list = node.children ?? []
  }
  return node
})
const levelNodes = computed<PickNode[]>(() => (opened.value ? opened.value.children ?? [] : roots.value))
const showingModels = computed(() => !!opened.value && !opened.value.children)
const root = ref<HTMLElement | null>(null)

const nameOf = (m: string) => modelDisplayName(m, props.labels)
const backText = computed(() => (path.value.length > 1 ? t('model.pick.backUp') : t('model.pick.back')))
const defaultRowText = computed(() => props.defaultText || t('nwc.modelDefault'))
const count = (n: number) => tn('model.pick.count', n)

function pick(value: string) {
  if (props.disabled) return
  emit('pick', value)
}

async function focusRow(index: number) {
  await nextTick()
  const rows = root.value?.querySelectorAll<HTMLElement>('[data-mpl-row]')
  rows?.[Math.max(0, Math.min(index, (rows?.length ?? 1) - 1))]?.focus()
}
async function enter(id: string) {
  path.value = [...path.value, id]
  await focusRow(1) // 第 0 行是「‹ 返回」，落在第一行上
}
async function back() {
  const from = path.value[path.value.length - 1]
  if (from === undefined) return
  path.value = path.value.slice(0, -1)
  await nextTick()
  const idx = levelNodes.value.findIndex((n) => n.id === from)
  await focusRow(idx + (props.withDefault && path.value.length === 0 ? 1 : 0) + (path.value.length ? 1 : 0))
}

function onKey(e: KeyboardEvent) {
  if (e.isComposing) return
  const rows = [...(root.value?.querySelectorAll<HTMLElement>('[data-mpl-row]') ?? [])]
  const i = rows.indexOf(document.activeElement as HTMLElement)
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault()
    const next = e.key === 'ArrowDown' ? i + 1 : i - 1
    rows[(next + rows.length) % rows.length]?.focus()
  } else if (e.key === 'ArrowRight' && !showingModels.value && (layered.value || path.value.length)) {
    const g = (document.activeElement as HTMLElement | null)?.dataset.node
    if (g) {
      e.preventDefault()
      void enter(g)
    }
  } else if (e.key === 'ArrowLeft' && path.value.length) {
    e.preventDefault()
    void back()
  }
}
const self = { deep: () => path.value.length > 0, back: () => void back() }
deepLayers.add(self)
onBeforeUnmount(() => deepLayers.delete(self))
watch(
  () => props.groups,
  () => {
    if (path.value.length && !opened.value) path.value = []
  },
)
</script>

<template>
  <div ref="root" class="mpl" role="group" :aria-label="t('model.pick.title')" data-testid="model-pick-list" :data-layer="layered ? (showingModels ? 'models' : 'groups') : 'flat'" @keydown="onKey">
    <!-- 打开了某个厂商（或最里一层）：顶上返回 + 名字；里面是更下一层或模型。 -->
    <template v-if="opened">
      <button type="button" class="mpl-row mpl-back" data-mpl-row data-testid="model-pick-back" @click="back()">
        <span class="mpl-t">{{ backText }}</span>
      </button>
      <p class="mpl-group" :title="opened.label" data-testid="model-pick-group-name">{{ opened.label }}</p>
    </template>
    <!-- 第二层 / 第三层：模型。 -->
    <div v-if="showingModels && opened" class="mpl-scroll" data-testid="model-pick-models">
      <button
        v-for="m in opened.models"
        :key="m"
        type="button"
        class="mpl-row"
        :class="{ on: model === m }"
        :aria-pressed="model === m"
        :title="m"
        :data-model="m"
        data-mpl-row
        :data-testid="rowTestid || 'model-pick-model'"
        :disabled="disabled"
        @click="pick(m)"
      >
        <span class="mpl-t">{{ modelNameInGroup(m, labels) }}</span>
        <i v-if="model === m && marked === 'check'" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
        <span v-else-if="model === m" class="mpl-cur">{{ t('model.pick.current') }}</span>
      </button>
    </div>
    <!-- 第一层（或中间层）：供应商 / 厂商。 -->
    <div v-else-if="layered || opened" class="mpl-scroll" data-testid="model-pick-groups">
      <button v-if="withDefault && !opened" type="button" class="mpl-row mpl-def" :class="{ on: !model }" data-mpl-row data-testid="model-pick-default" :disabled="disabled" @click="pick('')">
        <span class="mpl-t">{{ defaultRowText }}<small v-if="defaultNote" class="mpl-note" data-testid="model-pick-default-note">{{ defaultNote }}</small></span>
        <i v-if="!model" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
      </button>
      <button
        v-for="g in levelNodes"
        :key="g.id"
        type="button"
        class="mpl-row mpl-grp"
        :class="{ cur: currentGroup === g.id }"
        :title="g.label"
        :data-provider="g.label"
        :data-node="g.id"
        data-mpl-row
        data-testid="model-pick-group"
        @click="enter(g.id)"
      >
        <span class="mpl-t mpl-name">{{ g.label }}</span>
        <span class="mpl-n">{{ count(g.models.length) }}</span>
        <span v-if="currentGroup === g.id" class="mpl-cur">{{ t('model.pick.current') }}</span>
        <span class="mpl-chev" aria-hidden="true">›</span>
      </button>
    </div>
    <!-- 平铺：只有一个厂商、或没有分组（其它智能体）。 -->
    <div v-else class="mpl-scroll" data-testid="model-pick-flat">
      <button v-if="withDefault" type="button" class="mpl-row mpl-def" :class="{ on: !model }" data-mpl-row data-testid="model-pick-default" :disabled="disabled" @click="pick('')">
        <span class="mpl-t">{{ defaultRowText }}<small v-if="defaultNote" class="mpl-note" data-testid="model-pick-default-note">{{ defaultNote }}</small></span>
        <i v-if="!model" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
      </button>
      <button
        v-for="m in models"
        :key="m"
        type="button"
        class="mpl-row"
        :class="{ on: model === m }"
        :aria-pressed="model === m"
        :title="m"
        :data-model="m"
        data-mpl-row
        :data-testid="rowTestid"
        :disabled="disabled"
        @click="pick(m)"
      >
        <span class="mpl-t">{{ nameOf(m) }}</span>
        <i v-if="model === m && marked === 'check'" class="wb-ico mpl-check" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></i>
        <span v-else-if="model === m" class="mpl-cur">{{ t('model.pick.current') }}</span>
      </button>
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
/* 组名过长时省略号截断，右侧的「{n} 个模型」和「当前」不换行。 */
.mpl-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; overflow-wrap: normal; }
.mpl-n { flex: none; font-size: 12px; color: var(--ink-2); white-space: nowrap; }
.mpl-cur { flex: none; padding: 1px 7px; border-radius: 999px; font-size: 11px; font-weight: 500; color: var(--mpl-azure); background: var(--azure-wash); white-space: nowrap; }
.mpl-note { display: block; margin-top: 2px; font-size: 12px; font-weight: 400; color: var(--ink-2); }
.mpl-chev { flex: none; color: var(--ink-faint); }
.mpl-check { flex: none; width: 12px; height: 12px; color: var(--azure); }
.mpl-back { color: var(--ink-2); font-weight: 600; }
.mpl-group { margin: 2px 0 4px; padding: 2px 8px 6px; font-size: 12px; font-weight: 600; color: var(--ink-2); border-bottom: 1px solid var(--line-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 窄屏：行高不低于 40px，好点。 */
@media (max-width: 680px) {
  .mpl-row { min-height: 40px; }
}
</style>
