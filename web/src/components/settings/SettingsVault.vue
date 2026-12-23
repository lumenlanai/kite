<script setup lang="ts">
// 设置 → 保险箱：你存下的密钥，加上插件和智能体拿到的授权。只列名称、用在哪、什么时候到期，没有任何地方能看到内容。
// 表头以上固定，只有表格体滚动；滚到底再取下一页。新增与更换走弹框，删除 / 断开先确认；结果走浮层，行高不随状态变。
import { nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import PhraseText from '../PhraseText.vue'
import VaultKeyDialog from './VaultKeyDialog.vue'
import VaultRemoveDialog from './VaultRemoveDialog.vue'
import { expiryText, kindText, usedText } from './vaultText'
import { vaultApi } from '../../api/vault'
import { fetchKeySupport } from '../../api/agentKey'
import type { VaultItem, VaultPage } from '../../wire/vault'
import { useAgentKeyStore } from '../../stores/agentKey'
import { useFleetStore } from '../../stores/fleet'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { VAULT_DEEP_KEYS } from '../../router/hostQuery'
import { toastError } from '../../composables/useToast'
import { t } from '../../i18n'
import { lt, opsList } from '../../util/opsFormat'

const emit = defineEmits<{ summary: [v: { total: number; need: number } | 'error']; changed: [] }>()
const router = useRouter()
const route = useRoute()
const ui = useSettingsUiStore()
const agentKey = useAgentKeyStore()
const fleet = useFleetStore()
const page = ref<VaultPage | null>(null)
const failed = ref(false)
const loadingMore = ref(false)
const keyDialog = ref<{ item?: VaultItem } | null>(null)
const removing = ref<VaultItem | null>(null)
let gone = false
onBeforeUnmount(() => { gone = true })
// 读列表的先后：晚到的旧结果直接丢弃。
let seq = 0

const report = (p: VaultPage) => emit('summary', { total: p.total, need: p.needCount })
async function load() {
  const mine = ++seq
  failed.value = false
  page.value = null
  try {
    const p = await vaultApi.list()
    if (mine !== seq || gone) return
    page.value = p
    report(p)
  } catch { if (mine === seq && !gone) { failed.value = true; emit('summary', 'error') } }
}
/** 改过一份之后在后台重读：列表照旧显示，已翻出来的几页都还在，其余各行的先后不变；读不到就先留着现在的。 */
async function refresh(renamed?: { from: string; to: string }) {
  const mine = ++seq
  const shown = page.value?.items ?? []
  try {
    let p = await vaultApi.list()
    while (p.next && p.items.length < shown.length) { const n = await vaultApi.list(p.next); p = { ...n, items: [...p.items, ...n.items] } }
    if (mine !== seq || gone) return
    const at = new Map(shown.map((x, i) => [x.id === renamed?.from ? renamed.to : x.id, i]))
    // 新来的（刚存的一份）排在最前，马上看得到。
    page.value = { ...p, items: [...p.items].sort((a, b) => (at.get(a.id) ?? -1) - (at.get(b.id) ?? -1)) }
    report(p)
    if (keyDialog.value?.item) { const now = p.items.find((x) => x.id === keyDialog.value?.item?.id); if (now) keyDialog.value = { item: now } }
  } catch { /* 现在显示的先留着 */ }
}
async function more() {
  const p = page.value
  if (!p?.next || loadingMore.value) return
  loadingMore.value = true
  const mine = seq
  try {
    const n = await vaultApi.list(p.next)
    const have = new Set(p.items.map((x) => x.id))
    if (mine === seq) page.value = { ...n, items: [...p.items, ...n.items.filter((x) => !have.has(x.id))] }
  } catch { /* 再滚一次会重取 */ } finally { loadingMore.value = false }
}
function onScroll(e: Event) {
  const el = e.target as HTMLElement
  if (el.scrollHeight - el.scrollTop - el.clientHeight < 160) void more()
}

// ── 从插件过来更换某一份：找到那一行（可能在后面几页），滚到它、标出来，并打开更换框；关掉框后仍停在那一行 ──
const marked = ref('')
const body = ref<HTMLElement | null>(null)
let unmark: ReturnType<typeof setTimeout> | undefined
onBeforeUnmount(() => clearTimeout(unmark))
async function locate() {
  const [id, plugin] = VAULT_DEEP_KEYS.map((k) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : ''))
  if (!id && !plugin) return
  const query = { ...route.query }
  for (const k of VAULT_DEEP_KEYS) delete query[k]
  void router.replace({ path: route.path, query, hash: route.hash })
  const has = (x: VaultItem) => (id ? x.id === id : (x.kind === 'secret' || x.kind === 'plugin_secret') && x.usedBy.some((u) => u.installId === plugin))
  let p = page.value
  if (!p) return // 列表没读到：页面自己会说
  const mine = seq
  try {
    while (!p.items.some(has) && p.next) { const n: VaultPage = await vaultApi.list(p.next); const have = new Set(p.items.map((x) => x.id)); p = { ...n, items: [...p.items, ...n.items.filter((x) => !have.has(x.id))] } }
  } catch { if (!gone) toastError(t('vault.failed')); return }
  if (gone || mine !== seq) return
  page.value = p
  const hit = p.items.find(has)
  if (!hit) { toastError(t('vault.err.gone')); return }
  clearTimeout(unmark)
  marked.value = hit.id
  await nextTick()
  body.value?.querySelector('[data-marked]')?.scrollIntoView({ block: 'nearest' })
  if (hit.actions.includes('replace')) act(hit, 'replace')
}
/** 标记留到更换框关掉之后再过一会儿，让人看得到是哪一行。 */
watch(keyDialog, (now) => { clearTimeout(unmark); if (!now && marked.value) unmark = setTimeout(() => { marked.value = '' }, 2400) })
onMounted(async () => { await load(); await locate() })
watch(() => VAULT_DEEP_KEYS.map((k) => route.query[k]).join(), async () => { if (page.value && VAULT_DEEP_KEYS.some((k) => k in route.query)) { await refresh(); await locate() } })

