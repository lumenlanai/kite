<script setup lang="ts">
// 卸载 / 移除 / 删除、停用（有应用用着它时）、更新、更改运行位置：设置 · 插件页签右栏里的确认视图，不另开确认框（设置本身已经是一层）。
// 主操作在设置弹框底栏（危险操作朱红），取消靠标题行返回按钮。
import { computed, onMounted, ref } from 'vue'
import { t, type MessageKey } from '../../i18n'
import { lt } from '../../util/opsFormat'
import type { LocalText } from '../../wire/events'
import { isContentUpdate, pluginsApi, PluginUpdateChangedError, upgradeDiffLines, type PluginMachine, type PluginRunOn, type PluginView } from '../../api/plugins'
import { effectText } from './dependency'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import PluginRunPicker, { type RunChoice } from './PluginRunPicker.vue'
import { failureText, pname, pt } from './pluginText'
import { pluginSay } from './pluginToast'

export type ConfirmKind = 'uninstall' | 'disable' | 'upgrade' | 'runOn'
const props = defineProps<{ kind: ConfirmKind; plugin: PluginView }>()
const emit = defineEmits<{ back: []; done: [kind: ConfirmKind, plugin: PluginView | null, kept?: LocalText[]]; changed: [plugin: PluginView] }>()

const p = computed(() => props.plugin)
const name = computed(() => pname(p.value))
const diff = computed(() => upgradeDiffLines(p.value))
const hasDiff = computed(() => diff.value.length > 0 || !!p.value.availableDiff?.connectChanged)
/** 办了以后会缺能力的应用。 */
const affected = computed(() => (props.kind === 'upgrade' ? p.value.availableDiff?.affectedApps : props.kind === 'runOn' ? [] : p.value.usedBy) ?? [])
/** 处理文件的应用可以装在多台电脑上。 */
const multi = computed(() => !!p.value.permissions.multiMachine && !p.value.fromMachineId)
/** 这个插件能选的运行位置（云端 / 电脑）；接口没给时两种都列。从文件夹装的只能回原来那台电脑。 */
const options = computed<RunChoice[]>(() => {
  if (p.value.fromMachineId) return ['machine']
  const o = p.value.permissions.runOptions.filter((k): k is 'cloud' | 'machine' => k === 'cloud' || k === 'machine')
  if (multi.value && o.includes('machine')) return [...(p.value.source === 'official' && p.value.scope === 'user' ? ['all' as const] : []), 'machine', ...o.filter((k) => k === 'cloud')]
  return o.length ? o : ['cloud', 'machine']
})
const machines = ref<PluginMachine[]>([])
const runKind = ref<RunChoice>(p.value.runOn.allMachines ? 'all' : p.value.fromMachineId || p.value.runOn.kind === 'machine' ? 'machine' : 'cloud')
/** 选中的电脑编号。 */
const machine = ref(p.value.fromMachineId ? '' : p.value.runOn.machineId ?? '')
const picked = ref<string[]>([...(p.value.runOn.machineIds ?? [])])
const busy = ref(false)
const failed = ref('')

onMounted(async () => {
  if (props.kind === 'runOn') {
    const all = await pluginsApi.machines().catch(() => [])
    machines.value = p.value.fromMachineId ? all.filter((m) => m.id === p.value.fromMachineId) : all
    if (!machine.value) machine.value = machines.value.find((m) => m.online)?.id ?? ''
  }
})

const verb = computed(() => (p.value.kind === 'package' ? 'uninstall' : p.value.kind === 'custom_guide' ? 'delete' : 'remove'))
const title = computed(() => {
  if (props.kind === 'upgrade' && isContentUpdate(p.value)) return pt('plugins.confirm.upgradeContentTitle', { name: name.value })
  if (props.kind === 'upgrade') return pt('plugins.confirm.upgradeTitle', { name: name.value, from: p.value.version ?? '', to: p.value.availableVersion ?? '' })
  if (props.kind === 'runOn') return pt('plugins.confirm.runOnTitle', { name: name.value })
  if (props.kind === 'disable') return pt('plugins.confirm.disableTitle', { name: name.value })
  return pt(`plugins.confirm.${verb.value}Title`, { name: name.value })
})
const unchanged = computed(() => {
  if (props.kind !== 'runOn') return false
  const on = p.value.runOn
  if (runKind.value === 'all') return !!on.allMachines
  if (runKind.value !== on.kind || on.allMachines) return false
  if (runKind.value === 'cloud') return true
  if (!multi.value) return machine.value === on.machineId
  const now = on.machineIds ?? []
  return picked.value.length === now.length && picked.value.every((id) => now.includes(id))
})
const noMachine = computed(() => (runKind.value === 'all' && !machines.value.length) || (runKind.value === 'machine' && (multi.value ? !picked.value.length : !machine.value)))

