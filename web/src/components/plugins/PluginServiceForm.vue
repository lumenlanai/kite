<script setup lang="ts">
// 「接入我自己的服务」/「编辑」：设置 · 插件页签右栏里的表单视图，不另开弹框。
// 接入分两步：先填好点「检查」（读到它能做的事与登录方式），再在同一页过目「它能做什么」后「保存」；改了地址或登录方式要重新检查。
// 编辑：服务地址与登录方式接入后不能改（只读并写明），可改名称、从哪里访问、换令牌、逐项能力的可用情况。
// 内部的名称前缀由这里按地址生成，不让人填；也不显示任何内部工具名（能做的事逐项列出，选「可用 / 需单独授权 / 禁用」）。
// 错误贴在对应字段下面预留好的说明位里，出现前后布局不变；保存成功由页签外壳发浮层。
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { pluginsApi, type PluginMachine, type PluginServiceInput, type PluginServiceTool, type PluginTeam, type PluginView } from '../../api/plugins'
import type { MCPToolAccess } from '../../api/mcpServices'
import KSelect, { type KOption } from '../ui/KSelect.vue'
import PluginFoot from './PluginFoot.vue'
import PluginPaneHead from './PluginPaneHead.vue'
import { authText, countText, pname, pt } from './pluginText'

const props = defineProps<{ plugin?: PluginView; focus?: 'egress' }>()
const emit = defineEmits<{ back: []; saved: [id: string, name: string] }>()

const edit = computed(() => !!props.plugin)
type Auth = PluginServiceInput['authKind']
const AUTHS: Auth[] = ['auto', 'none', 'token', 'oauth']
const form = reactive({ displayName: '', endpoint: '', authKind: 'auto' as Auth, token: '', via: 'cloud' as 'cloud' | 'machine', machine: '', audience: 'user' as 'user' | 'team', team: '' })
const err = reactive({ displayName: '', endpoint: '', token: '', check: '' })
const machines = ref<PluginMachine[]>([])
const teams = ref<PluginTeam[]>([])
const busy = ref(false)
const checked = ref<{ authKind: 'none' | 'token' | 'oauth' } | null>(null)
/** 逐项能力：接入时取自「检查」，编辑时取自这个服务现在的设置。 */
const tools = ref<PluginServiceTool[]>([])
const egressEl = ref<HTMLElement | null>(null)
const nameEl = ref<HTMLInputElement | null>(null)

onMounted(async () => {
  const p = props.plugin
  ;[machines.value, teams.value, tools.value] = await Promise.all([pluginsApi.machines().catch(() => []), pluginsApi.teams().catch(() => []), p ? pluginsApi.serviceTools(p).catch(() => []) : Promise.resolve([])])
  if (p) {
    form.displayName = pname(p)
    form.endpoint = p.custom?.endpointHost ?? ''
    form.authKind = p.custom?.authKind ?? 'none'
    form.via = p.runOn.kind === 'machine' ? 'machine' : 'cloud'
    form.machine = p.runOn.machineId ?? ''
    form.audience = p.custom?.audience.scope ?? 'user'
    form.team = p.custom?.audience.name ?? ''
  } else {
    form.machine = machines.value.find((m) => m.online)?.id ?? ''
    form.team = teams.value[0]?.id ?? ''
  }
  await nextTick()
  if (props.focus === 'egress') egressEl.value?.scrollIntoView({ block: 'center' })
  else if (!edit.value) nameEl.value?.focus()
})

const machineOptions = computed<KOption[]>(() => machines.value.map((m) => ({ value: m.id, label: m.name, sub: m.online ? undefined : pt('plugins.run.offline'), disabled: !m.online })))
const teamOptions = computed<KOption[]>(() => teams.value.map((x) => ({ value: x.id, label: x.name })))
const needToken = computed(() => (checked.value?.authKind ?? form.authKind) === 'token')
/** 个人的服务只有「可用 / 禁用」；给团队用的再多一档「需单独授权」。 */
const accessChoices = computed<MCPToolAccess[]>(() => (form.audience === 'team' ? ['open', 'grant', 'blocked'] : ['open', 'blocked']))

function resetCheck() { checked.value = null; tools.value = []; err.check = '' }
function validate(): boolean {
  err.displayName = form.displayName.trim() ? '' : pt('plugins.form.err.name')
  err.endpoint = edit.value || /^https?:\/\/\S+$/.test(form.endpoint.trim()) ? '' : pt('plugins.form.err.endpoint')
  return !err.displayName && !err.endpoint
}
function input(): PluginServiceInput {
  return {
    displayName: form.displayName.trim(), endpoint: form.endpoint.trim(), authKind: checked.value?.authKind ?? form.authKind, token: form.token.trim() || undefined,
    egressMachineId: form.via === 'machine' ? form.machine : '', audience: form.audience, scopeId: form.audience === 'team' ? form.team : undefined,
    ...(tools.value.length ? { tools: tools.value.map(({ name, access, readOnly, risk }) => ({ name, access, readOnly, ...(risk ? { risk } : {}) })) } : {}),
  }
}
async function check() {
  if (!validate() || busy.value) return
  busy.value = true
  err.check = ''
  try {
    const r = await pluginsApi.checkService(input())
    checked.value = { authKind: r.authKind }
    tools.value = r.tools.map((x) => ({ ...x, label: x.name }))
  } catch {
    err.check = pt('plugins.form.err.unreachable')
  } finally {
    busy.value = false
  }
}
async function save() {
  if (!validate() || busy.value) return
  busy.value = true
  try {
    const p = await pluginsApi.saveService(input(), props.plugin)
    emit('saved', p.installId, pname(p))
  } catch {
    err.check = pt('plugins.toast.failed')
  } finally {
    busy.value = false
  }
}
const title = computed(() => (edit.value ? pt('plugins.form.editTitle', { name: pname(props.plugin!) }) : pt('plugins.own.service')))
</script>

