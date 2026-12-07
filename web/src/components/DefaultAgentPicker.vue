<script setup lang="ts">
// 默认智能体选择：单选列表，首项「跟随机器」，其余只列「允许且已装」的（候选由调用方给）。
// 只改待存值（v-model）：设备页的「默认智能体」弹框与机器设置弹框「基本设置」共用。
import { computed } from 'vue'
import { t } from '../i18n'
import { toast } from '../composables/useToast'
import { dispatchBlock, dispatchBlockText } from '../util/agentCaps'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; choices: string[]; modelValue: string; busy?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [agent: string] }>()

const saved = computed(() => props.machine.defaultAgent ?? '')
const rows = computed(() => {
  const info = new Map((props.machine.supportedAgents ?? []).map((a) => [a.name, a]))
  const ver = new Map(props.machine.agents.map((a) => [a.name, a.version]))
  const reported = new Map(props.machine.agents.map((a) => [a.name, a]))
  return props.choices.map((name) => {
    const display = info.get(name)?.display || reported.get(name)?.custom?.display
    // 默认智能体也是委派的回落：电脑说它不能派活的置灰，并说明为什么（当前已存的那一项照旧可见）。
    const blocked = dispatchBlockText(dispatchBlock(reported.get(name)))
    return { name, display: display && display !== name ? display : '', version: info.get(name)?.version || ver.get(name) || '', blocked }
  })
})
const name = `dap-${Math.random().toString(36).slice(2, 8)}`
const pick = (agent: string) => { if (!props.busy) emit('update:modelValue', agent) }
// 置灰的点按不选中，只说清原因（浮层，不占位）。
function refuse(e: Event, a: { name: string; blocked: string }) {
  if (!a.blocked || a.name === saved.value) return
  e.preventDefault()
  toast(a.blocked)
}
</script>

<template>
  <div class="dap" role="radiogroup" :aria-label="t('dev.kv.defaultAgent')" data-testid="agent-picker">
    <label class="dap-opt" :class="{ on: modelValue === '' }" data-default-agent="" data-testid="agent-choice">
      <input type="radio" class="dap-radio" :name="name" value="" :checked="modelValue === ''" :disabled="busy" @change="pick('')" />
      <span class="dap-txt">
        <span class="dap-main">{{ t('dev.agent.follow') }}</span>
        <span class="dap-sub">{{ t('dev.agent.followSub') }}</span>
      </span>
      <span v-if="saved === ''" class="dap-tag">{{ t('dev.edit.current') }}</span>
    </label>
    <label v-for="a in rows" :key="a.name" class="dap-opt" :class="{ on: modelValue === a.name, blocked: !!a.blocked && a.name !== saved }" :title="a.blocked || undefined" :data-default-agent="a.name" data-testid="agent-choice">
      <input type="radio" class="dap-radio" :name="name" :value="a.name" :checked="modelValue === a.name" :disabled="busy" :aria-disabled="(!!a.blocked && a.name !== saved) || undefined" @click="refuse($event, a)" @change="pick(a.name)" />
      <span class="dap-txt">
        <span class="dap-main"><b class="dap-id">{{ a.name }}</b><span v-if="a.display" class="dap-disp">{{ a.display }}</span></span>
        <span v-if="a.version" class="dap-sub tnum">{{ a.version }}</span>
      </span>
      <span v-if="saved === a.name" class="dap-tag">{{ t('dev.edit.current') }}</span>
    </label>
    <p v-if="!rows.length" class="dap-note" data-testid="agent-none">{{ t('dev.agent.none') }}</p>
  </div>
</template>

<style scoped>
.dap { display: grid; gap: 2px; }
.dap-opt { display: grid; grid-template-columns: 16px minmax(0, 1fr) auto; align-items: start; gap: 10px; padding: 9px 10px; border-radius: 10px; cursor: pointer; transition: background .15s; }
.dap-opt:hover { background: var(--paper-3, rgba(127,127,127,.08)); }
.dap-opt.on { background: color-mix(in srgb, var(--azure) 9%, transparent); }
.dap-opt:has(.dap-radio:disabled) { cursor: default; }
.dap-opt.blocked { opacity: .55; }
.dap-radio { appearance: none; width: 16px; height: 16px; margin: 2px 0 0; border: 1.5px solid var(--ink-faint); border-radius: 50%; background: var(--paper); cursor: inherit; transition: border-color .15s, box-shadow .15s; }
.dap-radio:checked { border-color: var(--azure); box-shadow: inset 0 0 0 3.5px var(--paper), inset 0 0 0 8px var(--azure); }
.dap-radio:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.dap-txt { display: grid; gap: 3px; min-width: 0; }
.dap-main { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; font-size: 13.5px; line-height: 20px; color: var(--ink); }
.dap-id { font-family: var(--mono); font-size: 13px; font-weight: 500; }
.dap-disp { font-size: 12.5px; color: var(--ink-2); }
.dap-sub { font-size: 12px; line-height: 18px; color: var(--ink-2); text-wrap: pretty; }
.dap-tag { align-self: center; padding: 1px 7px; font-size: 11.5px; line-height: 18px; color: var(--ink-2); background: var(--paper-3, rgba(127,127,127,.12)); border-radius: 999px; white-space: nowrap; }
.dap-note { margin: 8px 10px 0; font-size: 12px; line-height: 1.6; color: var(--ink-2); }
</style>
