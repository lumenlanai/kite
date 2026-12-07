<script setup lang="ts">
// 概览「达成条件」里引用自项目管理应用的那部分，按项目分组：每个项目一块，块里每个里程碑默认只占一行——
// 名字、一条三段细条（已达成 / 已转交 / 未达成）和计数；点开这一行才列条目（转交写明去了哪儿）。首屏要留给下面的分路表。
// 条件与达成情况都由服务端按里程碑实时读回，这里只显示、不另算。
// 项目名与里程碑名读项目页同一份数据；读不到就写「绑定的项目 / 里程碑」，不把编号露给人看。
// 改绑 / 解绑之后，旧项目里还被引用着的判据（比如已经转交出去的）照样成组，标明「已不再绑定」。
import { computed, inject, ref, watch } from 'vue'
import { routerKey } from 'vue-router'
import { groupBoundCriteria, type BindingView, type BoundCriterion } from '../../api/actionDossier'
import { projectsHook } from '@lumenlanai/kite-web/hooks'
import { t, type MessageKey } from '../../i18n'

const props = defineProps<{ binding: BindingView }>()

const k = (s: string, p?: Record<string, string | number>) => t(`actionCodename.overview.groups.${s}` as MessageKey, p)

const available = computed(() => props.binding.criteriaStatus === 'available')

// ── 分组 ──
// missing：项目管理应用里那条判据已经不在了（引用失效），单独计、单独说，不算成未达成。
type Kind = 'met' | 'handoff' | 'unmet' | 'missing'
const kindOf = (c: BoundCriterion): Kind => (c.status === 'missing' ? 'missing' : c.met ? 'met' : c.handoff ? 'handoff' : 'unmet')
const ORDER: Kind[] = ['unmet', 'missing', 'handoff', 'met']
interface MilestoneGroup { id: string; rows: BoundCriterion[]; n: Record<Kind, number> }
interface ProjectGroup { id: string; bound: boolean; milestones: MilestoneGroup[] }

const groups = computed<ProjectGroup[]>(() =>
  groupBoundCriteria(props.binding).map((p) => ({
    id: p.projectId,
    bound: p.bound,
    milestones: p.milestones.map(({ id, rows }) => {
      const n: Record<Kind, number> = { met: 0, handoff: 0, unmet: 0, missing: 0 }
      for (const c of rows) n[kindOf(c)]++
      // 点开后按「没达成 → 引用失效 → 转交出去 → 已达成」排，同类保持服务端给的顺序
      const sorted = ORDER.flatMap((kind) => rows.filter((c) => kindOf(c) === kind))
      return { id, rows: sorted, n }
    }),
  })),
)

// ── 名字（项目页同一份数据）──
const projectNames = ref<Record<string, string>>({})
const milestoneNames = ref<Record<string, Record<string, string>>>({})
let nameSeq = 0
watch(
  () => groups.value.map((p) => p.id).filter(Boolean).join('|'),
  async (ids) => {
    const mine = ++nameSeq
    if (!ids) return
    try {
      const list = await projectsHook().list()
      if (mine !== nameSeq) return
      projectNames.value = Object.fromEntries(list.projects.map((p) => [p.id, p.name]))
    } catch {
      /* 读不到就用通用叫法 */
    }
    await Promise.all(
      ids.split('|').map(async (id) => {
        try {
          const out = await projectsHook().milestones(id)
          if (mine !== nameSeq) return
          milestoneNames.value = { ...milestoneNames.value, [id]: Object.fromEntries(out.milestones.map((m) => [m.id, m.name])) }
        } catch {
          /* 同上 */
        }
      }),
    )
  },
  { immediate: true },
)
const projectName = (p: ProjectGroup) => projectNames.value[p.id] || k(p.bound ? 'projectFallback' : 'projectFallbackUnbound')
const milestoneName = (projectId: string, id?: string) => (id && milestoneNames.value[projectId]?.[id]) || k('milestoneFallback')

const projectPath = (id: string) => (id ? `/projects?project=${encodeURIComponent(id)}` : '')
const router = inject(routerKey, null) // 没装路由的场合（单测、嵌入）退回普通链接
function openProject(id: string) {
  if (router) void router.push(projectPath(id))
  else window.location.assign(projectPath(id))
}

