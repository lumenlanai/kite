<script setup lang="ts">
// 「新建 Skill」/「编辑 Skill」弹框：名称、标题、一句话说明、正文（64 KB 内）、用到的工具（从对我生效的工具里多选）。
// 编辑时名称只读。错误贴在对应字段下面预留好的说明位里并保留输入；成功关弹框，由顶部浮层告知。
import { computed, onMounted, reactive, ref } from 'vue'
import { t } from '../../i18n'
import { toast, toastError } from '../../composables/useToast'
import { McpApiError, mcpApi, mcpErrorText } from '../../api/mcpServicesApi'
import type { SkillView } from '../../api/mcpServices'
import { useMcpServicesStore } from '../../stores/mcpServices'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import type { ScopeOption } from './McpServiceDialog.vue'

const props = defineProps<{ mode: 'add' | 'edit'; skill?: SkillView; scopeOptions?: ScopeOption[] }>()
const emit = defineEmits<{ close: []; saved: [] }>()

const BODY_MAX = 64 * 1024
const store = useMcpServicesStore()
const edit = computed(() => props.mode === 'edit' && !!props.skill)
const busy = ref(false)
const loading = ref(false)
const owner = ref(0)
const form = reactive({ name: '', title: '', summary: '', body: '' })
const refs = ref<string[]>([])
const err = reactive<Record<string, string>>({})
const firstInput = ref<HTMLInputElement | null>(null)

const ownerOpt = computed<ScopeOption>(() => props.scopeOptions?.[owner.value] ?? { scope: 'user', label: '' })
const ownerOptions = computed<KOption[]>(() => (props.scopeOptions ?? []).map((o, i) => ({ value: String(i), label: o.label })))
const showOwner = computed(() => !edit.value && (props.scopeOptions?.length ?? 0) > 1)
// 可选的工具：对我生效的，再并上这个 Skill 已经写着的（改的时候不会因为那个服务暂时不可用而被悄悄丢掉）。
const choices = computed(() => [...new Set([...store.toolRefs, ...(props.skill?.toolRefs.map((r) => r.ref) ?? [])])])
const tooLarge = computed(() => new TextEncoder().encode(form.body).length > BODY_MAX)
const canSave = computed(() => !!form.name.trim() && !!form.title.trim() && !!form.summary.trim() && !tooLarge.value && !loading.value)

onMounted(async () => {
  const s = props.skill
  if (props.mode === 'edit' && s) {
    form.name = s.name
    form.title = s.title
    form.summary = s.summary
    refs.value = s.toolRefs.map((r) => r.ref)
    loading.value = true
    try {
      form.body = (await mcpApi.skill(s.id)).body
    } catch (e) {
      toastError(mcpErrorText(e))
      emit('close')
      return
    } finally {
      loading.value = false
    }
  }
  firstInput.value?.focus()
})

function fail(e: unknown) {
  const code = e instanceof McpApiError ? e.code : ''
  const field = e instanceof McpApiError ? e.field : ''
  const target = code === 'skill_name_taken' ? 'name' : code === 'skill_body_too_large' ? 'body' : field
  if (['name', 'title', 'summary', 'body'].includes(target)) err[target] = mcpErrorText(e)
  else toastError(mcpErrorText(e))
}

