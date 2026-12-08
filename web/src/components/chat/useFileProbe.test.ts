// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { installTestAuth } from '../../test/auth.fixture'

import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { defineComponent, h, nextTick, ref } from 'vue'
import type { FileStatEntry, FileStatResponse } from '../../wire/events'

// 文件卡状态：成批、同路径只问一次、问不到不缓存、离线不问 / 重新上线重问、确实没了同路径全部「已删除」。
// 走真实的 createChatPathSource → probeOf：那台电脑的回答（含 reason）原样进来。
const stat = vi.fn<(machineId: string, root: string, paths: string[], sessionId?: string) => Promise<FileStatResponse>>()
vi.mock('../../api/files', async (orig) => ({ ...(await orig<object>()), fileStat: (...a: [string, string, string[], string?]) => stat(...a) }))

const { createChatPathSource } = await import('./chatPathSource')
const { useFileProbe } = await import('./useFileProbe')
const { watchPaths, chatPathsKey } = await import('./chatPaths')
const MarkdownRenderer = (await import('../MarkdownRenderer.vue')).default
const { locale } = await import('../../i18n')
type Hub = ReturnType<typeof useFileProbe>

const ROOT = '/ws'
let answers: Record<string, FileStatEntry> = {}
const reply = (paths: string[]): FileStatResponse => ({ reqId: 'r', machineId: 'PC', status: 'ok', entries: paths.map((p) => answers[p] ?? { path: p, exists: false }) })
const okEntry = (p: string): FileStatEntry => ({ path: p, exists: true, kind: 'file', relPath: p.slice(ROOT.length + 1) })

function setup(online = ref(true)) {
  const source = createChatPathSource(() => ({ machineId: 'PC', root: ROOT }))
  let hub!: Hub
  const C = defineComponent({
    setup() {
      hub = useFileProbe({ source: () => source, online: () => online.value })
      return () => h('div')
    },
  })
  const w = mount(C, { global: { plugins: [createPinia()] } })
  return { hub, w, online, source }
}
const flush = async () => {
  await vi.advanceTimersByTimeAsync(200)
  await nextTick()
}

beforeEach(() => installTestAuth('tok', 'account.example.com'))