const opened = ref<Record<string, boolean>>({})
const msKey = (p: string, m: string) => `${p}\u0000${m}`
const pct = (n: number, total: number) => (total ? (n / total) * 100 : 0)
const allMet = (m: MilestoneGroup) => m.rows.length > 0 && m.n.met === m.rows.length
// 一行进度的读法，也是这一行按钮的名字（读屏念的就是看到的）：里程碑名 + 各类计数
function progressLabel(projectId: string, m: MilestoneGroup): string {
  const name = milestoneName(projectId, m.id)
  if (!available.value || !m.rows.length) return name
  if (allMet(m)) return k('lineLabel', { name, progress: k('allMet') })
  const parts = [k('met', { n: m.n.met }), ...(m.n.handoff ? [k('handoff', { n: m.n.handoff })] : []), k('unmet', { n: m.n.unmet }), ...(m.n.missing ? [k('missing', { n: m.n.missing })] : [])]
  return k('lineLabel', { name, progress: parts.join(k('sep')) })
}
function handoffText(projectId: string, c: BoundCriterion): string {
  const to = c.handoff?.toMilestoneId
  const where = to ? k('handoffTo', { to: milestoneName(projectId, to) }) : k('handoffSomewhere')
  return c.handoff?.reason ? `${where} · ${c.handoff.reason}` : where
}
const ICON: Record<Kind, string> = { met: 'crit-met', handoff: 'crit-handoff', unmet: 'crit-pending', missing: 'crit-pending' }
const kindText = (kind: Kind) =>
  t(({ met: 'actionCodename.overview.crit.met', handoff: 'actionCodename.overview.crit.handoff', unmet: 'actionCodename.overview.bound.unmet', missing: 'actionCodename.overview.bound.missing' } as const)[kind])
</script>

<template>
  <div class="acg" data-testid="acg">
    <p v-if="!available" class="aov-faint" data-testid="aoc-bound-unavailable">{{ t('actionCodename.overview.bound.unavailable') }}</p>
    <section v-for="p in groups" :key="p.id" class="acg-proj" data-testid="acg-project" :data-project="p.id" :data-unbound="p.bound ? undefined : '1'">
      <header class="acg-proj-h">
        <b class="acg-proj-name">{{ projectName(p) }}</b>
        <span v-if="!p.bound" class="acg-proj-tag" data-testid="acg-unbound">{{ k('unbound') }}</span>
        <a v-if="projectPath(p.id)" class="acg-proj-link" :href="projectPath(p.id)" data-testid="acg-open-project" @click.prevent="openProject(p.id)">{{ k('openProject') }}</a>
      </header>
      <div v-for="m in p.milestones" :key="m.id" class="acg-ms" data-testid="acg-milestone" :data-milestone="m.id" :data-open="opened[msKey(p.id, m.id)] ? '1' : undefined">
        <component
          :is="available && m.rows.length ? 'button' : 'div'"
          class="acg-line"
          :type="available && m.rows.length ? 'button' : undefined"
          :aria-expanded="available && m.rows.length ? !!opened[msKey(p.id, m.id)] : undefined"
          :aria-label="available && m.rows.length ? progressLabel(p.id, m) : undefined"
          data-testid="acg-line"
          @click="available && m.rows.length && (opened[msKey(p.id, m.id)] = !opened[msKey(p.id, m.id)])"
        >
          <i v-if="available && m.rows.length" class="acg-chev" aria-hidden="true"></i>
          <span class="acg-ms-name">{{ milestoneName(p.id, m.id) }}</span>
          <span v-if="available && m.rows.length" class="acg-bar" aria-hidden="true">
            <i v-if="m.n.met" data-k="met" :style="{ width: pct(m.n.met, m.rows.length) + '%' }"></i>
            <i v-if="m.n.handoff" data-k="handoff" :style="{ width: pct(m.n.handoff, m.rows.length) + '%' }"></i>
          </span>
          <span v-if="available && m.rows.length" class="acg-counts" data-testid="acg-counts">
            <span v-if="allMet(m)" class="acg-c" data-k="met">{{ k('allMet') }}</span>
            <template v-else>
              <span class="acg-c" :data-k="m.n.met ? 'met' : undefined">{{ k('met', { n: m.n.met }) }}</span>
              <span v-if="m.n.handoff" class="acg-c" data-k="handoff">{{ k('handoff', { n: m.n.handoff }) }}</span>
              <span class="acg-c" data-k="unmet">{{ k('unmet', { n: m.n.unmet }) }}</span>
              <span v-if="m.n.missing" class="acg-c" data-k="missing">{{ k('missing', { n: m.n.missing }) }}</span>
            </template>
          </span>
          <span v-else-if="available" class="acg-none">{{ k('noRefs') }}</span>
        </component>
        <ol v-if="available && opened[msKey(p.id, m.id)]" class="acg-list" data-testid="acg-rows">
          <li v-for="c in m.rows" :key="c.id" class="acg-row" :data-k="kindOf(c)" :data-state="kindOf(c) === 'missing' ? 'missing' : undefined" :data-code="c.code" data-testid="acg-row">
            <i class="wb-ico acg-ico" :style="`--src: url(/icons/wb/${ICON[kindOf(c)]}.svg)`" role="img" :aria-label="kindText(kindOf(c))"></i>
            <b class="acg-code">{{ c.code }}</b>
            <span class="acg-text">
              <template v-if="kindOf(c) === 'missing'">{{ kindText('missing') }}</template>
              <template v-else>{{ c.text }}</template>
              <small v-if="kindOf(c) === 'handoff'" class="acg-to" data-testid="acg-handoff-to">{{ handoffText(p.id, c) }}</small>
            </span>
          </li>
        </ol>
      </div>
    </section>
  </div>
