<script setup lang="ts">
// 调试页：左边三组列表，右边选中那一条。首屏只读「等你看」「已打开」，「已结束」展开才读；打开、新开、复制都交给云鸢。
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { KButton, KEmpty, KFailed, KMain, KMainBody, KMainHead, KRail, KRailGroup, KRailHead, KRailItem, KShell, KTag, KToast, toast, type KiteApp } from '../../../packages/kite-app-ui/src'
import backIcon from '../icons/back.svg'
import chevronIcon from '../icons/chevron.svg'
import appIcon from '../icons/debug-pages.svg'
import { ago, clock, setLocale, t, type MessageKey } from './i18n'
import { codeOf, errorKey, outcomeKey, type Group, type Page, type PageList } from './pages'

const props = defineProps<{ app: KiteApp }>()
type Row = Page & { group: Group }
type Op = 'open' | 'renew' | 'copy' | 'close' | 'dismiss'
const OPS: Record<Group, Op[]> = { waiting: ['open', 'dismiss'], open: ['open', 'renew', 'copy', 'close'], ended: [] }
const PAGE = 20

const live = ref<PageList | null>(null)
const ended = ref<Page[] | null>(null)
const next = ref('')
const expanded = ref(false)
const block = ref<'' | 'denied' | 'failed' | 'unconfigured'>('')
const slow = ref(false)
const busy = ref<Record<string, Op>>({})
const selId = ref('')
const detail = ref(false)
const now = ref(Date.now())
const listEl = ref<HTMLElement>()

const rowsOf = (group: Group, list: Page[] | null | undefined): Row[] => (list ?? []).map((p) => ({ ...p, group }))
const waiting = computed(() => rowsOf('waiting', live.value?.waiting))
const open = computed(() => rowsOf('open', live.value?.open).filter((p) => Date.parse(p.expiresAt ?? '') > now.value))
const past = computed(() => (expanded.value ? rowsOf('ended', ended.value) : []))
const rows = computed(() => [...waiting.value, ...open.value, ...past.value])
const sel = computed(() => rows.value.find((p) => p.id === selId.value) ?? rows.value[0])
const empty = computed(() => !!live.value && !rows.value.length)
const focus = computed(() => sel.value?.reviewFocus?.items?.filter((x) => x.text.trim()) ?? [])

const zone = () => props.app.hostContext.timeZone
const machineOf = (p: Page) => (p.machine && p.machine !== p.machineId ? p.machine : t('computer'))
const titleOf = (p: Page) => p.title?.trim() || t('untitled', { port: p.port })
const leftOf = (p: Page) => t('left', { n: Math.max(1, Math.ceil((Date.parse(p.expiresAt ?? '') - now.value) / 60_000)) })
const stateOf = (p: Row) => t(p.group === 'ended' ? outcomeKey(p.outcome) : p.group)
const metaOf = (p: Row) => `${machineOf(p)} · ${p.group === 'waiting' ? p.port : p.group === 'open' ? leftOf(p) : stateOf(p)}`
const sourceOf = (p: Row) => [p.agent, machineOf(p), ago(p.handledAt ?? p.openedAt ?? p.requestedAt, now.value, zone()), p.group === 'open' ? leftOf(p) : ''].filter(Boolean).join(' · ')
const mask = (icon: string) => ({ '--src': `url("${icon}")` })

const list = (args: Record<string, unknown>) => props.app.callJSON<PageList>('kite_list_debug_pages', args)
function sayFailed(error: unknown) {
  const code = codeOf(error)
  if (code === 'app_permission_required') block.value = 'denied'
  else toast(t(errorKey(code)), { tone: 'bad' })
}

let want = ''
let reading: Promise<void> | undefined
let again = false
/** 读首屏；正在读时再叫，读完补一次，不并发。 */
function load(): Promise<void> {
  if (reading) { again = true; return reading }
  reading = (async () => {
    do {
      again = false
      await read()
    } while (again)
  })().finally(() => { reading = undefined })
  return reading
}
async function read() {
  try {
    live.value = await list({ groups: ['waiting', 'open'] })
    now.value = Date.now()
    block.value = ''
  } catch (error) {
    const code = codeOf(error)
    if (code === 'app_permission_required') block.value = 'denied'
    else if (code === 'tunnel.unconfigured') block.value = 'unconfigured'
    else if (live.value) toast(t('failed'), { tone: 'bad' })
    else block.value = 'failed'
    return
  }
  if (ended.value) await readEnded()
  if (want) void locate(want)
  want = ''
}

