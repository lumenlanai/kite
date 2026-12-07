<script setup lang="ts">
// 修改登录密码（头像菜单打开）：原生 <dialog>，与密钥填写框同一种遮罩与卡片；正在提交时 Esc、点遮罩、×、「取消」一律不理。
// 成功后服务端已撤销全部网页会话：清掉登录态、去登录页、浮层说一句。结果一律浮层提示，出错只把对应输入框标成错误态。
// 三个密码只在本组件的局部变量里，请求返回后（成功失败都一样）和关框时清空。输入框与登录页同一种（团队版的 .t-field / .t-input）。
import '../../styles/authSurface.css'
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { useAuthStore } from '../../stores/auth'
import PasswordField from '../../components/PasswordField.vue'
import { SoloAuthError, soloChangePassword, soloErrorText } from './auth'

const emit = defineEmits<{ close: [] }>()
const router = useRouter()

const oldPw = ref('')
const newPw = ref('')
const again = ref('')
const busy = ref(false)
const oldBad = ref(false)
const weak = ref(false)
const lockedUntil = ref(0)
const now = ref(Date.now())
let ticker: ReturnType<typeof setInterval> | undefined
const oldField = ref<InstanceType<typeof PasswordField>>()
const newField = ref<InstanceType<typeof PasswordField>>()
const againField = ref<InstanceType<typeof PasswordField>>()

const mismatch = computed(() => again.value !== '' && again.value !== newPw.value)
const canSubmit = computed(() => !busy.value && lockedUntil.value <= now.value && oldPw.value !== '' && newPw.value !== '' && again.value === newPw.value)

const dialog = ref<HTMLDialogElement>()
function clearAll() {
  oldPw.value = ''
  newPw.value = ''
  again.value = ''
  for (const f of [oldField, newField, againField]) f.value?.clear()
}
function close() {
  if (!busy.value) emit('close')
}
function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) close()
}
let leaving = false
function onNativeClose() {
  if (leaving) return
  if (busy.value) dialog.value?.showModal?.()
  else emit('close')
}

async function submit() {
  if (!canSubmit.value) return
  busy.value = true
  const [o, n] = [oldPw.value, newPw.value]
  clearAll()
  try {
    await soloChangePassword(o, n)
    useAuthStore().markUnauthed()
    busy.value = false
    emit('close')
    toast(t('solo.pw.done'), 6000, 'success')
    await router.replace({ name: 'login' })
  } catch (e) {
    busy.value = false
    const err = e instanceof SoloAuthError ? e : new SoloAuthError('request_unavailable')
    // 会话已失效：核心已经转去登录页（带过期提示），这里只关框。
    if (err.code === 'session_invalid' || err.code === 'csrf_invalid') return emit('close')
    toast(soloErrorText(err.code, err.retryAfter), 6000, 'error')
    if (err.code === 'login_invalid') {
      oldBad.value = true
      oldField.value?.focus()
    } else if (err.code === 'password_weak') {
      weak.value = true
      newField.value?.focus()
    } else if (err.code === 'login_locked' || err.code === 'rate_limited') {
      lockedUntil.value = Date.now() + Math.max(1, err.retryAfter) * 1000
      ticker ??= setInterval(() => (now.value = Date.now()), 1000)
    }
  }
}

let opener: HTMLElement | null = null
onMounted(() => {
  opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
  dialog.value?.showModal?.()
  oldField.value?.focus()
})
onBeforeUnmount(() => {
  clearAll()
  if (ticker) clearInterval(ticker)
  leaving = true
  if (dialog.value?.open) dialog.value.close?.()
  if (opener?.isConnected) opener.focus()
})
</script>

