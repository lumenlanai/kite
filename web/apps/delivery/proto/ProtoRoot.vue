<script setup lang="ts">
// 原型外壳：按切换器选中的状态喂假数据；点主按钮会走到下一个状态，方便顺着流程点一遍。
// 地址参数：state、lang（en）、theme（dark）、bare（不显示切换器，截图用）。
import { computed, onBeforeUnmount, ref, watch, watchEffect } from 'vue'
import '../../../src/styles/kite.css'
import '../../../src/styles/workbench.css'
import { toast } from '../../../packages/kite-app-ui/src'
import DeliveryApp from '../DeliveryApp.vue'
import { locale, setLocale, t } from '../i18n'
import type { DeliveryAct, DeliveryDependency, DeliveryProduct, DeliverySave } from '../types'
import { CHOICES, VERSIONS, products as makeProducts } from './data'
import ProtoInstall from './ProtoInstall.vue'
import ProtoSwitcher from './ProtoSwitcher.vue'
import { SCENES } from './scenes'

const q = new URLSearchParams(location.search)
setLocale(q.get('lang') ?? 'zh')
const theme = ref<'light' | 'dark'>(q.get('theme') === 'dark' ? 'dark' : 'light')
const bare = q.has('bare')
const key = ref(SCENES.some((s) => s.key === q.get('state')) ? q.get('state')! : 'confirm')
const scene = computed(() => SCENES.find((s) => s.key === key.value)!)
const product = ref('kite')
const version = ref('')
const environment = ref('https://kite-test.example.com')
const added = ref<DeliveryProduct[]>([])
const names = ref<Record<string, string>>({})
const deps = ref<DeliveryDependency[]>()
const busy = ref(false)

const list = computed(() => {
  if (scene.value.empty) return []
  const v = VERSIONS[scene.value.version ?? 'confirm']
  const withoutUrl = ['environment', 'setup', 'empty'].includes(key.value)
  return [...makeProducts(v, withoutUrl ? '' : environment.value), ...added.value].map((p) => (names.value[p.id] ? { ...p, name: { zh: names.value[p.id], en: names.value[p.id] } } : p))
})
let timer: ReturnType<typeof setTimeout> | undefined
function show(next: string) {
  clearTimeout(timer)
  busy.value = false
  key.value = next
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
  if (locale.value === 'en') p.set('lang', 'en')
  if (theme.value === 'dark') p.set('theme', 'dark')
  if (bare) p.set('bare', '')
  history.replaceState(null, '', `?${p}`)
})

const say = (zh: string, en: string) => toast(locale.value === 'en' ? en : zh)
const SAID: Partial<Record<DeliveryAct, [string, string]>> = {
  openPlan: ['已在新页面打开巡枝', 'Opened Flicker in a new tab'],
  openReview: ['已在新页面打开巡枝', 'Opened Flicker in a new tab'],
  viewRelease: ['已在新页面打开发布说明', 'Opened the release notes in a new tab'],
  fixFirst: ['已改为先修好再发', 'Changed to fix first'],
  openSession: ['已打开对话', 'Session opened'],
}
function act(a: DeliveryAct) {
  if (a !== 'retry') say(...(SAID[a] ?? ['已打开新对话，内容已填好', 'New session opened with the details filled in']))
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
      added.value = [...added.value, { ...rest, id, name: { zh: name, en: name }, versions: [{ ...VERSIONS.plan, version: 'v0.1.0', history: [] }] }]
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
    v-model:product="product" v-model:version="version" :products="list" :choices="CHOICES" :dependencies="deps" :can-connect="!scene.http" :busy="busy"
    @act="act" @save="save" @dependency="dependency" @refresh="toast(t('delivery.refreshed'))"
  />
  <ProtoSwitcher v-if="!bare" :scene="key" :theme="theme" @scene="show" @theme="theme = theme === 'dark' ? 'light' : 'dark'" @locale="setLocale(locale === 'en' ? 'zh' : 'en')" />
</template>