let endedSeq = 0
let turning = false
/** 读「已结束」：重读时一次取回已经显示的那么多条，列表不缩短。 */
async function readEnded(): Promise<boolean> {
  const seq = ++endedSeq
  try {
    const reply = await list({ groups: ['ended'], limit: Math.min(50, Math.max(PAGE, ended.value?.length ?? 0)) })
    if (seq !== endedSeq) return true
    ended.value = reply.ended ?? []
    next.value = reply.nextAfter ?? ''
    void nextTick(fill)
    return true
  } catch (error) {
    if (seq !== endedSeq) return false
    if (!ended.value) expanded.value = false
    if (codeOf(error) === 'app_permission_required') block.value = 'denied'
    else toast(t('failed'), { tone: 'bad' })
    return false
  }
}
async function moreEnded(): Promise<boolean> {
  if (turning || !next.value) return false
  turning = true
  const seq = endedSeq
  try {
    const reply = await list({ groups: ['ended'], limit: PAGE, after: next.value })
    if (seq !== endedSeq) return true
    const had = new Set(ended.value?.map((p) => p.id))
    ended.value = [...(ended.value ?? []), ...(reply.ended ?? []).filter((p) => !had.has(p.id))]
    next.value = reply.nextAfter ?? ''
    void nextTick(fill)
    return true
  } catch {
    toast(t('failed'), { tone: 'bad' })
    return false
  } finally {
    turning = false
  }
}
/** 滚到底，或一页还没填满列表区时，取下一页。 */
function fill() {
  const el = listEl.value?.querySelector('.k-rail-scroll')
  if (expanded.value && el?.clientHeight && el.scrollTop + el.clientHeight >= el.scrollHeight - 48) void moreEnded()
}
function toggleEnded() {
  expanded.value = !expanded.value
  if (expanded.value && !ended.value) void readEnded()
}

function pick(id: string) {
  selId.value = id
  detail.value = true
}
/** 选中地址里指明的那一条，「等你看」打开后仍按原编号认；不在前两组就到「已结束」里按页找。 */
async function locate(id: string) {
  const found = () => rows.value.find((p) => p.id === id || p.requestId === id)
  if (!found()) {
    expanded.value = true
    if (!ended.value && !(await readEnded())) return
    while (!found() && next.value) if (!(await moreEnded())) return
  }
  const hit = found()
  if (hit) pick(hit.id)
  else toast(t('gone'))
}
// 选中的那条没了：同一台电脑同一端口还有就跟过去（等你看的打开之后），没有就回到列表。
watch(rows, (list, before) => {
  if (!selId.value || list.some((p) => p.id === selId.value)) return
  const old = before.find((p) => p.id === selId.value)
  const heir = old && list.find((p) => p.port === old.port && p.machineId === old.machineId)
  selId.value = heir?.id ?? ''
  if (!heir) detail.value = false
})

async function act(op: Op, p: Row, path?: string) {
  if (busy.value[p.id]) return
  busy.value = { ...busy.value, [p.id]: op }
  selId.value = p.id
  try {
    if (op === 'open') {
      if ((await props.app.hostOpen('debug.open', { id: p.id, ...(path ? { path } : {}) })).changed) await load()
    } else if (op === 'copy') await props.app.hostOpen('debug.copy', { id: p.id })
    else if (op === 'renew') {
      const { expiresAt } = await props.app.callJSON<{ expiresAt: string }>('kite_renew_debug_page', { pageId: p.id })
      live.value = { ...live.value, open: live.value?.open?.map((x) => (x.id === p.id ? { ...x, expiresAt } : x)) }
      toast(t('renewed', { time: clock(expiresAt, zone()) }))
    } else if (op === 'close') {
      await props.app.callJSON('kite_close_debug_page', { pageId: p.id })
      live.value = { ...live.value, open: live.value?.open?.filter((x) => x.id !== p.id) }
      toast(t('end.closed'))
    } else {
      await props.app.callJSON('kite_dismiss_debug_request', { requestId: p.id })
      live.value = { ...live.value, waiting: live.value?.waiting?.filter((x) => x.id !== p.id) }
      toast(t('dismissed'))
    }
  } catch (error) {
    sayFailed(error)
    if (errorKey(codeOf(error)) === 'err.closed') await load()
  } finally {
    const { [p.id]: _done, ...left } = busy.value
    busy.value = left
  }
}
async function openThenReload(target: 'debug.new' | 'app.permissions') {
  try {
    if ((await props.app.hostOpen(target)).changed) await load()
  } catch (error) {
    sayFailed(error)
  }
}