<template>
  <Teleport to="body">
    <dialog ref="dialog" class="spd" aria-labelledby="spd-t" data-testid="solo-password-dialog" @cancel.prevent="close" @close="onNativeClose" @click="onBackdrop">
      <form class="spd-card" autocomplete="off" @submit.prevent="submit">
        <header class="spd-head">
          <h2 id="spd-t">{{ t('solo.pw.change') }}</h2>
          <button type="button" class="spd-x" :aria-label="t('common.close')" :disabled="busy" data-testid="solo-password-close" @click="close">
            <i class="wb-ico" style="--src: url(/icons/wb/close.svg)" aria-hidden="true"></i>
          </button>
        </header>
        <div class="t-field">
          <label for="spd-old">{{ t('solo.pw.old') }}</label>
          <PasswordField
            ref="oldField"
            v-model="oldPw"
            look="field"
            input-id="spd-old"
            autocomplete="current-password"
            :invalid="oldBad"
            :disabled="busy"
            :show-label="t('solo.pw.show')"
            :hide-label="t('solo.pw.hide')"
            testid="solo-password-old"
            @update:model-value="oldBad = false"
          />
        </div>
        <div class="t-field">
          <label for="spd-new">{{ t('solo.pw.new') }}</label>
          <PasswordField
            ref="newField"
            v-model="newPw"
            look="field"
            :placeholder="t('solo.pw.rule')"
            input-id="spd-new"
            :invalid="weak"
            :disabled="busy"
            :show-label="t('solo.pw.show')"
            :hide-label="t('solo.pw.hide')"
            testid="solo-password-new"
            @update:model-value="weak = false"
          />
        </div>
        <div class="t-field">
          <label for="spd-again">{{ t('solo.pw.newAgain') }}</label>
          <PasswordField
            ref="againField"
            v-model="again"
            look="field"
            input-id="spd-again"
            :invalid="mismatch"
            :disabled="busy"
            :show-label="t('solo.pw.show')"
            :hide-label="t('solo.pw.hide')"
            testid="solo-password-again"
          />
        </div>
        <div class="spd-foot">
          <button type="button" class="wb-btn" :disabled="busy" data-testid="solo-password-cancel" @click="close">{{ t('solo.pw.cancel') }}</button>
          <button type="submit" class="wb-btn primary spd-save" :disabled="!canSubmit" data-testid="solo-password-submit">
            <span :class="{ off: busy }">{{ t('solo.pw.submit') }}</span>
            <span :class="{ off: !busy }" aria-hidden="true">{{ t('solo.pw.going') }}</span>
          </button>
        </div>
      </form>
    </dialog>
  </Teleport>
</template>

<style scoped>
/* 与密钥填写框同一个遮罩与卡片。 */
.spd { position: fixed; inset: 0; width: 100vw; height: 100vh; max-width: none; max-height: none; margin: 0; padding: 0; border: 0; background: transparent; color: var(--ink); display: grid; place-items: center; }
.spd:not([open]) { display: none; }
.spd:focus { outline: none; }
.spd::backdrop { background: rgba(var(--mask-rgb), .32); backdrop-filter: blur(2px); animation: spd-fade .2s both; }
.spd-card { box-sizing: border-box; display: flex; flex-direction: column; gap: 12px; width: min(440px, calc(100vw - 32px)); max-height: calc(100vh - 48px); overflow: auto; padding: 18px 22px 16px; border-radius: 14px; background: var(--paper-2); box-shadow: 0 24px 64px rgba(var(--shadow-rgb), .22); animation: spd-pop .38s cubic-bezier(.34, 1.56, .64, 1) both; }
@keyframes spd-fade { from { opacity: 0; } }
@keyframes spd-pop { from { opacity: 0; transform: translateY(8px) scale(.96); } }
.spd-head { display: flex; align-items: center; gap: 8px; }
h2 { flex: 1; min-width: 0; margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.spd-x { display: grid; place-items: center; width: 28px; height: 28px; border: 0; border-radius: 7px; background: none; color: var(--ink-faint); cursor: pointer; }
.spd-x:hover:not(:disabled) { background: var(--paper-3); color: var(--ink); }
.spd-x:disabled { opacity: .4; cursor: not-allowed; }
.spd-x .wb-ico { width: 14px; height: 14px; }
.spd-card .t-field { margin-bottom: 0; }
.spd-foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
.spd-save { display: inline-grid; }
.spd-save > span { grid-area: 1 / 1; text-align: center; white-space: nowrap; }
.off { visibility: hidden; }
@media (prefers-reduced-motion: reduce) { .spd-card, .spd::backdrop { animation: none; } }
</style>
