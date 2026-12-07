import { computed, type ComputedRef } from 'vue'
import { useRouter } from 'vue-router'
import { config } from '../api/config'
import { useAuthStore } from '../stores/auth'
import { useConsentStore } from '../stores/consent'
import { useUiModeStore } from '../stores/uiMode'
import { useFocusStore } from '../stores/focus'

// 「使用方式」相关的两个全局判断，App.vue 用：
//   · active：要不要去读 / 维护账号的使用方式。已登录；开发预览（mock）没有登录用户，也照样走一遍。
//   · gateVisible：首次登录的选择框此刻该不该在屏上。次序是 同意协议 → 选使用方式 → 新手引导：
//     读到了且账号还没选过（读不到不弹）、协议页上不弹、协议同意门还没过时不弹（mock 不弹协议门，直接弹）。
export function useUiModeGate(routeName: () => unknown): {
  active: ComputedRef<boolean>
  consentGateVisible: ComputedRef<boolean>
  gateVisible: ComputedRef<boolean>
  focusGateVisible: ComputedRef<boolean>
} {
  const auth = useAuthStore()
  const consent = useConsentStore()
  const hasPolicyPage = useRouter().hasRoute('policy')
  const uiMode = useUiModeStore()
  const active = computed(() => auth.isAuthed || (import.meta.env.DEV && config.mock))
  const focus = useFocusStore()
  const consentGateVisible = computed(() =>
    hasPolicyPage && auth.isAuthed && !config.mock && consent.needsConsent && routeName() !== 'policy',
  )
  const consentPassed = computed(() => !hasPolicyPage || config.mock || (consent.loaded && !consent.needsConsent))
  const gateVisible = computed(() => {
    if (!active.value || !uiMode.needsChoice || focus.needsChoice || routeName() === 'policy') return false
    return consentPassed.value
  })
  // 身份选择在使用方式之前（CZ0 原型）：同意协议 → 选身份 →（开发者 / 跳过）选使用方式 → 新手引导。
  const focusGateVisible = computed(() => active.value && focus.needsChoice && routeName() !== 'policy' && consentPassed.value)
  return { active, consentGateVisible, gateVisible, focusGateVisible }
}
