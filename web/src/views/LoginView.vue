<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAuthStore } from '../stores/auth'
import { authIssuer } from '@lumenlanai/kite-web/auth'
import { useBrowserGuard } from '../composables/useBrowserGuard'
import { isWechat } from '../util/ua'
import { t, locale } from '../i18n'
import { toastError } from '../composables/useToast'
import BrandMark from '../components/BrandMark.vue'
import SiteFooter from '../components/SiteFooter.vue'

// 登录门：未登录入口。不连 WS、不入守卫。点[以账号服务登录]走 PKCE 跳 account 统一登录页。
// 已登录的人打开这里：直接去 redirect（没有就去首页），不再去账号中心。
// 模式（按序判定）：reason=unreachable 暂时连不上账号中心（立即重试 + 自动重试）；disconnected 本人在账号中心
// 断开了云鸢；idle 空闲登出；此浏览器登录过且没主动退出（且 10 分钟内没自动回去过）→ 自动回去；
// 自动回去过仍落到这里 → 提示后给按钮；其余（新访客、主动退出后）只有按钮。
// 原因行是固定高度的槽位：有无内容、哪种模式，按钮与卡片的位置都不变。
const auth = useAuthStore()
// 账号中心域名，给页脚文案用。
const accountHost = authIssuer().host
const route = useRoute()
const router = useRouter()

// 「此浏览器登录过」「上次自动回去的时刻」两个标记由账号 SDK 读写（localStorage / sessionStorage），键名与之一致。
const SIGNED_IN_KEY = 'kite.auth.signedIn'
const AUTO_RESUME_KEY = 'kite.auth.autoResumeAt'
const AUTO_RESUME_WINDOW_MS = 10 * 60 * 1000
const RETRY_DELAYS_MS = [5000, 15000, 30000, 60000]

function readMark(read: () => string | null): string | null {
  try {
    return read()
  } catch {
    return null // 读不到按「没有标记」处理，退回按钮
  }
}

const reason = computed(() => (typeof route.query.reason === 'string' ? route.query.reason : ''))
const unreachable = computed(() => reason.value === 'unreachable')
const inWechat = computed(() => isWechat())

// 此浏览器能不能自动回去：登录过且没主动退出、不在微信内、10 分钟内没自动回去过（防循环）。
// auto = 现在就回去；failed = 刚自动回去过仍落在这里（提示后给按钮）；none = 只给按钮。
function resumeMode(): 'auto' | 'failed' | 'none' {
  if (['unreachable', 'disconnected', 'idle'].includes(reason.value)) return 'none'
  if (readMark(() => localStorage.getItem(SIGNED_IN_KEY)) !== '1' || inWechat.value) return 'none'
  const at = Number(readMark(() => sessionStorage.getItem(AUTO_RESUME_KEY)) ?? 0)
  return at > 0 && Date.now() - at < AUTO_RESUME_WINDOW_MS ? 'failed' : 'auto'
}
const signedIn = computed(() => auth.isAuthed)
const initialMode = signedIn.value ? 'none' : resumeMode()
const busy = ref(initialMode === 'auto')
const resuming = ref(initialMode === 'auto') // 自动回去中：按钮显示「正在回到云鸢…」
const autoFailed = ref(initialMode === 'failed')
const retrying = ref(false)

// 原因槽：始终渲染、固定高度，有无内容都不挪动按钮。
const hint = computed(() => {
  if (unreachable.value) return t('login.unreachable')
  if (reason.value === 'disconnected') return t('login.disconnected')
  if (reason.value === 'idle') return t('login.idle')
  return autoFailed.value ? t('login.autoFailed') : ''
})
const buttonLabel = computed(() => {
  if (unreachable.value) return t('login.retryNow')
  if (resuming.value) return t('login.resuming')
  return busy.value ? t('login.going') : t('login.go')
})
const buttonDisabled = computed(() => (unreachable.value ? retrying.value : busy.value))

// 微信内 OAuth 降级（风险册 RK12）：微信对部分第三方 OAuth 域名做 UA 校验可能拦/异常回跳。
// 不阻断正常 OAuth（多数可走通）——只在按钮上方常驻温和提示 + 「复制链接」出口；失败 catch 再弹「浏览器打开」卡。
// redirect 经 auth.startLogin 的 sessionStorage 跨整页 bounce 保活，浏览器内登录后能续回 /invite 承接。
const { show } = useBrowserGuard()
const linkCopied = ref(false)
function copyLink() {
  if (typeof navigator !== 'undefined' && navigator.clipboard) {
    void navigator.clipboard.writeText(location.href)
  }
  linkCopied.value = true
  setTimeout(() => (linkCopied.value = false), 1600)
}

function stampAutoResume() {
  try {
    sessionStorage.setItem(AUTO_RESUME_KEY, String(Date.now()))
  } catch {
    /* 写不进去：最坏下次还会自动回去一次 */
  }
}

function redirectOf(): string | undefined {
  const r = route.query.redirect
  if (typeof r !== 'string' || !r.startsWith('/') || r.startsWith('//')) return undefined
  try {
    // 浏览器把反斜杠当斜杠、忽略制表与换行：按它的解析结果核对一遍仍是本站。
    if (new URL(r, location.origin).origin !== location.origin) return undefined
  } catch {
    return undefined
  }
  const name = router.resolve(r).name
  return name === 'login' || name === 'callback' ? undefined : r
}

watch(signedIn, (yes) => {
  if (yes) void router.replace(redirectOf() ?? '/')
}, { immediate: true })

