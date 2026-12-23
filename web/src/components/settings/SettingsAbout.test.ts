// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { locale } from '../../i18n'

vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
import SettingsAbout from './SettingsAbout.vue'

afterEach(() => { vi.unstubAllGlobals(); locale.value = 'zh' })
function about(product: string, core: string) {
  vi.stubGlobal('__APP_VERSION__', product)
  vi.stubGlobal('__KITE_CORE_VERSION__', core)
  const w = mount(SettingsAbout, { global: { plugins: [createPinia()] } })
  const lines = w.findAll('.sab-row > span').map((x) => x.text())
  const a = w.find('[data-testid="core-version"] a')
  return { lines, link: a.exists() ? [a.attributes('href'), a.attributes('target')] : null }
}

it('写明产品版本与所基于的开源核心版本，核心版本链到它的发布页；两者相同只写一行', () => {
  const link = ['https://github.com/lumenlanai/kite/releases/tag/v0.49.18', '_blank']
  expect(about('v0.54.9', 'v0.49.18')).toEqual({ lines: ['云鸢 v0.54.9', '基于开源核心 v0.49.18'], link })
  locale.value = 'en'
  expect(about('v0.54.9', 'v0.49.18')).toEqual({ lines: ['Kite v0.54.9', 'Built on open-source core v0.49.18'], link })
  expect(about('v0.49.18-rc2', 'v0.49.18')).toEqual({ lines: ['Kite v0.49.18-rc2'], link: null })
})
