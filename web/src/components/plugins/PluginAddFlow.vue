<script setup lang="ts">
// 添加插件：设置 · 插件页签右栏里的一个视图，不另开弹框（设置本身已经是一层）。
// 第一步三个页签：发现 / 从地址安装 / 自己接入；选中一个插件后右栏换成安装确认，标题行「‹ 返回」回上一步。
// 「自己接入」的两张卡把右栏换成服务表单 / 说明表单（由页签外壳切换），同样不叠层。
// 主操作（读取 / 安装）放进设置弹框底栏，一行只有一个主按钮。
import { computed, onMounted, ref } from 'vue'
import { lt } from '../../util/opsFormat'
import type { OpsPolicy } from '../../wire/events'
import { pluginsApi, type PluginInstallPreview, type PluginListing, type PluginMachine } from '../../api/plugins'
import OpsTierPicker from '../ops/OpsTierPicker.vue'
import WbTabs from '../WbTabs.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import PluginRunPicker from './PluginRunPicker.vue'
import { pt } from './pluginText'

export type AddTab = 'find' | 'url' | 'own'
export type AddCategory = 'all' | 'ops' | 'work'
const props = defineProps<{ tab?: AddTab; category?: AddCategory; confirm?: 'official' | 'third_party' }>()
const emit = defineEmits<{ back: []; installed: [id: string, name: string]; own: [what: 'service' | 'guide'] }>()

const tab = ref<AddTab>(props.tab ?? 'find')
const step = ref<'pick' | 'confirm'>('pick')
const cat = ref<AddCategory>(props.category ?? 'all')
const query = ref('')
const url = ref('')
const urlBad = ref(false)
const busy = ref(false)
const failed = ref('')
const catalog = ref<PluginListing[]>([])
const machines = ref<PluginMachine[]>([])
const preview = ref<PluginInstallPreview | null>(null)
const runKind = ref<'cloud' | 'machine'>('cloud')
const machine = ref('')
const policy = ref<OpsPolicy | null>(null)

onMounted(async () => {
  ;[catalog.value, machines.value] = await Promise.all([pluginsApi.catalog(), pluginsApi.machines()])
  if (props.confirm) await openConfirm(props.confirm)
})

const tabs = computed(() => [
  { key: 'find', label: pt('plugins.add.tab.find') },
  { key: 'url', label: pt('plugins.add.tab.url') },
  { key: 'own', label: pt('plugins.add.tab.own') },
])
const cats: AddCategory[] = ['all', 'ops', 'work']
const catCount = (c: AddCategory) => catalog.value.filter((x) => c === 'all' || x.category === c).length
const shown = computed(() => {
  const q = query.value.trim().toLowerCase()
  return catalog.value.filter((x) => (cat.value === 'all' || x.category === cat.value) && (!q || `${lt(x.name)} ${lt(x.description)}`.toLowerCase().includes(q)))
})

async function openConfirm(which: 'official' | 'third_party') {
  busy.value = true
  failed.value = ''
  try {
    const pv = await pluginsApi.preview(which)
    preview.value = pv
    runKind.value = pv.runOptions[0]
    machine.value = machines.value.find((m) => m.online)?.name ?? ''
    policy.value = { ...pv.policy }
    step.value = 'confirm'
  } catch {
    failed.value = pt('plugins.add.readFailed')
  } finally {
    busy.value = false
  }
}
async function readUrl() {
  urlBad.value = !/^https:\/\/\S+$/.test(url.value.trim())
  if (!urlBad.value) await openConfirm('third_party')
}
function back() {
  if (step.value === 'confirm' && !props.confirm) { step.value = 'pick'; preview.value = null; return }
  emit('back')
}
const title = computed(() => (step.value === 'confirm' && preview.value ? pt('plugins.add.installTitle', { name: lt(preview.value.name) }) : pt('plugins.add.title')))

