<script setup lang="ts">
// 概览「达成条件」（设计见 coord/design/KITE-DOSSIER-USER-TODOS.md）：一行总体达成情况 + 细进度条，下面每条一行。
// 绑定了项目时上面先按项目分组列各里程碑的进度（ActionCriteriaGroups），下面接着是这条行动自己的条件。
// 状态与进度只由本行动的主持写；你可以在每条的「⋯」里亲手改名称和说明、调整顺序、删掉（改完服务端告诉主持），入口刻意放低。
// 每次写入都带这一条的版本号；撞上「刚被改过」就静默刷新成现状并提示一句。
import { computed, inject, nextTick, ref, watch } from 'vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import ActionCriteriaGroups from './ActionCriteriaGroups.vue'
import { addCriterion, groupBoundCriteria, parseActionFileLink, patchCriterion, removeCriterion, type ActionCriterion, type BindingView, type CriterionState, type CriterionWriter } from '../../api/actionDossier'
import { agoText } from '../../util/agoText'
import { projectsHook } from '@lumenlanai/kite-web/hooks'
import { useAgentWorkStore } from '../../stores/agentWork'
import { actionFileLinkKey } from './actionDocOpener'
import { isStaleWrite, overviewErrorText } from '../../util/overviewError'
import { toast } from '../../composables/useToast'
import { t, type MessageKey } from '../../i18n'

const props = defineProps<{ taskId: string; criteria: ActionCriterion[]; writable: boolean; binding?: BindingView }>()
const emit = defineEmits<{ changed: [] }>()

const k = (s: string) => t(`actionCodename.overview.${s}` as MessageKey)

// 绑定了项目：引用的里程碑条件与达成情况都由服务端读回，分组里只显示、不能改；标题旁是全部引用条件的总进度。
// 有分组就按「绑了项目」的样子出；解绑之后还留着引用时同样成组。计数取分组里的同一批条件。
const boundGroups = computed(() => groupBoundCriteria(props.binding))
const bound = computed(() => boundGroups.value.length > 0)
const boundList = computed(() => boundGroups.value.flatMap((p) => p.milestones.flatMap((m) => m.rows)))
const boundMet = computed(() => boundList.value.filter((c) => c.met).length)
const boundHandoff = computed(() => boundList.value.filter((c) => !c.met && c.handoff).length)
const boundAllMet = computed(() => boundList.value.length > 0 && boundMet.value === boundList.value.length)
const list = computed(() =>
  [...props.criteria].sort((a, b) => (a.sortOrder ?? 0) - (b.sortOrder ?? 0) || (a.createdAt ?? '').localeCompare(b.createdAt ?? '') || a.id.localeCompare(b.id)),
)
// 绑定了项目时自有条件排在分组下面，默认只给一行计数，点「列出」才出细条和条目（首屏留给分路表）；没绑定时照旧全列。
const ownOpen = ref(false)
const ownExpanded = computed(() => !bound.value || ownOpen.value)
const shown = computed(() => (ownExpanded.value ? list.value : []))
const count = (s: CriterionState) => list.value.filter((c) => c.state === s).length
const total = computed(() => list.value.length)
const allMet = computed(() => total.value > 0 && count('met') > 0 && count('met') + count('dropped') === total.value)
const summaryParts = computed(() => {
  const parts: string[] = []
  if (count('active')) parts.push(t('actionCodename.overview.critActive', { n: count('active') }))
  if (count('handoff')) parts.push(t('actionCodename.overview.critHandedOff', { n: count('handoff') }))
  if (count('deferred')) parts.push(t('actionCodename.overview.critDeferred', { n: count('deferred') }))
  if (count('dropped')) parts.push(t('actionCodename.overview.critDropped', { n: count('dropped') }))
  if (count('pending')) parts.push(t('actionCodename.overview.critPending', { n: count('pending') }))
  return parts
})
// 细进度条按状态分段：已达成、进行中、已转交、顺延、未开始。
const segs = computed(() => {
  const n = total.value || 1
  return (['met', 'active', 'handoff', 'deferred', 'dropped', 'pending'] as CriterionState[]).map((s) => ({ s, w: (count(s) / n) * 100 })).filter((x) => x.w > 0)
})
const latest = computed(() => list.value.reduce<ActionCriterion | undefined>((m, c) => (!m || c.updatedAt > m.updatedAt ? c : m), undefined))

