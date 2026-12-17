// @vitest-environment jsdom
// 文件夹请求被拒时，文件抽屉按错误码显示本语言文案；只带码、不带原句的响应同样是错误（判据 C7b）。
// 走真实入口：挂载 FileDrawer，列目录经 api/files 的 fileTree → kite.sendFileRequest（这里换成 relay 拒绝回包的形态）。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { locale } from '../i18n'
import { useDirStore } from '../stores/dir'
import FileDrawer from './FileDrawer.vue'

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
})
afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

it('文件夹出错：码加原句、只有码都显示按码的文案，只有原句显示原句；目录仓库把只有码的响应当错误', async () => {
  const shown = async (resp: Record<string, unknown>) => {
    vi.spyOn(kite, 'sendFileRequest').mockResolvedValue({ reqId: 'r', root: '/ws', relPath: '', entries: [], ...resp } as never)
    const w = mount(FileDrawer, { props: { machineId: 'm1', root: '/ws', active: true }, attachTo: document.body })
    await flushPromises()
    const text = w.find('.fd-err').text()
    w.unmount()
    return text
  }
  expect(await shown({ error: 'daemon offline', errorCode: 'machine_unavailable' })).toBe('这台电脑暂时连不上，稍后再试')
  expect(await shown({ errorCode: 'machine_unavailable' })).toBe('这台电脑暂时连不上，稍后再试')
  expect(await shown({ errorCode: 'not_authorized' })).toBe('没有权限打开这个位置')
  expect(await shown({ error: '原始说明' })).toBe('原始说明')

  const dir = useDirStore()
  dir.begin('d1')
  dir.applyResponse({ reqId: 'd1', path: '/home', entries: [] })
  dir.begin('d2')
  dir.applyResponse({ reqId: 'd2', path: '/ws', entries: [], errorCode: 'machine_unavailable' })
  expect(dir.errorCode).toBe('machine_unavailable')
  expect(dir.error).not.toBe('')
  expect(dir.current?.path).toBe('/home')
})
