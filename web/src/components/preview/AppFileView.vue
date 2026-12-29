<script setup lang="ts">
// 文件预览应用的内联视图：一次性票据取视图、ui/initialize 握手后经专属端口把
// 文件 ArrayBuffer 零拷贝交给视图；换文件或卸载立即关闭旧端口并拒收旧消息。
// displayMode: inline 下 appBridge 已禁用 tools/navigate/host.open 与内联视图的 openLocal。
import { nextTick, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { locale, t } from '../../i18n'
import { appsApi, appViewSrc } from '../../api/apps'
import { createAppBridge, type AppBridge, type BridgeStatus } from '../../apps/appBridge'
import { hostStyleVariables, readDocumentThemeVar } from '../../apps/hostStyles'
import { useThemeStore } from '../../stores/theme'
import { useLinkGateStore } from '../../stores/linkGate'
import type { PluginFileHandler } from '../../wire/plugins'

const props = defineProps<{
  installId: string
  view: string
  name: string
  bytes: Uint8Array
  maxBytes: number
  mimeType?: string
  fileHandlers?: PluginFileHandler[]
}>()
const emit = defineEmits<{ ready: []; failed: [code: string] }>()

const theme = useThemeStore()
const frameEl = ref<HTMLIFrameElement | null>(null)
const src = ref('')
const frameKey = ref(0)
const currentView = ref(props.view)
const currentName = ref(props.name)
const currentBytes = shallowRef<Uint8Array>(props.bytes)
const currentMax = ref(props.maxBytes)
const loading = ref(true)
const generation = ref(0)
let bridge: AppBridge | null = null
let timer: ReturnType<typeof setTimeout> | undefined

const errorText = () => t('preview.state.retry')

function clearTimer() {
  if (timer !== undefined) {
    clearTimeout(timer)
    timer = undefined
  }
}

function teardown() {
  clearTimer()
  bridge?.dispose()
  bridge = null
  loading.value = true
}

function fail(code: string, mine: number) {
  if (mine !== generation.value) return
  clearTimer()
  loading.value = false
  emit('failed', code || 'failed')
}

function sendFile() {
  if (!bridge) return
  if (currentView.value === 'main') return
  bridge.loadFile({
    name: currentName.value,
    size: currentBytes.value.byteLength,
    maxBytes: currentMax.value,
    ...(props.mimeType ? { mimeType: props.mimeType } : {}),
    bytes: currentBytes.value,
  })
}

function attach(el: HTMLIFrameElement | null) {
  bridge?.dispose()
  bridge = null
  if (!el || !src.value) return
  const mine = generation.value
  bridge = createAppBridge({
    frame: el,
    installId: props.installId,
    view: currentView.value,
    api: appsApi,
    hostVersion: typeof __APP_VERSION__ === 'string' ? __APP_VERSION__ : 'dev',
    context: () => {
      const f = frameEl.value
      return {
        theme: theme.resolved,
        locale: locale.value === 'en' ? ('en-US' as const) : ('zh-CN' as const),
        variables: hostStyleVariables(readDocumentThemeVar),
        route: { path: '/', query: {} },
        size: { width: f?.clientWidth ?? 0, height: f?.clientHeight ?? 0 },
      }
    },
    tools: () => [],
    confirm: async () => 'deferred',
    navigate: () => {},
    back: () => {},
    hostOpen: () => null,
    openLink: async (url) => {
      if (url.protocol !== 'https:') return false
      // 宿主统一外链确认门禁：生态站点直接开，其他站点由 ExternalLinkDialog 确认后再开。
      try {
        useLinkGateStore().open(url.href, frameEl.value)
      } catch {
        /* 没有链路门禁的宿主环境不直接放行 */
      }
      return false
    },
    policyOff: () => {},
    errorText,
    onStatus: (status: BridgeStatus) => {
      if (mine !== generation.value) return
      if (status === 'ready') {
        sendFile()
        return
      }
      if (status === 'no_response') fail('failed', mine)
      else if (status === 'left') fail('failed', mine)
    },
    displayMode: 'inline',
    fileHandlers: props.fileHandlers ?? [],
    onFileReady: () => {
      if (mine !== generation.value) return
      clearTimer()
      loading.value = false
      emit('ready')
    },
    onFileFailed: (code) => fail(code, mine),
    onOpenLocal: (file) => {
      if (mine !== generation.value) return
      const handler = (props.fileHandlers ?? []).find((item) => item.view === file.view)
      const bytes = new Uint8Array(file.buffer)
      void openView(file.view, bytes, handler?.maxBytes ?? props.maxBytes, file.name)
    },
  })
}

async function openView(view: string, bytes: Uint8Array, maxBytes: number, name: string) {
  const mine = ++generation.value
  teardown()
  src.value = ''
  frameKey.value++
  currentView.value = view
  currentName.value = name
  currentBytes.value = bytes
  currentMax.value = maxBytes
  let ticket
  try {
    ticket = await appsApi.openView(props.installId, view)
  } catch {
    if (mine === generation.value) fail('failed', mine)
    return
  }
  if (mine !== generation.value) return
  src.value = appViewSrc(ticket)
  frameKey.value++
  await nextTick()
  clearTimer()
  timer = setTimeout(() => fail('timeout', mine), 15_000)
}

function reload() {
  void openView(props.view, props.bytes, props.maxBytes, props.name)
}

watch(frameEl, (el) => attach(el), { flush: 'post' })
watch(
  () => [props.installId, props.view, props.name, props.bytes, props.maxBytes] as const,
  () => reload(),
  { immediate: true },
)
onBeforeUnmount(() => {
  generation.value++
  teardown()
  src.value = ''
})
</script>

<template>
  <div class="afv" data-testid="app-file-view">
    <iframe
      v-if="src"
      :key="frameKey"
      ref="frameEl"
      class="afv-frame"
      :src="src"
      :title="currentName"
      sandbox="allow-scripts"
      referrerpolicy="no-referrer"
      data-testid="app-file-frame"
    ></iframe>
    <div v-if="loading" class="afv-loading" role="status">{{ t('preview.loading') }}</div>
  </div>
</template>

<style scoped>
.afv {
  position: relative;
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
}
.afv-frame {
  display: block;
  flex: 1 1 auto;
  width: 100%;
  min-height: 0;
  border: 0;
  background: var(--paper);
}
.afv-loading {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  color: var(--ink-faint);
  font-size: 13px;
  background: var(--paper);
  pointer-events: none;
}
</style>
