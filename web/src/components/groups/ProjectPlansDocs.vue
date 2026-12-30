<script setup lang="ts">
// 知识页「文档」分页的内置内容：按项目分组的项目文档（群聊纪要「存成项目预案」存来的就在这里）。
// 正文存在云鸢自己的对象存储里（单人自托管开箱即用；也可以接 S3 兼容的存储）。装了接文档应用的版本时，这一页由那个版本换成它自己的文档。
// 左：项目与文档列表（只在自己的栏里滚动）；右：正文、版本、来源、下载。
import './groupsTone.css'
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { GroupApiError, groupErrorText, plansApi } from '../../api/groups'
import { useCursorPager } from '../../composables/useCursorPager'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import PagerFooter from '../PagerFooter.vue'
import { listTime } from '../../views/actionCenter/timeText'
import type { PlanDocView, PlanSummaryView } from '../../wire/events'
import { groupToastError } from './groupToast'
import { g } from './groupsModel'

const route = useRoute()
const router = useRouter()
const q = ref('')
// 一次一页，列表滚到底再取下一页。没有这项功能的服务端回 404，按没有文档算。
const pager = useCursorPager<PlanSummaryView>(async (after) => {
  try {
    const page = await plansApi.list({ after })
    return { items: page.plans, next: page.next }
  } catch (e) {
    if (e instanceof GroupApiError && e.status === 404) return { items: [] }
    throw e
  }
})
const { items: plans, loading, failed, done, setScroller, onScroll, retry } = pager
// 筛选只看已取到的：筛完不够一屏就接着取，后面几页里的也找得到。
watch(q, () => void nextTick(onScroll))
const projects = computed(() => {
  const by = new Map<string, PlanSummaryView[]>()
  for (const d of plans.value) {
    if (q.value && !`${d.project}${d.title}`.includes(q.value)) continue
    by.set(d.project, [...(by.get(d.project) ?? []), d])
  }
  return [...by].map(([name, docs]) => ({ name, docs }))
})
const selectedId = ref(typeof route.query.plan === 'string' ? route.query.plan : '')
const doc = ref<PlanDocView | null>(null)
async function loadDoc(id: string) {
  doc.value = null
  if (!id) return
  try {
    const d = await plansApi.get(id)
    if (id === selectedId.value) doc.value = d
  } catch (e) {
    if (id === selectedId.value) groupToastError(groupErrorText(e))
  }
}
onMounted(() => void pager.reset())
watch(plans, (all) => { if (!selectedId.value) selectedId.value = all[0]?.planId ?? '' })
watch(() => route.query.plan, (v) => { if (typeof v === 'string') selectedId.value = v })
watch(selectedId, (id) => void loadDoc(id), { immediate: true })
function pick(id: string) {
  selectedId.value = id
  void router.replace({ query: { ...route.query, plan: id } })
}
const meta = computed(() => {
  const d = doc.value
  if (!d) return ''
  return d.from.kind === 'group' && d.from.groupName ? g('plans.meta', { project: d.project, version: d.version, from: d.from.groupName }) : g('plans.metaPlain', { project: d.project, version: d.version })
})
async function download() {
  const d = doc.value
  if (!d) return
  try {
    await plansApi.download(d.planId, `${d.title}.md`)
  } catch (e) {
    groupToastError(groupErrorText(e))
  }
}
</script>

<template>
  <div class="ppd" data-testid="project-plans">
    <aside class="ppd-list">
      <input v-model="q" class="ppd-q" :placeholder="g('plans.search')" />
      <div :ref="setScroller" class="ppd-scroll" data-testid="plans-scroll" @scroll.passive="onScroll">
        <p v-if="!projects.length && done" class="ppd-empty">{{ g('plans.empty') }}</p>
        <section v-for="p in projects" :key="p.name">
          <p class="ppd-proj"><i class="wb-ico" style="--src: url(/icons/wb/project.svg)" aria-hidden="true"></i>{{ p.name }}<small v-if="done">{{ p.docs.length }}</small></p>
          <button v-for="d in p.docs" :key="d.planId" type="button" class="ppd-doc" :class="{ on: d.planId === selectedId }" @click="pick(d.planId)">
            <i class="wb-ico" style="--src: url(/icons/wb/doc.svg)" aria-hidden="true"></i>
            <span class="ppd-t">{{ d.title }}</span>
            <small>{{ listTime(d.savedAt) }}</small>
          </button>
        </section>
        <PagerFooter :loading="loading" :failed="failed" :done="done" :count="projects.length" @retry="retry" />
      </div>
    </aside>
    <article v-if="doc" class="ppd-view">
      <header>
        <div>
          <h2>{{ doc.title }}</h2>
          <p>{{ meta }}</p>
        </div>
        <button type="button" class="btn" @click="download"><i class="wb-ico" style="--src: url(/icons/wb/download.svg)" aria-hidden="true"></i>{{ g('plans.download') }}</button>
      </header>
      <div class="ppd-body"><MarkdownRenderer :text="doc.markdown" variant="doc" /></div>
    </article>
    <article v-else class="ppd-view ppd-none">{{ plans.length ? g('plans.pick') : '' }}</article>
  </div>
</template>

<style scoped>
.ppd { display: grid; grid-template-columns: 260px minmax(0, 1fr); gap: 12px; height: calc(100vh - var(--kite-topbar-h, 52px) - 72px); padding: 12px clamp(12px, 2vw, 24px); box-sizing: border-box; color: var(--ink); }
.ppd-list, .ppd-view { min-height: 0; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); }
.ppd-list { display: flex; flex-direction: column; gap: 8px; padding: 10px; }
.ppd-q { flex: none; height: 32px; padding: 0 10px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; }
.ppd-scroll { flex: 1 1 auto; min-height: 0; overflow: auto; }
.ppd-empty { color: var(--ink-2); font-size: 13px; line-height: 1.6; padding: 8px; }
.ppd-proj { display: flex; align-items: center; gap: 6px; margin: 10px 4px 4px; font-size: 12px; font-weight: 600; color: var(--ink-2); }
.ppd-proj small { margin-left: auto; font-weight: 400; color: var(--gt-meta); }
.ppd-proj .wb-ico, .ppd-doc .wb-ico { width: 14px; height: 14px; flex: none; }
.ppd-doc { display: flex; align-items: center; gap: 7px; width: 100%; padding: 7px 8px; border: 1px solid transparent; border-radius: 8px; background: none; color: var(--ink); font: inherit; font-size: 13px; text-align: left; cursor: pointer; }
.ppd-doc:hover { background: var(--paper-3); }
.ppd-doc.on { border-color: var(--azure-soft); background: var(--azure-wash); }
.ppd-t { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ppd-doc small { color: var(--gt-meta); font-size: 11.5px; white-space: nowrap; }
.ppd-view { display: flex; flex-direction: column; overflow: hidden; }
.ppd-view header { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; padding: 14px 18px 10px; border-bottom: 1px solid var(--line); }
.ppd-view h2 { margin: 0; font-size: 16px; }
.ppd-view header p { margin: 4px 0 0; color: var(--ink-2); font-size: 12px; }
.ppd-body { flex: 1; min-height: 0; overflow: auto; padding: 8px 18px 18px; }
.ppd-none { align-items: center; justify-content: center; color: var(--ink-2); font-size: 13px; }
.btn { display: inline-flex; align-items: center; gap: 6px; height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--line-2); background: var(--paper); color: var(--ink); cursor: pointer; font: inherit; font-size: 13px; }
.btn .wb-ico { width: 14px; height: 14px; }
</style>