const stops: (() => void)[] = []
const clockTimer = setInterval(() => { now.value = Date.now() }, 30_000)
const slowTimer = setTimeout(() => { slow.value = true }, 1000)
onMounted(async () => {
  await props.app.ready.catch(() => undefined)
  setLocale(props.app.locale)
  want = props.app.route.query.ask ?? ''
  stops.push(
    props.app.onHostContext((ctx) => setLocale(ctx.locale)),
    props.app.onChange('debug', () => void load()),
    props.app.onRoute((route) => { if (route.query.ask) { want = route.query.ask; void load() } }),
  )
  void load()
})
onBeforeUnmount(() => { clearInterval(clockTimer); clearTimeout(slowTimer); stops.forEach((stop) => stop()) })

const BLOCKS: Record<'denied' | 'unconfigured', MessageKey> = { denied: 'denied', unconfigured: 'err.unconfigured' }
</script>

<template>
  <div class="dp-root" :class="{ 'is-detail': detail && sel, 'is-empty': empty, 'is-blocked': block }" data-testid="debug-pages">
    <KShell>
      <div v-if="!block" ref="listEl" class="dp-list" data-testid="dp-list" @scroll.capture.passive="fill">
        <KRail :model-value="sel?.id" :label="t('title')" @update:model-value="pick">
          <KRailHead :title="t('title')" :icon="appIcon" />
          <template v-if="live">
            <template v-for="g in [{ key: 'waiting' as const, rows: waiting }, { key: 'open' as const, rows: open }]" :key="g.key">
              <KRailGroup :label="t(g.key)" :count="g.rows.length" />
              <KRailItem v-for="p in g.rows" :key="p.id" :value="p.id" :meta="metaOf(p)" :data-group="g.key">{{ titleOf(p) }}</KRailItem>
            </template>
            <button type="button" class="k-rail-group dp-ended" :aria-expanded="expanded" data-testid="dp-ended" @click="toggleEnded">
              {{ t('ended') }}<span class="k-ico" :style="mask(chevronIcon)" aria-hidden="true"></span>
            </button>
            <KRailItem v-for="p in past" :key="p.id" :value="p.id" :meta="metaOf(p)" data-group="ended">{{ titleOf(p) }}</KRailItem>
          </template>
          <template v-if="(!live && slow) || (expanded && !ended)">
            <KRailItem v-for="n in 3" :key="`bone-${n}`" :value="`bone-${n}`" :selectable="false" meta="&nbsp;" aria-hidden="true" data-testid="dp-bone"><span class="dp-bone">&nbsp;</span></KRailItem>
          </template>
        </KRail>
        <KButton v-if="live && !empty" data-testid="dp-new" @click="openThenReload('debug.new')">{{ t('new') }}</KButton>
      </div>

      <KMain>
        <KFailed v-if="block === 'failed'" :message="t('failed')" :retry-label="t('retry')" @retry="load" />
        <KEmpty v-else-if="block" :title="t(BLOCKS[block])" :data-testid="`dp-${block}`">
          <template v-if="block === 'denied'" #actions><KButton variant="primary" data-testid="dp-allow" @click="openThenReload('app.permissions')">{{ t('allow') }}</KButton></template>
        </KEmpty>
        <KEmpty v-else-if="empty" :title="t('empty')" data-testid="dp-empty">
          <template #actions><KButton variant="primary" data-testid="dp-new" @click="openThenReload('debug.new')">{{ t('new') }}</KButton></template>
        </KEmpty>
        <template v-else-if="sel">
          <KMainHead :title="titleOf(sel)">
            <button type="button" class="dp-back" :aria-label="t('back')" data-testid="dp-back" @click="detail = false"><span class="k-ico" :style="mask(backIcon)" aria-hidden="true"></span></button>
            <template #actions><KTag :tone="sel.group === 'waiting' ? 'info' : sel.group === 'open' ? 'ok' : 'neutral'">{{ stateOf(sel) }}</KTag></template>
          </KMainHead>
          <KMainBody :key="sel.id" data-testid="dp-detail">
            <p class="dp-source">{{ sourceOf(sel) }}</p>
            <p v-if="sel.note" class="dp-note">{{ sel.note }}</p>
            <section v-if="focus.length" class="dp-focus" data-testid="dp-focus">
              <h3>{{ t('focus') }}</h3>
              <ul>
                <li v-for="(x, i) in focus" :key="i">
                  {{ x.text }}
                  <button v-if="x.path && sel.group !== 'ended'" type="button" class="k-link" :disabled="!!busy[sel.id]" @click="act('open', sel, x.path)">{{ x.path }}</button>
                </li>
              </ul>
            </section>
            <p class="dp-where">{{ t('port', { port: sel.port }) }}<template v-if="sel.path"> · {{ sel.path }}</template></p>
            <div v-if="OPS[sel.group].length" class="dp-acts">
              <KButton
                v-for="op in OPS[sel.group]" :key="op" :variant="op === 'open' ? 'primary' : 'default'" :disabled="!!busy[sel.id]" :aria-busy="busy[sel.id] === op"
                :data-testid="`dp-do-${op}`" @click="act(op, sel)"
              >{{ t(`do.${op}`) }}</KButton>
            </div>
          </KMainBody>
        </template>
      </KMain>
    </KShell>
    <KToast />
  </div>
