<script setup lang="ts">
// 插件自带的轻量卡片（ops_connection）：状态 / 数字 / 短列表 / 快捷操作四种固定样式，读不到的卡片不显示。
// 按钮发的是这枚按钮自己的工具与参数，需要确认时确认卡由宿主画，这里只等结果。
import { computed, ref, watch } from 'vue'
import { KButton, KTag, toast, type KiteApp } from '../../packages/kite-app-ui/src'
import { lt } from './format'
import { t } from './i18n'
import { failure, plain, useOpsState } from './ops'
import type { LocalText } from '../../src/wire/events'
import type { PluginView } from '../../src/wire/plugins'

interface CardData { id: string; status: string; data?: Record<string, unknown> }
interface CardButton { id: string; label: LocalText; tool: string; args: Record<string, unknown> }
const props = defineProps<{ app: KiteApp; plugin: PluginView }>()
const ops = useOpsState()

const defs = computed(() => props.plugin.cards.filter((c) => c.position === 'ops_connection'))
const data = ref<Record<string, CardData>>({})
let seq = 0
async function load() {
  const mine = ++seq
  data.value = {}
  try {
    const rows = await props.app.callJSON<CardData[]>('kite_list_plugin_cards', { installId: props.plugin.installId, position: 'ops_connection' })
    if (mine === seq) data.value = Object.fromEntries(rows.map((r) => [r.id, r]))
  } catch { /* 读不到就不显示卡片 */ }
}
watch(() => [props.plugin.installId, props.plugin.version], load, { immediate: true })

const shown = computed(() => defs.value.filter((c) => data.value[c.id]?.status === 'ok').slice(0, 6))
const body = (id: string) => data.value[id]?.data ?? {}
const text = (x: unknown) => lt(x as LocalText | undefined)
const items = (id: string) => ((body(id).items as { label: LocalText; value?: LocalText }[] | undefined) ?? []).slice(0, 5)
const buttons = (id: string) => ((body(id).buttons as CardButton[] | undefined) ?? []).slice(0, 3)
const tone = (id: string) => { const x = body(id).tone; return x === 'ok' || x === 'warn' || x === 'bad' ? x : undefined }

const busy = ref('')
async function press(b: CardButton) {
  if (busy.value) return
  busy.value = b.id
  try {
    const name = b.tool.startsWith(`${props.plugin.toolPrefix}_`) ? b.tool : `${props.plugin.toolPrefix}_${b.tool}`
    const result = await props.app.callTool(name, plain(b.args))
    if (result.isError) throw failure(result)
    toast(t('ops.card.done', { action: lt(b.label) }))
  } catch (e) {
    await ops.refused(e, lt(props.plugin.displayName), true, 'ops_view', b.tool)
  } finally {
    busy.value = ''
  }
}
</script>

<template>
  <div v-if="shown.length" class="pc-grid" data-testid="plugin-cards">
    <div v-for="c in shown" :key="c.id" class="pc" :data-kind="c.kind">
      <p class="pc-t">{{ lt(c.title) }}</p>
      <template v-if="c.kind === 'metric'">
        <p class="pc-v">{{ body(c.id).value }}<small v-if="text(body(c.id).unit)">{{ text(body(c.id).unit) }}</small></p>
        <p v-if="text(body(c.id).delta)" class="pc-n">{{ text(body(c.id).delta) }}</p>
      </template>
      <template v-else-if="c.kind === 'status'">
        <p class="pc-v"><KTag :tone="tone(c.id)">{{ text(body(c.id).label) }}</KTag></p>
        <p v-if="text(body(c.id).line)" class="pc-n">{{ text(body(c.id).line) }}</p>
      </template>
      <ul v-else-if="c.kind === 'list'" class="pc-list">
        <li v-for="(r, i) in items(c.id)" :key="i"><span>{{ lt(r.label) }}</span><small v-if="r.value">{{ lt(r.value) }}</small></li>
      </ul>
      <div v-else class="pc-btns">
        <KButton v-for="b in buttons(c.id)" :key="b.id" size="sm" :disabled="!!busy" :data-testid="`plugin-card-${c.id}-${b.id}`" @click="press(b)">{{ lt(b.label) }}</KButton>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pc-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(176px, 1fr)); gap: 10px; }
.pc { display: flex; flex-direction: column; gap: 6px; min-height: 92px; padding: 12px 14px; border: var(--k-bw) solid var(--k-line); border-radius: 11px; background: var(--k-surface); }
.pc-t { margin: 0; color: var(--k-text-2); font-size: 12px; }
.pc-v { margin: 0; font-size: 20px; font-weight: 600; line-height: 1.2; font-variant-numeric: tabular-nums; }
.pc-v small { margin-left: 3px; color: var(--k-text-2); font-size: 12px; font-weight: 400; }
.pc-n { margin: 0; color: var(--k-text-3); font-size: 12px; }
.pc-list { display: flex; flex-direction: column; gap: 4px; margin: 0; padding: 0; list-style: none; font-size: 13px; }
.pc-list li { display: flex; justify-content: space-between; gap: 8px; min-width: 0; }
.pc-list span { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pc-list small { flex: none; color: var(--k-text-3); font-size: 12px; }
.pc-btns { display: flex; flex-wrap: wrap; gap: 6px; }
</style>
