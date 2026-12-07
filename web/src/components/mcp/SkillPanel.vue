<script setup lang="ts">
// 「MCP / Skills」页里的「Skill」块：对我生效的全部 Skill，带来源标签与状态胶囊；「使用说明」看全文与用到的工具现在能不能用；
// 我自己的 Skill 在这里直接管理（编辑、停用、删除）。区块内分页（每页 20 条），操作结果走顶部浮层。
import { computed, ref, watch } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { mcpApi, mcpErrorText } from '../../api/mcpServicesApi'
import type { SkillView } from '../../api/mcpServices'
import { useMcpServicesStore } from '../../stores/mcpServices'
import ConfirmDialog from '../ConfirmDialog.vue'
import CursorPageNav from '../CursorPageNav.vue'
import PhraseText from '../PhraseText.vue'
import './mcpSurface.css'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import type { ScopeOption } from './McpServiceDialog.vue'
import SkillDialog from './SkillDialog.vue'
import SkillGuideDialog from './SkillGuideDialog.vue'
import { layerKey, SKILL_PILL, SOURCE_KEY } from './mcpLabels'

defineProps<{ scopeOptions?: ScopeOption[] }>()

const PAGE = 20
const store = useMcpServicesStore()
store.ensure()

const page = ref(1)
const rows = computed(() => store.skills)
const pageRows = computed(() => rows.value.slice((page.value - 1) * PAGE, page.value * PAGE))
const hasNext = computed(() => page.value * PAGE < rows.value.length)
watch(() => rows.value.length, (n) => { if (page.value > 1 && (page.value - 1) * PAGE >= n) page.value = Math.max(1, Math.ceil(n / PAGE)) })

const busy = ref<Record<string, boolean>>({})
const editing = ref<{ mode: 'add' } | { mode: 'edit'; skill: SkillView } | null>(null)
const guide = ref<SkillView | null>(null)
const removing = ref<SkillView | null>(null)

const sub = (s: SkillView) => (s.effect === 'shadowed' && s.shadowedBy ? t('skl.sub.shadowed', { layer: t(layerKey(s.shadowedBy)) }) : '')

async function act(s: SkillView, run: () => Promise<unknown>, done: string) {
  if (busy.value[s.id]) return
  busy.value = { ...busy.value, [s.id]: true }
  try {
    await run()
    toast(done)
    await store.load()
  } catch (e) {
    toastError(mcpErrorText(e))
  } finally {
    const next = { ...busy.value }
    delete next[s.id]
    busy.value = next
  }
}
const toggleState = (s: SkillView) => act(s, () => mcpApi.patchSkill(s.id, { state: s.state === 'enabled' ? 'disabled' : 'enabled' }), t(s.state === 'enabled' ? 'skl.toast.disabled' : 'skl.toast.enabled', { name: s.title }))
async function confirmRemove() {
  const s = removing.value
  if (!s) return
  removing.value = null
  await act(s, () => mcpApi.removeSkill(s.id), t('skl.toast.removed', { name: s.title }))
}

const menuFor = ref<SkillView | null>(null)
const menuAnchor = ref<HTMLElement | null>(null)
const menuItems = computed<PopupMenuItem[]>(() => {
  const s = menuFor.value
  if (!s) return []
  return [
    { label: t('mcp.menu.edit'), testid: 'skill-menu-edit', onClick: () => (editing.value = { mode: 'edit', skill: s }) },
    { label: t(s.state === 'enabled' ? 'mcp.menu.disable' : 'mcp.menu.enable'), testid: 'skill-menu-toggle', onClick: () => void toggleState(s) },
    { label: t('mcp.menu.remove'), danger: true, testid: 'skill-menu-remove', separatorBefore: true, onClick: () => (removing.value = s) },
  ]
})
function openMenu(s: SkillView, e: Event) {
  menuFor.value = s
  menuAnchor.value = e.currentTarget as HTMLElement
}
function onSaved() {
  editing.value = null
  void store.load()
}
</script>

