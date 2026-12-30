<script setup lang="ts">
// 云电脑：一张列表，点一行开右侧抽屉。首屏只读一次列表，点开哪台才读哪台；开机、新建交给云鸢的弹框。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { KButton, KDialog, KEmpty, KFailed, KMain, KMainHead, KTable, KTag, KToast, toast, type HostTarget, type KiteApp } from '../../../packages/kite-app-ui/src'
import { agentName, codeOf, errorKey, lookOf, type Computer, type Op } from './computers'
import { setLocale, t, when } from './i18n'

const props = defineProps<{ app: KiteApp }>()
const PAGE = 100
const TOOLS = { stop: 'kite_stop_container', restart: 'kite_restart_container', restore: 'kite_restore_container', remove: 'kite_remove_container' } as const

const rows = ref<Computer[] | null>(null)
const block = ref<'' | 'noService' | 'denied' | 'failed'>('')
const shown = ref(PAGE)
const openId = ref('')
const loadingId = ref('')
const busy = ref(new Set<string>())
const menu = ref<{ id: string; top: number; right: number } | null>(null)
const renaming = ref<{ id: string; name: string } | null>(null)
const drawer = ref<HTMLElement>()
let opener: Element | null = null
const narrow = ref(window.innerWidth < 640)
const byId = (id?: string) => rows.value?.find((c) => c.containerId === id)
const open = computed(() => byId(openId.value))
const menuRow = computed(() => byId(menu.value?.id))
const visible = computed(() => rows.value?.slice(0, shown.value) ?? [])
const columns = computed(() => [
  { key: 'name', label: t('col.name') },
  ...(narrow.value ? [] : [{ key: 'agent', label: t('col.agent'), nowrap: true, width: '20%' }]),
  { key: 'state', label: t('col.state'), nowrap: true, width: '112px' },
  ...(narrow.value ? [] : [{ key: 'savedAt', label: t('col.saved'), nowrap: true, width: '20%' }]),
  { key: 'more', label: '', align: 'right' as const, width: '52px' },
])
const facts = computed(() => {
  const c = open.value
  if (!c) return []
  const channel = c.channel === 'platform' ? t('channel.platform') : c.channel === 'byok' ? t('channel.byok') : ''
  return [
    { label: t('col.agent'), value: agentName(c.agent) },
    { label: t('channel'), value: channel },
    { label: t('col.saved'), value: c.savedAt ? when(c.savedAt) : '' },
    { label: t('disk'), value: c.disk ? `${Number(c.disk.usedGB.toFixed(1))} / ${c.disk.limitGB} GB` : '' },
    { label: t('idle'), value: c.idleDeadline ? when(c.idleDeadline) : '' },
    { label: t('archive'), value: c.archiveDeadline ? when(c.archiveDeadline) : '' },
  ].filter((f) => f.value)
})

const mine = (c: Computer) => c.state !== 'released' && (c.purpose ?? 'interactive') === 'interactive'
const sayFailed = (error: unknown, op?: Op) => toast(t(errorKey(codeOf(error), op)), { tone: 'bad' })
let listSeq = 0
const itemSeq = new Map<string, number>()

