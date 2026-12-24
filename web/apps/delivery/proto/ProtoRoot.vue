<script setup lang="ts">
// 原型外壳：按切换器选中的状态喂假数据；点主按钮会走到下一个状态，方便顺着流程点一遍。在做的对话每隔几秒往下走一行。
// 地址参数：state、look（years 为历程的另一种排法）、lang（en）、theme（dark）、fail（模拟没存上）、bare（不显示切换器，截图用）、still（输出不往下走，截图用）。
import { computed, onBeforeUnmount, ref, watch, watchEffect } from 'vue'
import '../../../src/styles/kite.css'
import '../../../src/styles/workbench.css'
import { toast } from '../../../packages/kite-app-ui/src'
import DeliveryApp from '../DeliveryApp.vue'
import { locale, setLocale, t } from '../i18n'
import type { DeliveryAct, DeliveryDependency, DeliveryFile, DeliveryOpen, DeliveryPlace, DeliveryProduct, JourneyLook, SaveDelivery } from '../types'
import { CHOICES, VERSIONS, live, products as makeProducts, type Draft } from './data'
import { journeyOf } from './history'
import ProtoFilePreview from './ProtoFilePreview.vue'
import type { Grants } from './ProtoGrants.vue'
import ProtoInstall from './ProtoInstall.vue'
import ProtoLinkPick from './ProtoLinkPick.vue'
import ProtoPermissions from './ProtoPermissions.vue'
import ProtoSwitcher from './ProtoSwitcher.vue'
import { SCENES } from './scenes'
import { ACTIONS, DEV, OTHER, seed } from './sessions'

const q = new URLSearchParams(location.search)
setLocale(q.get('lang') ?? 'zh')
const theme = ref<'light' | 'dark'>(q.get('theme') === 'dark' ? 'dark' : 'light')
const bare = q.has('bare')
const still = q.has('still')
/** 模拟没存上 */
const fail = ref(q.has('fail'))
/** 历程的两个方案，默认长路 */
const look = ref<JourneyLook>(q.get('look') === 'years' ? 'years' : 'road')
const known = (s: string | null) => (SCENES.some((x) => x.key === s) ? s! : 'devCalm')
const key = ref(known(q.get('state')))
const scene = computed(() => SCENES.find((s) => s.key === key.value)!)
const environment = ref('https://kite-test.example.com')
const added = ref<DeliveryProduct[]>([])
const names = ref<Record<string, string>>({})
const deps = ref<DeliveryDependency[]>()
const busy = ref(false)