async function confirm() {
  if (busy.value) return
  busy.value = true
  failed.value = ''
  try {
    if (props.kind === 'uninstall') { const kept = await pluginsApi.uninstall(p.value.installId); emit('done', 'uninstall', null, kept) }
    else if (props.kind === 'disable') emit('done', 'disable', await pluginsApi.setState(p.value.installId, 'disabled'))
    else if (props.kind === 'upgrade') emit('done', 'upgrade', await pluginsApi.upgrade(p.value))
    else {
      const to: PluginRunOn = runKind.value === 'cloud' ? { kind: 'cloud' }
        : runKind.value === 'all' ? { kind: 'machine', allMachines: true }
          : multi.value ? { kind: 'machine', machineIds: picked.value }
            : { kind: 'machine', machineId: machine.value, machineName: machines.value.find((m) => m.id === machine.value)?.name }
      emit('done', 'runOn', await pluginsApi.setState(p.value.installId, 'active', to))
    }
  } catch (e) {
    // 新版本在确认前又变了：交回最新内容（差异随之刷新），由浮层说明，不提交。
    if (e instanceof PluginUpdateChangedError) emit('changed', e.plugin)
    else {
      // 说得清原因的走浮层（底栏一行放不下），其余照旧。
      const why = failureText(e)
      if (why) pluginSay(why, 'error')
      else failed.value = pt('plugins.toast.failed')
    }
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <PluginPaneHead :title="title" back @back="emit('back')" />
  <div class="pcp" data-testid="plugin-confirm" :data-kind="kind">
    <template v-if="kind === 'uninstall'">
      <p class="pcp-p">{{ pt(`plugins.confirm.uninstallBody.${p.kind}`) }}</p>
    </template>
    <p v-else-if="kind === 'disable'" class="pcp-p">{{ pt('plugins.confirm.disableBody') }}</p>
    <template v-else-if="kind === 'upgrade'">
      <p class="pcp-p">{{ isContentUpdate(p) ? pt(hasDiff ? 'plugins.confirm.upgradeContentBody' : 'plugins.confirm.upgradeContentBodyPlain') : pt(hasDiff ? 'plugins.confirm.upgradeBody' : 'plugins.confirm.upgradeBodyPlain') }}</p>
      <ul v-if="hasDiff" class="wb-card pcp-diff" data-testid="plugin-diff">
        <li v-for="(d, i) in diff" :key="i" class="pcp-d">
          <span class="wb-tag" :class="d.change === 'added' ? 'ok' : d.change === 'stricter' || d.change === 'changed' ? 'warn' : ''">{{ pt(`plugins.diff.${d.change}`) }}</span>
          <span class="pcp-dl"><b>{{ lt(d.label) }}</b><small v-if="d.note">{{ lt(d.note) }}</small></span>
        </li>
        <li v-if="p.availableDiff?.connectChanged" class="pcp-d" data-testid="plugin-reconnect-after"><span class="wb-tag warn">{{ pt('plugins.sec.account') }}</span><span class="pcp-dl"><b>{{ pt('plugins.confirm.reconnect') }}</b></span></li>
      </ul>
    </template>
    <template v-else>
      <PluginRunPicker v-model:kind="runKind" v-model:machine="machine" v-model:picked="picked" :multi="multi" :options="options" :machines="machines" />
      <p class="pcp-p pcp-faint">{{ pt('plugins.confirm.runOnBody') }}</p>
    </template>
    <section v-if="affected.length" data-testid="plugin-affected">
      <p class="pcp-p">{{ t(`apps.dep.affected.${kind}` as MessageKey) }}</p>
      <ul class="wb-card pcp-diff pcp-apps">
        <li v-for="a in affected" :key="a.installId" class="pcp-a"><b>{{ lt(a.name) }}</b><small>{{ effectText(a) }}</small></li>
      </ul>
    </section>
  </div>
  <PluginFoot>
    <span v-if="failed" class="pf-msg bad" role="alert">{{ failed }}</span>
    <button
      type="button" :class="kind === 'uninstall' ? 'danger' : 'primary'" :disabled="busy || unchanged || (kind === 'runOn' && noMachine)" data-testid="plugin-confirm-go"
      @click="confirm"
    >{{ kind === 'uninstall' ? pt(`plugins.act.${verb}`) : kind === 'upgrade' ? pt('plugins.act.upgrade') : kind === 'disable' ? pt('plugins.act.disable') : pt('plugins.form.save') }}</button>
  </PluginFoot>
</template>

<style scoped>
.pcp { display: grid; gap: 12px; padding: 16px 18px 20px; }
.pcp-p { max-width: 56em; margin: 0; font-size: 13.5px; line-height: 1.7; color: var(--ink); text-wrap: pretty; line-break: strict; }
.pcp-faint { color: var(--ink-2); font-size: 12.5px; }
.pcp-diff { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.pcp-d { display: grid; grid-template-columns: 4.5em minmax(0, 1fr); gap: 12px; align-items: start; padding: 10px 14px; border-top: 1px solid var(--line-2); }
.pcp-apps { margin-top: 8px; }
.pcp-a { display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 2px 12px; padding: 10px 14px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); }
.pcp-a:first-child { border-top: 0; }
.pcp-a b { font-weight: 600; }
.pcp-a small { color: var(--ink-2); font-size: 12px; }
.pcp-d:first-child { border-top: 0; }
.pcp-d .wb-tag { justify-content: center; }
.pcp-dl { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.pcp-dl b { font-size: 13px; font-weight: 600; color: var(--ink); }
.pcp-dl small { font-size: 12px; color: var(--ink-2); }
</style>
