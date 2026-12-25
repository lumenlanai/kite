<script setup lang="ts">
// 安全：授权与审计并成一格，左右布局。左栏 = 授权管理 / 审计分类；
// 主区复用授权中心与审计页的内容（标题由左栏接管，经 props 传入）。
// 兼容地址 ?section=pending 会打开授权管理，并显示「等你决定」中的授权请求。
import { computed, onMounted, ref } from 'vue'
import { useFitViewportHeight } from '../composables/useFitViewportHeight'
import { useNarrowDetail } from '../composables/useNarrowDetail'
import { useRoute } from 'vue-router'
import BackToList from '../components/common/BackToList.vue'
import AuthzView from './AuthzView.vue'
import AuditView from './AuditView.vue'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import type { AuditCategory } from '../api/audit'
import { t, type MessageKey } from '../i18n'

type Sel = 'manage' | `audit:${AuditCategory | ''}`
// 旧地址落过来时 query 带着去向：/audit → section=audit（可带 category，或委派页留下的 origin 等价筛选）。
// 只在进来时读一次。
const CATEGORIES: AuditCategory[] = ['crossMachine', 'authorization', 'action', 'fromApp']
const LEGACY_ORIGIN: Record<string, AuditCategory> = { app: 'fromApp', self: 'action', agent: 'crossMachine' }
function initialSel(q: Record<string, unknown>): Sel {
  if (q.section !== 'audit') return 'manage'
  // 旧链接 ?category=delegation 承接一版，落到「来自其他应用」。
  const category = String(q.category ?? '') === 'delegation' ? 'fromApp' : String(q.category ?? '')
  if ((CATEGORIES as string[]).includes(category)) return `audit:${category as AuditCategory}`
  const origin = LEGACY_ORIGIN[String(q.origin ?? '')]
  return origin ? `audit:${origin}` : 'audit:'
}
const shellEl = ref<HTMLElement | null>(null)
useFitViewportHeight(shellEl)
const route = useRoute()
const sel = ref<Sel>(initialSel(route.query))
// 带着去向进来的（旧地址、通知）直接看那一项；从导航进来先看列表。
const { detail, showDetail, backToList } = useNarrowDetail(shellEl, !!route.query.section)
function pick(v: Sel) {
  sel.value = v
  showDetail()
}
const dialogs = useRouteDialogsStore()
onMounted(() => {
  if (route.query.section === 'pending') dialogs.open('waiting')
})
const AUDIT: { key: AuditCategory | ''; label: MessageKey }[] = [
  { key: '', label: 'sec.audit.all' },
  { key: 'crossMachine', label: 'audit.category.crossMachine' },
  { key: 'authorization', label: 'audit.category.authorization' },
  { key: 'action', label: 'audit.category.action' },
  { key: 'fromApp', label: 'audit.category.fromApp' },
]
const isAudit = computed(() => sel.value.startsWith('audit:'))
const auditCategory = computed(() => (isAudit.value ? (sel.value.slice(6) as AuditCategory | '') : ''))
const title = computed(() => {
  if (sel.value === 'manage') return t('sec.title.manage')
  const label = AUDIT.find((a) => a.key === auditCategory.value)?.label
  return t('sec.title.audit', { name: label ? t(label) : '' })
})
</script>

<template>
  <div ref="shellEl" class="wb-shell wb-drill" :class="{ 'in-detail': detail }" data-testid="security-view">
    <aside class="wb-list">
      <div v-rail class="wb-list-scroll">
        <div class="wb-rail-head"><b>{{ t('topbar.tab.security') }}</b><span>{{ t('sec.rail.sub') }}</span></div>
        <p class="wb-group">{{ t('sec.group.authz') }}</p>
        <button type="button" class="wb-item" :class="{ on: sel === 'manage' }" data-testid="sec-manage" @click="pick('manage')">
          <span class="wb-item-name"><b>{{ t('sec.item.manage') }}</b></span>
        </button>
        <p class="wb-group">{{ t('sec.group.audit') }}</p>
        <button
          v-for="a in AUDIT" :key="a.key" type="button" class="wb-item" :class="{ on: sel === `audit:${a.key}` }"
          :data-testid="`sec-audit-${a.key || 'all'}`" @click="pick(`audit:${a.key}`)"
        >
          <span class="wb-item-name"><b>{{ t(a.label) }}</b></span>
        </button>
      </div>
    </aside>
    <section class="wb-main sh-main">
      <header class="wb-main-head"><BackToList @click="backToList" /><h2 data-testid="sec-title">{{ title }}</h2></header>
      <div :key="isAudit ? 'audit' : 'authz'" class="sh-body">
        <AuditView v-if="isAudit" embedded :category="auditCategory" />
        <AuthzView v-else embedded />
      </div>
    </section>
  </div>
</template>

<style scoped>
.sh-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; padding: 4px 16px 16px; animation: wb-rise .3s cubic-bezier(.22,1,.36,1) both; }
@media (prefers-reduced-motion: reduce) { .sh-body { animation: none; } }
</style>
