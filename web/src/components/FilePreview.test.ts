// @vitest-environment jsdom
// 文件预览这条核心路径的常规用例（判据 C1 / C3 与非 Office 类型）。
// 走真实入口：挂载 FilePreview，读取经 api/files 的 readFileContent → kite.sendFileRequest（这里换成
// daemon 生产形态的响应），字节经预签名地址 fetch（这里换成真实样本字节）。核心保留 CSV 预览。
import { readFileSync } from 'node:fs'
import { Buffer } from 'node:buffer'
import { resolve } from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { locale } from '../i18n'
import { installTestAuth } from '../test/auth.fixture'
import type { FileReadResponse } from '../wire/events'
import { useAppsStore } from '../stores/apps'
import FilePreview from './FilePreview.vue'

vi.mock('../api/plugins', async (orig) => ({
  ...(await orig<typeof import('../api/plugins')>()),
  previewAppForExt: vi.fn(async () => null),
}))

const FIX = resolve(__dirname, '../test/fixtures/preview')
const sample = (name: string) => new Uint8Array(readFileSync(resolve(FIX, name)))
const MiB = 1024 * 1024

// daemon 生产形态：字节走对象存储，响应只带地址与类型。
const ok = (name: string, size: number, extra: Partial<FileReadResponse> = {}): FileReadResponse => ({
  reqId: 'r', machineId: 'm1', status: 'ok', name, size, mode: 'presigned', ref: `ref-${name}`,
  getUrl: `https://oss.example.com/xfer/${encodeURIComponent(name)}?sig=1`, digest: 'd', ...extra,
})

let send: ReturnType<typeof vi.spyOn>
let fetchMock: ReturnType<typeof vi.fn>
function serve(resp: FileReadResponse, bytes?: Uint8Array) {
  send = vi.spyOn(kite, 'sendFileRequest').mockResolvedValue(resp as never)
  fetchMock = vi.fn(async () => new Response(bytes ?? new Uint8Array()))
  vi.stubGlobal('fetch', fetchMock)
}
const mountPreview = (name: string, download?: () => void) =>
  mount(FilePreview, { props: { machineId: 'm1', root: '/ws', relPath: name, name, embedded: true, download }, attachTo: document.body })
const settle = (fn: () => void) => vi.waitFor(fn, { timeout: 15_000, interval: 50 })
const SLOW = 30_000

beforeEach(() => {
  setActivePinia(createPinia())
  useAppsStore().setPlugins([])
  locale.value = 'zh'
  if (!URL.createObjectURL) Object.assign(URL, { createObjectURL: () => 'blob:test', revokeObjectURL: () => {} })
})
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

describe('C1 轻量类型', () => {
  it.each([
    { name: 'dot.png', resp: { kind: 'image', mimeType: 'image/png' }, check: (el: Element) => expect(el.querySelector('img.fp-image')?.getAttribute('src')).toMatch(/^blob:/) },
    { name: 'clip.mp4', resp: { kind: 'video', mimeType: 'video/mp4' }, check: (el: Element) => {
      const v = el.querySelector('video')
      expect(v?.getAttribute('src')).toBe('https://oss.example.com/xfer/clip.mp4?sig=1')
      expect([v?.hasAttribute('controls'), v?.hasAttribute('playsinline'), v?.hasAttribute('controlslist')]).toEqual([true, true, false])
    } },
    { name: 'song.mp3', resp: { kind: 'audio', mimeType: 'audio/mpeg' }, check: (el: Element) => expect(el.querySelector('audio')?.getAttribute('src')).toBe('https://oss.example.com/xfer/song.mp3?sig=1') },
    { name: 'hello.pdf', resp: { kind: 'pdf', mimeType: 'application/pdf' }, check: (el: Element) => expect(el.querySelector('.fp-pdf-wrap')?.getAttribute('data-bytes')).toBe(String(sample('hello.pdf').length)) },
    { name: 'readme.md', resp: { lang: 'markdown', contentB64: Buffer.from('# 发布说明\n\n- 第一项\n- 第二项\n').toString('base64'), size: Buffer.byteLength('# 发布说明\n\n- 第一项\n- 第二项\n') }, check: (el: Element) => { expect(el.querySelector('.markdown-body')?.textContent).toContain('发布说明'); expect(el.querySelectorAll('.markdown-body li')).toHaveLength(2) } },
    { name: 'main.py', resp: { lang: 'python' }, check: (el: Element) => expect(el.querySelector('.fp-code .hljs-keyword')).not.toBeNull() },
    { name: 'compact.json', resp: { lang: 'json' }, check: (el: Element) => expect(el.querySelector('.fp-code')?.textContent).toContain('{\n  "name": "云鸢",') },
    { name: 'sample.gbk.log', resp: {}, check: (el: Element) => expect(el.querySelector('.fp-code')?.textContent).toContain('启动完成，共载入 3 个文件') },
    {
      name: 'cities.csv', resp: {}, check: (el: Element) => {
        const cells = [...el.querySelectorAll('[data-testid="sheet-cell"]')].map((c) => c.textContent)
        expect(cells.slice(0, 3)).toEqual(['城市', '省份', '人口（万）'])
        expect(cells).toContain('<img src=x onerror="window.__xss=1">')
        expect(el.querySelector('[data-testid="sheet-view"] img')).toBeNull()
      },
    },
  ])('$name', async ({ name, resp, check }) => {
    const media = resp.kind === 'video' || resp.kind === 'audio'
    const size = resp.size ?? (media ? 4096 : sample(name).length)
    serve(ok(name, size, resp as Partial<FileReadResponse>), media ? undefined : sample(name))
    const w = mountPreview(name)
    await settle(() => check(w.element))
    expect(w.find('[data-testid="preview-fallback"]').exists()).toBe(false)
    expect(send.mock.calls[0]![1]).toMatchObject({ relPath: name })
    expect(send.mock.calls[0]![1]).not.toHaveProperty('officeKinds')
    if (media) expect(fetchMock).not.toHaveBeenCalled()
  }, SLOW)

  it('视频：给了播放地址就不再读；载入后地址失效自动换一次、回到原位置接着放；再失败给重试', async () => {
    serve(ok('clip.mp4', 4096, { kind: 'video', mimeType: 'video/mp4', getUrl: 'https://oss.example.com/new' }))
    const onMediaReady = vi.fn()
    const w = mount(FilePreview, { props: { machineId: 'm1', root: '/ws', relPath: 'clip.mp4', name: 'clip.mp4', embedded: true, mediaUrl: 'https://oss.example.com/old', autoplay: true, onMediaReady }, attachTo: document.body })
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(0)
    const el = w.get('video').element as HTMLVideoElement
    expect(el.getAttribute('src')).toBe('https://oss.example.com/old')
    Object.defineProperty(el, 'duration', { value: 4 })
    Object.defineProperty(el, 'currentTime', { value: 2, writable: true })
    Object.defineProperty(el, 'paused', { value: false })
    el.play = vi.fn(async () => {})
    await w.get('video').trigger('loadedmetadata')
    expect(onMediaReady).toHaveBeenCalledWith('https://oss.example.com/old', expect.any(Number), 4000)
    await w.get('video').trigger('error')
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(1)
    expect(el.getAttribute('src')).toBe('https://oss.example.com/new')
    el.currentTime = 0
    await w.get('video').trigger('loadedmetadata')
    expect([el.currentTime, vi.mocked(el.play).mock.calls.length]).toEqual([2, 1])
    await w.get('video').trigger('error')
    expect(w.get('[data-testid="file-preview-media-reload-failed"]').text()).toContain('视频没能载入，可以重试，或下载后观看。')
    await w.get('[data-testid="file-preview-media-retry"]').trigger('click')
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(2)
    expect(w.get('video').attributes('src')).toBe('https://oss.example.com/new')
  })
})