// 「谁更新的」：你 / 主持 / 你确认了主持的申请 / 智能体替你。认不出的写入方按主持算（老服务端没有这个字段）。
function writerOf(c: ActionCriterion): CriterionWriter {
  const w = c.updatedByKind
  return w === 'user' || w === 'decision' || w === 'credential' ? w : 'session'
}
const byText = (c: ActionCriterion) => t(`actionCodename.overview.crit.by.${writerOf(c)}` as MessageKey, { ago: agoText(c.updatedAt) })
const latestText = computed(() => (latest.value ? byText(latest.value) : ''))
// 不是主持写的，条目下面留一句小字（你改过 / 智能体替你改过 / 你确认过）。
function editedNote(c: ActionCriterion): string {
  const w = writerOf(c)
  return w === 'session' ? '' : t(`actionCodename.overview.crit.note.${w}` as MessageKey)
}

const ICON: Record<CriterionState, string> = { met: 'crit-met', active: 'crit-active', pending: 'crit-pending', deferred: 'crit-deferred', handoff: 'crit-handoff', dropped: 'crit-dropped' }
const stateText = (s: CriterionState) => k(`crit.${s}`)
// 转交出去的自有条件写明去了哪儿：服务端只给去向的编号，名字在这里查——里程碑读项目页同一份数据，
// 行动读行动列表；读不到只说「已转交」，不露编号。
const work = useAgentWorkStore()
const milestoneNames = ref<Record<string, Record<string, string>>>({})
watch(
  () => [...new Set(list.value.flatMap((c) => (c.state === 'handoff' && c.handoff?.projectId && c.handoff.milestoneId ? [c.handoff.projectId] : [])))].join('|'),
  (ids) => {
    for (const id of ids ? ids.split('|') : []) {
      if (milestoneNames.value[id]) continue
      milestoneNames.value = { ...milestoneNames.value, [id]: {} }
      projectsHook().milestones(id)
        .then((out) => { milestoneNames.value = { ...milestoneNames.value, [id]: Object.fromEntries(out.milestones.map((m) => [m.id, m.name])) } })
        .catch(() => { /* 读不到就只说「已转交」 */ })
    }
  },
  { immediate: true },
)
function handoffTitle(h: NonNullable<ActionCriterion['handoff']>): string {
  if (h.actionId) {
    const g = work.groups.find((x) => x.taskId === h.actionId)
    return g?.codename || g?.name || ''
  }
  return (h.projectId && h.milestoneId && milestoneNames.value[h.projectId]?.[h.milestoneId]) || ''
}
function handoffText(c: ActionCriterion): string {
  const h = c.handoff
  const to = h ? handoffTitle(h) : ''
  const where = !to
    ? t('actionCodename.overview.groups.handoffSomewhere')
    : h?.actionId
      ? t('actionCodename.overview.groups.handoffToAction', { to })
      : t('actionCodename.overview.groups.handoffTo', { to })
  return h?.reason ? `${where} · ${h.reason}` : where
}

