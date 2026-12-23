<script setup lang="ts">
// 「写一份说明」/「编辑说明」：设置 · 插件页签右栏里的表单视图，不另开弹框。
// 正文用正文字体的多行输入，旁边一个「编辑 / 预览」切换，预览与详情里的排版一致（MarkdownRenderer）。
// 「会用到」按「插件 · 能力」点选胶囊，内部引用只在接口里流转，界面上不出现内部工具名。
import { computed, onMounted, reactive, ref } from 'vue'
import { lt } from '../../util/opsFormat'
import { pluginsApi, type PluginAbilityRef, type PluginTeam, type PluginView } from '../../api/plugins'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import WbTabs from '../WbTabs.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { pname, pt } from './pluginText'

const props = defineProps<{ plugin?: PluginView }>()
const emit = defineEmits<{ back: []; saved: [id: string, name: string] }>()

const edit = computed(() => !!props.plugin)
const form = reactive({ title: '', when: '', body: '', audience: 'user' as 'user' | 'team', team: '' })
const refs = ref<string[]>([])
const err = reactive({ title: '', when: '', body: '', save: '' })
const options = ref<PluginAbilityRef[]>([])
const teams = ref<PluginTeam[]>([])
/** 编辑时先取回完整说明（列表里只有摘要）；没取回前不能保存，免得拿空正文覆盖。 */
const loaded = ref(!props.plugin)
const mode = ref<'write' | 'preview'>('write')
const busy = ref(false)
const titleEl = ref<HTMLInputElement | null>(null)
/** 正文上限按字节算（64 KiB），与服务端一致；汉字占三个字节。 */
const BODY_MAX = 64 * 1024
const bodyBytes = (x: string) => new TextEncoder().encode(x).length

onMounted(async () => {
  const p = props.plugin
  ;[options.value, teams.value] = await Promise.all([pluginsApi.abilityRefs().catch(() => []), pluginsApi.teams().catch(() => [])])
  if (p) {
    form.title = pname(p)
    form.when = p.custom?.when ?? ''
    form.audience = p.custom?.audience.scope ?? 'user'
    form.team = p.custom?.audience.name ?? ''
    refs.value = (p.custom?.toolRefs ?? []).map((r) => r.ref)
    try {
      const full = await pluginsApi.get(p.installId)
      form.body = full.custom?.body ?? ''
      form.when = full.custom?.when ?? form.when
      refs.value = (full.custom?.toolRefs ?? []).map((r) => r.ref)
      loaded.value = true
    } catch {
      err.save = pt('plugins.toast.failed')
    }
  } else {
    form.team = teams.value[0]?.id ?? ''
    titleEl.value?.focus()
  }
})

const modes = computed(() => [{ key: 'write', label: pt('plugins.guideForm.write') }, { key: 'preview', label: pt('plugins.guideForm.preview') }])
const teamOptions = computed<KOption[]>(() => teams.value.map((x) => ({ value: x.id, label: x.name })))
/** 按插件分组：每组一行标题 + 该插件的能力胶囊。 */
const groups = computed(() => {
  const m = new Map<string, { plugin: string; items: PluginAbilityRef[] }>()
  for (const o of options.value) {
    const k = lt(o.plugin)
    if (!m.has(k)) m.set(k, { plugin: k, items: [] })
    m.get(k)!.items.push(o)
  }
  return [...m.values()]
})
function toggle(r: string) { refs.value = refs.value.includes(r) ? refs.value.filter((x) => x !== r) : [...refs.value, r] }

function validate(): boolean {
  err.title = form.title.trim() ? '' : pt('plugins.guideForm.err.title')
  err.when = form.when.trim() ? '' : pt('plugins.guideForm.err.when')
  err.body = !form.body.trim() ? pt('plugins.guideForm.err.body') : bodyBytes(form.body) > BODY_MAX ? pt('plugins.guideForm.err.tooLong') : ''
  if (err.body) mode.value = 'write'
  return !err.title && !err.when && !err.body
}
async function save() {
  if (!loaded.value || !validate() || busy.value) return
  busy.value = true
  err.save = ''
  try {
    const p = await pluginsApi.saveGuide({ title: form.title.trim(), when: form.when.trim(), body: form.body, refs: refs.value, audience: form.audience, scopeId: form.audience === 'team' ? form.team : undefined }, props.plugin)
    emit('saved', p.installId, pname(p))
  } catch {
    err.save = pt('plugins.toast.failed')
  } finally {
    busy.value = false
  }
}
const title = computed(() => (edit.value ? pt('plugins.form.editTitle', { name: pname(props.plugin!) }) : pt('plugins.own.guide')))
</script>

