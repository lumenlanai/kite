<script setup lang="ts">
// 设置 → 派活分档：账号自己的档位表——新增、改名、写用途、删除、拖动排序，各档选好智能体、模型、思考深度。
// 新建会话 / 新建行动时可一键按档位填好，智能体帮你派活时按每档的用途来选；这里和它们读写的是同一份。
// 档位的 key 由服务端发、改名不变；没选智能体的档派不了活，表里和顶部都标出来。
// 推荐的五档只给名称和用途、不替用户选厂商或模型：还没加进表里的，作为「推荐档位」收在表下。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { t } from '../../i18n'
import { effortLevelName, modelDisplayName } from '../../util/modelLabel'
import { useModelLabels } from '../../composables/useModelLabels'
import { splitTail } from '../../util/cjkText'
import ConfirmDialog from '../ConfirmDialog.vue'
import DispatchTierDialog from './DispatchTierDialog.vue'
import { useDispatchPolicyStore } from '../../stores/dispatchPolicy'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import {
  DispatchPolicyError,
  isRecommendedTierKey,
  tierDescription,
  tierMissingReason,
  tierName,
  type DispatchTier,
  type TierKey,
  type TierReference,
  type TierValues,
} from '../../api/dispatchPolicy'

const emit = defineEmits<{ summary: [count: number | 'error'] }>()

const store = useDispatchPolicyStore()
// 运营开关（容器平台）由版本给，没有就不出现。
const SettingsOpsSwitch = surfaceComponent(SURFACE.opsSwitch)
const { labelsForAgent } = useModelLabels()
/** 正在编辑的档：saved 表示已在账号里；新的自定义档 key 为空串。 */
const editing = ref<{ key: TierKey; saved: boolean } | null>(null)
const deleting = ref<TierKey | null>(null)
const inUse = ref<TierReference[] | null>(null)
const busy = ref(false)
const dialogError = ref('')
const notice = ref('')
const noticeBad = ref(false)
const announce = ref('')
const showRecommended = ref(false)
const slow = ref(false)
let slowTimer: ReturnType<typeof setTimeout> | undefined
let noticeTimer: ReturnType<typeof setTimeout> | undefined

onMounted(() => {
  slowTimer = setTimeout(() => (slow.value = true), 1000)
  void store.load(true).finally(() => clearTimeout(slowTimer))
})
onBeforeUnmount(() => {
  clearTimeout(slowTimer)
  clearTimeout(noticeTimer)
})
watch(
  () => [store.state, store.loadError] as const,
  () => {
    if (store.loadError && !store.state) emit('summary', 'error')
    else if (store.state) emit('summary', store.tiers.length)
  },
  { immediate: true },
)

/** 账号里存着的档，按用户排的顺序。 */
const saved = computed<DispatchTier[]>(() => store.state?.tiers ?? [])
/** 推荐的五档里还没加进账号的。 */
const recommended = computed(() =>
  (store.state?.tierKeys ?? []).filter((k) => isRecommendedTierKey(k.key) && !store.tierByKey(k.key)).map((k) => k.key),
)
const unconfigured = computed(() => saved.value.filter((row) => !row.agent))
const maxTiers = computed(() => store.state?.maxTiers ?? 20)
const atLimit = computed(() => saved.value.length >= maxTiers.value)
const empty = computed(() => !saved.value.length)

const nameOf = (key: TierKey) => tierName(key, store.tierByKey(key)?.label ?? '')
const descOf = (key: TierKey) => tierDescription(key, store.tierByKey(key)?.description)

const reason = tierMissingReason

