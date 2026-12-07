<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useAuthStore } from '../stores/auth'
import { assertNoTokenLeak } from '../util/assertNoTokenLeak'
import { t, locale } from '../i18n'

// OAuth 回调：account 授权后带 code+state 回跳本页。换 token 成功 → 落地控制台并连 WS（守卫放行）；
// 失败 → 露出错误 + 返回登录入口。redirect_uri 一律 origin + '/callback'（SDK 内固定）。
const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

const status = ref<'pending' | 'fail'>('pending')
const error = ref('')

onMounted(async () => {
  // dev 守卫：PKCE 回跳应只含 code/state，绝不含 access_token/refresh_token/id_token。
  // 真泄露（误用 implicit 流 / 配错 response_type）时在开发期当场告警，不静默。生产构建剔除。
  if (import.meta.env.DEV && !assertNoTokenLeak(window.location.href)) {
    console.error('[安全] OAuth 回跳 URL/hash 含令牌片段——PKCE 不应把 token 经 URL 暴露，请检查 response_type') // i18n-allow: console 诊断，不上界面
  }
  const code = String(route.query.code || '')
  const state = String(route.query.state || '')
  const errParam = String(route.query.error || '')
  if (errParam) {
    error.value = t('callback.errNoAuth')
    status.value = 'fail'
    return
  }
  if (!code || !state) {
    error.value = t('callback.errBadLink')
    status.value = 'fail'
    return
  }
  try {
    const target = await auth.handleCallback(code, state)
    router.replace(target)
  } catch (e) {
    error.value = e instanceof Error ? e.message : t('callback.errGeneric')
    status.value = 'fail'
  }
})
</script>

<template>
  <div class="cb">
    <div class="cb__card">
      <template v-if="status === 'pending'">
        <div class="cb__brand">{{ t('brand.name') }}<span v-if="locale === 'zh'" class="en">KITE</span></div>
        <p class="cb__sub">{{ t('callback.pending') }}</p>
      </template>
      <template v-else>
        <div class="cb__brand">{{ t('brand.name') }}<span v-if="locale === 'zh'" class="en">KITE</span></div>
        <p class="cb__err">{{ error }}</p>
        <button class="btn" @click="router.replace('/login')">{{ t('callback.back') }}</button>
      </template>
    </div>
  </div>
</template>

<style scoped>
.cb {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--paper);
  padding: 24px;
}
.cb__card {
  width: 100%;
  max-width: 360px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-top: 2px solid var(--azure);
  border-radius: 14px;
  padding: 40px 36px 30px;
  text-align: center;
}
.cb__brand {
  font-weight: 600;
  font-size: 22px;
  letter-spacing: 0.01em;
}
.cb__brand .en {
  color: var(--ink-faint);
  font-weight: 500;
  font-size: 12px;
  letter-spacing: 0.16em;
  margin-left: 8px;
}
.cb__sub {
  margin-top: 14px;
  font-size: 13px;
  color: var(--ink-2);
}
.cb__err {
  margin: 18px 0;
  font-size: 12.5px;
  color: var(--vermilion);
}
</style>
