import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { h } from 'vue'
import { RouterView } from 'vue-router'
import { createKiteApp, kiteRouterOf } from '@lumenlanai/kite-web'
import { accessToken } from '@lumenlanai/kite-web/auth'
import { installUnauthorizedRedirect } from '../../kite-core/start'
import { useAuthStore } from '../../stores/auth'
import { locale, t } from '../../i18n'
import { useToasts } from '../../composables/useToast'
import UserMenu from '../../components/UserMenu.vue'
import { soloAuthProvider } from './auth'
import { soloPlugin } from './plugin'
import SoloRootDialogs from './SoloRootDialogs.vue'

vi.mock('../../api/config', async (orig) => {
  const m = await orig<typeof import('../../api/config')>()
  return { ...m, config: { ...m.config, mock: false, apiBase: '/api' } }
})

const [PW, NEW] = ['first-admin-password', 'second-admin-password']
const jwt = (sub: string) => `h.${btoa(JSON.stringify({ sub }))}.s`

it('个人版管理员登录只连自建 relay 的同源 /solo-auth：设置即登录进设备页（直接用回应里的令牌）→ 换 bearer 带 CSRF → 改密码回登录页 → 再登录；换 bearer 被拒就带「已过期」回登录页；密码不留在页面与提示里', async () => {
  // 回应照 relay 原样：错误体 {code}，成功的设置 / 改密码是 204。
  const replies: Record<string, [number, unknown][]> = {
    'GET /solo-auth/status': [[200, { initialized: false }]],
    'POST /solo-auth/setup': [[401, { code: 'setup_code_invalid' }], [200, { accessToken: jwt('adm_1'), expiresIn: 30, csrfToken: 'c1' }]],
    'POST /solo-auth/login': [[200, { accessToken: jwt('adm_1'), expiresIn: 30, csrfToken: 'c2' }]],
    'POST /solo-auth/token': [[200, { accessToken: jwt('adm_1'), expiresIn: 900 }], [403, { code: 'csrf_invalid' }]],
    'POST /solo-auth/password': [[204, null]],
  }
  const calls: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    const key = `${init.method ?? 'GET'} ${url}`
    if (!replies[key]) return new Response('{}', { status: 404 })
    calls.push(`${key} ${init.cache} [${(init.headers as Record<string, string>)['X-CSRF-Token'] ?? ''}] ${init.body ? Object.keys(JSON.parse(String(init.body))) : ''}`)
    const [status, body] = replies[key]!.shift()!
    return new Response(status === 204 ? null : JSON.stringify(body), { status })
  }))

  const app = createKiteApp({ auth: soloAuthProvider, plugins: [soloPlugin] })
  const router = kiteRouterOf(app)
  installUnauthorizedRedirect(app)
  const auth = useAuthStore()
  expect(await auth.bootstrap()).toBe(false)
  app.use(router)
  await router.push('/actions')
  expect(router.currentRoute.value.name).toBe('solo-setup')
  // 只渲染不带外壳的门页（设置、登录）；设备页这类控制台页面与本用例无关。
  mount({ render: () => h(RouterView, null, { default: ({ Component, route }: { Component: unknown; route: { meta: { gate?: true } } }) => (route.meta.gate ? [Component] : []) }) }, { attachTo: document.body, global: { plugins: [router] } })
  await flushPromises()
  const $ = <T extends HTMLElement = HTMLInputElement>(id: string) => document.querySelector<T>(`[data-testid="${id}"]`)!
  const type = (id: string, v: string) => {
    $(id).value = v
    $(id).dispatchEvent(new Event('input'))
  }
  const submit = async (id: string) => {
    $(id).closest('form')!.dispatchEvent(new Event('submit'))
    await flushPromises()
  }
  // 提交后要换页时，目标页按需加载，路由等它载入后才切过去：等路由离开当前页再断言。
  const leave = (from: string) => vi.waitUntil(() => router.currentRoute.value.name !== from, { timeout: 10_000 })
  const lastToast = () => useToasts().items.value.map((x) => [x.kind, x.message]).at(-1)

  // 设置码不对：设置码框标错并清空，两个密码也清掉；对了就已登录、进设备页。
  for (const code of ['old-code', 'new-code']) {
    for (const [id, v] of [['solo-setup-code', code], ['solo-setup-password', PW], ['solo-setup-again', PW]]) type(id!, v!)
    await submit('solo-setup-submit')
    if (code === 'old-code') expect([lastToast(), $('solo-setup-code').value, $('solo-setup-code').getAttribute('aria-invalid'), $('solo-setup-password').value]).toEqual([['error', '设置码不对，请用服务器上最近一次启动时显示的那个。'], '', 'true', ''])
  }
  await leave('solo-setup')
  expect([lastToast(), router.currentRoute.value.name, auth.user?.id]).toEqual([['success', '设置完成'], 'devices', 'adm_1'])
  // 令牌剩 30 秒：下一次取就先换；并发的两次只换一次，换来的那张之后直接用。
  expect([...(await Promise.all([accessToken(), accessToken()])), await accessToken()]).toEqual(Array(3).fill(jwt('adm_1')))

  // 头像菜单「修改登录密码」开弹框；改好后清登录态、回登录页。
  mount(SoloRootDialogs, { attachTo: document.body, global: { plugins: [router] } })
  await mount(UserMenu, { attachTo: document.body, global: { plugins: [router] } }).get('[data-testid="user-menu"]').trigger('click')
  expect($('profile-menu-entry').textContent).toBe('修改登录密码')
  $('profile-menu-entry').click()
  await flushPromises()
  for (const [id, v] of [['solo-password-old', PW], ['solo-password-new', NEW], ['solo-password-again', NEW]]) type(id!, v!)
  await submit('solo-password-submit')
  await leave('devices')
  expect([auth.user, router.currentRoute.value.name, lastToast()]).toEqual([null, 'login', ['success', '密码已修改，请重新登录']])

  // 用新密码登录回到原地址；换 bearer 时 CSRF 不对：清登录态，带「已过期」与原地址回登录页。
  await router.replace('/login?redirect=%2Fdebug%2Funavailable%3Ffrom%3Dx')
  type('solo-login-password', NEW)
  expect(document.body.innerHTML).not.toContain(NEW) // 框里有字时也不写成 HTML 属性
  await submit('solo-login-submit')
  await leave('login')
  expect([auth.user?.id, router.currentRoute.value.fullPath]).toEqual(['adm_1', '/debug/unavailable?from=x'])
  await expect(accessToken()).rejects.toThrow('csrf_invalid')
  await leave('debug-unavailable')
  expect([auth.user, router.currentRoute.value.name, router.currentRoute.value.query]).toEqual([null, 'login', { redirect: '/debug/unavailable?from=x', reason: 'expired' }])

  // 每一步恰好一次、都不缓存；设置与登录后都不再另读会话；要 CSRF 的带的是最近一次设置 / 登录回应里给的那个。
  expect(calls).toEqual([
    'GET /solo-auth/status no-store [] ', 'POST /solo-auth/setup no-store [] code,password', 'POST /solo-auth/setup no-store [] code,password',
    'POST /solo-auth/token no-store [c1] ', 'POST /solo-auth/password no-store [c1] oldPassword,newPassword',
    'POST /solo-auth/login no-store [] password', 'POST /solo-auth/token no-store [c2] ',
  ])
  // 另一张标签刚完成了设置。本页仍在设置页，410 后必须能经原守卫抵达登录页。
  replies['GET /solo-auth/status']!.push([200, { initialized: false }])
  replies['POST /solo-auth/setup']!.push([410, { code: 'setup_closed' }])
  await auth.bootstrap()
  await router.push({ name: 'solo-setup' })
  await flushPromises()
  for (const [id, value] of [['solo-setup-code', 'stale'], ['solo-setup-password', PW], ['solo-setup-again', PW]]) type(id!, value!)
  await submit('solo-setup-submit')
  await vi.waitFor(() => expect(router.currentRoute.value.name).toBe('login'))
  expect(lastToast()).toEqual(['error', t('solo.err.setupClosed')])
  expect(calls.filter(c => c.startsWith('GET /solo-auth/status'))).toHaveLength(2)

  // 退出请求由实际头像菜单发出。503 后用户留在原页，可以重试；服务端确认后才退出。
  const signIn = async () => {
    replies['POST /solo-auth/login']!.push([200, { accessToken: jwt('adm_1'), expiresIn: 900, csrfToken: 'c3' }])
    type('solo-login-password', NEW)
    await submit('solo-login-submit')
    await leave('login')
    await flushPromises()
    $('user-menu').click()
    await flushPromises()
  }
  const logout = async () => {
    document.querySelector<HTMLButtonElement>('[data-testid="user-menu-list"] .logout')!.click()
    await flushPromises()
  }
  replies['POST /solo-auth/logout'] = [[503, { code: 'request_unavailable' }], [204, null], [401, { code: 'session_invalid' }]]
  await signIn()
  const previousPath = router.currentRoute.value.fullPath
  locale.value = 'en'
  await logout()
  expect([router.currentRoute.value.fullPath, auth.user?.id, lastToast()]).toEqual([previousPath, 'adm_1', ['error', t('devices.error')]])
  expect(await accessToken()).toBe(jwt('adm_1'))
  locale.value = 'zh'
  for (const status of [204, 401]) {
    if (status !== 204) await signIn()
    await logout()
    await vi.waitFor(() => expect([router.currentRoute.value.name, auth.user]).toEqual(['login', null]))
  }
  await signIn()
  const start = calls.length
  const stale: [number, unknown] = [403, { code: 'csrf_invalid' }]
  replies['GET /solo-auth/session'] = [
    [503, { code: 'request_unavailable' }],
    [200, { actor: 'adm_1', csrfToken: 'c4' }],
    [200, { actor: 'adm_1', csrfToken: 'c5' }],
  ]
  replies['POST /solo-auth/logout'] = [[403, { code: 'origin_denied' }], stale, stale, stale, stale, [204, null]]
  // 其他拒绝、取不到新 CSRF、换过一次仍被拒，都留在原页并可手动重试。
  for (const attempts of [1, 3, 6]) {
    await logout()
    expect([calls.length - start, router.currentRoute.value.fullPath, auth.user?.id, lastToast()]).toEqual([
      attempts, previousPath, 'adm_1', ['error', t('devices.error')],
    ])
    expect(await accessToken()).toBe(jwt('adm_1'))
  }
  await logout()
  await vi.waitFor(() => expect([router.currentRoute.value.name, auth.user]).toEqual(['login', null]))
  expect(calls.slice(start)).toEqual([
    'POST /solo-auth/logout no-store [c3] ',
    'POST /solo-auth/logout no-store [c3] ', 'GET /solo-auth/session no-store [] ',
    'POST /solo-auth/logout no-store [c3] ', 'GET /solo-auth/session no-store [] ', 'POST /solo-auth/logout no-store [c4] ',
    'POST /solo-auth/logout no-store [c4] ', 'GET /solo-auth/session no-store [] ', 'POST /solo-auth/logout no-store [c5] ',
  ])
  expect(document.body.innerHTML + JSON.stringify(useToasts().items.value)).not.toMatch(new RegExp(`${PW}|${NEW}`))
  vi.unstubAllGlobals()
}, 20_000) // 四处换页各等按需加载最多 10 秒；用例上限要盖得住，超时才会报在卡住的那一步