const openPlugin = (id: string, open = '') => { ui.switchTab('plugins'); void router.replace({ path: route.path, query: { ...route.query, plugin: id, ...(open ? { open } : {}) } }) }
async function replaceAgentKey(x: VaultItem) {
  // 是哪一家由后台上报的那一行说了算；一台电脑都没有时，框里的名字用条目自己的。
  const agent = fleet.machines.flatMap((m) => m.supportedAgents ?? []).find((a) => a.keySupport)?.name ?? lt(x.site)
  const now = await fetchKeySupport().catch(() => null)
  if (!gone) agentKey.openDialog(agent, 'replace', '', null, now?.agentKey?.account.keyVersion ?? null)
}
function act(x: VaultItem, a: VaultItem['actions'][number]) {
  if (a === 'reconnect') return openPlugin(x.usedBy[0]!.installId!, 'signin')
  // 智能体的密钥走它原来的填写框。
  if (a === 'replace' && x.kind === 'agent_key') return void replaceAgentKey(x)
  if (a === 'replace') keyDialog.value = { item: x }
  else removing.value = x
}
function after(renamed?: { from: string; to: string }) {
  if (renamed && marked.value === renamed.from) marked.value = renamed.to
  keyDialog.value = null
  removing.value = null
  void refresh(renamed)
  emit('changed')
}
</script>

<template>
  <div class="sv" data-testid="settings-vault">
    <div class="sv-top">
      <p class="sv-intro"><PhraseText :text="t('vault.intro')" /></p>
      <button v-if="page?.types.length" type="button" class="wb-btn primary" data-testid="vault-add" @click="keyDialog = {}">{{ t('vault.add') }}</button>
    </div>
    <div v-if="failed" class="sv-center" data-testid="vault-failed"><p>{{ t('vault.failed') }}</p><button type="button" class="wb-btn" @click="load()">{{ t('vault.retry') }}</button></div>
    <div v-else-if="!page" class="sv-skel" aria-busy="true"><span v-for="i in 4" :key="i"></span></div>
    <div v-else-if="!page.items.length" class="sv-center" data-testid="vault-empty">
      <span class="wb-ico sv-key" style="--src: url(/icons/wb/key.svg)" aria-hidden="true"></span>
      <b>{{ t('vault.empty.title') }}</b><p>{{ t(page.types.length ? 'vault.empty.text' : 'vault.empty.noType') }}</p>
    </div>
    <div v-else class="wb-card sv-table" role="table" :aria-label="t('vault.nav')">
      <div class="sv-row sv-head" role="row"><span role="columnheader">{{ t('vault.col.name') }}</span><span role="columnheader">{{ t('vault.col.used') }}</span><span role="columnheader">{{ t('vault.col.expires') }}</span><span></span></div>
      <div ref="body" class="sv-body" role="rowgroup" data-testid="vault-body" @scroll.passive="onScroll">
        <div v-for="x in page.items" :key="x.id" class="sv-row" role="row" data-testid="vault-row" :data-kind="x.kind" :data-status="x.status" :data-marked="x.id === marked || undefined">
          <span class="sv-n" role="cell"><b :title="x.name">{{ x.name }}</b><small>{{ kindText(x) }}</small></span>
          <span class="sv-u" role="cell" :title="opsList(x.usedBy.map((u) => u.name))">
            <button v-if="x.usedBy.length === 1 && x.usedBy[0]!.installId" type="button" @click="openPlugin(x.usedBy[0]!.installId!)">{{ x.kind === 'secret' ? usedText(x) : t('vault.used.only', { name: usedText(x) }) }}</button>
            <template v-else>{{ usedText(x) }}</template>
          </span>
          <span class="sv-e" role="cell" :data-tone="x.status">{{ expiryText(x) }}</span>
          <span class="sv-a" role="cell"><button v-for="a in x.actions" :key="a" type="button" :class="{ quiet: a !== 'replace' && a !== 'reconnect' }" :data-testid="`vault-${a}`" @click="act(x, a)">{{ t(`vault.act.${a}`) }}</button></span>
        </div>
        <p v-if="page.next" class="sv-more">{{ t('vault.more') }}</p>
      </div>
    </div>
    <VaultKeyDialog v-if="keyDialog" :item="keyDialog.item" :types="page?.types ?? []" @close="keyDialog = null" @stale="refresh()" @saved="after" />
    <VaultRemoveDialog v-if="removing" :item="removing" @close="removing = null" @removed="after()" />
  </div>