/** 这一档在各台机器上的可用情况：一句话（有可用的就用中性色，只有一台都用不了才用警示色）+ 悬浮里写不可用的台数与原因。 */
function availability(tier: DispatchTier): { text: string; detail: string; bad: boolean } {
  const total = tier.machines.length
  if (!total) return { text: t('dispatchPolicy.noMachines'), detail: '', bad: false }
  const bad = tier.machines.filter((m) => !m.available)
  const detail = bad.length
    ? [t('dispatchPolicy.unavailableHead', { n: bad.length }), ...bad.map((m) => `${m.machineName}：${reason(m)}`)].join('\n')
    : ''
  if (!bad.length) return { text: t('dispatchPolicy.allAvailable', { n: total }), detail, bad: false }
  if (bad.length === total) return { text: t('dispatchPolicy.noneAvailable'), detail, bad: true }
  return { text: t('dispatchPolicy.someAvailable', { ok: total - bad.length }), detail, bad: false }
}

function errorText(e: unknown): string {
  const code = e instanceof DispatchPolicyError ? e.code : ''
  if (code === 'conflict') return t('dispatchPolicy.err.conflict')
  if (code === 'tier_in_use') return t('dispatchPolicy.err.inUse')
  if (code === 'invalid_policy' || code === 'invalid_arguments') return t('dispatchPolicy.err.invalid')
  return t('dispatchPolicy.err.failed')
}

function say(text: string, bad = false) {
  clearTimeout(noticeTimer)
  notice.value = text
  noticeBad.value = bad
  if (!bad) noticeTimer = setTimeout(() => (notice.value = ''), 3000)
}

async function run(action: () => Promise<void>, onError: (e: unknown) => void, done = t('dispatchPolicy.saved')): Promise<boolean> {
  if (busy.value) return false
  busy.value = true
  try {
    await action()
    say(done)
    return true
  } catch (e) {
    onError(e)
    return false
  } finally {
    busy.value = false
  }
}

// ── 新增 / 修改 ────────────────────────────────────────────────────────────

function openEdit(key: TierKey, isSaved: boolean) {
  dialogError.value = ''
  notice.value = ''
  editing.value = { key, saved: isSaved }
}
const editingInitial = computed<TierValues | null>(() => {
  const e = editing.value
  if (!e) return null
  if (e.saved) return store.tierByKey(e.key)
  return e.key ? { key: e.key, label: '', description: '', agent: '', model: '', effort: '' } : null
})
const otherNames = computed(() => saved.value.filter((row) => row.key !== editing.value?.key).map((row) => nameOf(row.key)))
async function onSave(values: TierValues) {
  if (await run(() => store.upsertTier(values), (e) => (dialogError.value = errorText(e)))) editing.value = null
}

async function onSetDefault(key: TierKey) {
  await run(() => store.setDefault(store.defaultTier === key ? '' : key), (e) => say(errorText(e), true))
}

// ── 删除 ──────────────────────────────────────────────────────────────────

const deletingName = computed(() => (deleting.value ? nameOf(deleting.value) : ''))
const deleteLines = computed(() => {
  const key = deleting.value
  if (!key) return []
  const lines = [t('dispatchPolicy.deleteLine')]
  if (store.defaultTier === key) lines.push(t('dispatchPolicy.deleteLineDefault'))
  if (isRecommendedTierKey(key)) lines.push(t('dispatchPolicy.deleteLineBuiltin'))
  return lines
})
/** 占用方说成人话：行动写名字、授权只报条数；编号一律不露。 */
const inUseLines = computed(() => {
  const refs = inUse.value ?? []
  const lines: string[] = []
  const seen = new Set<string>()
  let grants = 0
  for (const ref of refs) {
    const id = `${ref.kind}:${ref.id}`
    if (seen.has(id)) continue
    seen.add(id)
    if (ref.kind === 'action') lines.push(ref.name ? t('dispatchPolicy.inUse.action', { name: ref.name }) : t('dispatchPolicy.inUse.actionUnnamed'))
    else if (ref.kind === 'action_grant') grants++
  }
  if (grants) lines.push(t('dispatchPolicy.inUse.grant', { n: grants }))
  if (!lines.length) lines.push(t('dispatchPolicy.inUse.other'))
  return lines
})
function askDelete(key: TierKey) {
  inUse.value = null
  deleting.value = key
}
function closeDelete() {
  const key = deleting.value
  deleting.value = null
  inUse.value = null
  // 焦点回到这一行的「删除」按钮（还在的话），键盘用户不会被丢回页首。
  if (key) void nextTick(() => document.querySelector<HTMLButtonElement>(`[data-testid="sdp-delete-${key}"]`)?.focus())
}
async function onDelete() {
  const key = deleting.value
  if (!key) return
  if (inUse.value) return closeDelete()
  const name = deletingName.value
  const ok = await run(
    () => store.deleteTier(key),
    (e) => {
      if (e instanceof DispatchPolicyError && e.code === 'tier_in_use') inUse.value = e.references
      else {
        deleting.value = null
        say(errorText(e), true)
      }
    },
    t('dispatchPolicy.deleted', { name }),
  )
  if (ok) deleting.value = null
}

