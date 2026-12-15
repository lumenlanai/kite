<script setup lang="ts">
// 自建 · 说明的详情：设置 · 插件页签的右栏。说明正文按文档排版（MarkdownRenderer），不是原始文本框。
// 「编辑」把右栏换成说明表单（PluginGuideForm），带「‹ 返回」，不另开弹框。
import { computed, ref } from 'vue'
import { lt } from '../../util/opsFormat'
import type { PluginView } from '../../api/plugins'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { audienceText, pluginStatus, pt } from './pluginText'
import type { PluginAct } from './PluginDetail.vue'

const props = defineProps<{ plugin: PluginView }>()
const emit = defineEmits<{ act: [act: PluginAct] }>()
const p = computed(() => props.plugin)
const status = computed(() => pluginStatus(p.value))
const isOff = computed(() => p.value.state === 'disabled')

const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreItems = computed<PopupMenuItem[]>(() => {
  const go = (act: PluginAct) => () => { moreOpen.value = false; emit('act', act) }
  return [
    isOff.value ? { label: pt('plugins.act.enable'), onClick: go('enable') } : { label: pt('plugins.act.disable'), onClick: go('disable'), testid: 'plugin-disable' },
    { label: pt('plugins.act.delete'), danger: true, separatorBefore: true, onClick: go('uninstall'), testid: 'plugin-uninstall' },
  ]
})
</script>

<template>
  <PluginPaneHead :title="lt(p.name)" :tag="{ text: status.text, cls: status.cls }">
    <button type="button" class="wb-btn primary" data-testid="plugin-primary" @click="emit('act', 'edit')">
      <span class="wb-ico" style="--src: url(/icons/wb/edit.svg)" aria-hidden="true"></span>{{ pt('plugins.act.edit') }}
    </button>
    <button ref="moreBtn" type="button" class="wb-btn" aria-haspopup="menu" :aria-expanded="moreOpen" data-testid="plugin-more" @click="moreOpen = !moreOpen">
      {{ pt('plugins.act.more') }}<span class="wb-ico" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></span>
    </button>
    <PopupMenu :open="moreOpen" :anchor="moreBtn" :items="moreItems" :label="pt('plugins.act.more')" testid="plugin-more-menu" @close="moreOpen = false" />
  </PluginPaneHead>

  <div class="pg-body" data-testid="plugin-detail" data-kind="custom_guide">
    <p class="pg-line">
      <span>{{ pt('plugins.source.customGuide') }}</span>
      <span>{{ audienceText(p) }}</span>
    </p>
    <div class="pg-when" data-testid="guide-when">
      <span class="pg-k">{{ pt('plugins.guide.when') }}</span>
      <span class="pg-v">{{ p.custom?.when }}</span>
    </div>
    <p v-if="isOff" class="pg-off">{{ pt('plugins.guide.offNote') }}</p>

    <p class="wb-sec">{{ pt('plugins.guide.content') }}</p>
    <article class="pg-doc" data-testid="guide-body"><MarkdownRenderer :text="p.custom?.body ?? ''" variant="doc" no-html /></article>

    <p class="wb-sec">{{ pt('plugins.guide.uses') }}</p>
    <div v-if="p.custom?.toolRefs?.length" class="pg-refs">
      <span v-for="(r, i) in p.custom.toolRefs" :key="i" class="pg-ref"><span class="wb-ico" style="--src: url(/icons/wb/plug-own.svg)" aria-hidden="true"></span>{{ lt(r.plugin) }}<em>·</em>{{ lt(r.tool) }}</span>
    </div>
    <p v-else class="pg-none">{{ pt('plugins.guide.usesNone') }}</p>
  </div>
</template>

<style scoped>
.pg-body { display: flex; flex-direction: column; padding: 14px 18px 20px; }
.pg-line { display: flex; flex-wrap: wrap; gap: 4px 16px; margin: 0 0 12px; color: var(--ink-2); font-size: 12.5px; }
.pg-when { display: flex; align-items: baseline; gap: 12px; padding: 10px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); }
.pg-k { flex: none; color: var(--ink-2); font-size: 12.5px; }
.pg-v { font-size: 13.5px; color: var(--ink); }
.pg-off { margin: 8px 0 0; color: var(--ink-2); font-size: 12.5px; }
.pg-doc { padding: 4px 18px; border: 1px solid var(--line); border-radius: 11px; background: var(--paper); font-size: 13.5px; line-height: 1.75; }
.pg-refs { display: flex; flex-wrap: wrap; gap: 8px; }
.pg-ref { display: inline-flex; align-items: center; gap: 6px; padding: 4px 12px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); font-size: 12.5px; color: var(--ink); }
.pg-ref .wb-ico { color: var(--ink-2); }
.pg-ref em { font-style: normal; color: var(--ink-faint); }
.pg-none { margin: 0; color: var(--ink-faint); font-size: 12.5px; }
</style>