async function login(auto = false) {
  if (busy.value && !auto) return
  busy.value = true
  try {
    if (auto) stampAutoResume()
    await auth.startLogin(redirectOf())
    // 正常会整页跳转，不会走到这里。
  } catch (e) {
    // 微信内失败 → 弹「浏览器打开」诚实降级卡（而非干瘪 error）；其它环境照常显错误（红线 G1）。
    if (inWechat.value) {
      show('oauth')
    } else {
      // 失败提示走全局浮层，登录卡里各行的位置在提示前后不变。
      toastError(e instanceof Error ? e.message : t('login.startError'))
    }
    if (auto) autoFailed.value = true
    resuming.value = false
    busy.value = false
  }
}

// 暂时连不上账号中心：立即重试，也按 5s、15s、30s、60s（此后每 60s）自动重试；成功就回原地址。
let retryTimer: ReturnType<typeof setTimeout> | undefined
let attempt = 0
async function retry() {
  if (retrying.value) return
  retrying.value = true
  let ok = false
  try {
    ok = await auth.retryBootstrap()
  } finally {
    retrying.value = false
  }
  if (ok) {
    await router.replace(redirectOf() ?? '/')
    return
  }
  if (auth.unreachable) return
  // 连上了但没有会话：落回普通登录门（可能写明「已断开」），登录过的照常自动回去。
  await router.replace({ name: 'login', query: { ...route.query, reason: auth.loginReason || undefined } })
  if (resumeMode() === 'auto') {
    resuming.value = true
    void login(true)
  }
}
function scheduleRetry() {
  clearTimeout(retryTimer)
  if (!unreachable.value) return
  retryTimer = setTimeout(async () => {
    await retry()
    attempt++
    scheduleRetry()
  }, RETRY_DELAYS_MS[Math.min(attempt, RETRY_DELAYS_MS.length - 1)])
}

function onButton() {
  if (unreachable.value) void retry()
  else void login()
}

onMounted(() => {
  if (signedIn.value) return
  if (initialMode === 'auto') void login(true)
  else scheduleRetry()
})
onUnmounted(() => clearTimeout(retryTimer))
</script>

<template>
  <div v-if="!signedIn" class="login">
    <div class="login__card">
      <div class="login__brand"><BrandMark :size="36" />{{ t('brand.name') }}<span v-if="locale === 'zh'" class="en">KITE</span></div>
      <p class="login__tag">{{ t('login.tag') }}</p>

      <!-- 原因槽：始终在、固定高度（无内容时隐藏占位），出现 / 消失都不挪动按钮。 -->
      <p class="login__hint login__hint--soft" :class="{ 'login__hint--empty': !hint }" data-testid="login-hint">{{ hint }}</p>

      <!-- 微信内温和提示：登录无法继续时去浏览器打开 + 复制链接出口。 -->
      <div v-if="inWechat" class="login__wechat" data-testid="login-wechat-tip">
        <span class="login__wechat-txt">{{ t('login.wechatTip') }}</span>
        <button type="button" class="login__wechat-copy" @click="copyLink">
          {{ linkCopied ? t('browserOnly.copied') : t('browserOnly.copyLink') }}
        </button>
      </div>

      <button class="btn btn--go login__btn" :disabled="buttonDisabled" @click="onButton">
        {{ buttonLabel }}
      </button>

      <p class="login__foot">{{ t('login.foot', { host: accountHost }) }}</p>
    </div>
    <!-- 备案号页脚：gate 页独立渲染分支，须自带页脚才符「任意页（含 /login）可见」。 -->
    <SiteFooter />
  </div>
</template>

<style scoped>
.login {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--paper);
  padding: 24px;
}
.login__card {
  width: 100%;
  max-width: 360px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 40px 36px 30px;
  /* 牵线母题：卡顶一道长空青细线，呼应「牵一根线」的产品意象（非居中渐变 hero）。 */
  border-top: 2px solid var(--azure);
}
.login__brand {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  font-weight: 600;
  font-size: 22px;
  letter-spacing: 0.01em;
}
.login__brand .en {
  color: var(--ink-faint);
  font-weight: 500;
  font-size: 12px;
  letter-spacing: 0.16em;
  margin-left: 8px;
}
.login__tag {
  margin-top: 8px;
  font-size: 13px;
  color: var(--ink-2);
}
.login__hint {
  margin-top: 18px;
  font-size: 12.5px;
  line-height: 1.5;
  border-radius: 8px;
  padding: 8px 11px;
  /* 固定占两行高：原因出现 / 消失、换哪种原因，按钮与卡片都不动。 */
  box-sizing: border-box;
  min-height: 56px;
}
.login__hint--empty {
  visibility: hidden;
}
.login__hint--soft {
  color: var(--gold-ink);
  background: var(--gold-wash);
  border: 1px solid var(--gold-line);
}
/* 微信内温和提示：金 wash「注意」语义 + 复制链接出口。 */
.login__wechat {
  margin-top: 18px;
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
  padding: 9px 11px;
  border: 1px solid var(--gold-line);
  background: var(--gold-wash);
  border-radius: 8px;
}
.login__wechat-txt {
  flex: 1;
  min-width: 0;
  font-size: 12px;
  color: var(--gold-ink);
  line-height: 1.5;
}
.login__wechat-copy {
  flex: none;
  min-height: 32px;
  font-size: 12px;
  color: var(--azure);
  background: var(--paper-2);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.login__btn {
  margin-top: 26px;
  width: 100%;
  justify-content: center;
}
.btn--go {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.btn--go:hover:not(:disabled) {
  background: var(--azure-strong);
}
.btn:disabled {
  opacity: 0.6;
  cursor: default;
}
.login__foot {
  margin-top: 16px;
  font-size: 11.5px;
  color: var(--ink-faint);
  line-height: 1.6;
}
</style>
