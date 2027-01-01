<script setup lang="ts">
// 操作密码挑战层：全局单例，由 useOpPasswordStore 驱动。高危动作（删机器 / 发起
// 分享）触发 relay op_password_required → guardedFetch 弹本层。无 PIN 引导设置（输入→再输一次确认），已设弹校验。
//
// 视觉 token 复用 ConfirmDialog（遮罩 / 白卡 / 圆角 / --vermilion）；窄屏 bottom-sheet、桌面居中。6 格点阵 +
// 数字键盘（同时支持物理键盘 0-9/退格），满 6 位自动提交。文案 T3 中性、无感叹号、无 emoji。
import { computed, nextTick, onBeforeUnmount, ref, watch, type ComponentPublicInstance } from 'vue'
import { storeToRefs } from 'pinia'
import { useOpPasswordStore } from '../stores/opPassword'
import { useViewport } from '../composables/useViewport'
import ReloginButton from './ReloginButton.vue'
import { useAuthStore } from '../stores/auth'
import KeyGlyph from './icons/KeyGlyph.vue'
import { t } from '../i18n'
import { authCanResetByLogin } from '@lumenlanai/kite-web/auth'

const store = useOpPasswordStore()
const auth = useAuthStore()
const { open, mode, busy, errorMsg, resetSending } = storeToRefs(store)
const { narrow } = useViewport()

const pin = ref('') // 当前输入
const firstPin = ref('') // 设置/改密/重置：待确认的新 PIN 暂存，末步比对
const oldPinCache = ref('') // 改密：第一步输入的旧 PIN 暂存，末步提交
// 忘记操作密码时验登录密码、不发短信（内网团队版）。
const teamEd = authCanResetByLogin()
const loginPw = ref('') // 团队版重置：登录密码
const smsCodeCache = ref('') // 重置：第一步输入的短信码暂存，末步随新 PIN 提交
// step：setup=enter→confirm；change=old→new→confirm；reset=sms→new→confirm；verify 不用。
const step = ref<'enter' | 'confirm' | 'old' | 'new' | 'sms'>('enter')

const KEYS = ['1', '2', '3', '4', '5', '6', '7', '8', '9', '', '0', 'del'] as const

// 标题 / 副文案按模式 + 步骤。
const title = computed(() => {
  if (mode.value === 'setup') {
    return step.value === 'enter' ? t('opPw.setupTitle') : t('opPw.confirmTitle')
  }
  if (mode.value === 'change') {
    if (step.value === 'old') return t('opPw.changeOldTitle')
    return step.value === 'new' ? t('opPw.changeNewTitle') : t('opPw.changeConfirmTitle')
  }
  if (mode.value === 'reset') {
    if (step.value === 'sms') return t(teamEd ? 'opPw.loginTitle' : 'opPw.resetSmsTitle')
    return step.value === 'new' ? t('opPw.changeNewTitle') : t('opPw.changeConfirmTitle')
  }
  return t('opPw.verifyTitle')
})
const subtitle = computed(() => {
  if (mode.value === 'setup') {
    return step.value === 'enter' ? t('opPw.setupHint') : t('opPw.confirmHint')
  }
  if (mode.value === 'change') {
    if (step.value === 'old') return t('opPw.changeOldHint')
    return step.value === 'new' ? t('opPw.changeNewHint') : t('opPw.changeConfirmHint')
  }
  if (mode.value === 'reset') {
    if (step.value === 'sms') {
      if (teamEd) return t('opPw.loginHint')
      return resetSending.value ? t('opPw.resetSending') : t('opPw.resetSmsHint')
    }
    return step.value === 'new' ? t('opPw.changeNewHint') : t('opPw.changeConfirmHint')
  }
  return t('opPw.verifyHint')
})

