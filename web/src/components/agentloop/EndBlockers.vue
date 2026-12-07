<script setup lang="ts">
// 结束行动时「还差什么」：服务端把没过的门（未闭合的达成条件、复盘）一次列全，这里逐道渲染并给就地入口。
// 只读码和结构化事实，文案按码查（i18n/endRefusal.ts）；入口按服务端给的 actions 出，不自己推导。
import { computed, reactive, ref } from 'vue'
import InlineConfirm from '../ui/InlineConfirm.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import type { EndBlocker, EndCriterionItem, MainReach } from '../../api/tasks'
import { ecoProductUrl } from '../../api/config'
import { endRefusalOf } from '../../i18n/endRefusal'
import { RETRO_SECTION_KEY } from '../../i18n/endRetro'
import { t } from '../../i18n'

export interface HandoffTarget { id: string; title: string }
export interface ResolveRequest {
  item: EndCriterionItem
  resolution: 'met' | 'dropped' | 'handoff'
  evidenceUrl?: string
  note?: string
  handoffActionId?: string
}

const props = defineProps<{
  blockers: EndBlocker[]
  mainReach: MainReach
  /** 有请求在路上：入口全部不可点。 */
  busy?: boolean
  /** 某一项上一次处理失败的码（按条件编号或「retro」）。 */
  errors?: Record<string, string>
  /** 转交可选的去向（另一条还没结束的代号行动）。 */
  handoffTargets?: HandoffTarget[]
  /** 已经请主对话补写复盘。 */
  askedRetro?: boolean
}>()
const emit = defineEmits<{
  resolve: [req: ResolveRequest]
  removeRef: [item: EndCriterionItem]
  recheck: []
  askRetro: []
  openRetro: []
  updateMachine: [machineId: string]
  openHandoff: []
}>()

const robinHref = ecoProductUrl('robin')
const sectionName = (title: string) => (Object.prototype.hasOwnProperty.call(RETRO_SECTION_KEY, title) ? t(RETRO_SECTION_KEY[title as keyof typeof RETRO_SECTION_KEY]) : title)
const copyOf = (code: string) => endRefusalOf(code)
const title = (b: EndBlocker) => t(copyOf(b.code).title, { n: b.items?.length ?? 0 })
const body = (b: EndBlocker) => { const k = copyOf(b.code).body; return k ? t(k) : '' }

// 防孤字：中文末尾 4 个字、英文末尾两个词绑在一起不拆行，末行不会只剩一两个字。
function split(text: string): [string, string] {
  if (/[一-鿿]/.test(text)) { const cut = Math.max(0, text.length - 4); return [text.slice(0, cut), text.slice(cut)] }
  const words = text.split(' ')
  return words.length > 3 ? [`${words.slice(0, -2).join(' ')} `, words.slice(-2).join(' ')] : ['', text]
}

// 条件行的副标题：进行中带进度，其余按原因。
function subtitle(it: EndCriterionItem): string {
  if (it.reason === 'criterion_unmet') {
    if (it.state === 'active') return it.progress != null ? t('tasks.end.crit.progress', { n: it.progress }) : t('tasks.end.crit.active')
    if (it.state === 'deferred') return t('tasks.end.crit.deferred')
    return t('tasks.end.crit.pending')
  }
  return t(copyOf(it.reason).title)
}
const has = (it: EndCriterionItem, a: string) => it.actions.includes(a)

