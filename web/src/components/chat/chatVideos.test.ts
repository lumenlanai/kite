// @vitest-environment jsdom
// c_7529db661d25：首帧不能一屏同时拉流——取址中心（设计 VP I2 / I3 / I4）。
import { afterEach, expect, it, vi } from 'vitest'
import { flushPromises } from '@vue/test-utils'
import { readFileContent } from '../../api/files'
import { createChatVideos } from './chatVideos'

vi.mock('../../api/files', () => ({ readFileContent: vi.fn(), mediaPreviewUrl: vi.fn(async (r: { getUrl: string }) => ({ url: r.getUrl, revoke: false })) }))

// IntersectionObserver 桩：记下每个观察者的窗口与盯着的元素，测试里手动报进出视野。
class FakeIO {
  static all: FakeIO[] = []
  els = new Set<Element>()
  constructor(readonly cb: (e: { target: Element; isIntersecting: boolean }[]) => void, readonly opts: { rootMargin: string }) {
    FakeIO.all.push(this)
  }
  observe(el: Element) { this.els.add(el) }
  unobserve(el: Element) { this.els.delete(el) }
  disconnect() {}
}
const show = (el: Element, on: boolean, margin = '25% 0px') => FakeIO.all.filter((io) => io.opts.rootMargin === margin).forEach((io) => io.cb([{ target: el, isIntersecting: on }]))
afterEach(() => { FakeIO.all = []; vi.unstubAllGlobals() })

it('进入视野才取首帧，一次一个；大小未知或超过 32 MB 不自动取；本页暂存的不向电脑取；扩展名放不了的不取', async () => {
  vi.stubGlobal('IntersectionObserver', FakeIO)
  const MB = 1 << 20
  const pending: ((v: unknown) => void)[] = []
  vi.mocked(readFileContent).mockImplementation(() => new Promise((res) => pending.push(res)) as never)
  const hub = createChatVideos(() => ({ machineId: 'm1', root: '/w' }), (p) => (p === '/w/local.mp4' ? 'blob:l' : undefined), () => true)
  const card = (name: string, size?: number) => {
    const el = document.createElement('div')
    hub.observe(el, `/w/${name}`, () => ({ name, size, state: 'ok' }))
    return el
  }
  const [a, b, c, d] = ['a.mp4', 'b.mp4', 'c.mp4', 'd.mp4'].map((n) => card(n, MB))
  const skipped = [card('big.mp4', 40 * MB), card('unknown.mp4'), card('local.mp4', MB), card('rec.mkv', MB)]
  for (const el of [a!, b!, c!, d!, ...skipped]) show(el, true)
  show(skipped[2]!, true, '200% 0px') // 本页暂存的画面挂载窗口
  await flushPromises()
  expect(readFileContent).toHaveBeenCalledTimes(1)
  expect(readFileContent).toHaveBeenLastCalledWith('m1', '/w', 'a.mp4', expect.anything())
  show(d!, false) // 排队期间滚出视野：出队
  pending[0]!({ status: 'ok', mode: 'presigned', getUrl: 'https://oss/a' })
  await flushPromises()
  expect(readFileContent).toHaveBeenCalledTimes(2) // 第一张回来后才轮到第二张
  expect(hub.playUrl('/w/a.mp4')).toBe('https://oss/a')
  pending[1]!({ status: 'ok', mode: 'presigned', getUrl: 'https://oss/b' })
  await flushPromises()
  pending[2]!({ status: 'ok', mode: 'presigned', getUrl: 'https://oss/c' })
  await flushPromises()
  expect(vi.mocked(readFileContent).mock.calls.map((x) => x[2])).toEqual(['a.mp4', 'b.mp4', 'c.mp4'])
  expect(hub.view('/w/local.mp4')).toMatchObject({ frame: 'loading', local: true, url: 'blob:l' })
  expect(hub.view('/w/rec.mkv').frame).toBe('unsupported')
  expect(hub.view('/w/big.mp4').frame).toBe('none')
  hub.dispose()
})
