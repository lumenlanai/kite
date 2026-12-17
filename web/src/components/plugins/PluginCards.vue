<script setup lang="ts">
// 插件自带的轻量卡片：只有四种固定样式（状态 / 数字 / 短列表 / 快捷操作），排在详情「概览」里，也排在运维页的那一家下面。
// 卡片内容由插件的只读工具读来（GET /v1/plugins/:id/cards），换了插件包版本内容随之变化，页面结构不变；读不到的卡片不显示。
// 按钮走与智能体同一道闸门（POST /v1/ops/calls）：发出的是这枚按钮自己的 tool / args，按返回显示待确认或完成，结果一律浮层。
import { computed, ref, watch } from 'vue'
import { lt } from '../../util/opsFormat'
import type { LocalText } from '../../wire/events'
import { pluginsApi, type PluginCard, type PluginCardData, type PluginView } from '../../api/plugins'
import { pluginSay } from './pluginToast'
import { pt } from './pluginText'

interface CardButton { id: string; label: LocalText; tool: string; args: Record<string, unknown> }
const props = defineProps<{ plugin: PluginView; position: PluginCard['position'] }>()

const defs = computed(() => props.plugin.cards.filter((c) => c.position === props.position))
const data = ref<Record<string, PluginCardData>>({})
let seq = 0
async function load() {
  const my = ++seq
  data.value = {}
  if (!defs.value.length) return
  try {
    const rows = await pluginsApi.cards(props.plugin.installId, props.position)
    if (my === seq) data.value = Object.fromEntries(rows.map((r) => [r.id, r]))
  } catch { /* 读不到就不显示卡片 */ }
}
watch(() => [props.plugin.installId, props.plugin.version, props.position, defs.value.length], load, { immediate: true })

const shown = computed(() => defs.value.filter((c) => data.value[c.id]?.status === 'ok').slice(0, 6))
const body = (c: PluginCard) => data.value[c.id]?.data as Record<string, unknown>
const text = (x: unknown) => lt(x as LocalText | undefined)
const items = (c: PluginCard) => ((body(c).items as { label: LocalText; value?: LocalText }[] | undefined) ?? []).slice(0, 5)
const buttons = (c: PluginCard) => ((body(c).buttons as CardButton[] | undefined) ?? []).slice(0, 3)
const tone = (c: PluginCard) => { const x = body(c).tone; return x === 'ok' || x === 'warn' || x === 'bad' ? x : '' }

const busy = ref('')
async function press(b: CardButton) {
  if (busy.value) return
  busy.value = b.id
  const action = lt(b.label)
  try {
    const r = await pluginsApi.callCard(props.plugin.serviceId ?? '', b.tool, b.args)
    pluginSay(pt(r.status === 'needs_confirmation' ? 'plugins.toast.cardPending' : 'plugins.toast.cardDone', { action }), r.status === 'needs_confirmation' ? 'info' : 'success')
  } catch {
    pluginSay(pt('plugins.toast.failed'), 'error')
  } finally {
    busy.value = ''
  }
}
</script>

<template>
  <div v-if="shown.length" class="pc-grid" data-testid="plugin-cards" :data-position="position">
    <div v-for="c in shown" :key="c.id" class="pc" :data-kind="c.kind">
      <p class="pc-t">{{ lt(c.title) }}</p>
      <template v-if="c.kind === 'metric'">
        <p class="pc-v">{{ body(c).value }}<small v-if="text(body(c).unit)">{{ text(body(c).unit) }}</small></p>
        <p v-if="text(body(c).delta)" class="pc-n">{{ text(body(c).delta) }}</p>
      </template>
      <template v-else-if="c.kind === 'status'">
        <p class="pc-v"><span class="wb-tag" :class="tone(c)">{{ text(body(c).label) }}</span></p>
        <p v-if="text(body(c).line)" class="pc-n">{{ text(body(c).line) }}</p>
      </template>
      <ul v-else-if="c.kind === 'list'" class="pc-list">
        <li v-for="(r, i) in items(c)" :key="i"><span>{{ lt(r.label) }}</span><small v-if="r.value">{{ lt(r.value) }}</small></li>
      </ul>
      <div v-else class="pc-btns">
        <button v-for="b in buttons(c)" :key="b.id" type="button" class="wb-btn" :disabled="!!busy" :data-testid="`plugin-card-${c.id}-${b.id}`" @click="press(b)">{{ lt(b.label) }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pc-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(176px, 1fr)); gap: 10px; }
.pc { display: flex; flex-direction: column; gap: 6px; min-height: 92px; padding: 12px 14px; border: 1px solid var(--line); border-radius: 11px; background: var(--paper); box-sizing: border-box; }
.pc-t { margin: 0; color: var(--ink-2); font-size: 12px; }
.pc-v { margin: 0; font-size: 22px; font-weight: 600; line-height: 1.2; font-variant-numeric: tabular-nums; }
.pc-v small { margin-left: 3px; font-size: 12px; font-weight: 400; color: var(--ink-2); }
.pc-v .wb-tag { font-size: 12.5px; padding: 2px 10px; }
.pc-n { margin: 0; color: var(--ink-faint); font-size: 12px; }
.pc-list { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 4px; font-size: 13px; }
.pc-list li { display: flex; justify-content: space-between; gap: 8px; min-width: 0; }
.pc-list span { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pc-list small { flex: none; color: var(--ink-faint); font-size: 12px; }
.pc-btns { display: flex; flex-wrap: wrap; gap: 6px; }
.pc-btns .wb-btn { font-size: 12px; }
</style>
