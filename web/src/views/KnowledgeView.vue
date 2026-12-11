<script setup lang="ts">
// 知识页展示记忆星图和文档应用中的项目目录及文档。
// 分页记在地址里（?tab=memory|docs），旧地址 /memory 一跳落到记忆分页；过往对话不再单设分页，在行动页的历史会话里回看。
// 旧的 ?tab=archives（含 ?archive=<编号>）落到行动页：有编号的定位到对应会话。
import { computed, watchEffect } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import WbTabs from '../components/WbTabs.vue'
import MemoryView from './MemoryView.vue'
import ProjectPlansDocs from '../components/groups/ProjectPlansDocs.vue'
import { kiteCap } from '@lumenlanai/kite-web/hooks'
import { SURFACE, surfaceComponent, surfaceCopy } from '@lumenlanai/kite-web/surface'
import { t, type MessageKey } from '../i18n'
import { useWebCapsStore } from '../stores/webCaps'

type Tab = 'memory' | 'docs'
const TABS: Tab[] = ['memory', 'docs']

const route = useRoute()
const router = useRouter()
// 只有记忆一页（内网团队版）：没有分页条与说明，页面贴边；记忆换成插件的组件与标题。
const teamEd = kiteCap('knowledgeMemoryOnly')
const memoryHub = surfaceComponent(SURFACE.memoryHub, MemoryView)
const memoryTitle = surfaceCopy(SURFACE.memoryHub, 'title')
// 文档页签的内容由版本给；版本没给时用云鸢自带的项目文档（存在云鸢自己的对象存储里）。
const caps = useWebCapsStore()
const knowledgeDocs = computed(() => surfaceComponent(SURFACE.knowledgeDocs) ?? (caps.projectPlans ? ProjectPlansDocs : undefined))
const tab = computed<Tab>({
  get: () => (teamEd ? 'memory' : TABS.includes(route.query.tab as Tab) ? (route.query.tab as Tab) : 'memory'),
  // 换分页时只留分页本身：别的分页的定位（?doc=）不跟着走。
  set: (v) => void router.replace({ query: { tab: v } }),
})
watchEffect(() => {
  if (route.query.tab !== 'archives') return
  const archive = typeof route.query.archive === 'string' ? route.query.archive : ''
  void router.replace({ path: '/actions', query: archive ? { locate: archive } : {} })
})
const items = computed(() => TABS.map((key) => ({ key, label: t(`knowledge.tab.${key}`) })))
</script>

<template>
  <div class="kn" :class="{ 't-bare': teamEd }" data-testid="knowledge-page">
    <div class="kn-bar">
      <h1>{{ teamEd && memoryTitle ? t(memoryTitle.key as MessageKey) : t('knowledge.title') }}</h1>
      <template v-if="!teamEd">
        <WbTabs v-model="tab" :items="items" data-testid="knowledge-tabs" />
        <p class="wb-intro kn-intro">{{ t('knowledge.intro') }}</p>
      </template>
    </div>
    <template v-if="tab === 'memory'"><component :is="memoryHub" /></template>
    <component :is="knowledgeDocs" v-else-if="knowledgeDocs" />
  </div>
</template>

<style scoped>
.kn-bar { display: flex; align-items: center; gap: 14px; min-width: 0; padding: 12px clamp(12px, 2vw, 24px) 0; }
.kn-bar h1 { flex: none; margin: 0; font-size: 18px; font-weight: 600; }
.kn-bar :deep(.wb-tabs button) { white-space: nowrap; }
.kn-intro { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
/* 窄窗口里一句说明放不下，与其截成半句不如不放。 */
@media (max-width: 899px) { .kn-intro { display: none; } }
</style>