// 条件行内展开的三种表单：本人确认达成 / 放弃 / 转交。同一时间只开一个。
const open = reactive<{ id: string; kind: 'met' | 'dropped' | 'handoff' | '' }>({ id: '', kind: '' })
const evidence = ref('')
const reason = ref('')
const target = ref('')
function toggle(it: EndCriterionItem, kind: 'met' | 'dropped' | 'handoff') {
  if (open.id === it.id && open.kind === kind) { open.id = ''; open.kind = ''; return }
  open.id = it.id; open.kind = kind
  evidence.value = ''; reason.value = ''; target.value = props.handoffTargets?.[0]?.id ?? ''
  if (kind === 'handoff') emit('openHandoff')
}
// 放弃的说明选填（常用原因一点即填）；转交的原因和去向仍然必填。
const hasReasonBox = computed(() => open.kind === 'dropped' || open.kind === 'handoff')
const canSubmit = computed(() => open.kind !== 'handoff' || (reason.value.trim() !== '' && target.value !== ''))
const DROP_PRESETS = ['tasks.end.act.dropPreset.scope', 'tasks.end.act.dropPreset.covered', 'tasks.end.act.dropPreset.wrong', 'tasks.end.act.dropPreset.later'] as const
const dropPresets = computed(() => DROP_PRESETS.map((k) => t(k)))
const targetOptions = computed<KOption[]>(() => (props.handoffTargets ?? []).map((x) => ({ value: x.id, label: x.title })))
function submit(it: EndCriterionItem) {
  if (!canSubmit.value || props.busy || !open.kind) return
  emit('resolve', {
    item: it, resolution: open.kind,
    ...(open.kind === 'met' ? { evidenceUrl: evidence.value.trim() || undefined } : {}),
    ...(open.kind === 'dropped' ? { note: reason.value.trim() || undefined } : {}),
    ...(open.kind === 'handoff' ? { note: reason.value.trim(), handoffActionId: target.value } : {}),
  })
  open.id = ''; open.kind = ''
}

// 主对话够不够得着：不能问时「请主对话写复盘」置灰并写明原因。
const reachText = computed(() => (props.mainReach.canAsk ? '' : t(copyOf(props.mainReach.reason ?? 'main_not_running').title, { machine: props.mainReach.machineName || t('tasks.end.thisMachine') })))
const needsUpdate = computed(() => props.mainReach.reason === 'main_update_required' && !!props.mainReach.machineId)
const errText = (key: string) => (props.errors?.[key] ? t(copyOf(props.errors[key]!).title, { n: 0, machine: props.mainReach.machineName || t('tasks.end.thisMachine') }) : '')

function itemProblemLine(p: NonNullable<EndBlocker['itemProblems']>[number]): string {
  return t('tasks.end.refusal.item', { n: p.item }) + (p.text ? `（${p.text}）` : '')
}
const isRetro = (b: EndBlocker) => b.code.startsWith('retro_')
</script>