</template>

<style scoped>
.dp-root { height: 100vh; height: 100dvh; overflow: hidden; background: var(--k-bg); }
.dp-root :deep(.k-shell) { grid-template-columns: 260px minmax(0, 1fr); grid-template-rows: minmax(0, 1fr); min-height: 0; }
.is-blocked :deep(.k-shell) { grid-template-columns: minmax(0, 1fr); }
.dp-list { display: flex; flex-direction: column; gap: 10px; min-width: 0; min-height: 0; }
.dp-list :deep(.k-rail) { flex: 1 1 auto; }
.dp-list > .k-btn { flex: none; }
.dp-ended { width: calc(100% - 8px); min-height: 28px; padding: 0; border: 0; background: none; cursor: pointer; }
.dp-ended:hover { color: var(--k-text); }
.dp-ended .k-ico { margin-left: auto; transition: transform .15s; }
.dp-ended[aria-expanded='true'] .k-ico { transform: rotate(90deg); }
.dp-bone { display: block; width: 130px; border-radius: 6px; background: var(--k-surface-2); }
.dp-root :deep(.k-main-head h2) { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dp-root :deep(.k-main-actions) { flex: none; }
.dp-back { display: none; order: -1; flex: none; place-items: center; width: 32px; height: 32px; padding: 0; border: 0; border-radius: 8px; background: none; color: var(--k-text-2); cursor: pointer; }
.dp-source, .dp-note, .dp-where { margin: 0 0 14px; overflow-wrap: anywhere; }
.dp-source, .dp-where { color: var(--k-text-2); font-size: 13px; }
.dp-note { white-space: pre-wrap; }
.dp-focus { margin: 0 0 14px; padding: 12px 14px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-bg); }
.dp-focus h3 { margin: 0 0 6px; color: var(--k-text-3); font-size: 12px; font-weight: 600; }
.dp-focus ul { margin: 0; padding-left: 18px; }
.dp-focus li { overflow-wrap: anywhere; }
.dp-focus .k-link { max-width: 100%; text-align: left; overflow-wrap: anywhere; }
.dp-acts { display: flex; flex-wrap: wrap; gap: 8px; }
@media (max-width: 680px) {
  /* 手机宽度：一次只显示一栏，先列表，点进去看详情，能返回。 */
  .dp-root :deep(.k-shell) { grid-template-columns: minmax(0, 1fr); padding: 8px; }
  .dp-root:not(.is-detail, .is-empty, .is-blocked) :deep(.k-main), .is-detail .dp-list { display: none; }
  .is-empty :deep(.k-shell) { grid-template-rows: auto minmax(0, 1fr); }
  .dp-back { display: inline-grid; }
  .dp-root :deep(.k-rail-ind), .dp-root :deep(.k-rail-bead) { display: none; }
  .dp-root :deep(.k-rail-item.is-on .k-rail-name) { color: var(--k-text); font-weight: inherit; }
  .dp-root :deep(.k-rail-item.is-on::after) { opacity: 1; }
}
@media (prefers-reduced-motion: reduce) { .dp-ended .k-ico { transition: none; } }
</style>