async function loadList() {
  const seq = ++listSeq
  try {
    const reply = await props.app.callJSON<{ containers?: Computer[] }>('kite_list_containers', {})
    if (seq !== listSeq) return
    rows.value = (reply?.containers ?? []).filter(mine)
    block.value = ''
  } catch (error) {
    if (seq !== listSeq) return
    const code = codeOf(error)
    if (code === 'mcp_tool_unknown') block.value = 'noService'
    else if (code === 'app_permission_required') block.value = 'denied'
    else if (rows.value) toast(t('failed'), { tone: 'bad' })
    else block.value = 'failed'
  }
}
/** 只重读一台；读回来已经没有了就从列表里拿掉。 */
async function loadOne(id: string, quiet = false) {
  const seq = (itemSeq.get(id) ?? 0) + 1
  itemSeq.set(id, seq)
  try {
    const reply = await props.app.callJSON<Computer & { container?: Computer }>('kite_get_container', { containerId: id })
    if (seq !== itemSeq.get(id) || !rows.value) return
    const next = reply.container ?? reply
    if (!mine(next)) rows.value = rows.value.filter((c) => c.containerId !== id)
    else if (byId(id)) rows.value = rows.value.map((c) => (c.containerId === id ? next : c))
    else rows.value = [...rows.value, next]
  } catch (error) {
    if (seq !== itemSeq.get(id)) return
    if (['not_found', 'container_not_found'].includes(codeOf(error))) rows.value = rows.value?.filter((c) => c.containerId !== id) ?? null
    else if (!quiet) toast(t('failed'), { tone: 'bad' })
  }
}
function changed(ids: string[]) {
  if (!ids.length || !rows.value) void loadList()
  else for (const id of ids) void loadOne(id, true)
}

async function show(c: Computer) {
  if (!drawer.value) opener = document.activeElement
  openId.value = c.containerId
  loadingId.value = c.containerId
  void nextTick(() => drawer.value?.focus())
  await loadOne(c.containerId)
  if (loadingId.value === c.containerId) loadingId.value = ''
}
function closeDrawer() {
  openId.value = ''
  if (opener instanceof HTMLElement) opener.focus()
}
function openMenu(event: MouseEvent, id: string) {
  const at = (event.currentTarget as HTMLElement).getBoundingClientRect()
  // 靠近底部时往上收，菜单最多四项。
  menu.value = { id, top: Math.max(8, Math.min(at.bottom + 4, window.innerHeight - 160)), right: Math.max(8, window.innerWidth - at.right) }
  void nextTick(() => document.querySelector<HTMLElement>('.cc-menu button')?.focus())
}
async function host(target: HostTarget, params: Record<string, unknown> = {}) {
  try {
    return (await props.app.hostOpen(target, params)).changed
  } catch (error) {
    sayFailed(error)
    return false
  }
}
async function openThenReload(target: HostTarget) {
  if (await host(target)) await loadList()
}

async function act(op: Op, id: string) {
  menu.value = null
  if (busy.value.has(id)) return
  if (op === 'rename') { renaming.value = { id, name: byId(id)?.name ?? '' }; return }
  busy.value = new Set(busy.value).add(id)
  try {
    if (op === 'refresh') await loadOne(id)
    else if (op === 'start') { if (await host('container.start', { id })) await loadOne(id) }
    else if (op === 'export') await props.app.openLink((await props.app.callJSON<{ url: string }>('kite_export_container', { containerId: id })).url)
    else {
      await props.app.callTool(TOOLS[op], { containerId: id }).then((r) => { if (r?.isError) throw r.structuredContent })
      // 删没删掉以列表为准。
      await (op === 'remove' ? loadList() : loadOne(id))
    }
  } catch (error) {
    const code = codeOf(error)
    if (code === 'decision_deferred') toast(t('deferred'))
    else if (code !== 'ops_call_rejected') sayFailed(error, op)
    if (code === 'app_call_unknown') await loadList()
  } finally {
    const left = new Set(busy.value)
    left.delete(id)
    busy.value = left
  }
}
async function rename() {
  const form = renaming.value
  const name = form?.name.trim()
  if (!form || !name || busy.value.has(form.id)) return
  busy.value = new Set(busy.value).add(form.id)
  try {
    await props.app.callJSON('kite_rename_container', { containerId: form.id, name })
    renaming.value = null
    await loadOne(form.id)
  } catch (error) {
    sayFailed(error)
  } finally {
    const left = new Set(busy.value)
    left.delete(form.id)
    busy.value = left
  }
}

