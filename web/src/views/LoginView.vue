<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { useAuthStore } from '../stores/auth'
import { authIssuer } from '@lumenlanai/kite-web/auth'
import { useBrowserGuard } from '../composables/useBrowserGuard'
import { isWechat } from '../util/ua'
import { t, locale } from '../i18n'
import { toastError } from '../composables/useToast'
import BrandMark from '../components/BrandMark.vue'
import SiteFooter from '../components/SiteFooter.vue'

// 登录门：未登录入口。不连 WS、不入守卫。点[以账号服务登录]走 PKCE 跳 account 统一登录页。
// reason=expired（会话过期被踢回）时给一句温和的提示，而非冷冰冰的报错。
const auth = useAuthStore()
// 账号中心域名，给页脚文案用。
const accountHost = authIssuer().host
const route = useRoute()

const expired = ref(false)
const idledOut = ref(false) // reason=idle（长时间无操作自动登出）
const busy = ref(false)

// 微信内 OAuth 降级（风险册 RK12）：微信对部分第三方 OAuth 域名做 UA 校验可能拦/异常回跳。
// 不阻断正常 OAuth（多数可走通）——只在按钮上方常驻温和提示 + 「复制链接」出口；失败 catch 再弹「浏览器打开」卡。
// redirect 经 auth.startLogin 的 sessionStorage 跨整页 bounce 保活，浏览器内登录后能续回 /invite 承接。
const inWechat = computed(() => isWechat())
const { show } = useBrowserGuard()
const linkCopied = ref(false)
function copyLink() {
  if (typeof navigator !== 'undefined' && navigator.clipboard) {
    void navigator.clipboard.writeText(location.href)
  }
  linkCopied.value = true
  setTimeout(() => (linkCopied.value = false), 1600)
}

onMounted(() => {
  expired.value = route.query.reason === 'expired'
  idledOut.value = route.query.reason === 'idle'
})

async function login() {
  if (busy.value) return
  busy.value = true
  try {
    const redirect = typeof route.query.redirect === 'string' ? route.query.redirect : undefined
    await auth.startLogin(redirect)
    // 正常会整页跳转，不会走到这里。
  } catch (e) {
    // 微信内失败 → 弹「浏览器打开」诚实降级卡（而非干瘪 error）；其它环境照常显错误（红线 G1）。
    if (inWechat.value) {
      show('oauth')
    } else {
      // 失败提示走全局浮层，登录卡里各行的位置在提示前后不变。
      toastError(e instanceof Error ? e.message : t('login.startError'))
    }
    busy.value = false
  }
}
</script>

<template>
  <div class="login">
    <div class="login__card">
      <div class="login__brand"><BrandMark :size="36" />{{ t('brand.name') }}<span v-if="locale === 'zh'" class="en">KITE</span></div>
      <p class="login__tag">{{ t('login.tag') }}</p>

      <p v-if="expired" class="login__hint login__hint--soft">{{ t('login.expired') }}</p>
      <p v-if="idledOut" class="login__hint login__hint--soft">{{ t('login.idle') }}</p>

      <!-- 微信内温和提示：登录无法继续时去浏览器打开 + 复制链接出口。 -->
      <div v-if="inWechat" class="login__wechat" data-testid="login-wechat-tip">
        <span class="login__wechat-txt">{{ t('login.wechatTip') }}</span>
        <button type="button" class="login__wechat-copy" @click="copyLink">
          {{ linkCopied ? t('browserOnly.copied') : t('browserOnly.copyLink') }}
        </button>
      </div>

      <button class="btn btn--go login__btn" :disabled="busy" @click="login">
        {{ busy ? t('login.going') : t('login.go') }}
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
  border-radius: 8px;
  padding: 8px 11px;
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