async function install() {
  if (!preview.value || !policy.value || busy.value) return
  busy.value = true
  failed.value = ''
  try {
    const p = await pluginsApi.install({ ...preview.value, policy: policy.value }, runKind.value === 'machine' ? { kind: 'machine', machineName: machine.value } : { kind: 'cloud' })
    emit('installed', p.installId, lt(p.name))
  } catch {
    failed.value = pt('plugins.toast.failed')
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <PluginPaneHead :title="title" back @back="back" />

  <div class="paf" data-testid="plugin-add" :data-step="step">
    <template v-if="step === 'pick'">
      <WbTabs class="paf-tabs" :items="tabs" :model-value="tab" @update:model-value="(k) => (tab = k as AddTab)" />

      <!-- 发现 -->
      <div v-if="tab === 'find'" class="paf-pane" data-testid="plugin-add-find">
        <div class="paf-bar">
          <label class="paf-search"><span class="wb-ico" style="--src: url(/icons/wb/search.svg)" aria-hidden="true"></span><input v-model="query" type="search" :placeholder="pt('plugins.add.search')" :aria-label="pt('plugins.add.search')" /></label>
          <div class="paf-chips" role="group" :aria-label="pt('plugins.filter.label')">
            <button v-for="c in cats" :key="c" type="button" class="paf-chip" :aria-pressed="cat === c" :data-testid="`plugin-add-cat-${c}`" @click="cat = c">{{ pt(`plugins.add.cat.${c}`) }} {{ catCount(c) }}</button>
          </div>
        </div>
        <div class="paf-grid">
          <button
            v-for="x in shown" :key="x.name.en" type="button" class="paf-cat" :disabled="x.installed || busy" data-testid="plugin-add-item"
            @click="openConfirm('official')"
          >
            <span class="paf-cat-h"><span class="paf-ico" style="--src: url(/icons/wb/plugin.svg)" aria-hidden="true"></span><b>{{ lt(x.name) }}</b>
              <span class="wb-tag" :class="x.installed ? '' : 'ok'">{{ x.installed ? pt('plugins.add.installed') : pt(`plugins.source.${x.source}`) }}</span></span>
            <span class="paf-cat-d">{{ lt(x.description) }}</span>
            <small>{{ pt('plugins.version', { v: x.version }) }}</small>
          </button>
          <p v-if="!shown.length" class="paf-none">{{ pt('plugins.add.noMatch') }}</p>
        </div>
      </div>

      <!-- 从地址安装 -->
      <div v-else-if="tab === 'url'" class="paf-pane" data-testid="plugin-add-url">
        <label class="paf-field">
          <span class="paf-label">{{ pt('plugins.add.url.label') }}</span>
          <input v-model="url" class="paf-input" :class="{ bad: urlBad }" type="url" placeholder="https://" :aria-invalid="urlBad" @keydown.enter="readUrl" @input="urlBad = false" />
          <span class="paf-hint" :class="{ bad: urlBad }">{{ urlBad ? pt('plugins.add.url.bad') : pt('plugins.add.url.hint') }}</span>
        </label>
      </div>

      <!-- 自己接入 -->
      <div v-else class="paf-pane" data-testid="plugin-add-own">
        <button type="button" class="paf-big" data-testid="plugin-add-own-service" @click="emit('own', 'service')">
          <span class="paf-big-ico" style="--src: url(/icons/wb/plug-own.svg)" aria-hidden="true"></span>
          <span><b>{{ pt('plugins.own.service') }}</b><span>{{ pt('plugins.own.serviceLine') }}</span></span>
          <span class="paf-go" aria-hidden="true">›</span>
        </button>
        <button type="button" class="paf-big" data-testid="plugin-add-own-guide" @click="emit('own', 'guide')">
          <span class="paf-big-ico" style="--src: url(/icons/wb/doc.svg)" aria-hidden="true"></span>
          <span><b>{{ pt('plugins.own.guide') }}</b><span>{{ pt('plugins.own.guideLine') }}</span></span>
          <span class="paf-go" aria-hidden="true">›</span>
        </button>
        <p class="paf-hint">{{ pt('plugins.own.note') }}</p>
      </div>
    </template>

    <!-- 安装确认 -->
    <div v-else-if="preview && policy" class="paf-confirm" data-testid="plugin-add-confirm" :data-source="preview.source">
      <div class="paf-src" :data-source="preview.source">
        <span class="paf-src-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span>
        <span><b>{{ pt(preview.source === 'official' ? 'plugins.confirm.official' : 'plugins.confirm.third', { v: preview.version, who: preview.publisher }) }}</b>
          <span>{{ pt(preview.source === 'official' ? 'plugins.confirm.officialLine' : 'plugins.confirm.thirdLine') }}</span></span>
      </div>

      <section>
        <p class="wb-sec">{{ pt('plugins.confirm.where') }}</p>
        <PluginRunPicker v-model:kind="runKind" v-model:machine="machine" :options="preview.runOptions" :machines="machines" />
      </section>

      <section>
        <p class="wb-sec">{{ pt('plugins.sec.abilities') }}<small class="paf-cnt">{{ pt('plugins.abilities.count', { n: preview.tools.length }) }}</small></p>
        <OpsTierPicker v-model="policy" :tools="preview.tools" />
      </section>

      <section>
        <p class="wb-sec">{{ pt('plugins.confirm.needs') }}</p>
        <div class="wb-card paf-rows">
          <div v-if="preview.credential" class="wb-row paf-row"><span class="k">{{ pt('plugins.row.credential') }}</span><span class="v">{{ lt(preview.credential) }}<small>{{ pt('plugins.confirm.credentialLine') }}</small></span></div>
          <div class="wb-row paf-row"><span class="k">{{ pt('plugins.row.hosts') }}</span><span class="v paf-hosts"><code v-for="h in preview.hosts" :key="h">{{ h }}</code></span></div>
        </div>
      </section>
    </div>
  </div>

  <PluginFoot v-if="step === 'confirm' || tab === 'url'">
    <span v-if="failed" class="pf-msg bad" role="alert">{{ failed }}</span>
    <button v-if="step === 'confirm'" type="button" class="primary" :disabled="busy || (runKind === 'machine' && !machine)" data-testid="plugin-install" @click="install">{{ pt('plugins.add.install') }}</button>
    <button v-else type="button" class="primary" :disabled="busy || !url.trim()" data-testid="plugin-read" @click="readUrl">{{ pt('plugins.add.url.read') }}</button>
  </PluginFoot>
</template>

<style scoped>
.paf { padding: 12px 18px 20px; }
.paf-tabs { margin-bottom: 14px; }
.paf-pane { display: flex; flex-direction: column; gap: 12px; }
.paf-bar { display: flex; align-items: center; gap: 10px 12px; flex-wrap: wrap; }
.paf-search { flex: 1 1 220px; display: flex; align-items: center; gap: 8px; height: 32px; padding: 0 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink-faint); box-sizing: border-box; }
.paf-search:focus-within { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.paf-search input { flex: 1; min-width: 0; border: 0; outline: 0; background: none; font: inherit; font-size: 13px; color: var(--ink); }
/* 筛选胶囊：与设置 · 守则的场景筛选同一种（.sr-chip） */
.paf-chips { display: flex; flex-wrap: wrap; gap: 6px; }
.paf-chip { padding: 3px 10px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; white-space: nowrap; cursor: pointer; font-variant-numeric: tabular-nums; }
.paf-chip:hover { border-color: var(--azure-soft); }
.paf-chip[aria-pressed='true'] { border-color: var(--azure); background: var(--azure-wash); color: var(--azure-ink); }
.paf-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(210px, 1fr)); gap: 10px; }
.paf-cat { display: flex; flex-direction: column; gap: 6px; text-align: left; padding: 12px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); font: inherit; color: var(--ink); cursor: pointer; transition: border-color .15s ease, background-color .15s ease; }
.paf-cat:hover:not(:disabled) { border-color: var(--azure-soft); background: var(--azure-wash); }
.paf-cat:disabled { cursor: default; }
.paf-cat:disabled b, .paf-cat:disabled .paf-cat-d { color: var(--ink-2); }
.paf-cat-h { display: flex; align-items: center; gap: 8px; min-width: 0; }
.paf-cat-h b { flex: 1; min-width: 0; font-size: 13.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.paf-ico, .paf-big-ico, .paf-src-ico { display: inline-block; flex: none; width: 16px; height: 16px; background: var(--azure); -webkit-mask: var(--src) center/contain no-repeat; mask: var(--src) center/contain no-repeat; }
.paf-cat-d { font-size: 12.5px; color: var(--ink-2); line-height: 1.5; }
.paf-cat small { font-size: 11.5px; color: var(--ink-faint); }
.paf-none { grid-column: 1 / -1; margin: 24px 0; text-align: center; color: var(--ink-faint); font-size: 13px; }
.paf-field { display: grid; gap: 6px; max-width: 560px; }
.paf-label { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.paf-input { width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.paf-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.paf-input.bad { border-color: var(--vermilion); }
/* 说明位预留一行高度：报错替换说明文字，出现前后下方内容不动。 */
.paf-hint { margin: 0; min-height: 1.6em; font-size: 12px; color: var(--ink-faint); line-height: 1.6; text-wrap: pretty; line-break: strict; }
.paf-hint.bad { color: var(--verm-ink); }
.paf-big { display: grid; grid-template-columns: 36px 1fr auto; gap: 12px; align-items: center; width: 100%; max-width: 640px; padding: 14px 16px; text-align: left; border: 1px solid var(--line); border-radius: 10px; background: var(--paper); font: inherit; color: var(--ink); cursor: pointer; transition: border-color .15s ease, background-color .15s ease; }
.paf-big:hover { border-color: var(--azure-soft); background: var(--azure-wash); }
.paf-big b { display: block; font-size: 13.5px; font-weight: 600; margin-bottom: 2px; }
.paf-big span span { font-size: 12.5px; color: var(--ink-2); }
.paf-big-ico { width: 24px; height: 24px; justify-self: center; }
.paf-go { color: var(--ink-faint); font-size: 18px; }
.paf-confirm section .wb-sec { margin-top: 20px; }
.paf-cnt { margin-left: 8px; font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.paf-src { display: grid; grid-template-columns: 22px 1fr; gap: 10px; align-items: start; padding: 10px 14px; border-radius: 10px; border: 1px solid var(--line); background: var(--teal-wash); }
.paf-src[data-source='third_party'] { background: var(--gold-wash); border-color: var(--gold-line); }
.paf-src .paf-src-ico { margin-top: 2px; width: 18px; height: 18px; background: var(--teal-ink); }
.paf-src[data-source='third_party'] .paf-src-ico { background: var(--gold-ink); }
.paf-src b { display: block; font-size: 13px; }
.paf-src span span { font-size: 12.5px; color: var(--ink-2); line-height: 1.55; }
.paf-rows { background: var(--paper); }
.paf-row { grid-template-columns: 96px minmax(0, 1fr); padding-top: 10px; padding-bottom: 10px; }
.paf-row:hover { background: transparent; }
.paf-row .k { color: var(--ink-2); font-size: 12.5px; }
.paf-row .v { display: flex; flex-direction: column; gap: 2px; min-width: 0; font-size: 13px; }
.paf-row .v small { color: var(--ink-faint); font-size: 12px; }
.paf-hosts { flex-direction: row !important; flex-wrap: wrap; gap: 6px !important; }
.paf-hosts code { padding: 1px 8px; border-radius: 6px; background: var(--paper-3); font-size: 12px; }
</style>
