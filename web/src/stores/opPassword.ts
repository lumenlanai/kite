import { defineStore } from 'pinia'
import { t } from '../i18n'
import { ref } from 'vue'

import { getOpPwStatus, sendOpPwReset, setOpPassword, verifyOpPassword, verifyOpPwReset } from '../api/opPassword'
import { authCanResetByLogin, authResetOpPasswordByLogin } from '@lumenlanai/kite-web/auth'

// 操作密码挑战层状态：全局单例，OpPasswordDialog 绑定之。
// 高危动作触发 guardedFetch 拦到 401 op_password_required → runChallenge 打开层（无 PIN=设置 / 有 PIN=校验），
// 用户设/验通过（拿到放行窗口）→ resolve(true)，调用方重发原请求；取消 → resolve(false)。
// 安全设置页（/security，增量2余）主动改密走 runChange（mode=change，验旧→设新→确认）。
export const useOpPasswordStore = defineStore('opPassword', () => {
  const open = ref(false)
  // setup：无 PIN 引导设置；verify：已设弹校验；change：改密；reset：忘记 PIN 短信重置
  const mode = ref<'setup' | 'verify' | 'change' | 'reset'>('verify')
  const busy = ref(false)
  const errorMsg = ref('')
  const resetSending = ref(false) // reset：发码中
  const resetSent = ref(false) // reset：验证码已发送

  let resolver: ((ok: boolean) => void) | null = null

  // runChange 主动改密（安全设置页调）：打开 change 模式（验旧→设新→确认），完成 / 取消时 resolve。
  function runChange(): Promise<boolean> {
    mode.value = 'change'
    errorMsg.value = ''
    busy.value = false
    open.value = true
    return new Promise<boolean>((resolve) => {
      resolver = resolve
    })
  }

  // runChallenge 打开挑战层，返回一个在用户完成（设/验通过）或取消时 resolve 的 Promise。
  function runChallenge(hasPin: boolean): Promise<boolean> {
    // 已有未决挑战 → 复用（不叠层），拒绝重复打开。
    if (open.value && resolver) {
      return new Promise<boolean>((resolve) => {
        const prev = resolver
        resolver = (ok: boolean) => {
          prev?.(ok)
          resolve(ok)
        }
      })
    }
    mode.value = hasPin ? 'verify' : 'setup'
    errorMsg.value = ''
    busy.value = false
    open.value = true
    return new Promise<boolean>((resolve) => {
      resolver = resolve
    })
  }

  function settle(ok: boolean) {
    open.value = false
    busy.value = false
    const r = resolver
    resolver = null
    r?.(ok)
  }

  // submitSetup 首次设置操作密码（设置即得放行窗口）。
  async function submitSetup(pin: string) {
    busy.value = true
    errorMsg.value = ''
    try {
      await setOpPassword(pin)
      settle(true)
    } catch (e) {
      errorMsg.value = (e as Error).message || t('err.opPasswordStore.set')
      busy.value = false
    }
  }

  // submitVerify 校验既有操作密码。
  async function submitVerify(pin: string) {
    busy.value = true
    errorMsg.value = ''
    try {
      await verifyOpPassword(pin)
      settle(true)
    } catch (e) {
      errorMsg.value = (e as Error).message || t('err.opPasswordStore.verify')
      busy.value = false
    }
  }

  // submitChange 改密：验旧 PIN + 设新 PIN（后端 ChangePIN）。旧密码错 → relay 401，errorMsg 提示。
  async function submitChange(oldPin: string, newPin: string) {
    busy.value = true
    errorMsg.value = ''
    try {
      await setOpPassword(newPin, oldPin)
      settle(true)
    } catch (e) {
      errorMsg.value = (e as Error).message || t('err.opPasswordStore.change')
      busy.value = false
    }
  }

  // runReset 忘记操作密码 → 短信重置（校验/改密层里的「忘记」链接触发，或安全设置页）：切 reset 模式并自动发码。
  // 复用当前 resolver（若从校验挑战里切入）——重置成功即拿到放行窗口、原被门动作可继续。无 resolver（安全设置页
  // 主动重置）则新建一个。
  function runReset(): Promise<boolean> {
    mode.value = 'reset'
    errorMsg.value = ''
    busy.value = false
    resetSent.value = false
    open.value = true
    // 没有短信的部署（内网团队版）：不发码，第一步改为验证登录密码。
    if (!authCanResetByLogin()) void sendResetCode()
    if (resolver) {
      // 从已有挑战（校验层「忘记」）切入：沿用原 resolver（settle 会 resolve 原被门动作），返回也随 settle resolve 的 Promise。
      return new Promise<boolean>((resolve) => {
        const prev = resolver as (ok: boolean) => void
        resolver = (ok: boolean) => {
          prev(ok)
          resolve(ok)
        }
      })
    }
    return new Promise<boolean>((resolve) => {
      resolver = resolve
    })
  }

  // sendResetCode 发/重发短信验证码到绑定手机。
  async function sendResetCode() {
    resetSending.value = true
    errorMsg.value = ''
    try {
      await sendOpPwReset()
      resetSent.value = true
    } catch (e) {
      errorMsg.value = (e as Error).message || t('err.opPasswordStore.sendCode')
    } finally {
      resetSending.value = false
    }
  }

  // submitReset 校短信码 + 设新 PIN（后端 ResetPIN）。短信码错/过期 → relay 401，errorMsg 提示。
  async function submitReset(smsCode: string, newPin: string) {
    busy.value = true
    errorMsg.value = ''
    try {
      // 验登录密码的部署（内网团队版）：第一步收的是登录密码（暂存在 smsCode 这个位置），不是短信码。
      await (authCanResetByLogin() ? authResetOpPasswordByLogin(smsCode, newPin) : verifyOpPwReset(smsCode, newPin))
      settle(true)
    } catch (e) {
      errorMsg.value = (e as Error).message || t('err.opPasswordStore.reset')
      busy.value = false
    }
  }

  // promptForGate 由**非 REST（WS）门**触发时打开挑战层：guardedFetch 只覆盖
  // REST 401；开 shell 是 WS session.start，门失败回 session.error(op_password_required)，由 session store 调本函数
  // 弹层。先查 hasPin 定设置 / 校验模式（查不到保守按已设走校验）；已在挑战中则不叠。用户设/验通过即得放行窗口，
  // 调用者在验证成功后可按自身 requestId 重发一次；挑战层只返回是否通过，不保存业务参数。
  async function promptForGate(): Promise<boolean> {
    if (open.value) return false
    let hasPin = true
    try {
      hasPin = (await getOpPwStatus()).hasPin
    } catch {
      /* 查状态失败 → 保守走校验模式（有 PIN 者可验；无 PIN 者会得到「未设置」提示去 /security 设） */
    }
    return await runChallenge(hasPin)
  }

  // cancel 用户放弃 → resolve(false)，调用方按原始 401 提示。
  function cancel() {
    settle(false)
  }

  return {
    open,
    mode,
    busy,
    errorMsg,
    resetSending,
    resetSent,
    runChallenge,
    runChange,
    runReset,
    promptForGate,
    sendResetCode,
    submitSetup,
    submitVerify,
    submitChange,
    submitReset,
    cancel,
  }
})