<template>
  <PluginPaneHead :title="title" back @back="emit('back')" />

  <form class="psf" data-testid="plugin-service-form" :data-mode="edit ? 'edit' : 'add'" @submit.prevent="edit || checked ? save() : check()">
    <label class="psf-f">
      <span class="psf-l">{{ pt('plugins.form.name') }}</span>
      <input ref="nameEl" v-model="form.displayName" class="psf-in" type="text" maxlength="40" :placeholder="pt('plugins.form.namePh')" :aria-invalid="!!err.displayName" data-testid="plugin-field-name" @input="err.displayName = ''" />
      <span class="psf-h" :class="{ bad: err.displayName }">{{ err.displayName || pt('plugins.form.nameHint') }}</span>
    </label>

    <label class="psf-f">
      <span class="psf-l">{{ pt('plugins.row.endpoint') }}</span>
      <input v-model="form.endpoint" class="psf-in" type="url" placeholder="https://" :readonly="edit" :aria-invalid="!!err.endpoint" data-testid="plugin-field-endpoint" @input="err.endpoint = ''; resetCheck()" />
      <span class="psf-h" :class="{ bad: err.endpoint }">{{ err.endpoint || pt(edit ? 'plugins.form.fixedHint' : 'plugins.form.endpointHint') }}</span>
    </label>

    <div class="psf-f">
      <span class="psf-l">{{ pt('plugins.row.auth') }}</span>
      <p v-if="edit" class="psf-ro">{{ authText(form.authKind === 'auto' ? 'none' : form.authKind) }}</p>
      <div v-else class="psf-seg" role="radiogroup" :aria-label="pt('plugins.row.auth')">
        <button v-for="a in AUTHS" :key="a" type="button" role="radio" class="psf-seg-b" :aria-checked="form.authKind === a" :data-testid="`plugin-auth-${a}`" @click="form.authKind = a; resetCheck()">{{ pt(`plugins.form.auth.${a}`) }}</button>
      </div>
      <span class="psf-h">{{ checked && form.authKind === 'auto' ? pt('plugins.form.authFound', { how: authText(checked.authKind) }) : pt(`plugins.form.authHint.${form.authKind}`) }}</span>
    </div>

    <label v-if="needToken" class="psf-f">
      <span class="psf-l">{{ pt(edit ? 'plugins.form.tokenNew' : 'plugins.form.token') }}</span>
      <input v-model="form.token" class="psf-in" type="password" autocomplete="off" :placeholder="edit ? pt('plugins.form.tokenKeep') : ''" data-testid="plugin-field-token" @input="err.token = ''" />
      <span class="psf-h" :class="{ bad: err.token }">{{ err.token || pt('plugins.form.tokenHint') }}</span>
    </label>

    <div ref="egressEl" class="psf-f" :class="{ focus: focus === 'egress' }">
      <span class="psf-l">{{ pt('plugins.row.egress') }}</span>
      <div class="psf-seg" role="radiogroup" :aria-label="pt('plugins.row.egress')">
        <button type="button" role="radio" class="psf-seg-b" :aria-checked="form.via === 'cloud'" data-testid="plugin-egress-cloud" @click="form.via = 'cloud'">{{ pt('plugins.egress.cloud') }}</button>
        <button type="button" role="radio" class="psf-seg-b" :aria-checked="form.via === 'machine'" data-testid="plugin-egress-machine" @click="form.via = 'machine'">{{ pt('plugins.form.viaMachine') }}</button>
      </div>
      <div v-if="form.via === 'machine'" class="psf-sub"><KSelect v-model="form.machine" :options="machineOptions" :label="pt('plugins.confirm.machine')" testid="plugin-egress-pick" /></div>
      <span class="psf-h">{{ pt('plugins.row.egressHint') }}</span>
    </div>

    <div class="psf-f">
      <span class="psf-l">{{ pt('plugins.row.audience') }}</span>
      <p v-if="edit" class="psf-ro">{{ form.audience === 'team' ? pt('plugins.audience.team', { name: form.team }) : pt('plugins.audience.me') }}</p>
      <div v-else class="psf-seg" role="radiogroup" :aria-label="pt('plugins.row.audience')">
        <button type="button" role="radio" class="psf-seg-b" :aria-checked="form.audience === 'user'" @click="form.audience = 'user'">{{ pt('plugins.audience.me') }}</button>
        <button v-if="teams.length" type="button" role="radio" class="psf-seg-b" :aria-checked="form.audience === 'team'" @click="form.audience = 'team'">{{ pt('plugins.form.forTeam') }}</button>
      </div>
      <div v-if="!edit && form.audience === 'team'" class="psf-sub"><KSelect v-model="form.team" :options="teamOptions" :label="pt('plugins.form.pickTeam')" testid="plugin-team-pick" /></div>
      <span class="psf-h">{{ pt(edit ? 'plugins.form.audienceFixed' : form.audience === 'team' ? 'plugins.form.teamHint' : 'plugins.form.meHint') }}</span>
    </div>

    <section v-if="tools.length && (edit || checked)" class="psf-found" data-testid="plugin-service-found">
      <p class="wb-sec">{{ pt('plugins.sec.abilities') }}<small class="psf-cnt">{{ countText('plugins.abilities.count', tools.length) }}</small></p>
      <ul class="wb-card psf-tools" data-testid="plugin-tool-access">
        <li v-for="x in tools" :key="x.name" class="psf-tool">
          <span class="psf-tn">{{ x.label }}</span>
          <div class="psf-seg" role="radiogroup" :aria-label="x.label">
            <button v-for="a in accessChoices" :key="a" type="button" role="radio" class="psf-seg-b" :aria-checked="x.access === a" :data-testid="`plugin-access-${x.name}-${a}`" @click="x.access = a">{{ pt(`mcp.dlg.access.${a}`) }}</button>
          </div>
        </li>
      </ul>
    </section>
    <button type="submit" hidden aria-hidden="true" tabindex="-1" class="psf-submit"></button>
  </form>

  <PluginFoot>
    <span v-if="err.check" class="pf-msg bad" role="alert" data-testid="plugin-check-error">{{ err.check }}</span>
    <span v-else-if="checked && !edit" class="pf-msg" data-testid="plugin-check-ok">{{ countText('plugins.form.checkedOk', tools.length) }}</span>
    <button v-if="edit || checked" type="button" class="primary" :disabled="busy" data-testid="plugin-save" @click="save">{{ pt('plugins.form.save') }}</button>
    <button v-else type="button" class="primary" :disabled="busy" data-testid="plugin-check" @click="check">{{ busy ? pt('plugins.form.checking') : pt('plugins.form.check') }}</button>
  </PluginFoot>
