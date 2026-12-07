import { vi } from 'vitest'
import { defineComponent, h, nextTick } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import type { UiPrefsChange, UiPrefsView } from '../api/uiPrefs'
import * as api from '../api/uiPrefs'
import { useConsentStore } from '../stores/consent'
import type { Component } from 'vue'
import { useAuthStore } from '../stores/auth'
import { useUiModeStore } from '../stores/uiMode'
import { useUiModeGate } from './useUiModeGate'

// 服务端那一份账号偏好：按 PUT 体里带的字段改、版本号 +1，形状取自 relay 的 ui-prefs 回包。
export const puts: UiPrefsChange[] = []

// 与 ConsoleShell 同一接法：身份选择框由 focusGateVisible 控制，使用方式选择框由 gateVisible 控制。
function hostFor(FocusGate: Component) {
  return defineComponent({
    setup() {
      const gate = useUiModeGate(() => 'home')
      return () => [gate.focusGateVisible.value ? h(FocusGate) : null, gate.gateVisible.value ? h('div', { 'data-testid': 'ui-mode-gate' }) : null]
    },
  })
}

export async function openUiModeGate(prefs: Partial<UiPrefsView>, focusGate: Component) {
  let server: UiPrefsView = { uiMode: null, focus: null, revision: 0, setBy: '', ...prefs }
  vi.spyOn(api, 'getUiPrefs').mockImplementation(async () => ({ ...server }))
  vi.spyOn(api, 'setUiPrefs').mockImplementation(async change => {
    puts.push(change)
    server = { ...server, ...change, revision: server.revision + 1, setBy: 'user' }
    return { ...server }
  })
  puts.length = 0
  setActivePinia(createPinia())
  useConsentStore().$patch({ loaded: true, agreed: { privacy: 'v1', terms: 'v1' } })
  useAuthStore().user = { id: 'u_1', name: 'Test User' } as never
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:p(.*)*', component: { render: () => null } }] })
  await router.push('/')
  const wrapper = mount(hostFor(focusGate), { global: { plugins: [router], stubs: { teleport: true } } })
  await useUiModeStore().load()
  await flushPromises()
  await nextTick()
  return { wrapper, router }
}