<template>
  <PluginPaneHead :title="title" back @back="emit('back')" />

  <form class="pgf" data-testid="plugin-guide-form" :data-mode="edit ? 'edit' : 'add'" @submit.prevent="save">
    <label class="pgf-f">
      <span class="pgf-l">{{ pt('plugins.guideForm.title') }}</span>
      <input ref="titleEl" v-model="form.title" class="pgf-in" type="text" maxlength="60" :placeholder="pt('plugins.guideForm.titlePh')" :aria-invalid="!!err.title" data-testid="guide-field-title" @input="err.title = ''" />
      <span class="pgf-h" :class="{ bad: err.title }">{{ err.title }}</span>
    </label>

    <label class="pgf-f">
      <span class="pgf-l">{{ pt('plugins.guide.when') }}</span>
      <input v-model="form.when" class="pgf-in" type="text" maxlength="120" :placeholder="pt('plugins.guideForm.whenPh')" :aria-invalid="!!err.when" data-testid="guide-field-when" @input="err.when = ''" />
      <span class="pgf-h" :class="{ bad: err.when }">{{ err.when || pt('plugins.guideForm.whenHint') }}</span>
    </label>

    <div class="pgf-f">
      <div class="pgf-bodyhead">
        <span class="pgf-l">{{ pt('plugins.guide.content') }}</span>
        <WbTabs :items="modes" :model-value="mode" @update:model-value="(k) => (mode = k as 'write' | 'preview')" />
      </div>
      <textarea
        v-if="mode === 'write'" v-model="form.body" class="pgf-in pgf-body" rows="12" :placeholder="pt('plugins.guideForm.bodyPh')" :aria-invalid="!!err.body"
        :aria-label="pt('plugins.guide.content')" data-testid="guide-field-body" @input="err.body = ''"
      ></textarea>
      <article v-else class="pgf-preview" data-testid="guide-preview">
        <MarkdownRenderer v-if="form.body.trim()" :text="form.body" variant="doc" no-html />
        <p v-else class="pgf-empty">{{ pt('plugins.guideForm.previewEmpty') }}</p>
      </article>
      <span class="pgf-h" :class="{ bad: err.body }">{{ err.body || pt('plugins.guideForm.bodyHint') }}</span>
    </div>

    <div class="pgf-f">
      <span class="pgf-l">{{ pt('plugins.guide.uses') }}<small>{{ pt('plugins.guideForm.usesOptional') }}</small></span>
      <div v-if="groups.length" class="pgf-groups" data-testid="guide-field-uses">
        <div v-for="g in groups" :key="g.plugin" class="pgf-group">
          <span class="pgf-gname">{{ g.plugin }}</span>
          <span class="pgf-chips">
            <button v-for="o in g.items" :key="o.ref" type="button" class="pgf-chip" :aria-pressed="refs.includes(o.ref)" @click="toggle(o.ref)">
              <span class="pgf-tick" aria-hidden="true"></span>{{ lt(o.tool) }}
            </button>
          </span>
        </div>
      </div>
      <p v-else class="pgf-h">{{ pt('plugins.guide.usesNone') }}</p>
      <span class="pgf-h">{{ pt('plugins.guideForm.usesHint') }}</span>
    </div>

    <div class="pgf-f">
      <span class="pgf-l">{{ pt('plugins.row.audience') }}</span>
      <p v-if="edit" class="pgf-ro">{{ form.audience === 'team' ? pt('plugins.audience.team', { name: form.team }) : pt('plugins.audience.me') }}</p>
      <div v-else class="pgf-seg" role="radiogroup" :aria-label="pt('plugins.row.audience')">
        <button type="button" role="radio" class="pgf-seg-b" :aria-checked="form.audience === 'user'" @click="form.audience = 'user'">{{ pt('plugins.audience.me') }}</button>
        <button type="button" role="radio" class="pgf-seg-b" :aria-checked="form.audience === 'team'" @click="form.audience = 'team'">{{ pt('plugins.form.forTeam') }}</button>
      </div>
      <div v-if="!edit && form.audience === 'team'" class="pgf-sub"><KSelect v-model="form.team" :options="teamOptions" :label="pt('plugins.form.pickTeam')" testid="guide-team-pick" /></div>
      <span class="pgf-h">{{ pt(edit ? 'plugins.form.audienceFixed' : form.audience === 'team' ? 'plugins.form.teamHint' : 'plugins.form.meHint') }}</span>
    </div>
  </form>

  <PluginFoot>
    <span v-if="err.save" class="pf-msg bad" role="alert">{{ err.save }}</span>
    <button type="button" class="primary" :disabled="busy || !loaded" data-testid="guide-save" @click="save">{{ pt('plugins.form.save') }}</button>
  </PluginFoot>
