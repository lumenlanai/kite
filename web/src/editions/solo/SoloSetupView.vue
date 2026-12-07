<script setup lang="ts">
// 个人版初始化页：部署后第一次打开网页时设管理员密码，要填服务器上给出的设置码。设置完成即登录、进设备页（接第一台电脑），这一页随之关闭。
// 密码要「再输一次」：忘了只能上服务器重设，第一次输错一个字就会被关在门外。两次不一致只标边框、「完成设置」不能点。
// 结果一律浮层提示，出错只把对应输入框的边框标成错误态（前后布局不变）。密码在请求返回后（成功失败都一样）和离开时清空。
// 背景、卡片与输入框与团队版登录页同一份（styles/authSurface.css + useAuthArt）。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import '../../styles/authSurface.css'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { useAuthStore } from '../../stores/auth'
import { useAuthArt } from '../../composables/useAuthArt'
import BrandMark from '../../components/BrandMark.vue'
import PasswordField from '../../components/PasswordField.vue'
import { SoloAuthError, soloErrorText, soloSetup } from './auth'

useAuthArt()
const router = useRouter()
const auth = useAuthStore()
const code = ref('')
const password = ref('')
const again = ref('')
const busy = ref(false)
const codeBad = ref(false)
const weak = ref(false)
const codeInput = ref<HTMLInputElement>()
const pwField = ref<InstanceType<typeof PasswordField>>()
const againField = ref<InstanceType<typeof PasswordField>>()
const lockedUntil = ref(0)
const now = ref(Date.now())
let ticker: ReturnType<typeof setInterval> | undefined

const mismatch = computed(() => again.value !== '' && again.value !== password.value)
const canSubmit = computed(() => !busy.value && lockedUntil.value <= now.value && code.value.trim() !== '' && password.value !== '' && again.value === password.value)

function clearPasswords() {
  password.value = ''
  again.value = ''
  pwField.value?.clear()
  againField.value?.clear()
}

async function submit() {
  if (!canSubmit.value) return
  busy.value = true
  const pw = password.value
  clearPasswords()
  try {
    // 与登录页同一条路：核心的登录态只在启动与回调时写入，这里自己交过去，守卫才放行。
    auth.user = (await soloSetup(code.value.trim(), pw)).user
    code.value = ''
    toast(t('solo.setup.done'), 5000, 'success')
    await router.replace({ name: 'devices' })
  } catch (e) {
    const err = e instanceof SoloAuthError ? e : new SoloAuthError('request_unavailable')
    toast(soloErrorText(err.code, err.retryAfter), 6000, 'error')
    switch (err.code) {
      case 'setup_closed':
        await router.replace({ name: 'login' })
        return
      case 'setup_code_invalid':
        codeBad.value = true
        code.value = ''
        codeInput.value?.focus()
        return
      case 'password_weak':
        weak.value = true
        pwField.value?.focus()
        return
      case 'rate_limited':
        lockedUntil.value = Date.now() + Math.max(1, err.retryAfter) * 1000
        ticker ??= setInterval(() => (now.value = Date.now()), 1000)
        return
    }
  } finally {
    busy.value = false
  }
}

onMounted(() => codeInput.value?.focus())
onBeforeUnmount(() => {
  clearPasswords()
  if (ticker) clearInterval(ticker)
})
</script>

<template>
  <div class="auth">
    <form class="auth-card" autocomplete="off" data-testid="solo-setup" @submit.prevent="submit">
      <div class="auth-brand"><BrandMark :size="32" />{{ t('brand.name') }}</div>
      <h1>{{ t('solo.setup.title') }}</h1>
      <div class="t-field">
        <label for="solo-setup-code">{{ t('solo.setup.code') }}</label>
        <input
          id="solo-setup-code"
          ref="codeInput"
          v-model="code"
          class="t-input mono"
          :class="{ bad: codeBad }"
          :aria-invalid="codeBad || undefined"
          :disabled="busy"
          autocomplete="one-time-code"
          autocapitalize="off"
          autocorrect="off"
          spellcheck="false"
          data-testid="solo-setup-code"
          @input="codeBad = false"
        />
      </div>
      <div class="t-field">
        <label for="solo-setup-pw">{{ t('solo.pw.label') }}</label>
        <PasswordField
          ref="pwField"
          v-model="password"
          look="field"
          input-id="solo-setup-pw"
          :placeholder="t('solo.pw.rule')"
          :invalid="weak"
          :disabled="busy"
          :show-label="t('solo.pw.show')"
          :hide-label="t('solo.pw.hide')"
          testid="solo-setup-password"
          @update:model-value="weak = false"
        />
      </div>
      <div class="t-field">
        <label for="solo-setup-again">{{ t('solo.pw.again') }}</label>
        <PasswordField
          ref="againField"
          v-model="again"
          look="field"
          input-id="solo-setup-again"
          :invalid="mismatch"
          :disabled="busy"
          :show-label="t('solo.pw.show')"
          :hide-label="t('solo.pw.hide')"
          testid="solo-setup-again"
        />
      </div>
      <button type="submit" class="wb-btn primary sf-go" :disabled="!canSubmit" data-testid="solo-setup-submit">
        <span :class="{ off: busy }">{{ t('solo.setup.submit') }}</span>
        <span :class="{ off: !busy }" aria-hidden="true">{{ t('solo.setup.going') }}</span>
      </button>
    </form>
  </div>
</template>

<style scoped src="./soloForm.css"></style>
