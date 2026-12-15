<script setup lang="ts">
// 插件自带的轻量卡片：只有四种固定样式（数字 / 状态 / 短列表 / 快捷操作），排在详情「概览」里。
// 卡片按钮走与智能体同一道闸门：写入及以上先问你（这里只示意外观，结果由页面以浮层提示）。
import { lt } from '../../util/opsFormat'
import type { PluginCard } from '../../api/plugins'

defineProps<{ cards: PluginCard[] }>()
const emit = defineEmits<{ action: [label: string] }>()
</script>

<template>
  <div class="pc-grid" data-testid="plugin-cards">
    <div v-for="(c, i) in cards" :key="i" class="pc" :data-kind="c.kind">
      <p class="pc-t">{{ lt(c.title) }}</p>
      <template v-if="c.kind === 'stat'">
        <p class="pc-v">{{ c.value }}<small v-if="c.unit && lt(c.unit)">{{ lt(c.unit) }}</small></p>
        <p v-if="c.note" class="pc-n">{{ lt(c.note) }}</p>
      </template>
      <template v-else-if="c.kind === 'status'">
        <p class="pc-v"><span class="wb-tag" :class="c.tone">{{ lt(c.label) }}</span></p>
        <p v-if="c.note" class="pc-n">{{ lt(c.note) }}</p>
      </template>
      <ul v-else-if="c.kind === 'list'" class="pc-list">
        <li v-for="r in c.rows" :key="r.label"><span>{{ r.label }}</span><small v-if="r.note">{{ lt(r.note) }}</small></li>
      </ul>
      <div v-else class="pc-btns">
        <button v-for="bt in c.buttons" :key="bt.zh" type="button" class="wb-btn" @click="emit('action', lt(bt))">{{ lt(bt) }}</button>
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
