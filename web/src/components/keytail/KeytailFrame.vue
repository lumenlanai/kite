<script setup lang="ts">
// 用户在密钥保管应用的 iframe 内输入密钥。跨源隔离阻止父页面脚本读取内容。
//
//   · iframe 不给 allow（不委托剪贴板读权限：委托一次，云鸢页面自己也能读剪贴板了）、不给 allow-top-navigation；
//   · 通道号放在 URL 片段里（不发给服务端、不进 Referer）；收消息逐项核对来源与通道（frameProtocol.ts）；
//   · 高度跟着框里的内容走，夹在 120–640；
//   · 8 秒内没握上手、或框报了错，就给退路：新标签页（noopener）打开密钥保管应用的整页；密钥保管应用地址不可用时只给一句话，不出链接；
//   · 给了 expectId 时，结果里带回的请求 / 密钥编号对不上就丢弃（框里跳去了别的请求，那条的结果不算本框的）。
// 用于：待决卡里「等你粘贴」的答复区（外部待决）、密钥页的新建 / 编辑 / 更换值。
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { ecoProductUrl } from '../../api/config'
import { locale, t } from '../../i18n'
import { useThemeStore } from '../../stores/theme'
import {
  clampHeight,
  FRAME_MIN_HEIGHT,
  FRAME_PROTOCOL_VERSION,
  keytailOrigin,
  newChannel,
  parseFrameMessage,
  resultMatches,
  type FrameErrorCode,
  type FrameOutcome,
} from './frameProtocol'

const props = withDefaults(
  defineProps<{
    /** 密钥保管应用 embed 路径，如 /embed/request/sr_…、/embed/credential/new。 */
    path: string
    /** 打不开时去的密钥保管应用整页路径（默认密钥保管应用首页）。 */
    fallbackPath?: string
    /** 退路那一行的文字（默认「这里打不开输入框，到密钥保管应用里填写」）。 */
    fallbackText?: string
    /** 本框对应的请求编号（sr_…）或密钥编号：结果带回的编号对不上就丢弃。新建时没有，不传。 */
    expectId?: string
    /** 框报「这一项已经不在了」（gone）时不出退路、只把码交给调用方——请求类的框由调用方收起并提示。 */
    goneHandled?: boolean
    /** 握手超时（毫秒），测试用。 */
    readyTimeoutMs?: number
  }>(),
  { fallbackPath: '/', fallbackText: '', goneHandled: false, readyTimeoutMs: 8000 },
)

const emit = defineEmits<{
  ready: []
  busy: [boolean]
  result: [{ outcome: FrameOutcome; requestId?: string; credentialId?: string; bound?: boolean; bindingId?: string; publicKey?: string; host?: string; port?: number; username?: string }]
  error: [FrameErrorCode]
  close: []
}>()

const base = ecoProductUrl('keytail')
const origin = keytailOrigin(base)
const ch = newChannel()
const { resolved: theme } = storeToRefs(useThemeStore())
const lang = computed(() => (locale.value === 'en' ? 'en' : 'zh-CN'))

// src 只在挂载时算一次：主题、语言之后经消息同步，不重载框（重载会丢掉用户已经填进去的内容）。
const src = (() => {
  if (!origin || !props.path.startsWith('/embed/')) return ''
  // path 可以自带查询参数（如 /embed/server/new?target=srv_…），与主题、语言合并成一条查询串。
  const [pathname, extra = ''] = props.path.split('?')
  const q = new URLSearchParams(extra)
  q.set('theme', theme.value)
  q.set('lang', lang.value)
  return `${origin}${pathname}?${q.toString()}#ch=${ch}`
})()
// 密钥保管应用地址不是 https（或配错了）就不出链接：退路只给一句话，不把人带到一个不可信的地址。
const fallbackUrl = origin ? `${origin}${props.fallbackPath.startsWith('/') ? props.fallbackPath : '/'}` : ''

const frameEl = ref<HTMLIFrameElement | null>(null)
const ready = ref(false)
const failed = ref(!src)
const height = ref(FRAME_MIN_HEIGHT)
let timer: ReturnType<typeof setTimeout> | undefined

function post(msg: Record<string, unknown>) {
  const win = frameEl.value?.contentWindow
  if (!win || !origin) return
  win.postMessage({ v: FRAME_PROTOCOL_VERSION, ch, ...msg }, origin)
}

function sendInit() {
  post({ type: 'init', theme: theme.value, locale: lang.value })
}