// 「忘记操作密码？」入口：仅在需要用旧 PIN 证明身份的态显示（校验 / 改密验旧步）。
const showForgot = computed(
  () => mode.value === 'verify' || (mode.value === 'change' && step.value === 'old'),
)
// 团队版重置的第一步：输入登录密码（不是 6 位数字）。
const loginStep = computed(() => teamEd && mode.value === 'reset' && step.value === 'sms')
function submitLogin() {
  if (!loginPw.value || busy.value) return
  smsCodeCache.value = loginPw.value
  loginPw.value = ''
  errorMsg.value = ''
  step.value = 'new'
  pin.value = ''
}
function onForgot() {
  void store.runReset()
}

function reset() {
  pin.value = ''
  firstPin.value = ''
  oldPinCache.value = ''
  smsCodeCache.value = ''
  loginPw.value = ''
  step.value = mode.value === 'change' ? 'old' : mode.value === 'reset' ? 'sms' : 'enter'
}

function press(k: string) {
  if (busy.value || loginStep.value) return
  if (k === 'del') {
    pin.value = pin.value.slice(0, -1)
    if (errorMsg.value) errorMsg.value = ''
    return
  }
  if (k === '' || pin.value.length >= 6) return
  if (errorMsg.value) errorMsg.value = ''
  pin.value += k
  if (pin.value.length === 6) void advance()
}

// advance 满 6 位后推进：校验直接提交；设置=输入→确认；改密=验旧→设新→确认。
async function advance() {
  const entered = pin.value
  await nextTick()
  if (mode.value === 'verify') {
    await store.submitVerify(entered)
    if (store.open) pin.value = '' // 失败 → 清空重来（store 已置 errorMsg）
    return
  }
  if (mode.value === 'change') {
    if (step.value === 'old') {
      oldPinCache.value = entered // 暂存旧 PIN，末步随新 PIN 一并提交给后端验旧
      step.value = 'new'
      pin.value = ''
      return
    }
    if (step.value === 'new') {
      firstPin.value = entered
      step.value = 'confirm'
      pin.value = ''
      return
    }
    // change confirm 步
    if (entered !== firstPin.value) {
      errorMsg.value = t('opPw.mismatch')
      firstPin.value = ''
      pin.value = ''
      step.value = 'new' // 新密码两次不一致 → 退回重设新密码（不必重输旧密码）
      return
    }
    await store.submitChange(oldPinCache.value, entered)
    if (store.open) reset() // 旧密码错 → 从头（store 已置 errorMsg）
    return
  }
  if (mode.value === 'reset') {
    if (step.value === 'sms') {
      smsCodeCache.value = entered // 暂存短信码，末步随新 PIN 一并交后端校验
      step.value = 'new'
      pin.value = ''
      return
    }
    if (step.value === 'new') {
      firstPin.value = entered
      step.value = 'confirm'
      pin.value = ''
      return
    }
    // reset confirm 步
    if (entered !== firstPin.value) {
      errorMsg.value = t('opPw.mismatch')
      firstPin.value = ''
      pin.value = ''
      step.value = 'new'
      return
    }
    await store.submitReset(smsCodeCache.value, entered)
    if (store.open) {
      // 短信码错 / 过期 → 退回重输短信码（新 PIN 不必重设，但短信码要重来）。
      pin.value = ''
      firstPin.value = ''
      smsCodeCache.value = ''
      step.value = 'sms'
    }
    return
  }
  // setup
  if (step.value === 'enter') {
    firstPin.value = entered
    step.value = 'confirm'
    pin.value = ''
    return
  }
  // setup confirm 步
  if (entered !== firstPin.value) {
    errorMsg.value = t('opPw.mismatch')
    reset()
    return
  }
  await store.submitSetup(entered)
  if (store.open) reset() // 失败 → 从头
}