const open = ref<string | null>(null)
const menu = ref<string | null>(null)
// 「⋯」菜单挂在页面最外层（PopupMenu），行里只留按钮；菜单要贴着的那颗按钮在点开时记下。
const menuAnchor = ref<HTMLElement | null>(null)
function toggleMenu(c: ActionCriterion, e: MouseEvent) {
  menuAnchor.value = e.currentTarget as HTMLElement
  menu.value = menu.value === c.id ? null : c.id
}
const menuItems = computed<PopupMenuItem[]>(() => {
  const i = list.value.findIndex((x) => x.id === menu.value)
  const c = list.value[i]
  if (!c) return []
  return [
    { label: k('crit.edit'), testid: `aoc-edit-${c.id}`, onClick: () => void startEdit(c) },
    { label: k('crit.moveUp'), testid: `aoc-up-${c.id}`, disabled: i === 0, onClick: () => void move(c, -1) },
    { label: k('crit.moveDown'), testid: `aoc-down-${c.id}`, disabled: i === list.value.length - 1, onClick: () => void move(c, 1) },
    { label: k('crit.remove'), testid: `aoc-remove-${c.id}`, danger: true, onClick: () => { menu.value = null; removing.value = c } },
  ]
})
const editing = ref<string | null>(null)
const draftTitle = ref('')
const draftDetail = ref('')
const saving = ref(false)
const removing = ref<ActionCriterion | null>(null)
const titleInput = ref<HTMLInputElement[]>()

function toggle(c: ActionCriterion) {
  if (editing.value === c.id) return
  open.value = open.value === c.id ? null : c.id
}
async function startEdit(c: ActionCriterion | null) {
  menu.value = null
  editing.value = c ? c.id : 'new'
  draftTitle.value = c?.title ?? ''
  draftDetail.value = c?.detail ?? ''
  await nextTick()
  titleInput.value?.[0]?.focus()
}
function cancel() {
  editing.value = null
}
const key = () => `web-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`

// 失败：撞上「刚被改过」就静默刷新成现状再提示一句；其它失败刷新后给一句人话。
function fail(e: unknown) {
  emit('changed')
  toast(overviewErrorText(e), 5000, isStaleWrite(e) ? 'info' : 'error')
}

async function save(c: ActionCriterion | null) {
  const title = draftTitle.value.trim()
  if (saving.value || !title) return
  saving.value = true
  try {
    if (c) {
      const detail = draftDetail.value.trim()
      const patch: { title?: string; detail?: string } = {}
      if (title !== c.title) patch.title = title
      if (detail !== (c.detail ?? '')) patch.detail = detail
      if (Object.keys(patch).length) await patchCriterion(props.taskId, c.id, { ...patch, expectedVersion: c.version, key: key() })
    } else {
      await addCriterion(props.taskId, { title, detail: draftDetail.value.trim() || undefined, key: key() })
    }
    editing.value = null
    toast(k('crit.saved'), 4000)
    emit('changed')
  } catch (e) {
    editing.value = null
    fail(e)
  } finally {
    saving.value = false
  }
}
async function confirmRemove() {
  const c = removing.value
  if (!c) return
  saving.value = true
  try {
    await removeCriterion(props.taskId, c.id, { expectedVersion: c.version, key: key() })
    toast(k('crit.saved'), 4000)
    emit('changed')
  } catch (e) {
    fail(e)
  } finally {
    saving.value = false
    removing.value = null
  }
}

// 调整顺序：和上（下）一条换位置。顺序号各不相同时只改这两条；有重号时按位置整体重排，保证换完确实动了。
async function move(c: ActionCriterion, dir: -1 | 1) {
  menu.value = null
  const items = list.value
  const i = items.findIndex((x) => x.id === c.id)
  const j = i + dir
  if (saving.value || i < 0 || j < 0 || j >= items.length) return
  const orders = items.map((x) => x.sortOrder ?? 0)
  const distinct = new Set(orders).size === orders.length
  const next = items.slice()
  ;[next[i], next[j]] = [next[j], next[i]]
  const want = distinct ? orders : orders.map((_, idx) => idx)
  saving.value = true
  try {
    for (let p = 0; p < next.length; p++) {
      if ((next[p].sortOrder ?? 0) === want[p]) continue
      await patchCriterion(props.taskId, next[p].id, { sortOrder: want[p], expectedVersion: next[p].version, key: key() })
    }
    emit('changed')
  } catch (e) {
    fail(e)
  } finally {
    saving.value = false
  }
}

