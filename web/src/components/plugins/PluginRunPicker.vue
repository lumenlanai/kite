<script setup lang="ts">
// 「在哪里运行」：可选卡 + 选电脑。安装确认与详情里「更改」共用。选中的是电脑的编号（接口按编号，名字只用于显示）。
// 只装一台时，不在线的电脑列出但不可选；处理文件的应用（multi）可以勾几台或选全部，离线的也能选，上线后自动装。
import { computed } from 'vue'
import type { PluginMachine } from '../../api/plugins'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import { pt } from './pluginText'

export type RunChoice = 'cloud' | 'machine' | 'all'
const props = defineProps<{ options: RunChoice[]; machines: PluginMachine[]; multi?: boolean; /** 电脑列表还没读到：先不说「没有电脑」。 */ pending?: boolean }>()
const kind = defineModel<RunChoice>('kind', { required: true })
const machine = defineModel<string>('machine', { required: true })
const picked = defineModel<string[]>('picked', { default: () => [] })
const title = (r: RunChoice) => pt(props.multi ? `plugins.confirm.multi.${r}` : `plugins.confirm.run.${r as 'cloud' | 'machine'}`)
function toggle(id: string) {
  picked.value = picked.value.includes(id) ? picked.value.filter((x) => x !== id) : [...picked.value, id]
}
const machineOptions = computed<KOption[]>(() => props.machines.map((m) => ({ value: m.id, label: m.name, sub: m.online ? undefined : pt('plugins.run.offline'), disabled: !m.online })))
</script>

<template>
  <div class="prp">
    <div class="prp-runs" role="radiogroup" :aria-label="pt('plugins.confirm.where')">
      <button
        v-for="r in options" :key="r" type="button" role="radio" class="prp-run" :class="{ on: kind === r }" :aria-checked="kind === r" :data-testid="`plugin-run-${r}`"
        @click="kind = r"
      >
        <span class="prp-radio" aria-hidden="true"></span>
        <span class="prp-txt"><b>{{ title(r) }}</b><span v-if="!multi && r !== 'all'">{{ pt(`plugins.confirm.run.${r}Line`) }}</span></span>
      </button>
    </div>
    <p v-if="multi && kind !== 'cloud' && !machines.length && !pending" class="prp-note" data-testid="plugin-run-none">{{ pt('plugins.run.none') }}</p>
    <div v-else-if="kind === 'machine' && multi" class="prp-list" data-testid="plugin-run-machines">
      <label v-for="m in machines" :key="m.id" class="prp-pick">
        <input type="checkbox" :checked="picked.includes(m.id)" @change="toggle(m.id)" />
        <span>{{ m.name }}</span><small v-if="!m.online">{{ pt('plugins.run.offline') }}</small>
      </label>
    </div>
    <div v-else-if="kind === 'machine'" class="prp-machine">
      <KSelect v-model="machine" :options="machineOptions" :label="pt('plugins.confirm.machine')" testid="plugin-run-machine" />
      <p class="prp-note">{{ pt('plugins.confirm.machineHint') }}</p>
    </div>
  </div>
</template>

<style scoped>
.prp-runs { display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr)); gap: 8px; }
.prp-run { display: flex; align-items: flex-start; gap: 10px; padding: 10px 12px; text-align: left; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); font: inherit; color: var(--ink); cursor: pointer; transition: border-color .15s ease, background-color .15s ease; }
.prp-run:hover { border-color: var(--azure-soft); }
.prp-run.on { border-color: var(--azure); background: var(--azure-wash); }
.prp-run:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.prp-radio { flex: none; width: 14px; height: 14px; margin-top: 2px; border: 1.5px solid var(--line); border-radius: 50%; box-sizing: border-box; background: var(--paper-2); }
.prp-run.on .prp-radio { border: 4px solid var(--azure); background: var(--paper); }
.prp-txt { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.prp-txt b { font-size: 13px; font-weight: 600; }
.prp-txt span { font-size: 12px; color: var(--ink-2); }
.prp-list { margin-top: 10px; max-height: 220px; overflow-y: auto; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.prp-pick { display: flex; align-items: center; gap: 8px; min-height: 36px; padding: 0 12px; font-size: 13px; cursor: pointer; }
.prp-pick + .prp-pick { border-top: 1px solid var(--line-2); }
.prp-pick small { margin-left: auto; color: var(--ink-faint); font-size: 12px; }
.prp-machine { margin-top: 10px; max-width: 300px; }
.prp-note { margin: 6px 0 0; font-size: 12px; color: var(--ink-faint); line-height: 1.6; }
</style>