</template>

<style scoped>
.psf { display: grid; grid-template-columns: minmax(0, 1fr); align-items: start; gap: 4px 20px; padding: 14px 18px 20px; }
.psf-f { display: grid; gap: 6px; padding: 6px 0 0; }
/* 宽的地方两格并排，窄了一格一行；能力列表始终占整行。 */
@container (min-width: 620px) { .psf { grid-template-columns: repeat(2, minmax(0, 1fr)); } .psf-found { grid-column: 1 / -1; } }
.psf-f.focus { scroll-margin: 40px; }
.psf-l { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.psf-in { display: block; width: 100%; box-sizing: border-box; padding: 8px 12px; font: inherit; font-size: 13.5px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.psf-in:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.psf-in[readonly] { color: var(--ink-2); background: var(--paper-2); }
.psf-in[aria-invalid='true'] { border-color: var(--vermilion); }
.psf-ro { margin: 0; padding: 8px 12px; border: 1px solid var(--line-2); border-radius: 8px; background: var(--paper-2); color: var(--ink-2); font-size: 13.5px; }
/* 说明位固定占一行：报错替换说明，前后布局不变。 */
.psf-h { min-height: 1.6em; font-size: 12px; line-height: 1.6; color: var(--ink-faint); text-wrap: pretty; line-break: strict; }
.psf-h.bad { color: var(--verm-ink); }
/* 分段选择：与 OpsTierPicker 每档的「直接执行 / 先问 / 关闭」同一种外观。 */
.psf-seg { display: inline-flex; flex-wrap: wrap; justify-self: start; gap: 2px; padding: 2px; border: 1px solid var(--line); border-radius: 9px; background: var(--paper-2); }
.psf-seg-b { height: 28px; padding: 0 11px; border: 0; border-radius: 7px; background: none; color: var(--ink-2); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.psf-seg-b:hover { color: var(--ink); }
.psf-seg-b[aria-checked='true'] { background: var(--paper); color: var(--ink); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, .12); }
.psf-seg-b:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.psf-sub { max-width: 300px; }
.psf-found .wb-sec { margin-top: 14px; }
.psf-cnt { margin-left: 8px; font-weight: 400; color: var(--ink-faint); font-size: 12px; }
.psf-tools { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.psf-tool { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 44px; padding: 6px 12px; border-top: 1px solid var(--line-2); }
.psf-tool:first-child { border-top: 0; }
.psf-tn { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink); font-size: 13px; }
</style>
