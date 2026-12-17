<script setup lang="ts">
// 自建 · 说明的详情（D-PLUG v4.3 §6.3）：头部与插件包同一套（图标、名称、「自建」标记、「更多」：编辑、停用 / 启用、删除），
// 描述行写「什么时候读」，停用时提示条带「启用」；下面是说明正文（按文档排版，MarkdownRenderer）、会用到的能力、给谁用。
// 「编辑」把主区换成说明表单（PluginGuideForm），带「‹ 返回」，不另开弹框。
import { computed } from 'vue'
import { lt } from '../../util/opsFormat'
import type { PluginView } from '../../api/plugins'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import PluginDetailHead from './PluginDetailHead.vue'
import { audienceText, pt, sourceText } from './pluginText'
import type { PluginAct } from './PluginDetail.vue'

/** plugins：已装与自建的全部插件，用来把「会用到」的能力编号换成显示名（接口只回编号）。 */
const props = defineProps<{ plugin: PluginView; plugins?: PluginView[] }>()
const emit = defineEmits<{ act: [act: PluginAct] }>()
const p = computed(() => props.plugin)
/** 会用到的能力：插件显示名 · 能力显示名；认不出来的（插件已被移除）不显示，不露内部名。 */
const uses = computed(() =>
  (p.value.custom?.toolRefs ?? []).flatMap((r) => {
    if (lt(r.plugin) && lt(r.tool)) return [{ plugin: lt(r.plugin), tool: lt(r.tool), key: r.ref }]
    for (const x of props.plugins ?? []) {
      const tl = x.permissions.tools.find((y) => y.name === r.ref)
      if (tl) return [{ plugin: lt(x.displayName), tool: lt(tl.label), key: r.ref }]
    }
    return []
  }),
)
const when = computed(() => (p.value.custom?.when ? pt('plugins.guide.whenLine', { when: p.value.custom.when }) : ''))
</script>

<template>
  <div class="pg" data-testid="plugin-detail" data-kind="custom_guide">
    <PluginDetailHead :plugin="p" :desc="when" @act="(a) => emit('act', a)" />

    <div class="pg-sec">
      <p class="pg-t">{{ pt('plugins.guide.content') }}<button v-if="p.editable" type="button" class="pg-link" data-testid="guide-edit" @click="emit('act', 'edit')">{{ pt('plugins.act.edit') }}</button></p>
      <article class="pg-doc" data-testid="guide-body"><MarkdownRenderer :text="p.custom?.body ?? ''" variant="doc" no-html /></article>
    </div>

    <div class="pg-sec">
      <p class="pg-t">{{ pt('plugins.guide.uses') }}</p>
      <div v-if="uses.length" class="pg-refs">
        <span v-for="r in uses" :key="r.key" class="pg-ref"><span class="wb-ico" style="--src: url(/icons/wb/plug-own.svg)" aria-hidden="true"></span>{{ r.plugin }}<em>·</em>{{ r.tool }}</span>
      </div>
      <p v-else class="pg-none">{{ pt('plugins.guide.usesNone') }}</p>
    </div>

    <dl class="pg-about">
      <div><dt>{{ pt('plugins.row.source') }}</dt><dd>{{ sourceText(p) }}</dd></div>
      <div><dt>{{ pt('plugins.row.audience') }}</dt><dd>{{ audienceText(p) }}</dd></div>
    </dl>
  </div>
</template>

<style scoped>
.pg { display: flex; flex-direction: column; padding: 26px 0 28px; }
.pg-sec { margin-top: 22px; }
.pg-t { display: flex; align-items: center; gap: 8px; margin: 0 0 10px; color: var(--ink); font-size: 14px; font-weight: 600; }
.pg-link { margin-left: auto; border: 0; background: none; padding: 2px 6px; border-radius: 6px; color: var(--azure-ink); font: inherit; font-size: 12.5px; font-weight: 400; cursor: pointer; }
.pg-link:hover { background: var(--azure-wash); }
.pg-doc { padding: 4px 18px; border: 1px solid var(--line); border-radius: 11px; background: var(--paper); font-size: 13.5px; line-height: 1.75; }
.pg-refs { display: flex; flex-wrap: wrap; gap: 8px; }
.pg-ref { display: inline-flex; align-items: center; gap: 6px; padding: 4px 12px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); font-size: 12.5px; color: var(--ink); }
.pg-ref .wb-ico { color: var(--ink-2); }
.pg-ref em { font-style: normal; color: var(--ink-faint); }
.pg-none { margin: 0; color: var(--ink-faint); font-size: 12.5px; }
.pg-about { margin: 26px 0 0; padding-top: 16px; border-top: 1px solid var(--line-2); display: flex; flex-direction: column; gap: 12px; }
.pg-about > div { display: grid; grid-template-columns: 96px minmax(0, 1fr); gap: 10px; }
.pg-about dt { color: var(--ink-faint); font-size: 12px; }
.pg-about dd { margin: 0; color: var(--ink); font-size: 13px; }
</style>