const onResize = () => { narrow.value = window.innerWidth < 640; menu.value = null }
setLocale(props.app.locale)
void props.app.ready.then(() => setLocale(props.app.locale))
onBeforeUnmount(props.app.onHostContext((ctx) => setLocale(ctx.locale)))
onBeforeUnmount(props.app.onChange('container', changed))
onMounted(() => { window.addEventListener('resize', onResize); void loadList() })
onBeforeUnmount(() => window.removeEventListener('resize', onResize))
</script>

<template>
  <div class="cc-root" data-testid="cloud-computers">
    <KMain>
      <KMainHead :title="t('title')">
        <template #actions>
          <div class="cc-head-act"><KButton v-if="rows?.length && !block" variant="primary" data-testid="cc-new" @click="openThenReload('container.new')">{{ t('new') }}</KButton></div>
        </template>
      </KMainHead>
      <KEmpty v-if="block === 'noService'" :title="t('noService')" data-testid="cc-no-service">
        <template #actions><KButton data-testid="cc-devices" @click="host('device')">{{ t('toDevices') }}</KButton></template>
      </KEmpty>
      <KEmpty v-else-if="block === 'denied'" :title="t('denied')" data-testid="cc-denied">
        <template #actions><KButton @click="openThenReload('app.permissions')">{{ t('allow') }}</KButton></template>
      </KEmpty>
      <KFailed v-else-if="block === 'failed'" :message="t('failed')" :retry-label="t('retry')" @retry="loadList" />
      <KEmpty v-else-if="rows && !rows.length" :title="t('empty')" data-testid="cc-empty">
        <template #actions><KButton variant="primary" data-testid="cc-new" @click="openThenReload('container.new')">{{ t('new') }}</KButton></template>
      </KEmpty>
      <div v-else-if="rows" class="cc-body">
        <KTable :columns="columns" :rows="visible" row-key="containerId" clickable @row-click="show">
          <template #cell-name="{ row }"><span class="cc-name" :title="row.name">{{ row.name }}</span></template>
          <template #cell-agent="{ row }">{{ agentName(row.agent) }}</template>
          <template #cell-state="{ row }"><KTag :tone="lookOf(row.state).tone">{{ t(lookOf(row.state).label) }}</KTag></template>
          <template #cell-savedAt="{ row }">{{ row.savedAt ? when(row.savedAt) : '' }}</template>
          <template #cell-more="{ row }">
            <button type="button" class="cc-more" :aria-label="t('more')" aria-haspopup="menu" :disabled="busy.has(row.containerId)" data-testid="cc-more" @click.stop="openMenu($event, row.containerId)">⋯</button>
          </template>
          <template v-if="rows.length > shown" #foot><button type="button" class="k-link" data-testid="cc-show-more" @click="shown += PAGE">{{ t('showMore') }}</button></template>
        </KTable>
      </div>
    </KMain>

    <aside v-if="open" ref="drawer" class="cc-drawer" role="dialog" :aria-label="open.name" tabindex="-1" data-testid="cc-drawer" @keydown.esc="closeDrawer">
      <header>
        <h3>{{ open.name }}</h3>
        <KTag :tone="lookOf(open.state).tone">{{ t(lookOf(open.state).label) }}</KTag>
        <KButton size="sm" data-testid="cc-close" @click="closeDrawer">{{ t('close') }}</KButton>
      </header>
      <dl :aria-busy="loadingId === open.containerId" data-testid="cc-facts">
        <div v-for="f in facts" :key="f.label"><dt>{{ f.label }}</dt><dd>{{ f.value }}</dd></div>
      </dl>
      <footer>
        <KButton v-for="op in lookOf(open.state).ops" :key="op" :variant="op === 'remove' ? 'danger' : 'default'" :disabled="busy.has(open.containerId)" :data-testid="`cc-do-${op}`" @click="act(op, open.containerId)">{{ t(`do.${op}`) }}</KButton>
      </footer>
    </aside>

    <div v-if="menu && menuRow" class="cc-menu-back" @mousedown.self="menu = null" @wheel="menu = null" @keydown.esc="menu = null">
      <div class="cc-menu" role="menu" :style="{ top: `${menu.top}px`, right: `${menu.right}px` }" data-testid="cc-menu">
        <button v-for="op in lookOf(menuRow.state).ops" :key="op" type="button" role="menuitem" :class="{ 'is-bad': op === 'remove' }" :data-testid="`cc-menu-${op}`" @click="act(op, menuRow.containerId)">{{ t(`do.${op}`) }}</button>
      </div>
    </div>

    <KDialog :open="!!renaming" :title="t('do.rename')" :close-label="t('close')" @close="renaming = null">
      <input v-if="renaming" v-model="renaming.name" class="cc-input" maxlength="40" :aria-label="t('col.name')" data-testid="cc-rename-input" @keydown.enter="!$event.isComposing && rename()" />
      <template #footer>
        <KButton @click="renaming = null">{{ t('cancel') }}</KButton>
        <KButton variant="primary" :disabled="!renaming?.name.trim() || busy.has(renaming.id)" data-testid="cc-rename-save" @click="rename">{{ t('save') }}</KButton>
      </template>
    </KDialog>
    <KToast />
  </div>