// ── 停在哪里：写在 # 后面，刷新、后退都回到原处（正式版由云鸢的地址承担）──
history.scrollRestoration = 'manual'
const PARTS = ['tab', 'kind', 'folder', 'status'] as const
function read(): DeliveryPlace {
  const [path, query] = location.hash.replace(/^#\/?/, '').split('?')
  const [product = '', version = '', page, id] = path.split('/').map(decodeURIComponent)
  const p = new URLSearchParams(query)
  const rest = Object.fromEntries(PARTS.flatMap((k) => (p.get(k) ? [[k, p.get(k)]] : [])))
  return { product, version, page: (['sessions', 'reqs', 'output', 'accept', 'journey'].includes(page) ? page : undefined) as DeliveryPlace['page'], id: id || undefined, ...rest }
}
function hash(p: DeliveryPlace) {
  const rest = new URLSearchParams(PARTS.flatMap((k) => (p[k] ? [[k, p[k]!]] : [])))
  const path = [p.product, p.version, p.page, p.id].map((x) => encodeURIComponent(x ?? '')).join('/').replace(/\/+$/, '')
  return path || `${rest}` ? `#/${path}${`${rest}` && `?${rest}`}` : ''
}
const place = ref<DeliveryPlace>(read())
const depth = () => (history.state?.depth as number | undefined) ?? 0
function url(p: DeliveryPlace) {
  const s = new URLSearchParams({ state: key.value })
  if (locale.value === 'en') s.set('lang', 'en')
  if (theme.value === 'dark') s.set('theme', 'dark')
  if (look.value === 'years') s.set('look', 'years')
  if (bare) s.set('bare', '')
  if (still) s.set('still', '')
  if (fail.value) s.set('fail', '')
  return `?${s}${hash(p)}`
}
function go(p: DeliveryPlace) {
  if (hash(p) === hash(place.value)) return
  history.pushState({ depth: depth() + 1 }, '', url(p))
  place.value = p
}
function swap(p: DeliveryPlace) {
  history.replaceState({ depth: depth() }, '', url(p))
  place.value = p
}
const back = (p: DeliveryPlace) => (depth() ? history.back() : swap(p))
function popped() {
  key.value = known(new URLSearchParams(location.search).get('state'))
  place.value = read()
}
addEventListener('popstate', popped)
onBeforeUnmount(() => removeEventListener('popstate', popped))

// ── 输出往下走 ──
const tick = ref(0)
const since = ref(0)
const beat = still ? undefined : setInterval(() => { if (document.visibilityState === 'visible') tick.value++ }, 3600)
onBeforeUnmount(() => clearInterval(beat))

// ── 关联与允许：没动过时用这个状态原来的 ──
const links = ref<Record<string, string[]>>()
const grants = ref<Grants>()
const plain = computed<Draft>(() => VERSIONS[scene.value.version ?? 'develop'])
const allowed = computed<Grants>(() => grants.value ?? { sessions: !plain.value.denied?.sessions, files: !plain.value.denied?.files })
const linked = computed(() => links.value ?? Object.fromEntries(plain.value.seeds.filter((s) => s.role === 'dev').map((s) => [s.id, s.covers])))
/** 有人在干活时，每隔一会儿多达成一条，看得到数字和图形怎么走。 */
const gained = computed(() => (/^dev(elop|Calm|More)$/.test(key.value) ? Math.min(5, Math.floor((tick.value - since.value + 1) / 2)) : 0))
const draft = computed<Draft>(() => {
  const base = { ...plain.value, denied: { sessions: !allowed.value.sessions, files: !allowed.value.files } }
  const next = new Set(base.requirements.filter((r) => !r.met && !r.handoff && base.seeds.some((s) => s.state === 'running' && s.covers.includes(r.id))).slice(0, gained.value).map((r) => r.id))
  const v: Draft = next.size ? { ...base, requirements: base.requirements.map((r) => (next.has(r.id) ? { ...r, met: true } : r)), daily: base.daily?.map((n, i, a) => (i === a.length - 1 ? n + next.size : n)) } : base
  if (!links.value) return v
  const ids = Object.keys(links.value).flatMap((id) => ACTIONS.find((a) => a.id === id)?.sessions ?? [id])
  return { ...v, seeds: [...[...new Set(ids)].map((id) => ({ ...(v.seeds.find((s) => s.id === id) ?? seed(id)), covers: links.value![id] ?? [] })), ...v.seeds.filter((s) => s.role !== 'dev')] }
})
/** 日期晚到：先只有骨架，过一会儿补上日期和更早的版本；截图时等按刷新 */
const arrived = ref(false)
let later: ReturnType<typeof setTimeout> | undefined
watch(key, (k) => {
  clearTimeout(later)
  arrived.value = false
  if (k === 'journeyLate' && !still) later = setTimeout(() => { arrived.value = true }, 2600)
}, { immediate: true })
onBeforeUnmount(() => clearTimeout(later))
const journey = computed(() => journeyOf(scene.value.journey ?? 'real', arrived.value))
const list = computed(() => {
  if (scene.value.empty) return []
  const withoutUrl = ['environment', 'setup', 'empty'].includes(key.value)
  return [...makeProducts(draft.value, withoutUrl ? '' : environment.value, tick.value, journey.value, place.value.version), ...added.value].map((p) => (names.value[p.id] ? { ...p, name: { zh: names.value[p.id], en: names.value[p.id] } } : p))
})
let timer: ReturnType<typeof setTimeout> | undefined
/** 换到另一个状态；stay：人还停在原来那一页 */
function show(next: string, stay = false) {
  clearTimeout(timer)
  busy.value = false
  key.value = next
  since.value = tick.value
  links.value = undefined
  swap(stay ? place.value : scene.value.journey ? { product: 'kite', version: '', page: 'journey' } : { product: 'kite', version: '' })
}
function soon(next: string, stay = false) {
  clearTimeout(timer)
  busy.value = true
  timer = setTimeout(() => show(next, stay), 900)
}
onBeforeUnmount(() => clearTimeout(timer))
watch(scene, (s) => { deps.value = s.deps?.map((d) => ({ ...d })) }, { immediate: true })
watchEffect(() => {
  document.documentElement.dataset.theme = theme.value
  document.documentElement.lang = locale.value === 'en' ? 'en' : 'zh-CN'
  document.title = t('delivery.name')
})
if (scene.value.journey && !location.hash) swap({ product: 'kite', version: '', page: 'journey' })
watch([theme, locale, fail, look], () => swap(place.value))

const say = (zh: string, en: string) => toast(locale.value === 'en' ? en : zh)
const FLICKER: [string, string] = ['已在新页面打开巡枝', 'Opened Flicker in a new tab']
const NEW: [string, string] = ['已打开新对话，内容已填好', 'New session opened with the details filled in']
const SAID: Partial<Record<DeliveryAct, [string, string]>> = {
  openPlan: FLICKER, openReview: FLICKER,
  viewRelease: ['已在新页面打开发布说明', 'Opened the release notes in a new tab'],
  fixFirst: ['已改为先修好再发', 'Changed to fix first'],
  openSession: ['已打开对话', 'Session opened'],
  connectRepo: ['已连接 GitHub', 'GitHub connected'],
}
function act(a: DeliveryAct) {
  if (a !== 'retry') say(...(SAID[a] ?? NEW))
  const next = ['', 'kite'].includes(place.value.product) && ['', plain.value.version].includes(place.value.version) ? scene.value.go?.[a] : undefined
  if (next) soon(next, a === 'retry' || a === 'connectRepo')
}
const wait = () => new Promise((done) => setTimeout(done, 800))
const save: SaveDelivery = async (v) => {
  await wait()
  if (fail.value) return t('delivery.err.save')
  if (v.kind === 'fixes') {
    show(key.value === 'reflow' ? 'next' : 'fix')
    toast(t('delivery.toast.fixes', { n: v.items.length, name: v.target }))
    return ''
  }
  if (v.kind === 'product') {
    const { name, ...rest } = v.value
    if (v.id) {
      names.value = { ...names.value, [v.id]: name }
      if (v.id === 'kite' && rest.environmentUrl) environment.value = rest.environmentUrl
      if (key.value === 'setup') show('plan')
    } else {
      if (scene.value.empty) show('plan')
      const id = `p${added.value.length + 1}`
      added.value = [...added.value, { ...rest, id, name: { zh: name, en: name }, versions: [{ ...live(VERSIONS.plan, 0), version: 'v0.1.0', history: [] }], journey: { items: [] } }]
      go({ product: id, version: '' })
    }
  } else if (v.kind === 'candidate') show('draft')
  else { environment.value = v.url; show('verify') }
  toast(t('delivery.toast.saved'))
  return ''
}

// ── 云鸢自己打开的几处 ──
const file = ref<DeliveryFile>()
const picking = ref<{ requirement?: string }>()
const asking = ref(false)
const rows = computed(() => [...ACTIONS.map((a) => ({ id: a.id, title: a.title, count: a.sessions.length })), ...[...DEV, ...OTHER].map((id) => ({ id, title: seed(id).title, seed: plain.value.seeds.find((s) => s.id === id) ?? seed(id) }))])
const OPENED: Record<string, [string, string]> = {
  session: ['已打开对话', 'Session opened'], todo: ['已打开「等你决定」', 'Opened the decision'], pull: ['已在新页面打开合并请求', 'Opened the pull request in a new tab'], package: ['开始下载', 'Download started'], item: FLICKER, round: FLICKER, evidence: ['已在新页面打开', 'Opened in a new tab'], newSession: NEW,
}
function open(x: DeliveryOpen) {
  if (x.kind === 'file') file.value = x.file
  else if (x.kind === 'link') picking.value = { requirement: x.requirement }
  else if (x.kind === 'permissions') asking.value = true
  else say(...OPENED[x.kind])
}
async function saveLinks(next: Record<string, string[]>) {
  await wait()
  if (fail.value) return t('delivery.err.save')
  const n = Object.keys(next).filter((id) => (next[id] ?? []).join() !== (linked.value[id] ?? []).join() || !(id in linked.value)).length
  links.value = next
  if (n) toast(t(n > 1 ? 'delivery.toast.linked' : 'delivery.toast.linkedOne', { n }))
  return ''
}
function grant(k: keyof Grants, on: boolean) {
  grants.value = { ...allowed.value, [k]: on }
  say(...((on ? ['已允许', 'Allowed'] : ['已改为不允许', 'No longer allowed']) as [string, string]))
}
function dependency(id: string) {
  const d = deps.value?.find((x) => x.id === id)
  if (!d) return
  d.state = d.state === 'disabled' || d.state === 'missing' || d.state === 'outdated' ? (id === 'flicker' && d.state === 'disabled' ? 'ready' : 'not_connected') : 'ready'
  if (deps.value!.every((x) => x.optional || x.state === 'ready')) soon('empty')
}
function choose(next: string) {
  grants.value = undefined
  show(next)
}
</script>

<template>
  <ProtoInstall v-if="scene.install" :phase="scene.install" @close="show('empty')" @installed="(g) => { grants = g; show('deps') }" />
  <DeliveryApp
    v-else
    :place="place" :products="list" :choices="CHOICES" :dependencies="deps" :can-connect="!scene.http" :busy="busy" :look="look" :save="save"
    @go="go" @swap="swap" @back="back" @act="act" @open="open" @dependency="dependency" @refresh="arrived = true; toast(t('delivery.refreshed'))"
  />
  <ProtoLinkPick :open="!!picking" :rows="rows" :requirements="plain.requirements" :links="linked" :requirement="picking?.requirement" :save="saveLinks" @close="picking = undefined" />
  <ProtoPermissions :open="asking" :value="allowed" :linked="Object.keys(linked).length" @close="asking = false" @set="grant" />
  <ProtoFilePreview v-if="file" :file="file" @close="file = undefined" @download="say(...OPENED.package)" />
  <ProtoSwitcher v-if="!bare" :scene="key" :look="look" @look="look = look === 'road' ? 'years' : 'road'" :theme="theme" :fail="fail" @fail="fail = !fail" @scene="choose" @theme="theme = theme === 'dark' ? 'light' : 'dark'" @locale="setLocale(locale === 'en' ? 'zh' : 'en')" />
</template>