function onCancel() {
  store.cancel()
}
// happy-dom / 老浏览器没有 showModal：退回 open 属性，内容照样可见、可点。
function showTop(el: Element | ComponentPublicInstance | null) {
  const d = el as HTMLDialogElement | null
  if (!d || d.open) return
  if (typeof d.showModal === 'function') d.showModal()
  else d.setAttribute('open', '')
}
function onBackdrop(e: MouseEvent) {
  if (e.target === e.currentTarget) onCancel()
}
function onKeydown(e: KeyboardEvent) {
  if (!open.value) return
  if (e.key === 'Escape') {
    // 只关这一层：拦下浏览器对模态框的关闭请求，否则这一层收起后，下面那个模态（例如牌堆）会接着被关掉。
    e.preventDefault()
    onCancel()
    return
  }
  if (loginStep.value) return
  if (e.key >= '0' && e.key <= '9') {
    press(e.key)
    e.preventDefault()
  } else if (e.key === 'Backspace') {
    press('del')
    e.preventDefault()
  }
}

watch(open, (o) => {
  if (o) {
    reset()
    window.addEventListener('keydown', onKeydown)
  } else {
    window.removeEventListener('keydown', onKeydown)
  }
})
// 层内切模式（如校验里点「忘记」→ reset）：重置本地步骤态到新模式起点。
watch(mode, () => {
  if (open.value) reset()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <!-- 放进顶层（模态 <dialog>）：从别的模态里触发（例如「等你决定」牌堆上的授权卡要验操作密码）时，
       这一层叠在最上面、点得到；Esc 交给下面的键盘监听统一处理，原生的 cancel 不另关。 -->
  <dialog v-if="open" :ref="showTop" class="opw-layer" @cancel.prevent>
  <div class="opw-mask" :class="{ sheet: narrow }" @click="onBackdrop">
    <div class="opw-box" :class="{ sheet: narrow }" role="dialog" aria-modal="true" :aria-label="title">
      <div class="opw-head">
        <div class="opw-title">{{ title }}</div>
        <button type="button" class="opw-x" :aria-label="t('common.cancel')" @click="onCancel">×</button>
      </div>
      <div class="opw-sub">{{ subtitle }}</div>

      <!-- 重置模式·输短信码步：重新发送入口（发码状态由 subtitle 显示）。 -->
      <div v-if="mode === 'reset' && step === 'sms' && !teamEd" class="opw-resend">
        <button type="button" class="opw-link" :disabled="resetSending" @click="store.sendResetCode()">
          {{ t('opPw.resetResend') }}
        </button>
      </div>

      <form v-if="loginStep" class="opw-login" @submit.prevent="submitLogin">
        <input v-model="loginPw" type="password" class="opw-login-in" autocomplete="current-password" :aria-label="t('opPw.loginTitle')" data-testid="op-login-password" />
        <button type="submit" class="opw-login-go" :disabled="!loginPw || busy">{{ t('opPw.loginGo') }}</button>
      </form>

      <!-- 6 格点阵：已填实心、当前位描边、未填空。 -->
      <div v-if="!loginStep" class="opw-cells" :aria-label="t('opPw.cellsAria')">
        <span
          v-for="i in 6"
          :key="i"
          class="opw-cell"
          :class="{ filled: pin.length >= i, active: pin.length === i - 1 && !busy }"
        >
          <span v-if="pin.length >= i" class="opw-dot" />
        </span>
      </div>

      <div v-if="errorMsg" class="opw-err">{{ errorMsg }}</div>
      <div v-else class="opw-err placeholder">&nbsp;</div>

      <!-- 忘记操作密码 → 短信重置（仅校验 / 改密验旧步）。 -->
      <div v-if="showForgot" class="opw-forgot">
        <ReloginButton v-if="auth.webEntry" class="opw-link" :label="t('opPw.forgotRelogin')" />
        <button v-else type="button" class="opw-link" @click="onForgot">{{ t('opPw.forgot') }}</button>
      </div>

      <!-- 数字键盘（触控 ≥44px；桌面也可用物理键盘）。 -->
      <div v-if="!loginStep" class="opw-pad">
        <button
          v-for="(k, i) in KEYS"
          :key="i"
          type="button"
          class="opw-key"
          :class="{ empty: k === '', del: k === 'del' }"
          :disabled="k === '' || busy"
          @click="press(k)"
        >
          <KeyGlyph v-if="k === 'del'" name="backspace" :size="20" />
          <span v-else>{{ k }}</span>
        </button>
      </div>
    </div>
  </div>
  </dialog>
</template>

<style scoped>
.opw-login { display: flex; flex-direction: column; gap: 10px; margin: 6px 0 2px; }
.opw-login-in { min-height: 40px; padding: 8px 12px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper, #fff); color: var(--ink); font: inherit; }
.opw-login-go { min-height: 40px; border: 0; border-radius: 10px; background: var(--azure, #2f6fd6); color: #fff; font: inherit; font-weight: 600; cursor: pointer; }
.opw-login-go:disabled { opacity: 0.5; cursor: not-allowed; }
.opw-layer {
  position: fixed;
  inset: 0;
  width: 100%;
  height: 100%;
  max-width: none;
  max-height: none;
  margin: 0;
  padding: 0;
  border: 0;
  background: transparent;
  overflow: visible;
}
.opw-layer::backdrop {
  background: transparent;
}
.opw-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-challenge);
  padding: 20px;
}
.opw-mask.sheet {
  align-items: flex-end;
  padding: 0;
}
.opw-box {
  width: min(360px, 92vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 20px 22px 22px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
}
.opw-box.sheet {
  width: 100%;
  border-radius: 16px 16px 0 0;
  padding-bottom: max(22px, env(safe-area-inset-bottom));
}
.opw-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.opw-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
}
.opw-x {
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 20px;
  line-height: 1;
  cursor: pointer;
  padding: 4px 6px;
  border-radius: 6px;
}
.opw-x:hover {
  background: var(--paper-3);
  color: var(--ink-2);
}
.opw-sub {
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 6px 0 18px;
}
.opw-cells {
  display: flex;
  gap: 10px;
  justify-content: center;
  margin-bottom: 4px;
}
.opw-cell {
  width: 40px;
  height: 48px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper);
  display: flex;
  align-items: center;
  justify-content: center;
  transition: border-color 0.16s cubic-bezier(0.22, 0.8, 0.2, 1);
}
.opw-cell.active {
  border-color: var(--azure);
  box-shadow: 0 0 0 3px var(--azure-wash);
}
.opw-cell.filled {
  border-color: var(--azure-soft);
}
.opw-dot {
  width: 11px;
  height: 11px;
  border-radius: 50%;
  background: var(--ink);
}
.opw-err {
  font-size: 12px;
  color: var(--vermilion);
  text-align: center;
  min-height: 16px;
  margin: 8px 0 14px;
  line-height: 1.4;
}
.opw-err.placeholder {
  color: transparent;
}
.opw-resend {
  text-align: center;
  margin: -8px 0 12px;
}
.opw-forgot {
  text-align: center;
  margin: 0 0 12px;
}
.opw-link {
  border: none;
  background: none;
  color: var(--azure);
  font-size: 12px;
  cursor: pointer;
  padding: 4px 6px;
}
.opw-link:hover:not(:disabled) {
  text-decoration: underline;
}
.opw-link:disabled {
  color: var(--ink-faint);
  cursor: default;
}
.opw-pad {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 8px;
}
.opw-key {
  height: 48px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper-2);
  color: var(--ink);
  font-size: 20px;
  font-family: var(--mono);
  cursor: pointer;
  display: flex;
  align-items: center;
  justify-content: center;
  transition: background 0.12s cubic-bezier(0.22, 0.8, 0.2, 1);
}
.opw-key:hover:not(:disabled) {
  background: var(--paper-3);
}
.opw-key:active:not(:disabled) {
  background: var(--azure-wash);
}
.opw-key.empty {
  border: none;
  background: none;
  cursor: default;
}
.opw-key.del {
  color: var(--ink-2);
}
.opw-key:disabled {
  cursor: default;
}
@media (prefers-reduced-motion: reduce) {
  .opw-cell,
  .opw-key {
    transition: none;
  }
}
</style>