<template>
  <section v-if="store.phase !== 'off'" class="skp" :aria-label="t('skl.title')" data-testid="skill-panel">
    <header class="mcs-head">
      <p class="mcs-desc"><PhraseText :text="t('skl.desc')" /></p>
      <button type="button" class="mcs-primary" data-testid="skill-add" @click="editing = { mode: 'add' }">{{ t('skl.add') }}</button>
    </header>

    <p v-if="store.phase === 'loading' || store.phase === 'idle'" class="skp-state" role="status">{{ t('common.loading') }}</p>
    <p v-else-if="store.phase === 'failed'" class="skp-state" role="alert">
      {{ t('mcp.loadFailed') }}
      <button type="button" class="skp-link" @click="store.load()">{{ t('mcp.retry') }}</button>
    </p>
    <p v-else-if="!rows.length" class="skp-state" data-testid="skill-empty">{{ t('skl.empty') }}</p>

    <template v-else>
      <ul class="skp-list mcs-card" data-testid="skill-list">
        <li v-for="s in pageRows" :key="s.id" class="skp-row" :class="{ 'skp-dim': s.effect !== 'active' }" :data-testid="`skill-row-${s.id}`" :data-effect="s.effect">
          <span class="skp-main">
            <span class="skp-title">
              <span class="skp-name">{{ s.title }}</span>
              <span class="skp-src" :data-source="s.source">{{ t(SOURCE_KEY[s.source]) }}</span>
            </span>
            <span v-if="s.summary" class="skp-summary">{{ s.summary }}</span>
          </span>
          <span class="skp-pill" :data-tone="SKILL_PILL[s.effect].tone" data-testid="skill-pill">{{ t(SKILL_PILL[s.effect].key) }}</span>
          <span class="skp-acts">
            <button type="button" class="skp-btn" data-testid="skill-guide" @click="guide = s">{{ t('skl.guide') }}</button>
            <button v-if="s.manageable" type="button" class="skp-more" :aria-label="t('mcp.more')" :disabled="busy[s.id]" data-testid="skill-more" @click="openMenu(s, $event)">⋯</button>
          </span>
          <p v-if="sub(s)" class="skp-sub" data-testid="skill-sub">{{ sub(s) }}</p>
        </li>
      </ul>
      <CursorPageNav v-if="rows.length > PAGE" :page="page" :has-prev="page > 1" :has-next="hasNext" @prev="page--" @next="page++" />
    </template>

    <PopupMenu :open="!!menuFor" :anchor="menuAnchor" :items="menuItems" :label="t('mcp.more')" testid="skill-menu" @close="menuFor = null" />
    <SkillDialog v-if="editing" :mode="editing.mode" :skill="editing.mode === 'edit' ? editing.skill : undefined" :scope-options="scopeOptions" @close="editing = null" @saved="onSaved" />
    <SkillGuideDialog v-if="guide" :skill="guide" @close="guide = null" />
    <ConfirmDialog :open="!!removing" :title="t('skl.remove.title', { name: removing?.title ?? '' })" :message="t('skl.remove.message')" :confirm-label="t('mcp.menu.remove')" danger @confirm="confirmRemove" @cancel="removing = null" />
  </section>
</template>

<style scoped>
/* 与「MCP 服务」页签同一版面（mcpSurface.css）：说明句在左、主按钮在右；列表收进圆角描边卡片；行高、分隔线、按钮尺寸与 MCP 行一致。 */
.skp { margin: 0 0 24px; min-width: 0; }
.skp-state { margin: 16px 0 0; font-size: 13px; line-height: 20px; color: var(--ink-2); overflow-wrap: anywhere; }
.skp-row { display: grid; grid-template-columns: minmax(0, 1fr) 96px auto 32px; column-gap: 12px; align-items: center; padding: 10px 10px 10px 14px; }
.skp-dim .skp-name { color: var(--ink-2); }
.skp-main { box-sizing: border-box; display: flex; flex-direction: column; justify-content: center; gap: 2px; min-width: 0; min-height: 32px; padding: 4px 0; }
.skp-title { display: flex; align-items: center; flex-wrap: wrap; gap: 0 10px; min-width: 0; min-height: 24px; }
.skp-name { font-size: 14px; font-weight: 600; line-height: 22px; overflow-wrap: anywhere; }
.skp-src { padding: 0 8px; font-size: 11.5px; line-height: 18px; color: var(--ink-2); background: var(--paper-3); border-radius: 999px; }
.skp-src[data-source='org'] { color: var(--azure-strong); background: var(--azure-wash); }
.skp-summary { font-size: 12.5px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; }
.skp-pill { justify-self: end; padding: 2px 10px; font-size: 12px; line-height: 18px; white-space: nowrap; border-radius: 999px; color: var(--ink-2); background: var(--paper-3); }
.skp-pill[data-tone='ok'] { color: var(--teal-ink); background: var(--teal-wash); }
.skp-acts { display: contents; }
.skp-btn { box-sizing: border-box; height: 32px; padding: 0 14px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; white-space: nowrap; }
.skp-btn:hover { border-color: var(--ink-faint); }
.skp-more { grid-column: 4; width: 32px; height: 32px; padding: 0; font: inherit; font-size: 16px; line-height: 1; color: var(--ink-2); background: transparent; border: 1px solid transparent; border-radius: 8px; cursor: pointer; }
.skp-more:hover:not(:disabled) { background: var(--paper-3); }
.skp-more:disabled { opacity: .55; cursor: default; }
.skp-link { margin-left: 6px; padding: 0; font: inherit; color: var(--ink-2); background: none; border: 0; text-decoration: underline; cursor: pointer; }
.skp-sub { grid-column: 1 / -1; margin: 2px 0 0; font-size: 12.5px; line-height: 18px; color: var(--ink-faint); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
@media (max-width: 640px) {
  .skp-row { grid-template-columns: minmax(0, 1fr) auto 32px; column-gap: 10px; row-gap: 8px; }
  .skp-main { grid-column: 1 / -1; }
  .skp-pill { justify-self: start; }
  .skp-more { grid-column: auto; }
}
</style>