// ── 排序：拖动手柄，或焦点在手柄上按上下方向键 ─────────────────────────────

const dragKey = ref<TierKey | null>(null)
const dropKey = ref<TierKey | null>(null)
const dropAfter = ref(false)

async function moveTo(key: TierKey, index: number) {
  const keys = saved.value.map((row) => row.key)
  const from = keys.indexOf(key)
  if (from < 0 || index < 0 || index >= keys.length || index === from) return
  keys.splice(from, 1)
  keys.splice(index, 0, key)
  const name = nameOf(key)
  const ok = await run(() => store.reorder(keys), (e) => say(errorText(e), true), '')
  if (ok) {
    notice.value = ''
    announce.value = t('dispatchPolicy.moved', { name, n: index + 1 })
    await nextTick()
    document.querySelector<HTMLButtonElement>(`[data-testid="sdp-grip-${key}"]`)?.focus()
  }
}
function onGripKey(e: KeyboardEvent, key: TierKey, index: number) {
  if (e.key === 'ArrowUp') moveTo(key, index - 1)
  else if (e.key === 'ArrowDown') moveTo(key, index + 1)
  else if (e.key === 'Home') moveTo(key, 0)
  else if (e.key === 'End') moveTo(key, saved.value.length - 1)
  else return
  e.preventDefault()
}
function onDragStart(e: DragEvent, key: TierKey) {
  dragKey.value = key
  e.dataTransfer?.setData('text/plain', key)
  if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move'
}
function onDragOver(e: DragEvent, key: TierKey) {
  if (!dragKey.value) return
  e.preventDefault()
  const box = (e.currentTarget as HTMLElement).getBoundingClientRect()
  dropKey.value = key
  dropAfter.value = e.clientY > box.top + box.height / 2
}
function onDragEnd() {
  dragKey.value = null
  dropKey.value = null
}
function onDrop(e: DragEvent) {
  e.preventDefault()
  const key = dragKey.value
  const target = dropKey.value
  onDragEnd()
  if (!key || !target || key === target) return
  const keys = saved.value.map((row) => row.key).filter((k) => k !== key)
  const at = keys.indexOf(target) + (dropAfter.value ? 1 : 0)
  void moveTo(key, at)
}

const intro = computed(() => splitTail(t('dispatchPolicy.intro')))
const emptyBody = computed(() => splitTail(t('dispatchPolicy.emptyBody')))
const banner = computed(() => {
  const rows = unconfigured.value
  if (!rows.length) return ''
  return rows.length === 1 ? t('dispatchPolicy.notConfiguredOne', { name: nameOf(rows[0].key) }) : t('dispatchPolicy.notConfiguredMany', { n: rows.length })
})
const bannerParts = computed(() => splitTail(banner.value))
</script>