function onMessage(ev: MessageEvent) {
  const m = parseFrameMessage(ev, { origin, source: frameEl.value?.contentWindow ?? null, ch })
  if (!m) return
  switch (m.type) {
    case 'ready':
      ready.value = true
      failed.value = false
      clearTimeout(timer)
      emit('ready')
      break
    case 'size':
      height.value = clampHeight(m.height)
      break
    case 'busy':
      emit('busy', m.busy)
      break
    case 'result': {
      if (!resultMatches(m, props.expectId)) break
      const out: { outcome: FrameOutcome; requestId?: string; credentialId?: string; bound?: boolean; bindingId?: string; publicKey?: string; host?: string; port?: number; username?: string } = { outcome: m.outcome }
      // 绑定编号与公钥只用来确认「已绑定」，不往外传。
      if (m.bindingId && m.publicKey) out.bound = true
      // 运维连接（mb_ 绑定）的框要把绑定编号交给连接弹框去建连接；服务器绑定（sb_）的编号仍不往外传。
      if (m.bindingId?.startsWith('mb_')) out.bindingId = m.bindingId
      // 公钥只给阿里云一键创建换创建页地址用；三项公开信息原样往外给（保存服务器登录信息后交给 connect）。
      if (m.publicKey) out.publicKey = m.publicKey
      if (m.host) out.host = m.host
      if (m.port) out.port = m.port
      if (m.username) out.username = m.username
      if (m.requestId) out.requestId = m.requestId
      if (m.credentialId) out.credentialId = m.credentialId
      emit('result', out)
      break
    }
    case 'error':
      // 已经处理过的请求再去密钥保管应用里也无事可做：交给调用方收起，不露「到密钥保管应用里继续」。
      if (!(m.code === 'gone' && props.goneHandled)) failed.value = true
      emit('error', m.code)
      break
    case 'close':
      emit('close')
      break
  }
}

// 框每次加载完都发一次 init（框里的页面只认首个合法 init，之后的重复无害）。
function onLoad() {
  sendInit()
}

watch(theme, (v) => {
  if (ready.value) post({ type: 'theme', theme: v })
})

onMounted(() => {
  window.addEventListener('message', onMessage)
  if (src) timer = setTimeout(() => { if (!ready.value) failed.value = true }, props.readyTimeoutMs)
})
onBeforeUnmount(() => {
  window.removeEventListener('message', onMessage)
  clearTimeout(timer)
})

defineExpose({ fallbackUrl })
</script>

<template>
  <div class="ktf" :class="{ ready }" data-testid="keytail-frame">
    <div v-if="src" v-show="ready || !failed" class="ktf-box" :style="{ height: `${height}px` }">
      <iframe
        ref="frameEl"
        :src="src"
        class="ktf-iframe"
        sandbox="allow-scripts allow-same-origin allow-forms allow-popups allow-popups-to-escape-sandbox"
        referrerpolicy="no-referrer"
        :title="t('keys.frame.title')"
        @load="onLoad"
      ></iframe>
      <div v-if="!ready && !failed" class="ktf-wait" aria-live="polite">{{ t('keys.frame.loading') }}</div>
    </div>
    <p v-if="failed" class="ktf-fallback" data-testid="keytail-frame-fallback">
      <a v-if="fallbackUrl" :href="fallbackUrl" target="_blank" rel="noopener noreferrer">{{ fallbackText || t('keys.frame.fallback') }}</a>
      <template v-else>{{ fallbackText || t('keys.frame.fallback') }}</template>
    </p>
  </div>
</template>

<style scoped>
.ktf { display: flex; flex-direction: column; gap: 10px; }
.ktf-box { position: relative; transition: height .22s cubic-bezier(.22, 1, .36, 1); }
.ktf-iframe { display: block; width: 100%; height: 100%; border: 0; background: transparent; opacity: 0; transition: opacity .2s; color-scheme: normal; }
.ktf.ready .ktf-iframe { opacity: 1; }
.ktf-wait { position: absolute; inset: 0; display: grid; place-items: center; font-size: 12.5px; color: var(--ink-faint); }
.ktf-fallback { margin: 0; padding: 18px 14px; border: 1px dashed var(--line); border-radius: 10px; text-align: center; font-size: 13px; color: var(--ink-2); }
.ktf-fallback a { color: var(--azure); text-decoration: none; }
.ktf-fallback a:hover { text-decoration: underline; }
@media (prefers-reduced-motion: reduce) { .ktf-box, .ktf-iframe { transition: none; } }
</style>
