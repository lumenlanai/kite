<script setup lang="ts">
// 个人版登录页：只有一个管理员，所以只有密码一栏。忘记密码只能在服务器上重设，页面上直接写出那条命令（给部署者自己执行）。
// 结果一律浮层提示，出错只把密码框的边框标成错误态；登录过期也是进来时弹一次浮层，不在卡片里插一行（前后布局不变）。
// 背景、卡片与输入框与团队版登录页同一份（styles/authSurface.css + useAuthArt）。
// 密码只在本页的局部变量里，请求返回后（成功失败都一样）和离开时清空。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import '../../styles/authSurface.css'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { useAuthStore } from '../../stores/auth'
import { useAuthArt } from '../../composables/useAuthArt'
import BrandMark from '../../components/BrandMark.vue'
import PasswordField from '../../components/PasswordField.vue'
import { SoloAuthError, soloErrorText, soloLogin } from './auth'

const RESET_CMD = 'kite-relay admin-reset'

useAuthArt()
const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const password = ref('')
const invalid = ref(false)
const busy = ref(false)
const field = ref<InstanceType<typeof PasswordField>>()
// 锁定到这个时刻之前「登录」不能点。
const lockedUntil = ref(0)
const now = ref(Date.now())
let ticker: ReturnType<typeof setInterval> | undefined
const canSubmit = computed(() => !busy.value && lockedUntil.value <= now.value && password.value !== '')
const forgot = computed(() => t('solo.login.forgot').split('{cmd}'))

// 只回站内地址：redirect 是从地址栏来的，别被带去别的站。
function landing(): string {
  const r = route.query.redirect
  return typeof r === 'string' && r.startsWith('/') && !r.startsWith('//') ? r : '/'
}

function clear() {
  password.value = ''
  field.value?.clear()
}

async function submit() {
  if (!canSubmit.value) return
  busy.value = true
  const pw = password.value
  clear()
  try {
    // 核心的登录态只在启动与回调时写入；这里登录成功要自己交过去，守卫才放行。
    auth.user = (await soloLogin(pw)).user
    await router.replace(landing())
  } catch (e) {
    const err = e instanceof SoloAuthError ? e : new SoloAuthError('request_unavailable')
    if (err.code === 'login_locked' || err.code === 'rate_limited') {
      lockedUntil.value = Date.now() + Math.max(1, err.retryAfter) * 1000
      ticker ??= setInterval(() => (now.value = Date.now()), 1000)
    }
    if (err.code === 'login_invalid') invalid.value = true
    toast(soloErrorText(err.code, err.retryAfter), 6000, 'error')
    field.value?.focus()
  } finally {
    busy.value = false
  }
}

onMounted(() => {
  if (route.query.reason === 'expired') toast(t('solo.err.expired'), 6000, 'info')
  else if (route.query.reason === 'idle') toast(t('login.idle'), 6000, 'info')
  field.value?.focus()
})
onBeforeUnmount(() => {
  clear()
  if (ticker) clearInterval(ticker)
})
</script>

<template>
  <div class="auth">
    <form class="auth-card" autocomplete="off" data-testid="solo-login" @submit.prevent="submit">
      <div class="auth-brand"><BrandMark :size="32" />{{ t('brand.name') }}</div>
      <h1>{{ t('solo.login.title') }}</h1>
      <div class="t-field">
        <label for="solo-login-pw">{{ t('solo.pw.label') }}</label>
        <PasswordField
          ref="field"
          v-model="password"
          look="field"
          input-id="solo-login-pw"
          autocomplete="current-password"
          :invalid="invalid"
          :disabled="busy"
          :show-label="t('solo.pw.show')"
          :hide-label="t('solo.pw.hide')"
          testid="solo-login-password"
          @update:model-value="invalid = false"
        />
      </div>
      <button type="submit" class="wb-btn primary sf-go" :disabled="!canSubmit" data-testid="solo-login-submit">
        <span :class="{ off: busy }">{{ t('solo.login.submit') }}</span>
        <span :class="{ off: !busy }" aria-hidden="true">{{ t('solo.login.going') }}</span>
      </button>
      <p class="auth-foot" data-testid="solo-login-forgot">{{ forgot[0] }}<code class="sf-cmd">{{ RESET_CMD }}</code>{{ forgot[1] }}</p>
    </form>
  </div>
</template>

<style scoped src="./soloForm.css"></style>
