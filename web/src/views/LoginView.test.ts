// @vitest-environment jsdom
// 登录门：本人在账号中心断开了云鸢要写明原因、不自动连回；登录过的人掉线后不用点击就自动回去（10 分钟内最多一次）；
// 新访客与主动退出的人只看到按钮；原因槽始终在、各种模式下按钮前的结构一致（提示不占位）。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { installAuthProvider, type AuthProvider } from '@lumenlanai/kite-web/auth'
import { locale, t } from '../i18n'
import { useAuthStore } from '../stores/auth'
import LoginView from './LoginView.vue'

const login = vi.fn(async (_returnTo?: string) => {})
const auth: AuthProvider = {
  bootstrap: async () => null,
  login,
  logout: async () => {},
  accessToken: async () => '',
  issuer: () => ({ baseURL: 'https://account.test', host: 'account.test', clientId: 'kiteapp' }),
}

async function open(query: Record<string, string>) {
  const pinia = createPinia()
  installAuthProvider(auth)
  useAuthStore(pinia).useProvider(auth)
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { name: 'login', path: '/login', component: LoginView },
      { path: '/', component: { render: () => null } },
    ],
  })
  await router.push({ name: 'login', query })
  const wrapper = mount(LoginView, { global: { plugins: [pinia, router] } })
  await flushPromises()
  const hint = wrapper.find('[data-testid="login-hint"]')
  const button = wrapper.get('button.login__btn')
  return { wrapper, hint, button, card: wrapper.get('.login__card') }
}
const signedBefore = () => localStorage.setItem('kite.auth.signedIn', '1')

beforeEach(() => {
  locale.value = 'zh'
  login.mockClear()
})
afterEach(() => {
  localStorage.clear()
  sessionStorage.clear()
})

it('在账号中心断开了云鸢：写明原因，即使登录过也不自动连回，按钮照常等本人点', async () => {
  signedBefore()
  const { wrapper, hint, button } = await open({ reason: 'disconnected', redirect: '/fleet' })
  expect(hint.text()).toBe(t('login.disconnected'))
  expect([button.text(), button.attributes('disabled')]).toEqual([t('login.go'), undefined])
  expect(login).not.toHaveBeenCalled()
  await button.trigger('click')
  expect(login).toHaveBeenCalledWith('/fleet')
  wrapper.unmount()
})

it('登录过且没主动退出的人掉线后不用点击：挂载即带着原地址回登录，按钮显示忙态', async () => {
  signedBefore()
  const { wrapper, button } = await open({ reason: 'expired', redirect: '/fleet' })
  expect(login).toHaveBeenCalledTimes(1)
  expect(login).toHaveBeenCalledWith('/fleet')
  expect([button.text(), button.attributes('disabled')]).toEqual([t('login.resuming'), ''])
  wrapper.unmount()
})

it('10 分钟内已自动回去过就不再循环，只提示；新访客与主动退出后的人不自动', async () => {
  signedBefore()
  sessionStorage.setItem('kite.auth.autoResumeAt', String(Date.now() - 60_000))
  const again = await open({ reason: 'expired' })
  expect(again.hint.text()).toBe(t('login.autoFailed'))
  expect(again.button.text()).toBe(t('login.go'))
  again.wrapper.unmount()

  localStorage.clear()
  sessionStorage.clear()
  const fresh = await open({})
  expect(fresh.hint.text()).toBe('')
  expect(login).not.toHaveBeenCalled()
  fresh.wrapper.unmount()
})

it('原因槽始终存在：无原因、已断开、暂时连不上、自动回去失败四种模式下按钮前的结构一致', async () => {
  const shape = (card: { element: Element }) => [...card.element.children].map((el) => el.tagName)
  const plain = await open({})
  const disconnected = await open({ reason: 'disconnected' })
  const unreachable = await open({ reason: 'unreachable' })
  sessionStorage.setItem('kite.auth.autoResumeAt', String(Date.now()))
  signedBefore()
  const failed = await open({ reason: 'expired' })
  const modes = [plain, disconnected, unreachable, failed]
  expect(modes.map((m) => m.hint.exists())).toEqual([true, true, true, true])
  expect(new Set(modes.map((m) => shape(m.card).join())).size).toBe(1)
  expect(modes.map((m) => m.hint.classes().includes('login__hint--empty'))).toEqual([true, false, false, false])
  expect(unreachable.button.text()).toBe(t('login.retryNow'))
  modes.forEach((m) => m.wrapper.unmount())
})