</template>

<style scoped>
.sv { display: flex; flex-direction: column; gap: 14px; box-sizing: border-box; height: 100%; min-height: 0; padding: 18px 22px 20px; container-type: inline-size; }
.sv-top { flex: none; display: flex; align-items: center; justify-content: space-between; gap: 16px; }
.sv-top .wb-btn { flex: none; white-space: nowrap; }
.sv-intro { margin: 0; font-size: 13px; line-height: 1.7; color: var(--ink-2); }
.sv-table { display: flex; flex-direction: column; min-height: 0; background: var(--paper); }
.sv-body { min-height: 0; overflow-y: auto; }
.sv-row { display: grid; grid-template-columns: minmax(0, 1.2fr) minmax(0, 1.2fr) minmax(0, .85fr) 124px; align-items: center; gap: 14px; height: 60px; padding: 0 16px; border-top: 1px solid var(--line-2); font-size: 13px; color: var(--ink); }
.sv-row[data-marked] { background: var(--azure-wash); box-shadow: inset 3px 0 0 var(--azure); }
.sv-head { flex: none; height: 36px; border-top: 0; background: var(--paper-3); font-size: 12px; color: var(--ink-2); }
.sv-n { min-width: 0; }
.sv-n b, .sv-n small { display: block; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sv-n b { font-weight: 600; }
.sv-n small { margin-top: 2px; font-size: 12px; color: var(--ink-2); }
.sv-u { min-width: 0; color: var(--ink-2); font-size: 12.5px; line-height: 1.5; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }
.sv-u button { padding: 0; border: 0; background: none; color: inherit; font: inherit; text-align: left; cursor: pointer; }
.sv-u button:hover { color: var(--azure-ink); text-decoration: underline; }
.sv-e { font-size: 12.5px; color: var(--ink-2); }
.sv-e[data-tone='expiring'] { color: var(--gold-ink); }
.sv-e[data-tone='expired'], .sv-e[data-tone='rejected'] { color: var(--verm-ink); }
.sv-a { display: flex; justify-content: flex-end; gap: 12px; }
.sv-a button { padding: 4px 0; border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; white-space: nowrap; cursor: pointer; }
.sv-a button.quiet { color: var(--ink-2); }
.sv-a button:hover { text-decoration: underline; }
.sv-more { margin: 0; padding: 12px; text-align: center; font-size: 12px; color: var(--ink-2); }
.sv-center { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 10px; text-align: center; color: var(--ink-2); font-size: 13px; }
.sv-center b { color: var(--ink); }
.sv-center p { margin: 0; max-width: 30em; line-height: 1.7; text-wrap: balance; }
.sv-key { width: 26px; height: 26px; color: var(--ink-faint); }
.sv-skel { display: grid; gap: 8px; }
.sv-skel span { height: 60px; border-radius: 10px; background: var(--paper-2); }
@container (max-width: 560px) {
  .sv-head { display: none; }
  .sv-top { align-items: flex-start; }
  /* 第二行的「用在」可以伸到操作按钮下面，只让出到期日的宽度；一行写不下就省略，行高不变。 */
  .sv-row { grid-template-columns: minmax(0, 1fr) auto max-content; grid-template-rows: auto auto; gap: 2px 12px; height: 84px; align-content: center; padding: 0 14px; }
  .sv-table > .sv-body > .sv-row:first-child { border-top: 0; }
  .sv-n { grid-area: 1 / 1; } .sv-a { grid-area: 1 / 2 / 2 / 4; } .sv-u { grid-area: 2 / 1 / 3 / 3; display: block; text-overflow: ellipsis; white-space: nowrap; } .sv-e { grid-area: 2 / 3; text-align: right; }
  .sv-u button { max-width: 100%; overflow: hidden; text-overflow: ellipsis; vertical-align: top; }
}
@media (max-width: 720px) { .sv { padding: 14px 16px 16px; } }
</style>