</template>

<style scoped>
.acg { display: grid; gap: 8px; }
.acg-proj { border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); padding: 8px 12px 6px; }
.acg-proj-h { display: flex; align-items: baseline; gap: 10px; margin-bottom: 2px; }
.acg-proj-name { font-size: 13.5px; font-weight: 600; color: var(--ink); min-width: 0; overflow-wrap: anywhere; }
.acg-proj-tag { flex: none; font-size: 11.5px; color: var(--ink-faint); border: 1px solid var(--line); border-radius: 999px; padding: 0 7px; line-height: 18px; }
.acg-proj-link { margin-left: auto; flex: none; font-size: 12px; color: var(--azure-ink); text-decoration: none; }
.acg-proj-link:hover { text-decoration: underline; }
.acg-proj-link:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
.acg-ms { border-top: 1px solid var(--line-2); }
.acg-ms:first-of-type { border-top: 0; }
/* 一个里程碑一行：名字 · 细条 · 计数；窄屏计数换到下一行 */
.acg-line {
  display: flex; align-items: center; flex-wrap: wrap; gap: 2px 10px; width: 100%; min-height: 30px; margin: 0; padding: 4px 4px 4px 2px;
  border: 0; border-radius: 6px; background: none; color: inherit; font: inherit; text-align: left;
}
button.acg-line { cursor: pointer; }
button.acg-line:hover { background: var(--azure-wash); }
button.acg-line:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.acg-chev { flex: none; width: 7px; height: 7px; margin: 0 2px 0 3px; border-right: 1.5px solid var(--ink-faint); border-bottom: 1.5px solid var(--ink-faint); transform: rotate(-45deg); transition: transform .18s ease; }
.acg-ms[data-open] .acg-chev { transform: rotate(45deg); }
.acg-ms-name { flex: 0 1 auto; min-width: 0; font-size: 13px; color: var(--ink); font-weight: 500; overflow-wrap: anywhere; }
.acg-bar { flex: 1 1 60px; min-width: 60px; max-width: 220px; display: flex; gap: 2px; height: 4px; border-radius: 999px; overflow: hidden; background: var(--paper-3); }
.acg-bar i { display: block; height: 100%; transition: width .5s cubic-bezier(.22,1,.36,1); }
.acg-bar i[data-k='met'] { background: var(--teal); }
.acg-bar i[data-k='handoff'] { background: color-mix(in srgb, var(--gold) 55%, var(--paper-3)); }
.acg-counts { display: inline-flex; flex-wrap: wrap; gap: 2px 10px; margin-left: auto; font-size: 12px; color: var(--ink-faint); font-variant-numeric: tabular-nums; }
.acg-c[data-k='met'] { color: var(--teal-ink); }
.acg-c[data-k='handoff'] { color: var(--gold-ink); }
.acg-c[data-k='unmet'] { color: var(--ink-2); }
.acg-c[data-k='missing'] { color: var(--verm-ink); }
.acg-none { margin-left: auto; font-size: 12px; color: var(--ink-faint); }
.acg-list { margin: 0 0 6px; padding: 0 0 0 18px; list-style: none; }
.acg-row { display: grid; grid-template-columns: 15px auto minmax(0, 1fr); align-items: baseline; column-gap: 8px; padding: 3px 0; font-size: 13px; line-height: 1.55; }
.acg-ico { width: 14px; height: 14px; align-self: start; margin-top: 3px; color: var(--ink-faint); }
.acg-row[data-k='met'] .acg-ico { color: var(--teal); }
.acg-row[data-k='handoff'] .acg-ico { color: var(--gold); }
.acg-code { font-size: 12px; font-weight: 600; color: var(--ink-2); font-variant-numeric: tabular-nums; }
.acg-text { min-width: 0; color: var(--ink); text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.acg-row[data-k='met'] .acg-text, .acg-row[data-k='missing'] .acg-text { color: var(--ink-2); }
.acg-to { display: block; font-size: 12px; color: var(--gold-ink); }
@media (prefers-reduced-motion: reduce) { .acg-bar i, .acg-chev { transition: none; } }
</style>
