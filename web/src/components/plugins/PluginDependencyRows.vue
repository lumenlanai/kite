<script setup lang="ts">
// 应用用到的插件，逐行：名称、必需或可选、用途、现在的情况，右侧是下一步按钮或安装进度。
// 情况那一行的高度与右侧的宽度都预先留好，状态怎么变，各行的位置与高度都不动。
import { lt } from '../../util/opsFormat'
import { t, type MessageKey } from '../../i18n'
import type { PluginDependency } from '../../wire/plugins'
import { depAct, depReason, type CatalogState, type DepAct, type DepRun } from './dependency'

const props = defineProps<{
  items: PluginDependency[]
  /** 安装进度，按插件名。 */
  run?: Record<string, DepRun>
  /** 要先单独更新的那几个。 */
  updateFirst?: string[]
  /** 安装确认里只给「去更新 / 去卸载」：其余的安装时会一起办好。 */
  installing?: boolean
  busy?: string
  catalog?: CatalogState
}>()
const emit = defineEmits<{ go: [dep: PluginDependency, act: DepAct] }>()
const first = (d: PluginDependency) => !!props.updateFirst?.includes(d.plugin)
const act = (d: PluginDependency) => {
  const a = depAct(d)
  return props.installing && !first(d) && a !== 'remove' ? null : a
}
</script>

<template>
  <ul class="wb-card pdr" data-testid="plugin-deps">
    <li v-for="d in items" :key="d.plugin" class="pdr-row" :data-testid="`plugin-dep-${d.plugin}`" :data-state="d.state" :data-run="run?.[d.plugin]">
      <span class="pdr-l">
        <span class="pdr-n"><b>{{ lt(d.name) }}</b><span v-if="d.optional" class="wb-tag">{{ t('apps.dep.optional') }}</span></span>
        <span v-if="lt(d.purpose)" class="pdr-p">{{ lt(d.purpose) }}</span>
        <span class="pdr-s" :class="{ ok: d.state === 'ready' }" :title="depReason(d, first(d), catalog)">{{ depReason(d, first(d), catalog) }}</span>
      </span>
      <span class="pdr-r">
        <span v-if="run?.[d.plugin]" class="wb-tag" :class="{ az: run[d.plugin] === 'running', ok: run[d.plugin] === 'done', bad: run[d.plugin] === 'failed' }">{{ t(`apps.dep.run.${run[d.plugin]}` as MessageKey) }}</span>
        <button v-else-if="act(d)" type="button" class="wb-btn" :disabled="busy === d.plugin" :data-testid="`plugin-dep-go-${d.plugin}`" @click="emit('go', d, act(d)!)">{{ t(`apps.dep.act.${act(d)}` as MessageKey) }}</button>
      </span>
    </li>
  </ul>
</template>

<style scoped>
.pdr { margin: 0; padding: 0; list-style: none; background: var(--paper); text-align: left; }
.pdr-row { display: grid; grid-template-columns: minmax(0, 1fr) 116px; align-items: center; gap: 12px; min-height: 60px; box-sizing: border-box; padding: 9px 14px; border-top: 1px solid var(--line-2); }
.pdr-row:first-child { border-top: 0; }
.pdr-l { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.pdr-n { display: flex; align-items: center; gap: 8px; min-width: 0; }
.pdr-n b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); font-size: 13px; font-weight: 600; }
.pdr-n .wb-tag { flex: none; }
.pdr-p { color: var(--ink-2); font-size: 12px; line-height: 1.6; overflow-wrap: anywhere; }
.pdr-s { height: 1.6em; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--gold-ink); font-size: 12px; line-height: 1.6; }
.pdr-s.ok { color: var(--ink-faint); }
.pdr-r { display: flex; align-items: center; justify-content: flex-end; height: 32px; }
@media (max-width: 680px) {
  .pdr-row { grid-template-columns: minmax(0, 1fr) 104px; gap: 8px; padding-inline: 12px; }
  .pdr-s { display: -webkit-box; height: 3.2em; white-space: normal; -webkit-box-orient: vertical; -webkit-line-clamp: 2; }
}
</style>
