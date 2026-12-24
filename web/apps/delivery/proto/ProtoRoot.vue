<script setup lang="ts">
// 原型外壳：按切换器选中的状态喂假数据；点主按钮会走到下一个状态，方便顺着流程点一遍。在做的对话每隔几秒往下走一行。
// 地址参数：state、layout（steps）、lang（en）、theme（dark）、bare（不显示切换器，截图用）、still（输出不往下走，截图用）。
import { computed, onBeforeUnmount, ref, watch, watchEffect } from 'vue'
import '../../../src/styles/kite.css'
import '../../../src/styles/workbench.css'
import { toast } from '../../../packages/kite-app-ui/src'
import DeliveryApp from '../DeliveryApp.vue'
import { locale, setLocale, t } from '../i18n'
import type { DeliveryAct, DeliveryDependency, DeliveryFile, DeliveryOpen, DeliveryProduct, DeliverySave } from '../types'
import { CHOICES, VERSIONS, live, products as makeProducts, type Draft } from './data'
import ProtoFilePreview from './ProtoFilePreview.vue'
import ProtoInstall from './ProtoInstall.vue'
import ProtoLinkPick from './ProtoLinkPick.vue'
import ProtoSwitcher from './ProtoSwitcher.vue'
import { SCENES } from './scenes'
import { ACTIONS, DEV, OTHER, seed } from './sessions'

const q = new URLSearchParams(location.search)
setLocale(q.get('lang') ?? 'zh')
const theme = ref<'light' | 'dark'>(q.get('theme') === 'dark' ? 'dark' : 'light')
const layout = ref<'ring' | 'steps'>(q.get('layout') === 'steps' ? 'steps' : 'ring')
const bare = q.has('bare')
const still = q.has('still')
const key = ref(SCENES.some((s) => s.key === q.get('state')) ? q.get('state')! : 'develop')
const scene = computed(() => SCENES.find((s) => s.key === key.value)!)
const product = ref('kite')
const version = ref('')
const environment = ref('https://kite-test.example.com')
const added = ref<DeliveryProduct[]>([])
const names = ref<Record<string, string>>({})
const deps = ref<DeliveryDependency[]>()
const busy = ref(false)

// ── 输出往下走 ──
const tick = ref(0)
const since = ref(0)
const beat = still ? undefined : setInterval(() => { if (document.visibilityState === 'visible') tick.value++ }, 3600)
onBeforeUnmount(() => clearInterval(beat))

// ── 关联：没动过时用这个状态原来的 ──
const links = ref<Record<string, string[]>>()
const plain = computed<Draft>(() => VERSIONS[scene.value.version ?? 'develop'])
const linked = computed(() => links.value ?? Object.fromEntries(plain.value.seeds.filter((s) => s.role === 'dev').map((s) => [s.id, s.covers])))
/** 有人在干活时，每隔一会儿多达成一条，看得到数字和图形怎么走。 */
const gained = computed(() => (/^dev(elop|Calm|More)$/.test(key.value) ? Math.min(5, Math.floor((tick.value - since.value + 1) / 2)) : 0))
const draft = computed<Draft>(() => {
  const base = plain.value
  const next = new Set(base.requirements.filter((r) => !r.met && !r.handoff && base.seeds.some((s) => s.state === 'running' && s.covers.includes(r.id))).slice(0, gained.value).map((r) => r.id))
  const v: Draft = next.size ? { ...base, requirements: base.requirements.map((r) => (next.has(r.id) ? { ...r, met: true } : r)), daily: base.daily?.map((n, i, a) => (i === a.length - 1 ? n + next.size : n)) } : base
  if (!links.value) return v
  const ids = Object.keys(links.value).flatMap((id) => ACTIONS.find((a) => a.id === id)?.sessions ?? [id])
  return { ...v, seeds: [...[...new Set(ids)].map((id) => ({ ...(v.seeds.find((s) => s.id === id) ?? seed(id)), covers: links.value![id] ?? [] })), ...v.seeds.filter((s) => s.role !== 'dev')] }
})
const list = computed(() => {
  if (scene.value.empty) return []
  const withoutUrl = ['environment', 'setup', 'empty'].includes(key.value)
  return [...makeProducts(draft.value, withoutUrl ? '' : environment.value, tick.value), ...added.value].map((p) => (names.value[p.id] ? { ...p, name: { zh: names.value[p.id], en: names.value[p.id] } } : p))
})
let timer: ReturnType<typeof setTimeout> | undefined
function show(next: string) {
  clearTimeout(timer)
  busy.value = false
  key.value = next
  since.value = tick.value
  links.value = undefined
  product.value = 'kite'
  version.value = ''
}
function soon(next: string) {
  clearTimeout(timer)
  busy.value = true
  timer = setTimeout(() => show(next), 900)
}
onBeforeUnmount(() => clearTimeout(timer))
watch(scene, (s) => { deps.value = s.deps?.map((d) => ({ ...d })) }, { immediate: true })
watch(product, () => { version.value = '' })
watchEffect(() => {
  document.documentElement.dataset.theme = theme.value
  document.documentElement.lang = locale.value === 'en' ? 'en' : 'zh-CN'
  document.title = t('delivery.name')
  const p = new URLSearchParams({ state: key.value })
  if (layout.value === 'steps') p.set('layout', 'steps')
  if (locale.value === 'en') p.set('lang', 'en')
  if (theme.value === 'dark') p.set('theme', 'dark')
  if (bare) p.set('bare', '')
  if (still) p.set('still', '')
  history.replaceState(null, '', `?${p}`)
})