</template>

<style scoped>
.cc-root { display: grid; height: 100vh; height: 100dvh; padding: 12px clamp(12px, 2vw, 24px) 14px; overflow: hidden; background: var(--k-bg); }
.cc-head-act { min-height: 32px; }
.cc-body { display: flex; flex: 1 1 auto; min-height: 0; padding: 12px; }
.cc-name { display: block; max-width: min(42vw, 420px); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.cc-more { width: 28px; height: 28px; border: 0; border-radius: 7px; background: none; color: var(--k-text-2); cursor: pointer; }
.cc-more:hover:not(:disabled) { background: var(--k-surface-2); }
.cc-more:disabled { opacity: .4; cursor: default; }
.cc-drawer { position: fixed; top: 0; right: 0; bottom: 0; z-index: 2; display: flex; flex-direction: column; width: min(380px, 100vw); border-left: var(--k-bw) solid var(--k-line); background: var(--k-surface); box-shadow: var(--k-shadow-lg); outline: none; }
@media (max-width: 639px) { .cc-drawer { width: 100%; border-left: 0; } }
.cc-drawer header { display: flex; align-items: center; gap: 10px; padding: 14px 16px; border-bottom: var(--k-bw) solid var(--k-line-2); }
.cc-drawer h3 { flex: 1; min-width: 0; margin: 0; overflow: hidden; font-size: 15px; font-weight: 600; text-overflow: ellipsis; white-space: nowrap; }
.cc-drawer dl { flex: 1 1 auto; min-height: 0; margin: 0; padding: 8px 16px; overflow-y: auto; font-size: 13px; }
.cc-drawer dl > div { display: flex; align-items: center; justify-content: space-between; gap: 12px; height: 40px; border-bottom: var(--k-bw) solid var(--k-line-2); }
.cc-drawer dt { color: var(--k-text-3); }
.cc-drawer dd { margin: 0; text-align: right; }
.cc-drawer footer { display: flex; flex-wrap: wrap; gap: 8px; padding: 12px 16px; border-top: var(--k-bw) solid var(--k-line-2); }
.cc-menu-back { position: fixed; inset: 0; z-index: 3; }
.cc-menu { position: absolute; display: grid; min-width: 128px; padding: 5px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); }
.cc-menu button { min-height: 34px; padding: 0 12px; border: 0; border-radius: 7px; background: none; font-size: 13px; text-align: left; cursor: pointer; }
.cc-menu button:hover, .cc-menu button:focus-visible { background: var(--k-surface-2); }
.cc-menu .is-bad { color: var(--k-bad); }
.cc-input { width: 100%; min-height: 36px; padding: 6px 10px; border: var(--k-bw) solid var(--k-line); border-radius: 8px; background: var(--k-bg); color: var(--k-text); font: inherit; }
</style>
