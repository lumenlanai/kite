// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { UiPrefsApiError, type UiPrefsChange, type UiPrefsView } from '../api/uiPrefs'
import { locale, setLocale } from '../i18n'
import { useUiModeStore } from './uiMode'

// 界面语言记在账号偏好里（ui_prefs.locale）：切语言写回账号，首次登录账号里没有就把识别出的语言写一次，账号里有值以账号为准。
// 假服务端只在内存里记一份，按真实形态回 { uiMode, locale, revision, setBy }。
const api = vi.hoisted(() => ({ getUiPrefs: vi.fn(), setUiPrefs: vi.fn() }))
vi.mock('../api/uiPrefs', async (orig) => ({ ...(await orig<typeof import('../api/uiPrefs')>()), ...api }))

let server: UiPrefsView
let puts: UiPrefsChange[]
// 每个 store 里都挂着监听语言的 watch；用完要卸掉，不然上一个 store 会对后面的 setLocale 也写一次。
let stores: ReturnType<typeof useUiModeStore>[]
function newStore() {
  const s = useUiModeStore()
  stores.push(s)
  return s
}

beforeEach(() => {
  localStorage.clear()
  setLocale('zh')
  setActivePinia(createPinia())
  puts = []
  stores = []
  api.getUiPrefs.mockImplementation(async () => ({ ...server }))
  api.setUiPrefs.mockImplementation(async (change: UiPrefsChange) => {
    puts.push(change)
    if (change.expectedRevision !== server.revision) throw new UiPrefsApiError('ui_prefs_conflict', 409, { ...server })
    server = { ...server, ...(change.locale ? { locale: change.locale } : {}), revision: server.revision + 1, setBy: 'user' }
    return { ...server }
  })
})
afterEach(() => {
  stores.forEach((s) => s.$dispose())
  setLocale('zh')
  vi.clearAllMocks()
})

describe('界面语言写回账号', () => {
  it('切语言只带 locale 写回账号；别处刚改过时按服务端当前版本重试一次', async () => {
    server = { uiMode: 'geek', locale: 'zh', revision: 1, setBy: 'user' }
    const store = newStore()
    await store.load()

    setLocale('en')
    await vi.waitFor(() => expect(server.locale).toBe('en'))
    expect(puts).toEqual([{ locale: 'en', expectedRevision: 1, idempotencyKey: expect.any(String) }])
    expect(puts[0]).not.toHaveProperty('uiMode')

    // 另一处把版本推进了：第一次撞冲突，采用服务端当前值，同一个选择再写一次。
    server = { ...server, revision: 5 }
    puts = []
    setLocale('zh')
    await vi.waitFor(() => expect(server.locale).toBe('zh'))
    expect(puts.map((p) => p.expectedRevision)).toEqual([2, 5])
    expect(store.localeError).toBe('')
  })

  it('账号里没有语言就把本机识别出的写一次；账号里有就以账号为准并同步到本机', async () => {
    setLocale('en')
    server = { uiMode: 'geek', locale: null, revision: 0, setBy: '' }
    await newStore().load()
    await vi.waitFor(() => expect(server.locale).toBe('en'))
    expect(puts).toHaveLength(1)
    expect(puts[0].locale).toBe('en')

    // 换一个浏览器：本机是 en，账号里存的是 zh → 采用账号的，不写回。
    stores.forEach((s) => s.$dispose())
    setActivePinia(createPinia())
    puts = []
    server = { uiMode: 'geek', locale: 'zh', revision: 3, setBy: 'user' }
    await newStore().load()
    expect(locale.value).toBe('zh')
    expect(localStorage.getItem('kite.lang')).toBe('zh')
    expect(puts).toEqual([])
  })
})
