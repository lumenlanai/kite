// @vitest-environment jsdom
// 用 jsdom：pptx 渲染库要用 XML 命名空间接口（lookupNamespaceURI），happy-dom 没有。
// 文件预览这条核心路径的常规用例（判据 C1 / C2 / C3 与安全 T6）。
// 走真实入口：挂载 FilePreview，读取经 api/files 的 readFileContent → kite.sendFileRequest（这里换成
// daemon 生产形态的响应），字节经预签名地址 fetch（这里换成真实样本字节）。渲染库不 mock，测的是接线。
import { createServer, type Server } from 'node:http'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import JSZip from 'jszip'
import { kite } from '../api/ws'
import { locale } from '../i18n'
import { installTestAuth } from '../test/auth.fixture'
import type { FileReadResponse } from '../wire/events'
import FilePreview from './FilePreview.vue'

const FIX = resolve(__dirname, '../test/fixtures/preview')
const sample = (name: string) => new Uint8Array(readFileSync(resolve(FIX, name)))
const MiB = 1024 * 1024
const OFFICE_MIME = {
  docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  xlsx: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  pptx: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
} as const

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
const SLOW = 30_000 // 渲染库在单测环境里首次加载较慢

// jsdom 不做布局：补上渲染库量 SVG 尺寸要用的 getBBox（真实尺寸由视觉门在浏览器里量）。
beforeAll(() => {
  const proto = window.SVGElement.prototype as SVGElement & { getBBox?: () => DOMRect }
  if (!proto.getBBox) proto.getBBox = () => ({ x: 0, y: 0, width: 0, height: 0 }) as DOMRect
})
beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  // jsdom 没有对象地址：给一个只回 blob: 前缀的替身（图片分支只看地址形态）。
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
      // c_7529db661d25：原生控制条（拖进度、音量、全屏）、页内播放，不禁下载与全屏。
      expect([v?.hasAttribute('controls'), v?.hasAttribute('playsinline'), v?.hasAttribute('controlslist')]).toEqual([true, true, false])
    } },
    { name: 'song.mp3', resp: { kind: 'audio', mimeType: 'audio/mpeg' }, check: (el: Element) => expect(el.querySelector('audio')?.getAttribute('src')).toBe('https://oss.example.com/xfer/song.mp3?sig=1') },
    { name: 'hello.pdf', resp: { kind: 'pdf', mimeType: 'application/pdf' }, check: (el: Element) => expect(el.querySelector('.fp-pdf-wrap')?.getAttribute('data-bytes')).toBe(String(sample('hello.pdf').length)) },
    { name: 'readme.md', resp: { lang: 'markdown' }, check: (el: Element) => { expect(el.querySelector('.markdown-body')?.textContent).toContain('发布说明'); expect(el.querySelectorAll('.markdown-body li')).toHaveLength(2) } },
    { name: 'minutes.md', resp: { lang: 'markdown' }, check: (el: Element) => expect(el.querySelector('.markdown-body li strong')?.textContent).toBe('Decision') },
    { name: 'main.py', resp: { lang: 'python' }, check: (el: Element) => expect(el.querySelector('.fp-code .hljs-keyword')).not.toBeNull() },
    { name: 'compact.json', resp: { lang: 'json' }, check: (el: Element) => expect(el.querySelector('.fp-code')?.textContent).toContain('{\n  "name": "云鸢",') },
    { name: 'sample.gbk.log', resp: {}, check: (el: Element) => expect(el.querySelector('.fp-code')?.textContent).toContain('启动完成，共载入 3 个文件') },
    {
      name: 'cities.csv', resp: {}, check: (el: Element) => {
        const cells = [...el.querySelectorAll('[data-testid="sheet-cell"]')].map((c) => c.textContent)
        expect(cells.slice(0, 3)).toEqual(['城市', '省份', '人口（万）'])
        // 单元格一律按原文显示，不当成标记。
        expect(cells).toContain('<img src=x onerror="window.__xss=1">')
        expect(el.querySelector('[data-testid="sheet-view"] img')).toBeNull()
      },
    },
  ])('$name', async ({ name, resp, check }) => {
    if (name === 'minutes.md') {
      installTestAuth()
      vi.stubGlobal('fetch', vi.fn(async () => new Response('## Summary\n\n- **Decision**')))
      const w = mount(FilePreview, { props: { name, groupFile: { path: '纪要/minutes.md', version: 1, groupId: 'gg_fixture' } } })
      await settle(() => check(w.element))
      w.unmount()
      return
    }
    const media = resp.kind === 'video' || resp.kind === 'audio'
    serve(ok(name, media ? 4096 : sample(name).length, resp as Partial<FileReadResponse>), media ? undefined : sample(name))
    const w = mountPreview(name)
    await settle(() => check(w.element))
    expect(w.find('[data-testid="preview-fallback"]').exists()).toBe(false)
    expect(send.mock.calls[0]![1]).toMatchObject({ relPath: name, officeKinds: true })
    if (media) expect(fetchMock).not.toHaveBeenCalled()
  }, SLOW)

  it('视频：给了播放地址就不再读；载入后地址失效自动换一次、回到原位置接着放；再失败给重试', async () => {
    // c_7529db661d25
    serve(ok('clip.mp4', 4096, { kind: 'video', mimeType: 'video/mp4', getUrl: 'https://oss.example.com/new' }))
    const onMediaReady = vi.fn()
    const w = mount(FilePreview, { props: { machineId: 'm1', root: '/ws', relPath: 'clip.mp4', name: 'clip.mp4', embedded: true, mediaUrl: 'https://oss.example.com/old', autoplay: true, onMediaReady }, attachTo: document.body })
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(0)
    const el = w.get('video').element as HTMLVideoElement
    expect(el.getAttribute('src')).toBe('https://oss.example.com/old')
    // jsdom 没有播放引擎：补上读写位置、播放状态与 play。
    Object.defineProperty(el, 'duration', { value: 4 })
    Object.defineProperty(el, 'currentTime', { value: 2, writable: true })
    Object.defineProperty(el, 'paused', { value: false })
    el.play = vi.fn(async () => {})
    await w.get('video').trigger('loadedmetadata')
    expect(onMediaReady).toHaveBeenCalledWith('https://oss.example.com/old', expect.any(Number), 4000)
    await w.get('video').trigger('error') // 元数据之后报错 = 地址过期：换一次地址
    await flushPromises()
    expect(send).toHaveBeenCalledTimes(1)
    expect(el.getAttribute('src')).toBe('https://oss.example.com/new')
    el.currentTime = 0
    await w.get('video').trigger('loadedmetadata')
    expect([el.currentTime, vi.mocked(el.play).mock.calls.length]).toEqual([2, 1])
    await w.get('video').trigger('error') // 已换过地址又失败：一句话 + 重试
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

describe('C2 Office 新格式', () => {
  it('docx：纸面版式，正文、表格、图片都在', async () => {
    const bytes = sample('drawing.docx')
    serve(ok('drawing.docx', bytes.length, { kind: 'docx', mimeType: OFFICE_MIME.docx }), bytes)
    const w = mountPreview('drawing.docx')
    await settle(() => expect(w.find('[data-testid="docx-view"] section').exists()).toBe(true))
    const view = w.get('[data-testid="docx-view"]').element
    expect(view.textContent).toContain('МОНИТОРИНГ СМИ')
    expect(view.querySelectorAll('table').length).toBeGreaterThanOrEqual(12)
    expect(view.querySelectorAll('img').length).toBeGreaterThanOrEqual(1)
    expect(send.mock.calls[0]![1]).toMatchObject({ officeKinds: true, maxBytes: 20 * MiB })
  }, SLOW)

  it('xlsx：12 个工作表，点第 2 个页签换成第 2 张表', async () => {
    const bytes = sample('Tables.xlsx')
    serve(ok('Tables.xlsx', bytes.length, { kind: 'xlsx', mimeType: OFFICE_MIME.xlsx }), bytes)
    const w = mountPreview('Tables.xlsx')
    await settle(() => expect(w.findAll('[data-testid="sheet-tab"]').length).toBe(12))
    const text = () => w.get('[data-testid="sheet-view"] table').text()
    expect(text()).toContain('EXAMPLE 1')
    await w.findAll('[data-testid="sheet-tab"]')[1]!.trigger('click')
    expect(w.findAll('[data-testid="sheet-tab"]')[1]!.attributes('aria-selected')).toBe('true')
    expect(text()).toContain('Example 2')
    expect(text()).not.toContain('EXAMPLE 1')
  }, SLOW)

  it('pptx：单页翻看，1 / 6 → 下一页 → 2 / 6 且换成第 2 页的文字', async () => {
    const bytes = sample('shapes.pptx')
    serve(ok('shapes.pptx', bytes.length, { kind: 'pptx', mimeType: OFFICE_MIME.pptx }), bytes)
    const w = mountPreview('shapes.pptx')
    await settle(() => expect(w.find('[data-testid="pptx-position"]').exists(), w.html().slice(0, 1500)).toBe(true))
    const stage = () => w.get('[data-testid="pptx-stage"]').text()
    expect(w.get('[data-testid="pptx-position"]').text()).toContain('1 / 6')
    expect(stage()).toContain('Learning PPTX')
    await w.get('[data-testid="pptx-next"]').trigger('click')
    await settle(() => expect(w.get('[data-testid="pptx-position"]').text()).toContain('2 / 6'))
    await settle(() => expect(stage()).toContain('Subtitle'))
    expect(stage()).not.toContain('Learning PPTX')
  }, SLOW)
})

describe('C3 打不开的落文件卡', () => {
  const pptx = sample('shapes.pptx')
  it.each([
    { name: '季度汇报.ppt', resp: ok('季度汇报.ppt', 12_400_000, { binary: true, mode: undefined, getUrl: undefined }), bytes: undefined, text: '这种文件需要下载后用本机软件打开。', fetched: 0 },
    { name: 'shapes.pptx', resp: ok('shapes.pptx', 20_000, { kind: 'pptx', mimeType: OFFICE_MIME.pptx }), bytes: pptx.slice(0, 20_000), text: '这个文件没能在网页里打开，可以下载后查看。', fetched: 1 },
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

describe('安全 T6', () => {
  let server: Server
  let hits = 0
  let beacon = ''
  beforeAll(async () => {
    server = createServer((_req, res) => { hits++; res.end() })
    await new Promise<void>((r) => server.listen(0, '127.0.0.1', () => r()))
    const addr = server.address()
    beacon = `http://127.0.0.1:${typeof addr === 'object' && addr ? addr.port : 0}/beacon.png`
  })
  afterAll(() => new Promise<void>((r) => server.close(() => r())))

  it('docx 里的外部图片不发请求，javascript: 链接被去掉', async () => {
    // 在真实样本上改两处：第一条图片关系指向外部地址；正文开头加一条 javascript: 超链接。
    const zip = await JSZip.loadAsync(sample('VariousPictures.docx'))
    const relsPath = 'word/_rels/document.xml.rels'
    let rels = await zip.file(relsPath)!.async('string')
    rels = rels.replace(/<Relationship ([^>]*?)Type="([^"]*\/image)" Target="[^"]*"([^>]*)\/>/, `<Relationship $1Type="$2" Target="${beacon}" TargetMode="External"$3/>`)
    rels = rels.replace('</Relationships>', '<Relationship Id="rIdJs" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink" Target="javascript:window.__pwned=1" TargetMode="External"/></Relationships>')
    expect(rels).toContain(beacon)
    zip.file(relsPath, rels)
    const doc = await zip.file('word/document.xml')!.async('string')
    zip.file('word/document.xml', doc.replace(/<w:body>/, '<w:body><w:p><w:hyperlink r:id="rIdJs"><w:r><w:t>LINK-JS</w:t></w:r></w:hyperlink></w:p>'))
    const bytes = await zip.generateAsync({ type: 'uint8array' })
    serve(ok('pictures.docx', bytes.length, { kind: 'docx', mimeType: OFFICE_MIME.docx }), bytes)

    const w = mountPreview('pictures.docx')
    await settle(() => expect(w.find('[data-testid="docx-view"] section').exists()).toBe(true))
    await new Promise((r) => setTimeout(r, 300))
    await flushPromises()
    const html = w.get('[data-testid="docx-view"]').html()
    expect(html).toContain('LINK-JS')
    expect(html).not.toContain(beacon)
    expect(html).not.toMatch(/javascript:/i)
    expect(hits).toBe(0)
    expect(fetchMock.mock.calls.filter((c) => String(c[0]).includes('/beacon'))).toHaveLength(0)
  }, SLOW)
})