<template>
  <div class="end-blockers" data-testid="end-blockers">
    <section v-for="b in blockers" :key="b.code" class="end-blocker" :data-code="b.code" :data-testid="`end-blocker-${b.code}`">
      <h3 data-testid="end-blocker-title">{{ title(b) }}</h3>
      <p v-if="body(b)" class="end-blocker-body">{{ split(body(b))[0] }}<span class="nw">{{ split(body(b))[1] }}</span></p>

      <!-- 达成条件：逐条列出，每条按服务端给的 actions 出入口 -->
      <ul v-if="b.items" class="end-crits">
        <li v-for="it in b.items" :key="it.id" class="end-crit" :data-id="it.id" :data-reason="it.reason" data-testid="end-crit">
          <div class="end-crit-head">
            <span class="end-crit-title">{{ it.title || '—' }}</span>
            <small class="end-crit-sub" data-testid="end-crit-sub">{{ subtitle(it) }}</small>
          </div>
          <div class="end-crit-actions">
            <button v-if="has(it, 'mark_met')" type="button" class="wb-btn" :aria-expanded="open.id === it.id && open.kind === 'met'" :disabled="busy" data-testid="end-act-mark_met" @click="toggle(it, 'met')">{{ t('tasks.end.act.mark_met') }}</button>
            <button v-if="has(it, 'drop')" type="button" class="wb-btn" :aria-expanded="open.id === it.id && open.kind === 'dropped'" :disabled="busy" data-testid="end-act-drop" @click="toggle(it, 'dropped')">{{ t('tasks.end.act.drop') }}</button>
            <button v-if="has(it, 'handoff')" type="button" class="wb-btn" :aria-expanded="open.id === it.id && open.kind === 'handoff'" :disabled="busy" data-testid="end-act-handoff" @click="toggle(it, 'handoff')">{{ t('tasks.end.act.handoff') }}</button>
            <a v-if="has(it, 'view_source') && robinHref" class="wb-btn" :href="robinHref" target="_blank" rel="noopener" data-testid="end-act-view_source">{{ t('tasks.end.act.view_source') }}</a>
            <InlineConfirm v-if="has(it, 'remove_ref')" :label="t('tasks.end.act.remove_ref')" :confirm-label="t('tasks.end.act.remove_ref.confirm')" :cancel-label="t('tasks.end.act.cancel')" :disabled="busy" testid="end-act-remove_ref" @confirm="emit('removeRef', it)" />
            <button v-if="has(it, 'recheck')" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-recheck" @click="emit('recheck')">{{ t('tasks.end.act.recheck') }}</button>
          </div>
          <p v-if="has(it, 'remove_ref')" class="end-act-hint">{{ t('tasks.end.act.remove_ref.hint') }}</p>
          <form v-if="open.id === it.id && open.kind" class="end-form" :data-kind="open.kind" data-testid="end-form" @submit.prevent="submit(it)">
            <p class="end-act-hint">{{ t(open.kind === 'met' ? 'tasks.end.act.mark_met.hint' : open.kind === 'dropped' ? 'tasks.end.act.drop.hint' : 'tasks.end.act.handoff.hint') }}</p>
            <input v-if="open.kind === 'met'" v-model="evidence" class="end-in" type="url" maxlength="2048" :placeholder="t('tasks.end.act.evidencePh')" :aria-label="t('tasks.end.act.evidencePh')" data-testid="end-evidence" />
            <template v-if="open.kind === 'handoff'">
              <KSelect v-if="targetOptions.length" v-model="target" :options="targetOptions" :label="t('tasks.end.act.handoffTarget')" testid="end-handoff-target" />
              <p v-else class="end-act-hint" data-testid="end-handoff-none">{{ t('tasks.end.act.handoffNone') }}</p>
            </template>
            <div v-if="open.kind === 'dropped'" class="end-presets" role="group" :aria-label="t('tasks.end.act.dropPresets')" data-testid="end-drop-presets">
              <button v-for="(text, i) in dropPresets" :key="DROP_PRESETS[i]" type="button" class="end-chip" :aria-pressed="reason === text" :data-testid="`end-drop-preset-${i}`" @click="reason = text">{{ text }}</button>
            </div>
            <textarea v-if="hasReasonBox" v-model="reason" class="end-in" rows="2" maxlength="120" :placeholder="t(open.kind === 'dropped' ? 'tasks.end.act.dropReasonPh' : 'tasks.end.act.handoffReasonPh')" :aria-label="t(open.kind === 'dropped' ? 'tasks.end.act.dropReasonPh' : 'tasks.end.act.handoffReasonPh')" data-testid="end-reason-input"></textarea>
            <div class="end-form-btns">
              <button type="button" class="wb-btn" @click="open.id = ''; open.kind = ''">{{ t('tasks.end.act.cancel') }}</button>
              <button type="submit" class="wb-btn primary" :disabled="busy || !canSubmit" data-testid="end-form-submit">{{ t(open.kind === 'met' ? 'tasks.end.act.mark_met.confirm' : open.kind === 'dropped' ? 'tasks.end.act.drop.confirm' : 'tasks.end.act.handoff.confirm') }}</button>
            </div>
          </form>
          <p v-if="errText(it.id)" class="end-err" role="alert" data-testid="end-item-error">{{ errText(it.id) }}</p>
        </li>
      </ul>

      <!-- 复盘：缺的节、有问题的改进项 -->
      <template v-if="isRetro(b)">
        <p v-if="b.missing?.length" class="end-chips" data-testid="end-retro-list"><span v-for="name in b.missing" :key="name" class="wb-tag warn" data-testid="end-retro-section">{{ sectionName(name) }}</span></p>
        <ul v-if="b.itemProblems?.length" class="end-retro-items"><li v-for="p in b.itemProblems" :key="`${p.item}-${p.reason}-${p.ref ?? ''}`" data-testid="end-retro-item">{{ itemProblemLine(p) }}</li></ul>
        <ul v-else-if="b.invalidItems?.length" class="end-retro-items"><li v-for="n in b.invalidItems" :key="n" data-testid="end-retro-item">{{ t('tasks.end.refusal.item', { n }) }}</li></ul>
        <div class="end-crit-actions">
          <button v-if="b.actions.includes('open_retro')" type="button" class="wb-btn" :disabled="busy" data-testid="end-act-open_retro" @click="emit('openRetro')">{{ t('tasks.end.act.open_retro') }}</button>
          <button v-if="b.actions.includes('ask_main_write_retro')" type="button" class="wb-btn" :disabled="busy || askedRetro" data-testid="end-act-ask_main_write_retro" @click="emit('askRetro')">{{ t('tasks.end.act.ask_main_write_retro') }}</button>
          <button type="button" class="wb-btn" :disabled="busy" data-testid="end-act-recheck-retro" @click="emit('recheck')">{{ t('tasks.end.act.recheck') }}</button>
        </div>
        <!-- 请主对话写不了：置灰的原因写在这里，并就近给更新入口 -->
        <p v-if="!mainReach.canAsk && !b.actions.includes('ask_main_write_retro') && b.code !== 'retro_dossier_full'" class="end-act-hint" data-testid="end-reach-note">
          {{ t('tasks.end.act.reachWhy') }}{{ reachText }}
          <button v-if="needsUpdate" type="button" class="end-link" data-testid="end-act-update_machine" @click="emit('updateMachine', mainReach.machineId!)">{{ t('tasks.end.act.update_machine') }}</button>
        </p>
        <p v-if="askedRetro" class="end-act-hint" role="status" data-testid="end-asked-retro">{{ t('tasks.end.act.askedRetro') }}</p>
        <p v-if="errText('retro')" class="end-err" role="alert" data-testid="end-retro-error">{{ errText('retro') }}</p>
      </template>
    </section>
  </div>