describe('完整输出', () => {
  it('宿主重渲染传来值相同的新对象时不重新读取，换了一段才读', async () => {
    installTestAuth()
    fetchMock = vi.fn(async () => new Response(JSON.stringify({ content: 'whole output' })))
    vi.stubGlobal('fetch', fetchMock)
    const convBody = { sessionId: 's1', blobId: 'b1', bytes: 12 }
    const w = mount(FilePreview, { props: { name: 'output', embedded: true, convBody }, attachTo: document.body })
    await settle(() => expect(w.text()).toContain('whole output'))
    await w.setProps({ convBody: { ...convBody } })
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await w.setProps({ convBody: { ...convBody, blobId: 'b2' } })
    await settle(() => expect(fetchMock).toHaveBeenCalledTimes(2))
  })
})

describe('C3 打不开的落文件卡', () => {
  it.each([
    { name: '季度汇报.ppt', resp: ok('季度汇报.ppt', 12_400_000, { binary: true, mode: undefined, getUrl: undefined }), bytes: undefined, text: '这种文件需要下载后用本机软件打开。', fetched: 0 },
    // 旧版电脑端不认 maxBytes，照常回了地址：网页按 size 兜底，不再去取字节。
    { name: 'huge.csv', resp: ok('huge.csv', 30 * MiB), bytes: undefined, text: '超过 20.0 MB 的表格请下载后查看。', fetched: 0 },
  ])('$name', async ({ name, resp, bytes, text, fetched }) => {
    serve(resp, bytes)
    const download = vi.fn()
    const w = mountPreview(name, download)
    await settle(() => expect(w.find('[data-testid="preview-fallback"]').exists()).toBe(true))
    const card = w.get('[data-testid="preview-fallback"]')
    expect(card.get('.pfc-name').text()).toBe(name)
    expect(card.get('[data-testid="preview-fallback-text"]').text()).toBe(text)
    expect(card.text()).toMatch(/(演示文稿|表格) · /)
    expect(w.find('.fp-errtext').exists()).toBe(false)
    expect(send).toHaveBeenCalledTimes(1)
    expect((send.mock.calls[0]![1] as { maxBytes?: number }).maxBytes).toBeGreaterThan(0)
    expect(fetchMock).toHaveBeenCalledTimes(fetched)
    await card.get('[data-testid="preview-fallback-download"]').trigger('click')
    expect(download).toHaveBeenCalledTimes(1)
  }, SLOW)

  it.each([
    ['file_storage_not_configured', '这个站点还没配置文件存储，管理员配好后才能预览。', []],
    ['file_transfer_unavailable', '暂时没取到这个文件，请稍后重试。', ['重试']],
  ])('%s', async (error, text, buttons) => {
    serve({ reqId: 'r', machineId: 'm1', status: 'error', error } as FileReadResponse)
    const w = mountPreview('说明.md', vi.fn())
    await settle(() => expect(w.find('[data-testid="preview-fallback"]').exists()).toBe(true))
    expect(w.get('[data-testid="preview-fallback-text"]').text()).toBe(text)
    expect(w.findAll('[data-testid="preview-fallback"] button').map((x) => x.text())).toEqual(buttons)
  })
})
