// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installAuthProvider } from '@lumenlanai/kite-web/auth'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { config } from '../api/config'
import { locale } from '../i18n'
import { installTestSession } from '../test/auth.fixture'
import { useInstallCommand } from '../composables/useInstallCommand'
import DeviceActivate from './DeviceActivate.vue'
import OnboardModal from './OnboardModal.vue'

// 单人版两处「添加电脑」入口：命令自带接入码、只请求 install-codes 与进度；提示出现前后布局不变。
const CODES = { code: 'K1', command: 'sh1', commands: { linux: 'sh1', macos: 'sh1', windows: 'ps1' }, expiresAt: 0, expiresInSec: 900 }
const MACHINE = { machineId: 'm', token: 't', install: 'old-sh', installPs1: 'old-ps', baseUrl: '' }
let calls: string[]
let pinia: ReturnType<typeof createPinia>
let release: () => void
let progress: { status: number; body: unknown }[] // 进度请求依次得到这些回复，用完重复最后一个
// 各入口挂出的包装器类型不同，这里只用它们共有的 find / unmount
type W = VueWrapper<any>
let mounted: W[]
function stubFetch() {
  const hold = new Promise<void>((r) => (release = r))
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    calls.push(`${init?.method ?? 'GET'} ${url}`)
    await hold
    const r = url.endsWith('/progress') ? (progress.length > 1 ? progress.shift()! : progress[0]) : { status: 201, body: url.endsWith('/install-codes') ? CODES : MACHINE }
    return { ok: r.status < 400, status: r.status, json: async () => r.body, text: async () => JSON.stringify(r.body) }
  }))
}
const setCap = (on: boolean) => installPluginHooks(on ? [{ id: 'solo', caps: { enrollByCode: true } }] : [])
// 根下全部元素的「标签名 + class」；状态（高亮、色调）不算结构。
const shape = (root: Element) => [...root.querySelectorAll('*')].map((e) => `${e.tagName}.${e.className.toString().replace(/\b(active|done|idle|busy|ok|warn)\b/g, '').trim()}`)
const track = <T extends W>(w: T) => (mounted.push(w), w)
const mountModal = () => track(mount(OnboardModal, { props: { open: true }, global: { plugins: [pinia] } }))
const issues = () => calls.filter((c) => c === 'POST /api/install-codes').length
const cmd = (w: W) => w.find('[data-testid="install-cmd"]').text()
const body = (w: W) => w.find('[data-testid="install-dialog-body"]').element
const status = (w: W) => w.find('[data-testid="install-status-text"]').text()
const copyOff = (w: W) => w.find('[data-testid="install-copy"]').attributes('disabled')