beforeEach(() => {
  vi.useFakeTimers()
  // 没有视野观察器时，盯住就立刻排队问（视野逻辑在视觉门里验）。
  vi.stubGlobal('IntersectionObserver', undefined)
  setActivePinia(createPinia())
  answers = {}
  stat.mockReset()
  stat.mockImplementation(async (_m, _r, paths) => reply(paths))
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('useFileProbe', () => {
  it('同一时段进入视野的卡成批问一次；同路径只问一次', async () => {
    answers = { '/ws/a.md': okEntry('/ws/a.md'), '/ws/b.docx': okEntry('/ws/b.docx') }
    const { hub } = setup()
    const el1 = document.createElement('div')
    const el2 = document.createElement('div')
    hub.observe(el1, '/ws/a.md')
    hub.observe(el2, '/ws/b.docx')
    hub.observe(el2, '/ws/a.md')
    expect(hub.view('/ws/a.md').state).toBe('unknown')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
    expect(stat.mock.calls[0]![2].sort()).toEqual(['/ws/a.md', '/ws/b.docx'])
    expect(hub.view('/ws/a.md').state).toBe('ok')
    expect(hub.view('/ws/a.md').loc?.relPath).toBe('a.md')
    // 再看见同一路径：不再问
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
  })

  it('文件卡与正文路径记号同一时段进入视野：共用一个成批计时器，合成一条请求', async () => {
    // 假的视野观察器：一盯住就报「在视野里」。
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        constructor(private readonly cb: (entries: { isIntersecting: boolean; target: Element }[]) => void) {}
        observe(target: Element) {
          this.cb([{ isIntersecting: true, target }])
        }
        unobserve() {}
        disconnect() {}
      },
    )
    answers = { '/ws/a.md': okEntry('/ws/a.md'), '/ws/c.md': okEntry('/ws/c.md') }
    const { hub, source } = setup()
    const root = document.createElement('div')
    const mark = document.createElement('span')
    mark.className = 'md-path'
    mark.dataset.path = '/ws/c.md'
    mark.textContent = '/ws/c.md'
    root.append(mark)
    document.body.append(root)
    const stop = watchPaths(root, source)
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
    expect(stat.mock.calls[0]![2].sort()).toEqual(['/ws/a.md', '/ws/c.md'])
    expect(hub.view('/ws/a.md').state).toBe('ok')
    expect(root.querySelector('[data-testid="chat-path-chip"]')).not.toBeNull()
    stop()
    root.remove()
  })

  it('正文里指向本机文件的链接：不再有会跳走的 <a>；探查到「在」才成可点的预览，其余是普通文字；不在对话页就是纯文字', async () => {
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        constructor(private readonly cb: (entries: { isIntersecting: boolean; target: Element }[]) => void) {}
        observe(target: Element) {
          this.cb([{ isIntersecting: true, target }])
        }
        unobserve() {}
        disconnect() {}
      },
    )
    answers = {
      '/ws/禅道/处理方案评审.md': okEntry('/ws/禅道/处理方案评审.md'),
      'src/a.ts': { path: 'src/a.ts', exists: true, kind: 'file', relPath: 'src/a.ts' },
      '/ws/b.md': okEntry('/ws/b.md'),
      '/ws/gone.md': { path: '/ws/gone.md', exists: false, reason: 'missing' },
      '../../etc/x.md': { path: '../../etc/x.md', exists: false, reason: 'outside' },
    }
    const { source } = setup()
    const open = vi.fn()
    const src = { ...source, open }
    const text = '[D01](/ws/禅道/处理方案评审.md:17) [规格](src/a.ts#L42-L50) [旧](file:///ws/b.md) [没了](/ws/gone.md) [外面](../../etc/x.md) [网](https://example.com/a)'
    const w = mount(MarkdownRenderer, { props: { text }, global: { plugins: [createPinia()], provide: { [chatPathsKey as symbol]: src } }, attachTo: document.body })
    await flush()
    expect(w.findAll('a').map((a) => a.text())).toEqual(['网'])
    expect(stat).toHaveBeenCalledTimes(1)
    expect([...stat.mock.calls[0]![2]].sort()).toEqual(['../../etc/x.md', '/ws/b.md', '/ws/gone.md', '/ws/禅道/处理方案评审.md', 'src/a.ts'])
    const links = w.findAll('[data-testid="chat-path-link"]')
    expect(links.map((l) => l.text())).toEqual(['D01', '规格', '旧'])
    expect(links.map((l) => l.attributes('title'))).toEqual(['/ws/禅道/处理方案评审.md:17', 'src/a.ts:42', '/ws/b.md'])
    await links[0]!.trigger('click')
    expect(open).toHaveBeenCalledTimes(1)
    expect(open.mock.calls[0]![0].relPath).toBe('禅道/处理方案评审.md')
    const before = location.href
    const plain = w.findAll('span.md-path-link')
    expect(plain.map((s) => s.text())).toEqual(['没了', '外面'])
    for (const s of plain) {
      expect(s.find('button').exists()).toBe(false)
      expect(s.attributes('href')).toBeUndefined()
      expect(s.attributes('title')).toBeUndefined()
      await s.trigger('click')
    }
    expect(location.href).toBe(before)
    w.unmount()

    const bare = mount(MarkdownRenderer, { props: { text }, global: { plugins: [createPinia()] } })
    // 不在对话页：file:/// 那条没有链接可点、只剩文字；其余照常渲染。
    expect(bare.findAll('a').map((a) => a.text())).not.toContain('旧')
    expect(bare.findAll('a').map((a) => a.text())).toContain('网')
    expect(bare.text()).toContain('旧')
    expect(bare.text()).not.toContain('file://')
  })

  it('那台电脑说没有了（reason=missing）→ 已删除；目录外 → 不在文件夹里', async () => {
    answers = {
      '/ws/gone.md': { path: '/ws/gone.md', exists: false, reason: 'missing' },
      '/etc/x.md': { path: '/etc/x.md', exists: false, reason: 'outside' },
    }
    const { hub } = setup()
    hub.observe(document.createElement('div'), '/ws/gone.md')
    hub.observe(document.createElement('div'), '/etc/x.md')
    await flush()
    expect(hub.view('/ws/gone.md').state).toBe('missing')
    expect(hub.view('/etc/x.md').state).toBe('outside')
  })

  it('回答里没有原因（旧版本电脑）→ 不当成已删除，下次看见再问', async () => {
    answers = { '/ws/gone.md': { path: '/ws/gone.md', exists: false } }
    const { hub } = setup()
    hub.observe(document.createElement('div'), '/ws/gone.md')
    await flush()
    expect(hub.view('/ws/gone.md').state).not.toBe('missing')
    expect(hub.view('/ws/gone.md').state).toBe('unknown')
    hub.observe(document.createElement('div'), '/ws/gone.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(2)
  })

  it('问不到（整批失败）不缓存：下次看见再问', async () => {
    stat.mockImplementationOnce(async () => ({ reqId: 'r', machineId: 'PC', status: 'error', error: 'timeout' }) as FileStatResponse)
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    const { hub } = setup()
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(hub.view('/ws/a.md').state).toBe('unknown')
    answers = { '/ws/a.md': okEntry('/ws/a.md') }
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(2)
    expect(hub.view('/ws/a.md').state).toBe('ok')
    warn.mockRestore()
  })

  it('电脑离线：一律「电脑离线」、不发请求；重新上线后忘掉旧判定、看得见的重新问', async () => {
    answers = { '/ws/a.md': okEntry('/ws/a.md') }
    const online = ref(true)
    const { hub } = setup(online)
    const el = document.createElement('div')
    document.body.append(el)
    hub.observe(el, '/ws/a.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
    online.value = false
    await nextTick()
    expect(hub.view('/ws/a.md').state).toBe('offline')
    hub.observe(document.createElement('div'), '/ws/b.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
    // 离线期间文件被删了；上线后要问到新的结论
    answers = { '/ws/a.md': { path: '/ws/a.md', exists: false, reason: 'missing' } }
    online.value = true
    await nextTick()
    await flush()
    expect(stat).toHaveBeenCalledTimes(2)
    expect(hub.view('/ws/a.md').state).toBe('missing')
    el.remove()
  })

  it('确实没了（markMissing）：同一路径的卡全部转「已删除」，以后不再问', async () => {
    answers = { '/ws/a.md': okEntry('/ws/a.md') }
    const { hub } = setup()
    hub.observe(document.createElement('div'), '/ws/a.md')
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(hub.view('/ws/a.md').state).toBe('ok')
    hub.markMissing('/ws/a.md')
    expect(hub.view('/ws/a.md').state).toBe('missing')
    hub.observe(document.createElement('div'), '/ws/a.md')
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
  })

  it('智能体自己文件夹里的文件：电脑回答带 root 时用它打开，位置写「… 生成的文件」', async () => {
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        constructor(private readonly cb: (entries: { isIntersecting: boolean; target: Element }[]) => void) {}
        observe(target: Element) {
          this.cb([{ isIntersecting: true, target }])
        }
        unobserve() {}
        disconnect() {}
      },
    )
    locale.value = 'zh'
    const brain = '/h/.gemini/antigravity-cli/brain/931f7203'
    answers = {
      [`${brain}/plan.md`]: { path: `${brain}/plan.md`, exists: true, kind: 'file', relPath: 'plan.md', root: brain },
      [`${brain}/out/notes.md`]: { path: `${brain}/out/notes.md`, exists: true, kind: 'file', relPath: 'out/notes.md', root: brain },
    }
    const source = createChatPathSource(() => ({ machineId: 'PC', root: ROOT, sessionId: 's-1', agentName: 'Antigravity' }))
    const open = vi.fn()
    const text = `[计划](file://${brain}/plan.md) 另见 ${brain}/out/notes.md 。`
    const w = mount(MarkdownRenderer, { props: { text }, global: { plugins: [createPinia()], provide: { [chatPathsKey as symbol]: { ...source, open } } }, attachTo: document.body })
    await flush()
    expect(stat).toHaveBeenCalledTimes(1)
    expect(stat.mock.calls[0]![1]).toBe(ROOT)
    expect(stat.mock.calls[0]![3]).toBe('s-1')
    await w.get('[data-testid="chat-path-link"]').trigger('click')
    expect(open).toHaveBeenCalledTimes(1)
    expect(open.mock.calls[0]![0]).toMatchObject({ root: brain, relPath: 'plan.md', dirLabel: 'Antigravity 生成的文件' })
    expect(w.get('[data-testid="chat-path-chip"] .md-path-dir').text()).toBe('Antigravity 生成的文件 · out')
    w.unmount()
  })
})