<template>
  <div class="sdp" data-testid="settings-dispatch-policy">
    <section class="sdp-intro">
      <div class="sdp-titlebar">
        <h3>{{ t('dispatchPolicy.title') }}</h3>
        <button
          v-if="store.state"
          type="button"
          class="sdp-btn primary"
          :disabled="busy || atLimit"
          :title="atLimit ? t('dispatchPolicy.addLimit', { n: maxTiers }) : undefined"
          data-testid="sdp-add"
          @click="openEdit('', false)"
        >
          <span class="sdp-glyph plus" aria-hidden="true" />{{ t('dispatchPolicy.add') }}
        </button>
      </div>
      <p>{{ intro[0] }}<span class="nw">{{ intro[1] }}</span></p>
    </section>

    <div v-if="store.loading && !store.state" class="sdp-skel" aria-busy="true" :aria-label="t('common.loading')" data-testid="sdp-loading">
      <span v-for="i in 4" :key="i" class="sdp-skel-row" />
      <p v-if="slow" class="sdp-muted" role="status">{{ t('dispatchPolicy.loadingSlow') }}</p>
    </div>
    <div v-else-if="!store.state" class="sdp-fail" role="alert" data-testid="sdp-load-failed">
      <span>{{ t('common.loadFailed') }}</span>
      <button type="button" class="sdp-btn" @click="store.load(true)">{{ t('dispatchPolicy.retry') }}</button>
    </div>

    <template v-else>
      <p v-if="banner" class="sdp-banner" role="status" data-testid="sdp-unconfigured-banner">
        <span class="sdp-glyph alert" aria-hidden="true" />
        <span>{{ bannerParts[0] }}<span class="nw">{{ bannerParts[1] }}</span></span>
      </p>
      <p v-if="atLimit" class="sdp-note" data-testid="sdp-limit">{{ t('dispatchPolicy.addLimit', { n: maxTiers }) }}</p>

      <div v-if="!empty" class="sdp-table" role="table" :aria-label="t('dispatchPolicy.title')" :aria-rowcount="saved.length + 1">
        <div class="sdp-head" role="row">
          <span role="columnheader" class="sdp-grip-h"><span class="sr-only">{{ t('dispatchPolicy.reorderHint') }}</span></span>
          <span role="columnheader">{{ t('dispatchPolicy.col.type') }}</span>
          <span role="columnheader">{{ t('dispatchPolicy.col.agent') }}</span>
          <span role="columnheader">{{ t('dispatchPolicy.col.model') }}</span>
          <span role="columnheader">{{ t('dispatchPolicy.col.effort') }}</span>
          <span role="columnheader">{{ t('dispatchPolicy.col.machines') }}</span>
          <span role="columnheader" class="sdp-acts-h">{{ t('dispatchPolicy.col.actions') }}</span>
        </div>
        <TransitionGroup name="sdp-move" tag="div" class="sdp-body" role="rowgroup">
          <div
            v-for="(row, index) in saved"
            :key="row.key"
            class="sdp-row"
            :class="{
              unconfigured: !row.agent,
              def: store.defaultTier === row.key,
              dragging: dragKey === row.key,
              'drop-before': dropKey === row.key && !dropAfter && dragKey !== row.key,
              'drop-after': dropKey === row.key && dropAfter && dragKey !== row.key,
            }"
            role="row"
            :data-testid="`sdp-row-${row.key}`"
            @dragover="onDragOver($event, row.key)"
            @drop="onDrop"
          >
            <span role="cell" class="sdp-grip-c">
              <button
                type="button"
                class="sdp-grip"
                draggable="true"
                :disabled="busy || saved.length < 2"
                :aria-label="t('dispatchPolicy.reorder', { name: nameOf(row.key) })"
                aria-describedby="sdp-reorder-hint"
                :title="t('dispatchPolicy.reorderHint')"
                :data-testid="`sdp-grip-${row.key}`"
                @keydown="onGripKey($event, row.key, index)"
                @dragstart="onDragStart($event, row.key)"
                @dragend="onDragEnd"
              ><span class="sdp-glyph grip" aria-hidden="true" /></button>
            </span>
            <span class="sdp-type" role="cell">
              <span class="sdp-name">
                <b>{{ nameOf(row.key) }}</b>
                <i v-if="store.defaultTier === row.key" class="sdp-badge" data-testid="sdp-default-badge">{{ t('dispatchPolicy.defaultBadge') }}</i>
              </span>
              <span class="sdp-desc" :title="descOf(row.key)">{{ descOf(row.key) }}</span>
            </span>
            <template v-if="row.agent">
              <span role="cell" class="sdp-v">{{ row.agent }}</span>
              <span role="cell" class="sdp-v" :class="{ dim: !row.model }">{{ row.model ? modelDisplayName(row.model, labelsForAgent(row.agent)) : '—' }}</span>
              <span role="cell" class="sdp-v" :class="{ dim: !row.effort }">{{ effortLevelName(row.effort) || '—' }}</span>
              <span
                role="cell"
                class="sdp-avail"
                :class="{ bad: availability(row).bad }"
                :title="availability(row).detail || undefined"
                :data-testid="`sdp-avail-${row.key}`"
              >{{ availability(row).text }}</span>
            </template>
            <span v-else role="cell" class="sdp-unset">
              <i class="sdp-warn" :data-testid="`sdp-unconfigured-${row.key}`"><span class="sdp-glyph alert" aria-hidden="true" />{{ t('dispatchPolicy.notConfigured') }}</i>
            </span>
            <span class="sdp-acts" role="cell">
              <button type="button" class="sdp-btn" :class="{ attention: !row.agent }" :data-testid="`sdp-edit-${row.key}`" @click="openEdit(row.key, true)">
                {{ t(row.agent ? 'dispatchPolicy.edit' : 'dispatchPolicy.pickAgent') }}
              </button>
              <button
                v-if="row.agent"
                type="button"
                class="sdp-btn ghost"
                :disabled="busy"
                :aria-pressed="store.defaultTier === row.key"
                :data-testid="`sdp-default-${row.key}`"
                @click="onSetDefault(row.key)"
              >
                {{ t(store.defaultTier === row.key ? 'dispatchPolicy.unsetDefault' : 'dispatchPolicy.setDefault') }}
              </button>
              <button type="button" class="sdp-btn ghost danger" :disabled="busy" :data-testid="`sdp-delete-${row.key}`" @click="askDelete(row.key)">
                {{ t('dispatchPolicy.delete') }}
              </button>
            </span>
          </div>
        </TransitionGroup>
      </div>
      <span id="sdp-reorder-hint" class="sr-only">{{ t('dispatchPolicy.reorderHint') }}</span>

      <section v-if="empty" class="sdp-empty" data-testid="sdp-empty">
        <span class="sdp-glyph tiers big" aria-hidden="true" />
        <h4>{{ t('dispatchPolicy.emptyTitle') }}</h4>
        <p>{{ emptyBody[0] }}<span class="nw">{{ emptyBody[1] }}</span></p>
      </section>

      <section v-if="recommended.length" class="sdp-rec" :class="{ open: empty || showRecommended }" data-testid="sdp-recommended">
        <h4 v-if="empty" class="sdp-rec-h">{{ t('dispatchPolicy.recommendedHead') }}</h4>
        <button
          v-else
          type="button"
          class="sdp-rec-toggle"
          :aria-expanded="showRecommended"
          aria-controls="sdp-rec-list"
          data-testid="sdp-recommended-toggle"
          @click="showRecommended = !showRecommended"
        >
          <span class="sdp-caret" aria-hidden="true" />
          {{ showRecommended ? t('dispatchPolicy.recommendedHide') : t('dispatchPolicy.recommendedMore', { n: recommended.length }) }}
        </button>
        <Transition name="sdp-fold">
          <ul v-if="empty || showRecommended" id="sdp-rec-list" class="sdp-rec-list">
            <li v-for="key in recommended" :key="key" :data-testid="`sdp-rec-${key}`">
              <span class="sdp-type">
                <b>{{ tierName(key, '') }}</b>
                <span class="sdp-desc">{{ tierDescription(key, '') }}</span>
              </span>
              <i class="sdp-warn subtle"><span class="sdp-glyph alert" aria-hidden="true" />{{ t('dispatchPolicy.notConfigured') }}</i>
              <button type="button" class="sdp-btn" :disabled="busy || atLimit" :data-testid="`sdp-rec-add-${key}`" @click="openEdit(key, false)">
                {{ t('dispatchPolicy.pickAgent') }}
              </button>
            </li>
          </ul>
        </Transition>
      </section>

      <p v-if="!empty" class="sdp-note">{{ t('dispatchPolicy.defaultHelp') }}</p>
      <p v-if="notice" class="sdp-notice" :class="{ bad: noticeBad }" :role="noticeBad ? 'alert' : 'status'" data-testid="sdp-notice">{{ notice }}</p>
      <p class="sr-only" aria-live="polite" data-testid="sdp-announce">{{ announce }}</p>
    </template>

    <component :is="SettingsOpsSwitch" v-if="SettingsOpsSwitch" />

    <DispatchTierDialog
      v-if="editing && store.state"
      :tier-key="editing.key"
      :initial="editingInitial"
      :saved="editing.saved"
      :other-names="otherNames"
      :machines="store.state.machines"
      :busy="busy"
      :error="dialogError"
      @close="editing = null"
      @save="onSave"
    />
    <ConfirmDialog
      :open="!!deleting"
      :title="inUse ? t('dispatchPolicy.inUseTitle', { name: deletingName }) : t('dispatchPolicy.deleteTitle', { name: deletingName })"
      :message="inUse ? t('dispatchPolicy.inUseMessage') : ''"
      :lines="inUse ? inUseLines : deleteLines"
      :confirm-label="inUse ? t('dispatchPolicy.gotIt') : t('dispatchPolicy.delete')"
      :danger="!inUse"
      :acknowledge="!!inUse"
      :busy="busy"
      @confirm="onDelete"
      @cancel="closeDelete"
    />
  </div>