beforeEach(() => {
  calls = []
  mounted = []
  progress = [{ status: 200, body: { state: 'waiting' } }]
  locale.value = 'zh'
  pinia = createPinia()
  setActivePinia(pinia)
  installAuthProvider({ bootstrap: async () => null, login: async () => {}, logout: async () => {}, accessToken: async () => 't' })
  stubFetch()
  config.mock = false
  setCap(true)
})
afterEach(() => {
  mounted.forEach((w) => w.unmount())
  useInstallCommand().consume()
  setCap(false)
  window.innerWidth = 1024
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

it('空设备页（单人版）：请求 install-codes 与进度，没有手动输码入口', async () => {
  const w = track(mount(DeviceActivate, { global: { plugins: [pinia] } }))
  release()
  await flushPromises()
  expect([calls, w.find('.wizard-link').exists(), cmd(w)]).toEqual([['POST /api/install-codes', 'POST /api/install-codes/progress'], false, 'sh1'])
})

it('空设备页（非单人版）：仍走 /machines，仍有手动输码入口', async () => {
  setCap(false)
  const w = track(mount(DeviceActivate, { global: { plugins: [pinia] } }))
  release()
  await flushPromises()
  expect([calls, w.find('.wizard-link').exists()]).toEqual([['POST /api/machines'], true])
})

it.each([true, false])('受限登录里的添加电脑与空设备页（单人版 %s）：不发请求，只给「重新登录后办理」；换到普通票才取命令', async (solo) => {
  setCap(solo)
  const session = installTestSession(true)
  release()
  for (const w of [mountModal(), track(mount(DeviceActivate, { global: { plugins: [pinia] } }))]) {
    await flushPromises()
    expect([calls, w.findAll('[data-testid="relogin"]').length, w.find('[data-testid="install-cmd"]').exists()]).toEqual([[], 1, false])
  }
  session.renew(false)
  await flushPromises()
  expect(calls[0]).toBe(solo ? 'POST /api/install-codes' : 'POST /api/machines')
  expect(mounted.some((w) => w.find('[data-testid="relogin"]').exists())).toBe(false)
})

it('添加电脑弹框（单人版）：一个步骤、无编号、无信任步骤，状态条在底部固定区，没有分享', async () => {
  window.innerWidth = 500
  const w = mountModal()
  release()
  await flushPromises()
  expect([
    calls.filter((c) => !c.endsWith('/progress')),
    w.findAll('[data-testid="install-step"]').length,
    w.find('[data-testid="install-step-title"]').text(),
    w.find('[data-testid="enroll-share"]').exists(),
    w.find('[data-testid="install-dialog-foot"] [data-testid="install-status"]').exists(),
  ]).toEqual([['POST /api/install-codes'], 1, '安装并接入', false, true])
})

it('生成中 → 可用：弹框里的元素与位置不变，只换文字', async () => {
  const w = mountModal()
  await flushPromises()
  const before = shape(w.element)
  expect(cmd(w)).toBe('生成中…')
  release()
  await flushPromises()
  expect([shape(w.element), cmd(w)]).toEqual([before, 'sh1'])
})

it('进度 installing → connected：状态条换成已接入并带「查看这台电脑」，命令框为「这条命令已用过」、复制禁用', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  progress = [{ status: 200, body: { state: 'installing' } }, { status: 200, body: { state: 'connected', machineId: 'm1', machineName: 'PC-1' } }]
  const w = mountModal()
  release()
  await flushPromises()
  const before = shape(body(w))
  expect([w.find('[data-testid="install-status"]').attributes('data-state'), cmd(w), copyOff(w)]).toEqual(['installing', 'sh1', undefined])
  vi.advanceTimersByTime(3000)
  await flushPromises()
  expect([shape(body(w)), w.find('.is-name').text(), w.find('.is-link').text(), cmd(w), copyOff(w)]).toEqual([before, 'PC-1', '查看这台电脑', '这条命令已用过', ''])
  w.find('.is-link').trigger('click')
  expect(w.emitted('close')?.length).toBe(1)
})

it('有效期倒计时到 0：立即查一次进度，服务端说过期才换成「请先重新生成命令」；点重新生成签发一次', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  progress = [{ status: 200, body: { state: 'waiting' } }, { status: 200, body: { state: 'expired' } }]
  const w = mountModal()
  release()
  await flushPromises()
  const before = shape(body(w))
  vi.advanceTimersByTime(900_000)
  await flushPromises()
  expect([shape(body(w)), cmd(w), copyOff(w), status(w)]).toEqual([before, '请先重新生成命令', '', '这条命令已过期，请重新生成'])
  progress = [{ status: 200, body: { state: 'waiting' } }]
  await w.find('[data-testid="install-regenerate"]').trigger('click')
  await flushPromises()
  expect([issues(), cmd(w)]).toEqual([2, 'sh1'])
})

it('进度请求连续 3 次 503：状态条为「暂时查不到进度」，之后一次 200 恢复', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  progress = [503, 503, 503, 200].map((status) => (status === 200 ? { status, body: { state: 'waiting' } } : { status, body: { error: 'store_unavailable' } }))
  const w = mountModal()
  release()
  await flushPromises()
  for (const wait of [3000, 6000]) {
    expect(status(w)).toBe('等你在那台电脑上执行命令')
    vi.advanceTimersByTime(wait)
    await flushPromises()
  }
  expect(status(w)).toBe('暂时查不到进度，会自动重试')
  vi.advanceTimersByTime(12_000)
  await flushPromises()
  expect(status(w)).toBe('等你在那台电脑上执行命令')
})