function onEditKey(e: KeyboardEvent, c: ActionCriterion | null) {
  if (e.key === 'Escape') cancel()
  if (e.key === 'Enter' && !e.isComposing && (e.target as HTMLElement).tagName === 'INPUT') {
    e.preventDefault()
    void save(c)
  }
}
const evText = (ev: { label?: string; url: string }) => ev.label?.trim() || ev.url.replace(/^https?:\/\//, '').split('/')[0]
// 依据是行动档案里的文件（kite-action://…）：在行动页的文件页打开那一版，不当外链。
const openFile = inject(actionFileLinkKey, null)
const evFile = (ev: { url: string }) => parseActionFileLink(ev.url)
const evFileText = (ev: { label?: string; url: string }) => ev.label?.trim() || evFile(ev)?.path.split('/').pop() || ''
</script>

<template>
  <section class="aoc" data-testid="aov-criteria" :data-bound="bound ? '1' : undefined" @keydown.escape="menu = null">
    <template v-if="bound">
      <header class="aoc-head">
        <h3 class="aov-h">{{ k('criteria') }}</h3>
        <span v-if="binding?.criteriaStatus === 'available' && boundList.length" class="aoc-sum" :class="{ done: boundAllMet }" data-testid="aoc-summary">
          <b>{{ boundAllMet ? t('actionCodename.overview.critAllMet', { total: boundList.length }) : t('actionCodename.overview.bound.summary', { met: boundMet, total: boundList.length }) }}</b>
          <span v-if="boundHandoff" class="aoc-sum-p">{{ t('actionCodename.overview.critHandedOff', { n: boundHandoff }) }}</span>
        </span>
      </header>
      <ActionCriteriaGroups :binding="binding!" />
    </template>
    <header v-if="!bound || total || writable" class="aoc-head" :class="{ 'aoc-own': bound }" :data-testid="bound ? 'aoc-own' : undefined">
      <h4 v-if="bound" class="aoc-own-h">{{ t('actionCodename.overview.groups.own') }}</h4>
      <h3 v-else class="aov-h">{{ k('criteria') }}</h3>
      <span v-if="total" class="aoc-sum" :class="{ done: allMet }" :data-testid="bound ? 'aoc-own-summary' : 'aoc-summary'">
        <template v-if="allMet">{{ t('actionCodename.overview.critAllMet', { total }) }}</template>
        <template v-else>
          <b>{{ t('actionCodename.overview.critSummary', { total, met: count('met') }) }}</b>
          <span v-for="p in summaryParts" :key="p" class="aoc-sum-p">{{ p }}</span>
        </template>
      </span>
      <button v-if="bound && total" type="button" class="aoc-own-toggle" :aria-expanded="ownOpen" data-testid="aoc-own-toggle" @click="ownOpen = !ownOpen">
        {{ ownOpen ? t('actionCodename.overview.groups.ownHide') : t('actionCodename.overview.groups.ownShow', { n: total }) }}
      </button>
      <span v-if="latestText" class="aoc-when" data-testid="aoc-latest">{{ latestText }}</span>
      <button v-if="writable" type="button" class="aoc-more" :aria-label="k('crit.add')" :title="k('crit.add')" data-testid="aoc-add" @click="startEdit(null)">
        <span aria-hidden="true">＋</span>
      </button>
    </header>

    <div v-if="total && ownExpanded" class="aoc-bar" role="img" :aria-label="allMet ? t('actionCodename.overview.critAllMet', { total }) : t('actionCodename.overview.critSummary', { total, met: count('met') })">
      <i v-for="s in segs" :key="s.s" :data-s="s.s" :style="{ width: s.w + '%' }"></i>
    </div>

    <ol v-if="(total && ownExpanded) || editing === 'new'" class="aoc-list wb-stagger">
      <li
        v-for="(c, i) in shown"
        :key="c.id"
        class="aoc-row"
        :data-state="c.state"
        :class="{ open: open === c.id, editing: editing === c.id }"
        :style="{ '--i': i }"
        :data-testid="`aoc-row-${c.id}`"
      >
        <i class="wb-ico aoc-ico" :style="`--src: url(/icons/wb/${ICON[c.state]}.svg)`" role="img" :aria-label="stateText(c.state)"></i>
        <template v-if="editing === c.id">
          <div class="aoc-edit" @keydown="onEditKey($event, c)">
            <input ref="titleInput" v-model="draftTitle" class="aoc-in" maxlength="120" :placeholder="k('crit.titlePh')" :aria-label="k('crit.titlePh')" data-testid="aoc-title-input" />
            <textarea v-model="draftDetail" class="aoc-in" rows="2" maxlength="1000" :placeholder="k('crit.detailPh')" :aria-label="k('crit.detailPh')"></textarea>
            <div class="aoc-edit-act">
              <small class="wb-faint">{{ k('todo.hostNotified') }}</small>
              <button type="button" class="wb-btn" @click="cancel">{{ k('crit.cancel') }}</button>
              <button type="button" class="wb-btn primary" :disabled="saving || !draftTitle.trim()" data-testid="aoc-save" @click="save(c)">{{ k('crit.save') }}</button>
            </div>
          </div>
        </template>
        <template v-else>
          <button type="button" class="aoc-main" :aria-expanded="open === c.id" :aria-label="`${c.title} · ${stateText(c.state)}`" @click="toggle(c)">
            <span class="aoc-title">{{ c.title }}</span>
            <span v-if="c.state === 'handoff' && open !== c.id" class="aoc-note aoc-handoff" data-testid="aoc-handoff-to">{{ handoffText(c) }}</span>
            <span v-if="c.note && open !== c.id" class="aoc-note">{{ c.note }}</span>
            <span v-if="c.closure?.kind === 'attested'" class="aoc-note aoc-attested" data-testid="aoc-attested">{{ k('crit.attested') }}</span>
          </button>
          <span class="aoc-state">
            <span v-if="c.progress != null && c.state === 'active'" class="aoc-prog" role="img" :aria-label="t('actionCodename.overview.crit.progress', { n: c.progress })">
              <i :style="{ width: c.progress + '%' }"></i>
            </span>
            <span class="aoc-st">{{ c.state === 'active' && c.progress != null ? `${c.progress}%` : stateText(c.state) }}</span>
          </span>
          <span v-if="writable">
            <button type="button" class="aoc-more" :aria-label="k('crit.menu')" :aria-expanded="menu === c.id" aria-haspopup="menu" :data-testid="`aoc-menu-${c.id}`" @click.stop="toggleMenu(c, $event)">
              <span aria-hidden="true">⋯</span>
            </button>
          </span>
          <div v-if="open === c.id" class="aoc-detail" data-testid="aoc-detail">
            <p v-if="c.note" class="aoc-d-note">{{ c.note }}</p>
            <p v-if="c.detail" class="aoc-d-text">{{ c.detail }}</p>
            <p class="aoc-d-meta">
              <span data-testid="aoc-by">{{ byText(c) }}</span>
              <template v-for="ev in c.evidence ?? []" :key="ev.url">
                <button v-if="evFile(ev)" type="button" class="aoc-ev aoc-ev-file" data-testid="aoc-ev-file" @click="openFile?.(evFile(ev)!)">
                  <i class="wb-ico" style="--src: url(/icons/wb/doc.svg)" aria-hidden="true"></i>{{ evFileText(ev) }}
                </button>
                <a v-else class="aoc-ev" :href="ev.url" target="_blank" rel="noopener">
                  <i class="wb-ico" style="--src: url(/icons/wb/external.svg)" aria-hidden="true"></i>{{ evText(ev) }}
                </a>
              </template>
            </p>
          </div>
          <small v-if="editedNote(c) && open !== c.id" class="aoc-you" :data-writer="writerOf(c)" data-testid="aoc-edited-note">{{ editedNote(c) }}</small>
        </template>
      </li>
      <li v-if="editing === 'new'" class="aoc-row editing" data-state="pending">
        <i class="wb-ico aoc-ico" style="--src: url(/icons/wb/crit-pending.svg)" aria-hidden="true"></i>
        <div class="aoc-edit" @keydown="onEditKey($event, null)">
          <input ref="titleInput" v-model="draftTitle" class="aoc-in" maxlength="120" :placeholder="k('crit.titlePh')" :aria-label="k('crit.titlePh')" data-testid="aoc-title-input" />
          <textarea v-model="draftDetail" class="aoc-in" rows="2" maxlength="1000" :placeholder="k('crit.detailPh')" :aria-label="k('crit.detailPh')"></textarea>
          <div class="aoc-edit-act">
            <small class="wb-faint">{{ k('todo.hostNotified') }}</small>
            <button type="button" class="wb-btn" @click="cancel">{{ k('crit.cancel') }}</button>
            <button type="button" class="wb-btn primary" :disabled="saving || !draftTitle.trim()" data-testid="aoc-save" @click="save(null)">{{ k('crit.save') }}</button>
          </div>
        </div>
      </li>
    </ol>
    <p v-else-if="!bound" class="aov-faint" data-testid="aoc-none">{{ k('critNone') }}</p>

    <PopupMenu :open="menu !== null && menuItems.length > 0" :anchor="menuAnchor" :items="menuItems" :label="k('crit.menu')" @close="menu = null" />
    <ConfirmDialog
      :open="!!removing"
      :title="k('crit.removeTitle')"
      :message="t('actionCodename.overview.crit.removeBody', { name: removing?.title ?? '' })"
      :confirm-label="k('crit.removeConfirm')"
      :cancel-label="k('crit.cancel')"
      danger
      :busy="saving"
      @confirm="confirmRemove"
      @cancel="removing = null"
    />
  </section>
</template>

<style scoped>
.aoc-head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 4px 12px; margin-bottom: 8px; }
.aoc-head .aov-h { margin: 0; }
.aoc-sum { display: inline-flex; flex-wrap: wrap; gap: 2px 10px; font-size: 12.5px; color: var(--ink-2); }
.aoc-sum b { font-weight: 600; color: var(--ink); }
.aoc-sum.done { color: var(--teal-ink); font-weight: 600; }
.aoc-sum-p { color: var(--ink-faint); }
.aoc-when { margin-left: auto; font-size: 12px; color: var(--ink-faint); }
.aoc-bar { display: flex; gap: 2px; height: 4px; margin: 0 0 10px; border-radius: 999px; overflow: hidden; background: var(--paper-3); }
.aoc-bar i { display: block; height: 100%; transition: width .5s cubic-bezier(.22,1,.36,1); }
.aoc-bar i[data-s='met'] { background: var(--teal); }
.aoc-bar i[data-s='active'] { background: color-mix(in srgb, var(--azure) 70%, var(--paper-3)); }
.aoc-bar i[data-s='dropped'] { background: color-mix(in srgb, var(--ink-2) 35%, var(--paper-3)); }
.aoc-bar i[data-s='deferred'] { background: color-mix(in srgb, var(--gold) 45%, var(--paper-3)); }
.aoc-bar i[data-s='handoff'] { background: color-mix(in srgb, var(--gold) 55%, var(--paper-3)); }
.aoc-bar i[data-s='pending'] { background: transparent; }
.aoc-list { margin: 0; padding: 0; list-style: none; border: 1px solid var(--line); border-radius: 11px; background: var(--paper-2); }
.aoc-row { position: relative; display: grid; grid-template-columns: 16px minmax(0, 1fr) auto 26px; align-items: start; column-gap: 10px; padding: 8px 10px 8px 14px; border-top: 1px solid var(--line-2); }
.aoc-row:first-child { border-top: 0; }
.aoc-ico { width: 15px; height: 15px; margin-top: 2px; color: var(--ink-faint); }
.aoc-row[data-state='met'] .aoc-ico { color: var(--teal); }
.aoc-row[data-state='active'] .aoc-ico { color: var(--azure); }
.aoc-row[data-state='dropped'] .aoc-ico { color: var(--ink-2); }
.aoc-row[data-state='dropped'] .aoc-st { color: var(--ink-2); }
.aoc-row[data-state='deferred'] .aoc-ico { color: var(--gold); }
.aoc-row[data-state='handoff'] .aoc-ico { color: var(--gold); }
.aoc-row[data-state='handoff'] .aoc-st { color: var(--gold-ink); }
.aoc-handoff { color: var(--gold-ink); }
.aoc-own { margin-top: 10px; }
.aoc-own-toggle { margin: 0; padding: 1px 4px; border: 0; border-radius: 5px; background: none; color: var(--ink-faint); font: inherit; font-size: 12px; cursor: pointer; }
.aoc-own-toggle:hover { color: var(--azure-ink); background: var(--azure-wash); }
.aoc-own-toggle:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.aoc-own-h { margin: 0; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.aoc-main { display: flex; flex-direction: column; gap: 1px; min-width: 0; padding: 0; border: 0; background: none; color: inherit; font: inherit; text-align: left; cursor: pointer; }
.aoc-title { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; line-height: 1.55; color: var(--ink); }
.aoc-row[data-state='met'] .aoc-title { color: var(--ink-2); }
.aoc-row.open .aoc-title { white-space: normal; text-wrap: pretty; line-break: strict; }
.aoc-main:hover .aoc-title { color: var(--azure-ink); }
.aoc-note { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
.aoc-state { display: inline-flex; align-items: center; gap: 7px; margin-top: 2px; font-size: 12px; color: var(--ink-faint); white-space: nowrap; font-variant-numeric: tabular-nums; }
.aoc-row[data-state='met'] .aoc-st { color: var(--teal-ink); }
.aoc-row[data-state='active'] .aoc-st { color: var(--azure-ink); }
.aoc-row[data-state='deferred'] .aoc-st { color: var(--gold-ink); }
.aoc-prog { display: inline-block; width: 44px; height: 3px; border-radius: 999px; background: var(--paper-3); overflow: hidden; }
.aoc-prog i { display: block; height: 100%; background: var(--azure); border-radius: inherit; }
.aoc-more { display: inline-grid; place-items: center; width: 24px; height: 22px; padding: 0; border: 0; border-radius: 6px; background: none; color: var(--ink-faint); font: inherit; font-size: 14px; line-height: 1; cursor: pointer; opacity: .55; transition: opacity .15s, background .15s; }
.aoc-row:hover .aoc-more, .aoc-more:focus-visible, .aoc-more[aria-expanded='true'], .aoc-head .aoc-more:hover { opacity: 1; }
.aoc-more:hover { background: var(--paper-3); color: var(--ink); }
.aoc-head .aoc-more { align-self: center; width: 22px; height: 20px; font-size: 13px; }
.aoc-detail { grid-column: 2 / -1; display: grid; gap: 4px; padding: 4px 0 2px; font-size: 12.5px; line-height: 1.6; color: var(--ink-2); }
.aoc-detail p { margin: 0; text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; }
.aoc-d-meta { display: flex; flex-wrap: wrap; gap: 4px 14px; color: var(--ink-faint); font-size: 12px; }
.aoc-ev { display: inline-flex; align-items: center; gap: 4px; color: var(--azure-ink); text-decoration: none; }
.aoc-ev .wb-ico { width: 12px; height: 12px; }
.aoc-ev-file { padding: 0; border: 0; background: none; font: inherit; cursor: pointer; }
.aoc-ev-file:hover { text-decoration: underline; }
.aoc-ev-file:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
.aoc-ev:hover { text-decoration: underline; }
.aoc-you { grid-column: 2 / -1; font-size: 11.5px; color: var(--azure-ink); }
.aoc-edit { grid-column: 2 / -1; display: grid; gap: 6px; }
.aoc-in { box-sizing: border-box; width: 100%; padding: 6px 9px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink); font: inherit; font-size: 13px; resize: vertical; }
.aoc-in:focus { outline: none; border-color: var(--azure); box-shadow: 0 0 0 3px var(--azure-wash); }
.aoc-edit-act { display: flex; align-items: center; justify-content: flex-end; gap: 8px; }
.aoc-edit-act small { margin-right: auto; }
@media (prefers-reduced-motion: reduce) { .aoc-bar i { transition: none; } }
</style>
