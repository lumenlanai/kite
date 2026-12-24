import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { homeLocation } from './home'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { useUiModeStore } from '../stores/uiMode'
import { useAppsStore } from '../stores/apps'
import type { UiPrefsView } from '../api/uiPrefs'

// 账号的默认模式在偏好里：读回来之前首页不能先按控制台落点；默认模式是创作时，桌面与手机的 `/` 都落创作台。
let prefs: UiPrefsView
vi.mock('../api/uiPrefs', async (orig) => ({ ...(await orig<typeof import('../api/uiPrefs')>()), getUiPrefs: async () => ({ ...prefs }) }))
vi.mock('../api/config', async (orig) => {
  const m = await orig<typeof import('../api/config')>()
  return { ...m, config: { ...m.config, mock: false } }
})
const width = (px: number) => Object.defineProperty(window, 'innerWidth', { value: px, configurable: true })

describe('首页落点', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    useAuthStore().user = { id: 'u_1' } as never
    useFleetStore().synced = true
  })

  it('默认模式读回来之前不定落点；读回来后按它分流', async () => {
    prefs = { uiMode: 'easy', focus: 'creator', revision: 3, setBy: 'user' }
    expect(homeLocation({})).toBeNull()
    await useUiModeStore().load()
    expect(homeLocation({ utm_source: 'share' })).toEqual({ path: '/create', query: { utm_source: 'share' } })
  })

  it.each([
    { name: '创作：桌面', focus: 'creator' as const, px: 1440, path: '/create' },
    { name: '创作：手机', focus: 'creator' as const, px: 390, path: '/create' },
    { name: '开发：桌面没有机器去设备页', focus: 'developer' as const, px: 1440, path: '/devices' },
    { name: '开发：手机照旧去行动页（由照野入口页接住）', focus: 'developer' as const, px: 390, path: '/actions' },
  ])('$name', async ({ focus, px, path }) => {
    prefs = { uiMode: 'easy', focus, revision: 3, setBy: 'user' }
    width(px)
    await useUiModeStore().load()
    expect(homeLocation({})).toMatchObject({ path })
  })

  it('首页指向的应用：装着且在顶栏就落它；停用或不在了落默认', async () => {
    prefs = { uiMode: 'easy', focus: 'developer', revision: 3, setBy: 'user', appNav: { order: ['ops'], hidden: [], home: 'ops' } }
    width(1440)
    await useUiModeStore().load()
    const apps = useAppsStore()
    const view = (state: string) => ({ installId: 'ad_ops', name: 'ops', kind: 'package', state, displayName: { zh: '运维', en: 'Ops' }, source: 'builtin', app: { views: ['main'], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/ops' } }) as never
    // 应用列表没到：先不定落点
    expect(homeLocation({})).toBeNull()
    apps.setPlugins([view('active')])
    expect(homeLocation({ a: '1' })).toEqual({ path: '/apps/ops', query: { a: '1' } })
    apps.setPlugins([view('disabled')])
    expect(homeLocation({})).toMatchObject({ path: '/devices' })
    apps.setPlugins([])
    expect(homeLocation({})).toMatchObject({ path: '/devices' })
  })
})