</template>

<style scoped>
.sdp { display: grid; gap: 12px; min-width: 0; }
.sdp-titlebar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 4px; }
.sdp-intro h3 { margin: 0; color: var(--ink); font-size: 15px; }
.sdp-intro p { margin: 0; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.nw { white-space: nowrap; }
.sr-only { position: absolute; width: 1px; height: 1px; padding: 0; margin: -1px; overflow: hidden; clip: rect(0 0 0 0); white-space: nowrap; border: 0; }
.sdp-muted { margin: 0; color: var(--ink-faint); font-size: 12.5px; }
.sdp-skel { display: grid; gap: 8px; }
.sdp-skel-row { height: 44px; border-radius: 8px; background: linear-gradient(90deg, var(--paper-2), var(--line-2), var(--paper-2)); background-size: 200% 100%; animation: sdp-shimmer 1.4s ease-in-out infinite; }
@keyframes sdp-shimmer { from { background-position: 100% 0; } to { background-position: -100% 0; } }
.sdp-fail { display: flex; align-items: center; gap: 10px; color: var(--ink-2); font-size: 13px; }

.sdp-glyph { display: inline-block; flex: none; width: 14px; height: 14px; background: currentColor; -webkit-mask: var(--glyph) center/contain no-repeat; mask: var(--glyph) center/contain no-repeat; }
.sdp-glyph.plus { --glyph: url('../../assets/icons/memory/plus.svg'); margin-right: 4px; vertical-align: -2px; }
.sdp-glyph.grip { --glyph: url('../../assets/icons/dispatch/grip.svg'); }
.sdp-glyph.alert { --glyph: url('../../assets/icons/dispatch/alert.svg'); }
.sdp-glyph.tiers { --glyph: url('../../assets/icons/memory/layers.svg'); }
.sdp-glyph.big { width: 30px; height: 30px; color: var(--ink-faint); }

.sdp-banner { display: flex; align-items: flex-start; gap: 8px; margin: 0; padding: 8px 12px; border: 1px solid var(--gold-line); border-radius: 9px; background: var(--gold-wash); color: var(--gold-ink); font-size: 12.5px; line-height: 1.55; text-wrap: pretty; line-break: strict; }
.sdp-banner .sdp-glyph { margin-top: 2px; }

.sdp-table { display: grid; min-width: 0; border: 1px solid var(--line); border-radius: 10px; overflow: hidden; }
.sdp-head, .sdp-row {
  display: grid;
  grid-template-columns: 24px minmax(180px, 1.6fr) minmax(64px, .55fr) minmax(80px, .8fr) minmax(72px, .6fr) minmax(110px, .9fr) 200px;
  align-items: center;
  gap: 10px;
  padding: 9px 12px 9px 6px;
}
.sdp-head { background: var(--paper-2); color: var(--ink-faint); font-size: 12px; }
.sdp-row { position: relative; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); background: var(--paper); transition: background-color .15s ease; }
.sdp-row:hover { background: var(--paper-2); }
.sdp-row.def::before { content: ''; position: absolute; left: 0; top: 8px; bottom: 8px; width: 3px; border-radius: 0 3px 3px 0; background: var(--azure); }
.sdp-row.dragging { opacity: .45; }
.sdp-row.drop-before { box-shadow: inset 0 2px 0 var(--azure); }
.sdp-row.drop-after { box-shadow: inset 0 -2px 0 var(--azure); }
.sdp-grip-c { display: flex; justify-content: center; }
.sdp-grip { display: grid; place-items: center; width: 24px; height: 28px; padding: 0; border: 1px solid transparent; border-radius: 6px; background: none; color: var(--ink-faint); cursor: grab; }
.sdp-grip:hover:not(:disabled) { color: var(--ink-2); background: var(--paper-3, var(--line-2)); }
.sdp-grip:active:not(:disabled) { cursor: grabbing; }
.sdp-grip:disabled { opacity: .35; cursor: default; }
.sdp-type { display: grid; gap: 2px; min-width: 0; }
.sdp-name { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; min-width: 0; }
.sdp-name b { font-weight: 600; overflow-wrap: anywhere; }
.sdp-desc { min-width: 0; overflow: hidden; color: var(--ink-faint); font-size: 12px; line-height: 1.45; white-space: nowrap; text-overflow: ellipsis; }
.sdp-badge { font-style: normal; padding: 1px 7px; border-radius: 999px; background: var(--azure-wash); color: var(--azure-ink); font-size: 11.5px; white-space: nowrap; }
.sdp-v { min-width: 0; overflow-wrap: anywhere; }
.sdp-v.dim { color: var(--ink-faint); }
.sdp-unset { grid-column: 3 / 7; }
.sdp-warn { display: inline-flex; align-items: center; gap: 5px; padding: 2px 9px; border-radius: 999px; background: var(--gold-wash); color: var(--gold-ink); font-style: normal; font-size: 12px; white-space: nowrap; }
.sdp-warn .sdp-glyph { width: 12px; height: 12px; }
.sdp-warn.subtle { background: none; padding: 0; color: var(--ink-faint); }
.sdp-avail { min-width: 0; color: var(--ink-2); font-size: 12.5px; line-height: 1.4; }
.sdp-avail.bad { color: var(--verm-ink, #c0392b); }
.sdp-avail[title] { cursor: help; text-decoration: underline dotted var(--line); text-underline-offset: 3px; }
.sdp-acts, .sdp-acts-h { display: flex; justify-content: flex-end; gap: 4px; }
.sdp-acts { flex-wrap: nowrap; }
.sdp-btn { border: 1px solid var(--line); border-radius: 7px; padding: 4px 11px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; transition: border-color .15s ease, color .15s ease, background-color .15s ease; }
.sdp-btn.ghost { border-color: transparent; background: none; }
.sdp-btn.primary { display: inline-flex; align-items: center; border-color: transparent; background: var(--azure); color: var(--on-accent); padding: 5px 12px; }
.sdp-btn.attention { border-color: var(--gold-line); color: var(--gold-ink); background: var(--gold-wash); }
.sdp-btn:hover:not(:disabled) { border-color: var(--azure-soft); color: var(--azure-ink); }
.sdp-btn.primary:hover:not(:disabled) { color: var(--on-accent); filter: brightness(1.06); }
.sdp-btn.danger:hover:not(:disabled) { border-color: var(--verm-wash); color: var(--verm-ink); }
.sdp-btn:disabled { opacity: .5; cursor: default; }
.sdp-btn:focus-visible, .sdp-grip:focus-visible, .sdp-rec-toggle:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }

.sdp-empty { display: grid; justify-items: center; gap: 6px; padding: 22px 16px 8px; text-align: center; }
.sdp-empty h4 { margin: 4px 0 0; color: var(--ink); font-size: 14px; }
.sdp-empty p { margin: 0; max-width: 34em; color: var(--ink-2); font-size: 13px; line-height: 1.6; text-wrap: pretty; line-break: strict; }

.sdp-rec { display: grid; gap: 8px; }
.sdp-rec-h { margin: 0; color: var(--ink-2); font-size: 12.5px; font-weight: 600; }
.sdp-rec-toggle { justify-self: start; display: inline-flex; align-items: center; gap: 6px; padding: 3px 6px; border: 0; border-radius: 6px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.sdp-rec-toggle:hover { color: var(--azure-ink); }
.sdp-caret { width: 0; height: 0; border-left: 5px solid currentColor; border-top: 4px solid transparent; border-bottom: 4px solid transparent; transition: transform .2s ease; }
.sdp-rec.open .sdp-caret { transform: rotate(90deg); }
.sdp-rec-list { display: grid; margin: 0; padding: 0; list-style: none; border: 1px dashed var(--line); border-radius: 10px; overflow: hidden; }
.sdp-rec-list li { display: grid; grid-template-columns: minmax(0, 1fr) auto auto; align-items: center; gap: 12px; padding: 9px 12px; font-size: 13px; color: var(--ink); }
.sdp-rec-list li + li { border-top: 1px dashed var(--line-2); }

.sdp-note { margin: 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; text-wrap: pretty; line-break: strict; }
.sdp-notice { margin: 0; color: var(--ok, #2f8f5b); font-size: 12.5px; }
.sdp-notice.bad { color: var(--verm-ink, #c0392b); }

.sdp-move-move { transition: transform .2s ease; }
.sdp-fold-enter-active, .sdp-fold-leave-active { transition: opacity .18s ease, transform .18s ease; }
.sdp-fold-enter-from, .sdp-fold-leave-to { opacity: 0; transform: translateY(-4px); }
@media (prefers-reduced-motion: reduce) {
  .sdp-move-move, .sdp-fold-enter-active, .sdp-fold-leave-active, .sdp-caret, .sdp-row, .sdp-btn { transition: none; }
  .sdp-skel-row { animation: none; }
}
@media (max-width: 900px) {
  .sdp-head { display: none; }
  /* 窄屏：名称一行，智能体 · 模型 · 深度 · 可用机器压成一行，操作一行。 */
  .sdp-row { grid-template-columns: 24px auto auto auto minmax(0, 1fr); row-gap: 4px; column-gap: 12px; }
  .sdp-grip-c { grid-row: 1 / span 3; align-self: start; }
  .sdp-type, .sdp-acts, .sdp-unset { grid-column: 2 / -1; }
  .sdp-v, .sdp-avail { font-size: 12.5px; }
  .sdp-acts { justify-content: flex-start; flex-wrap: wrap; margin-left: -6px; }
  .sdp-rec-list li { grid-template-columns: minmax(0, 1fr) auto; }
  .sdp-rec-list li .sdp-warn { display: none; }
}
</style>
