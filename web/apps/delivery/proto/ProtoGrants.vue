<script setup lang="ts">
// 逐项选择这个应用能看什么：安装框与权限弹框用同一块。名称、说明和去向都由云鸢写，不预选。
import { computed } from 'vue'
import { locale } from '../i18n'
export type Grants = { sessions?: boolean; files?: boolean }
defineProps<{ value: Grants; disabled?: boolean; /** 已经关联了几个对话 */ linked?: number }>()
const emit = defineEmits<{ set: [key: keyof Grants, on: boolean] }>()
const L = {
  zh: { yes: '允许', no: '不允许', reach: '看到的内容可能写进：知更、巡枝、GitHub', linked: (n: number) => `现在关联了 ${n} 个`, rows: [
    ['sessions', '查看关联的对话', '只看你或你的智能体关联给它的对话：标题、状态、最近内容和等你处理的事。不能发消息'],
    ['files', '查看关联行动的文件清单', '只看文件的名称、大小和时间，看不到内容'],
  ] as const },
  en: { yes: 'Allow', no: 'Don’t allow', reach: 'What it sees may be written to: Robin, Flicker, GitHub', linked: (n: number) => `${n} linked now`, rows: [
    ['sessions', 'View linked sessions', 'Only sessions you or your agents link to it: titles, status, recent content and what’s waiting for you. It can’t send messages'],
    ['files', 'View the file list of linked actions', 'File names, sizes and times only, not their contents'],
  ] as const },
}
const s = computed(() => L[locale.value])
</script>
<template>
  <div class="pg" data-testid="grants">
    <div v-for="[key, name, detail] in s.rows" :key="key" class="pg-row" :data-key="key">
      <div class="pg-what"><b>{{ name }}<small v-if="linked !== undefined && key === 'sessions'">{{ s.linked(linked) }}</small></b><p>{{ detail }}</p></div>
      <div class="pg-pick" role="radiogroup" :aria-label="name">
        <button v-for="on in [false, true]" :key="String(on)" type="button" role="radio" :aria-checked="value[key] === on" :disabled="disabled" :data-on="on" @click="emit('set', key, on)">{{ on ? s.yes : s.no }}</button>
      </div>
    </div>
    <p class="pg-reach">{{ s.reach }}</p>
  </div>
</template>
<style scoped>
.pg-row { display: flex; align-items: center; gap: 20px; min-height: 68px; padding: 10px 16px; border-bottom: 1px solid var(--line-2); }
.pg-what { flex: 1 1 auto; min-width: 0; }
.pg-what b { font-size: 13px; font-weight: 600; }
.pg-what small { margin-left: 10px; color: var(--ink-2); font-size: 12px; font-weight: 400; }
.pg-what p, .pg-reach { margin: 2px 0 0; color: var(--ink-2); font-size: 12.5px; line-height: 19px; }
.pg-reach { margin: 0; padding: 10px 16px; }
.pg-pick { flex: none; display: inline-flex; gap: 2px; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper); }
.pg-pick button { min-width: 76px; min-height: 30px; padding: 0 10px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font-size: 13px; white-space: nowrap; cursor: pointer; }
.pg-pick button:hover:not(:disabled) { color: var(--ink); }
.pg-pick button:disabled { cursor: default; }
.pg-pick [aria-checked='true'] { background: var(--azure-wash); color: var(--azure-strong); font-weight: 600; }
.pg-pick [data-on='false'][aria-checked='true'] { background: var(--paper-3); color: var(--ink); }
@media (max-width: 680px) { .pg-row { flex-direction: column; align-items: stretch; gap: 8px; padding-inline: 12px; } .pg-pick button { flex: 1; } .pg-pick { align-self: stretch; } }
</style>