</template>

<style scoped>
.end-blockers { display: grid; gap: 12px; margin: 4px 0 8px; min-width: 0; }
.end-blocker { padding: 12px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-2); min-width: 0; }
h3 { margin: 0 0 6px; font-size: 15px; } p { line-height: 1.6; text-wrap: pretty; line-break: strict; overflow-wrap: anywhere; } .nw { white-space: nowrap; }
.end-blocker-body { margin: 6px 0; color: var(--ink-2); }
.end-crits { list-style: none; margin: 8px 0 0; padding: 0; display: grid; gap: 10px; }
.end-crit { padding-top: 10px; border-top: 1px solid var(--line); min-width: 0; } .end-crit:first-child { padding-top: 0; border-top: 0; }
.end-crit-head { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 10px; min-width: 0; } .end-crit-title { font-weight: 600; overflow-wrap: anywhere; min-width: 0; }
.end-crit-sub { color: var(--ink-2); }
.end-crit-actions { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; align-items: center; }
.wb-btn:disabled { opacity: .45; cursor: not-allowed; } a.wb-btn { text-decoration: none; }
.end-act-hint { margin: 6px 0 0; color: var(--ink-2); font-size: 13px; }
.end-form { display: grid; gap: 8px; margin-top: 8px; padding: 10px; border: 1px dashed var(--line); border-radius: 8px; }
.end-presets { display: flex; flex-wrap: wrap; gap: 6px; }
.end-chip { font: inherit; font-size: 13px; padding: 4px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); cursor: pointer; }
.end-chip:hover { border-color: var(--azure); color: var(--azure); }
.end-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-strong); }
.end-chip:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.end-in { box-sizing: border-box; width: 100%; padding: 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper); color: var(--ink); font: inherit; resize: vertical; }
.end-form-btns { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 6px; }
.end-chips { display: flex; flex-wrap: wrap; gap: 6px; margin: 10px 0; } .end-chips .wb-tag { font-size: 13px; padding: 3px 10px; }
.end-retro-items { margin: 8px 0; padding-left: 20px; line-height: 1.7; overflow-wrap: anywhere; }
.end-err { margin: 6px 0 0; color: var(--verm-ink); font-size: 13px; }
.end-link { font: inherit; font-size: 13px; padding: 0; margin-left: 6px; border: 0; background: none; color: var(--azure); text-decoration: underline; text-underline-offset: 3px; cursor: pointer; }
</style>