</template>

<style scoped>
.pgf { display: grid; grid-template-columns: minmax(0, 1fr); align-items: start; gap: 4px 20px; padding: 14px 18px 20px; }
.pgf-f { display: grid; gap: 6px; padding-top: 6px; }
/* 标题与「什么时候用」在宽的地方并排；正文、插件和谁能用各占整行。 */
@container (min-width: 620px) { .pgf { grid-template-columns: repeat(2, minmax(0, 1fr)); } .pgf > div { grid-column: 1 / -1; } }
.pgf-l { display: flex; align-items: baseline; gap: 8px; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.pgf-l small { font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.pgf-in { display: block; width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.pgf-in:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.pgf-in[aria-invalid='true'] { border-color: var(--vermilion); }
/* 正文：正文字体、舒适行高，固定高度内滚动，切到预览时高度不变。 */
.pgf-body, .pgf-preview { height: 280px; box-sizing: border-box; }
.pgf-body { resize: vertical; min-height: 180px; line-height: 1.7; }
.pgf-preview { overflow-y: auto; padding: 4px 16px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); font-size: 13.5px; line-height: 1.75; }
.pgf-empty { margin: 14px 0; color: var(--ink-faint); font-size: 13px; }
.pgf-bodyhead { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
.pgf-h { min-height: 1.6em; font-size: 12px; line-height: 1.6; color: var(--ink-faint); text-wrap: pretty; line-break: strict; margin: 0; }
.pgf-h.bad { color: var(--verm-ink); }
.pgf-ro { margin: 0; padding: 8px 12px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper-2); color: var(--ink-2); font-size: 13.5px; }
.pgf-groups { display: grid; gap: 2px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); padding: 4px 0; }
.pgf-group { display: grid; grid-template-columns: 110px minmax(0, 1fr); gap: 10px; align-items: start; padding: 6px 12px; }
.pgf-gname { padding-top: 4px; font-size: 12.5px; color: var(--ink-2); overflow-wrap: anywhere; }
.pgf-chips { display: flex; flex-wrap: wrap; gap: 6px; }
.pgf-chip { display: inline-flex; align-items: center; gap: 6px; padding: 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12.5px; cursor: pointer; }
.pgf-chip:hover { border-color: var(--azure-soft); }
.pgf-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }
.pgf-tick { width: 10px; height: 10px; border: 1.5px solid currentColor; border-radius: 3px; opacity: .6; box-sizing: border-box; }
.pgf-chip[aria-pressed='true'] .pgf-tick { background: currentColor; opacity: 1; }
.pgf-seg { display: inline-flex; flex-wrap: wrap; justify-self: start; gap: 2px; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); }
.pgf-seg-b { height: 28px; padding: 0 11px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.pgf-seg-b[aria-checked='true'] { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .12); }
.pgf-sub { max-width: 300px; }
@media (max-width: 680px) { .pgf-group { grid-template-columns: 1fr; gap: 4px; } }
</style>
