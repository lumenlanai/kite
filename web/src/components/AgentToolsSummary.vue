<script setup lang="ts">
// 设备页右栏的「编码工具」：标题 + 至多两行概括 + 「更多」。完整列表与全部操作（装 / 升级 / 重试 / 改用云鸢维护的版本）
// 在点「更多」打开的弹框里（AgentToolsDialog → AgentInstallList），这里只读电脑上报的状态，不做任何操作。
// 概括与列表读同一个 installRows()；弹框关掉后列表里「正在安装」的乐观态随之丢失，这里以电脑上报的为准。
import { computed, ref } from 'vue'
import AgentToolsDialog from './AgentToolsDialog.vue'
import ChevronIcon from './icons/ChevronIcon.vue'
import { useAgentCatalog } from '../composables/useAgentCatalog'
import { installRows, installSummary, installView } from '../util/agentInstall'
import { t, tn } from '../i18n'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine }>()
const emit = defineEmits<{ upgrade: [] }>()
const { catalog } = useAgentCatalog()

const items = computed(() => installRows(props.machine, catalog.value).map((r) => ({ display: r.display, view: installView(r.agent, props.machine, r.manageable) })))
const sum = computed(() => installSummary(items.value))

// 第 1 行：已装 / 可升级 / 未装，为 0 的省略；一家都没有时说没有。
const line1 = computed(() => {
  if (!items.value.length) return t('install.summary.empty')
  const s = sum.value
  return [
    s.installed ? tn('install.summary.installed', s.installed) : '',
    s.update ? tn('install.summary.update', s.update) : '',
    s.missing ? tn('install.summary.missing', s.missing) : '',
  ].filter(Boolean).join(t('install.summary.sep'))
})
// 第 2 行：正在安装的、没装上的；都没有就不渲染。
const line2 = computed(() => {
  const s = sum.value
  const installing = s.installing === 1 ? t('install.summary.installingOne', { name: s.installingName }) : s.installing > 1 ? t('install.summary.installingMany', { n: s.installing }) : ''
  const failed = s.failed ? tn('install.summary.failed', s.failed) : ''
  return [installing, failed].filter(Boolean).join(t('install.summary.sep'))
})

// 弹框：先 open=false 等收回动画播完（closed）再卸，否则收回没机会播。
const mounted = ref(false)
const open = ref(false)
function openDialog() {
  mounted.value = true
  open.value = true
}
defineExpose({ openDialog })
</script>

<template>
  <section id="dev-tools" class="ats" data-testid="agent-tools-summary">
    <div class="ats-head">
      <p class="ats-h">{{ t('install.section') }}</p>
      <button v-if="machine.online" type="button" class="ats-more" data-testid="agent-tools-more" @click="openDialog">{{ t('install.more') }}<ChevronIcon :size="13" dir="right" /></button>
    </div>
    <p v-if="!machine.online" class="ats-l" data-testid="ats-offline">{{ t('install.offline') }}</p>
    <template v-else>
      <p v-if="line1" class="ats-l" data-testid="ats-line1">{{ line1 }}</p>
      <p v-if="line2" class="ats-l" :class="{ bad: sum.failed > 0 }" data-testid="ats-line2">{{ line2 }}</p>
    </template>
    <AgentToolsDialog v-if="mounted" :machine="machine" :open="open" @close="open = false" @closed="mounted = false" @upgrade="open = false; emit('upgrade')" />
  </section>
</template>

<style scoped>
.ats { margin: 14px 0 12px; }
.ats-head { display: flex; align-items: center; justify-content: space-between; gap: 10px; margin: 0 0 6px; min-width: 0; }
.ats-h { margin: 0; font-size: 11px; font-weight: 600; letter-spacing: .1em; color: var(--ink-faint); }
.ats-more { flex: none; display: inline-flex; align-items: center; gap: 2px; padding: 2px 0 2px 6px; font: inherit; font-size: 12.5px; color: var(--azure-ink); background: transparent; border: 0; border-radius: 6px; cursor: pointer; }
.ats-more:hover { color: var(--azure-strong); }
.ats-more:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.ats-l { margin: 0; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; overflow-wrap: anywhere; }
.ats-l + .ats-l { margin-top: 2px; }
.ats-l.bad { color: var(--warn-ink, #b7791f); }
</style>