const say = (zh: string, en: string) => toast(locale.value === 'en' ? en : zh)
const FLICKER: [string, string] = ['已在新页面打开巡枝', 'Opened Flicker in a new tab']
const NEW: [string, string] = ['已打开新对话，内容已填好', 'New session opened with the details filled in']
const SAID: Partial<Record<DeliveryAct, [string, string]>> = {
  openPlan: FLICKER, openReview: FLICKER,
  viewRelease: ['已在新页面打开发布说明', 'Opened the release notes in a new tab'],
  fixFirst: ['已改为先修好再发', 'Changed to fix first'],
  openSession: ['已打开对话', 'Session opened'],
}
function act(a: DeliveryAct) {
  if (a !== 'retry') say(...(SAID[a] ?? NEW))
  const next = product.value === 'kite' && !version.value.startsWith('v0.52') ? scene.value.go?.[a] : undefined
  if (next) soon(next)
}
function save(v: DeliverySave) {
  if (v.kind === 'product') {
    const { name, ...rest } = v.value
    if (v.id) {
      names.value = { ...names.value, [v.id]: name }
      if (v.id === 'kite' && rest.environmentUrl) environment.value = rest.environmentUrl
      if (key.value === 'setup') show('plan')
    } else {
      if (scene.value.empty) show('plan')
      const id = `p${added.value.length + 1}`
      added.value = [...added.value, { ...rest, id, name: { zh: name, en: name }, versions: [{ ...live(VERSIONS.plan, 0), version: 'v0.1.0', history: [] }] }]
      product.value = id
    }
  } else if (v.kind === 'candidate') show('draft')
  else if (v.kind === 'environment') { environment.value = v.url; show('verify') }
  else {
    const reflow = key.value === 'reflow'
    show(reflow ? 'next' : 'fix')
    toast(t('delivery.toast.fixes', { n: v.items.length, name: v.target }))
    return
  }
  toast(t('delivery.toast.saved'))
}

// ── 云鸢自己打开的几处 ──
const file = ref<DeliveryFile>()
const picking = ref<{ requirement?: string }>()
const rows = computed(() => [...ACTIONS.map((a) => ({ id: a.id, title: a.title, count: a.sessions.length })), ...[...DEV, ...OTHER].map((id) => ({ id, title: seed(id).title, seed: plain.value.seeds.find((s) => s.id === id) ?? seed(id) }))])
const OPENED: Record<string, [string, string]> = {
  session: ['已打开对话', 'Session opened'], todo: ['已打开「等你决定」', 'Opened the decision'], pull: ['已在新页面打开合并请求', 'Opened the pull request in a new tab'], package: ['开始下载', 'Download started'], item: FLICKER, newSession: NEW,
}
function open(x: DeliveryOpen) {
  if (x.kind === 'file') file.value = x.file
  else if (x.kind === 'link') picking.value = { requirement: x.requirement }
  else say(...OPENED[x.kind])
}
function saveLinks(next: Record<string, string[]>) {
  const n = Object.keys(next).filter((id) => (next[id] ?? []).join() !== (linked.value[id] ?? []).join() || !(id in linked.value)).length
  links.value = next
  picking.value = undefined
  if (n) toast(t(n > 1 ? 'delivery.toast.linked' : 'delivery.toast.linkedOne', { n }))
}
function dependency(id: string) {
  const d = deps.value?.find((x) => x.id === id)
  if (!d) return
  d.state = d.state === 'disabled' || d.state === 'missing' || d.state === 'outdated' ? (id === 'flicker' && d.state === 'disabled' ? 'ready' : 'not_connected') : 'ready'
  if (deps.value!.every((x) => x.optional || x.state === 'ready')) soon('empty')
}
</script>

<template>
  <ProtoInstall v-if="scene.install" :phase="scene.install" @close="show('empty')" @installed="show('deps')" />
  <DeliveryApp
    v-else
    v-model:product="product" v-model:version="version" :products="list" :choices="CHOICES" :dependencies="deps" :can-connect="!scene.http" :busy="busy" :layout="layout"
    @act="act" @save="save" @open="open" @dependency="dependency" @refresh="toast(t('delivery.refreshed'))"
  />
  <ProtoLinkPick :open="!!picking" :rows="rows" :requirements="plain.requirements" :links="linked" :requirement="picking?.requirement" @close="picking = undefined" @save="saveLinks" />
  <ProtoFilePreview v-if="file" :file="file" @close="file = undefined" @download="say(...OPENED.package)" />
  <ProtoSwitcher v-if="!bare" :layout="layout" @layout="layout = $event" :scene="key" :theme="theme" @scene="show" @theme="theme = theme === 'dark' ? 'light' : 'dark'" @locale="setLocale(locale === 'en' ? 'zh' : 'en')" />
</template>