async function save() {
  if (busy.value || !canSave.value) return
  for (const k of Object.keys(err)) delete err[k]
  busy.value = true
  try {
    if (edit.value) {
      await mcpApi.patchSkill(props.skill!.id, { title: form.title.trim(), summary: form.summary.trim(), body: form.body, toolRefs: refs.value })
      toast(t('skl.toast.saved', { name: form.title.trim() }))
    } else {
      await mcpApi.addSkill({ scope: ownerOpt.value.scope, ...(ownerOpt.value.scopeId ? { scopeId: ownerOpt.value.scopeId } : {}), name: form.name.trim(), title: form.title.trim(), summary: form.summary.trim(), body: form.body, toolRefs: refs.value })
      toast(t('skl.toast.added', { name: form.title.trim() }))
    }
    emit('saved')
  } catch (e) {
    fail(e)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="skd-mask" data-testid="skill-mask" @click.self="emit('close')" @keydown.esc="emit('close')">
    <form class="skd" role="dialog" aria-modal="true" aria-labelledby="skd-title" :aria-busy="busy || loading" data-testid="skill-dialog" @submit.prevent="save">
      <header class="skd-head">
        <h2 id="skd-title">{{ t(edit ? 'skl.dlg.editTitle' : 'skl.dlg.addTitle') }}</h2>
        <button type="button" class="skd-x" :aria-label="t('mcp.dlg.close')" :disabled="busy" data-testid="skill-close" @click="emit('close')">✕</button>
      </header>
      <div class="skd-body">
        <div v-if="showOwner" class="skd-field">
          <span class="skd-label">{{ t('mcp.dlg.owner') }}</span>
          <KSelect :model-value="String(owner)" :options="ownerOptions" :label="t('mcp.dlg.owner')" testid="skill-field-owner" @update:model-value="owner = Number($event)" />
        </div>
        <label class="skd-field">
          <span class="skd-label">{{ t('skl.dlg.name') }}</span>
          <input ref="firstInput" v-model="form.name" class="skd-input skd-mono" type="text" maxlength="64" :readonly="edit || busy" spellcheck="false" autocomplete="off" data-testid="skill-field-name" />
          <span class="skd-err" role="alert" data-testid="skill-err-name">{{ err.name }}</span>
        </label>
        <label class="skd-field">
          <span class="skd-label">{{ t('skl.dlg.title') }}</span>
          <input v-model="form.title" class="skd-input" type="text" maxlength="255" :readonly="busy" autocomplete="off" data-testid="skill-field-title" />
          <span class="skd-err" role="alert" data-testid="skill-err-title">{{ err.title }}</span>
        </label>
        <label class="skd-field">
          <span class="skd-label">{{ t('skl.dlg.summary') }}</span>
          <input v-model="form.summary" class="skd-input" type="text" maxlength="500" :readonly="busy" autocomplete="off" data-testid="skill-field-summary" />
          <span class="skd-err" role="alert" data-testid="skill-err-summary">{{ err.summary }}</span>
        </label>
        <label class="skd-field">
          <span class="skd-label">{{ t('skl.dlg.body') }}</span>
          <textarea v-model="form.body" class="skd-input skd-body-input" rows="8" :readonly="busy || loading" spellcheck="false" data-testid="skill-field-body"></textarea>
          <span class="skd-hint">{{ t('skl.dlg.bodyHint') }}</span>
          <span class="skd-err" role="alert" data-testid="skill-err-body">{{ tooLarge ? t('skl.err.too_large') : err.body }}</span>
        </label>
        <fieldset class="skd-tools" data-testid="skill-field-tools">
          <legend class="skd-label">{{ t('skl.dlg.tools') }}</legend>
          <p v-if="!choices.length" class="skd-hint">{{ t('skl.dlg.noTools') }}</p>
          <label v-for="r in choices" :key="r" class="skd-check"><input v-model="refs" type="checkbox" :value="r" :disabled="busy" /><span>{{ r }}</span></label>
        </fieldset>
      </div>
      <div class="skd-acts">
        <button type="button" class="skd-btn" :disabled="busy" data-testid="skill-cancel" @click="emit('close')">{{ t('common.cancel') }}</button>
        <button type="submit" class="skd-btn primary" :disabled="busy || !canSave" data-testid="skill-save">{{ t('common.save') }}</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.skd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.skd { display: flex; flex-direction: column; box-sizing: border-box; width: min(560px, 100%); height: min(680px, calc(100dvh - 40px)); padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.skd-head { flex: none; display: flex; align-items: center; gap: 10px; }
.skd-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; }
.skd-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.skd-x:hover:not(:disabled) { background: var(--paper-3); }
.skd-body { flex: 1 1 auto; min-height: 0; margin-top: 12px; overflow-y: auto; overscroll-behavior: contain; }
.skd-field { display: grid; gap: 4px; margin-bottom: 6px; }
.skd-label { padding: 0; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.skd-input { display: block; width: 100%; box-sizing: border-box; padding: 9px 12px; font: inherit; font-size: 14px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.skd-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.skd-input[readonly] { color: var(--ink-2); }
.skd-mono { font-family: var(--mono); font-size: 13px; }
.skd-body-input { resize: vertical; min-height: 120px; line-height: 1.6; }
.skd-hint { font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
.skd-err { min-height: 18px; font-size: 12px; line-height: 18px; color: var(--vermilion); overflow-wrap: anywhere; }
.skd-tools { margin: 0 0 6px; padding: 0; border: 0; display: grid; gap: 6px; min-width: 0; }
.skd-check { display: flex; align-items: center; gap: 8px; font-family: var(--mono); font-size: 12.5px; overflow-wrap: anywhere; }
.skd-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; margin-top: 16px; }
.skd-btn { min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.skd-btn:disabled { opacity: .6; cursor: default; }
.skd-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.skd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.skd .skd-input:focus-visible { outline: none; }
@media (max-width: 640px) {
  .skd-mask { align-items: flex-end; padding: 0; }
  .skd { width: 100vw; height: 92dvh; border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
}
</style>
