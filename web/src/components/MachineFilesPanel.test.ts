// @vitest-environment jsdom
// C6 文件区的根：不限目录的机器默认显示会话目录（不是机器默认工作目录那一盘），能切到别的盘、能回到会话目录，
// Windows 形态的路径整段不分大小写；配了允许目录的机器只能在其内切换，会话目录在范围外时说一句。
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import { kite } from '../api/ws'
import { dismissToast, useToasts } from '../composables/useToast'
import type { FileEntry, FileTreeDelta, FileTreeResponse } from '../wire/events'
import { useFleetStore } from '../stores/fleet'
import type { Machine } from '../wire/view'
import MachineFilesPanel from './MachineFilesPanel.vue'

// FileDrawer 只看它收到的 root 与初始子路径；DirPicker 点一下就选中一个目录（它自己的目录浏览不在这条用例里）。
const FileDrawerStub = { name: 'FileDrawer', props: ['machineId', 'root', 'initialRelPath', 'active', 'split', 'toolsTo'], template: '<div data-testid="stub-drawer" :data-root="root" :data-sub="initialRelPath" />' }
const PICK = { value: 'E:\\data' }
const DirPickerStub = { name: 'DirPicker', props: ['machineId', 'modal', 'title'], template: '<button data-testid="stub-pick" :data-title="title" @click="pick" />', emits: ['select', 'close'], setup: (_: unknown, { emit }: { emit: (e: 'select' | 'close', p?: string) => void }) => ({ pick: () => { emit('select', PICK.value); emit('close') } }) }
const mountPanel = (machine: Partial<Machine>, sessionRoot: string | null) => {
  // 每次挂载一份自己的机群仓库：同一用例里挂好几个面板，互不串。
  const pinia = createPinia()
  useFleetStore(pinia).machines = [{ id: 'm1', online: true, owned: true, pending: 0, agents: [], os: 'windows', ...machine } as unknown as Machine]
  return mount(MachineFilesPanel, {
    props: { machineId: 'm1', sessionRoot, active: true },
    global: { plugins: [pinia], stubs: { FileDrawer: FileDrawerStub, DirPicker: DirPickerStub, KSelect: true } },
    attachTo: document.body,
  })
}
const root = (w: ReturnType<typeof mountPanel>) => w.get('[data-testid="stub-drawer"]').attributes('data-root')
const sub = (w: ReturnType<typeof mountPanel>) => w.get('[data-testid="stub-drawer"]').attributes('data-sub')

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
  PICK.value = 'E:\\data'
})
afterEach(() => {
  document.body.innerHTML = ''
  locale.value = 'zh'
})

describe('文件区的根', () => {
  it('不限目录：默认会话目录、能切到别的盘并回得来、d:\\works 与 D:\\works 是同一个目录；配了允许目录的只能在其内、范围外说一句', async () => {
    // 机器默认工作目录在 C 盘，会话在 D 盘：根是会话目录，不落在 C 盘。
    const w = mountPanel({ workspace: 'C:\\Users\\me\\work' }, 'D:\\works\\gitlab')
    await flushPromises()
    expect(root(w)).toBe('D:\\works\\gitlab')
    expect(w.get('[data-testid="mf-change-folder"]').text()).toBe('换个文件夹')
    expect(w.find('[data-testid="mf-back-session"]').exists()).toBe(false)

    // 换个文件夹 → 切到 E 盘；浏览别处时出现「回到这个对话的文件夹」，点了回到会话目录。
    await w.get('[data-testid="mf-change-folder"]').trigger('click')
    // 选目录窗口的可见标题是「选择要查看的文件夹」（不是通用的「选择目录」）。
    expect(document.body.querySelector('[data-testid="stub-pick"]')!.getAttribute('data-title')).toBe('选择要查看的文件夹')
    await document.body.querySelector<HTMLElement>('[data-testid="stub-pick"]')!.click()
    await flushPromises()
    expect(root(w)).toBe('E:\\data')
    expect(sub(w)).toBe('')
    expect(w.get('[data-testid="mf-back-session"]').text()).toBe('回到这个对话的文件夹')
    await w.get('[data-testid="mf-back-session"]').trigger('click')
    await flushPromises()
    expect(root(w)).toBe('D:\\works\\gitlab')
    expect(w.find('[data-testid="mf-back-session"]').exists()).toBe(false)

    // 盘符与目录名大小写、反斜杠与正斜杠都不算不同：选回「同一个目录」不算在浏览别处。
    PICK.value = 'd:/WORKS/GitLab'
    await w.get('[data-testid="mf-change-folder"]').trigger('click')
    await document.body.querySelector<HTMLElement>('[data-testid="stub-pick"]')!.click()
    await flushPromises()
    expect(w.find('[data-testid="mf-back-session"]').exists()).toBe(false)

    // 没有会话：机器默认工作目录。
    const bare = mountPanel({ workspace: 'C:\\Users\\me\\work' }, null)
    await flushPromises()
    expect(root(bare)).toBe('C:\\Users\\me\\work')
    // 既没有会话也没有默认工作目录：提示选一个文件夹（不再说「输入」）。
    const empty = mountPanel({}, null)
    await flushPromises()
    expect(empty.get('.mfp-notice').text()).toBe('选择一个文件夹开始浏览。')

    // 配了允许目录：不出现「换个文件夹」；会话目录写成小写盘符也认得出是这个允许目录下的子目录，并定位过去。
    const limited = mountPanel({ workspaces: ['D:\\works'], workspace: 'D:\\works' }, 'd:\\Works\\a\\b')
    await flushPromises()
    expect(limited.find('[data-testid="mf-change-folder"]').exists()).toBe(false)
    expect(root(limited)).toBe('D:\\works')
    expect(sub(limited)).toBe('a/b')
    expect(limited.find('[data-testid="mf-session-outside"]').exists()).toBe(false)
    // 会话目录在允许范围外：不切根，说一句。
    const outside = mountPanel({ workspaces: ['D:\\works'], workspace: 'D:\\works' }, 'E:\\x')
    await flushPromises()
    expect(root(outside)).toBe('D:\\works')
    expect(outside.get('[data-testid="mf-session-outside"]').text()).toBe('这个对话的文件夹不在这台电脑允许访问的范围内')

    // 英文界面不混中文。
    locale.value = 'en'
    await flushPromises()
    expect(w.get('[data-testid="mf-change-folder"]').text()).toBe('Change folder')
    expect(outside.get('[data-testid="mf-session-outside"]').text()).not.toMatch(/[一-鿿]/)
  })
})

describe('文件区的目录缓存与增量', () => {
  afterEach(() => vi.restoreAllMocks())
  it('第二次打开同一目录：请求没回来就先显示缓存，带上次的版本与订阅编号；增量原位应用，基准对不上就整列重取，失败时保留列表并只弹一条提醒', async () => {
    for (const x of [...useToasts().items.value]) dismissToast(x.id)
    const file = (name: string): FileEntry => ({ name, size: 1, mtime: 1_700_000_000, isDir: false })
    const frames: Record<string, unknown>[] = []
    const answers: Array<(p: Record<string, unknown>) => Promise<FileTreeResponse>> = []
    vi.spyOn(kite, 'sendFileRequest').mockImplementation(((_: string, payload: Record<string, unknown>) => {
      frames.push(payload)
      return answers.shift()!(payload)
    }) as never)
    const unwatched = vi.spyOn(kite, 'sendFileTreeUnwatch').mockImplementation(() => {})
    const head = { reqId: 'r', machineId: 'm1', root: '/work/repo', relPath: '' }
    const pinia = createPinia()
    useFleetStore(pinia).machines = [{ id: 'm1', online: true, owned: true, pending: 0, agents: [], os: 'linux', fileTreeWatch: true } as unknown as Machine]
    const open = () => mount(MachineFilesPanel, { props: { machineId: 'm1', sessionRoot: '/work/repo', active: true }, global: { plugins: [pinia], stubs: { DirPicker: DirPickerStub, KSelect: true } }, attachTo: document.body })
    const delta = (over: Partial<FileTreeDelta>) => (kite as unknown as { dispatch(raw: string): void }).dispatch(JSON.stringify({ type: 'file.tree.delta', payload: { ...head, baseVersion: 'v1', version: 'v2', added: [], changed: [], removed: [], dropped: false, ...over } }))

    // 第一次打开：没有缓存，请求带订阅编号、不带版本。
    answers.push(async () => ({ ...head, version: 'v1', entries: [file('a.txt'), file('b.txt')] }))
    const first = open()
    await flushPromises()
    expect(frames[0]).toMatchObject({ machineId: 'm1', root: '/work/repo', watch: true })
    expect(frames[0].known).toBeUndefined()
    expect(first.text()).toContain('a.txt')
    first.unmount()

    // 第二次打开：请求还没回来，缓存里的条目已经在了；请求带上次的版本，订阅编号换了新的。
    let release!: (r: FileTreeResponse) => void
    answers.push(() => new Promise<FileTreeResponse>((resolve) => { release = resolve }))
    const second = open()
    await flushPromises()
    expect(second.text()).toContain('a.txt')
    expect(second.text()).toContain('b.txt')
    expect(frames[1]).toMatchObject({ known: 'v1', watch: true })
    expect(frames[1].watchId).not.toBe(frames[0].watchId)
    release({ ...head, version: 'v1', entries: [], unchanged: true })
    await flushPromises()
    expect(second.text()).toContain('b.txt')

    // 基准对得上的增量：原位应用，不再发请求。
    delta({ added: [file('c.txt')], removed: ['b.txt'] })
    await flushPromises()
    expect(second.text()).toContain('c.txt')
    expect(second.text()).not.toContain('b.txt')
    expect(frames).toHaveLength(2)

    // 基准对不上：整列重取（不带版本）；这次失败，列表保持原样，只弹一条带「重试」的提醒。
    answers.push(() => Promise.reject(new Error('boom')))
    delta({ baseVersion: 'zzz', version: 'v9' })
    await flushPromises()
    expect(frames).toHaveLength(3)
    expect(frames[2].known).toBeUndefined()
    // 换新编号重订之前，旧编号已经退订。
    expect(unwatched).toHaveBeenLastCalledWith({ machineId: 'm1', root: '/work/repo', relPath: '', watchId: frames[1].watchId })
    expect(frames[2].watchId).not.toBe(frames[1].watchId)
    expect(second.text()).toContain('c.txt')
    const toasts = useToasts().items.value
    expect(toasts).toHaveLength(1)
    expect(toasts[0]).toMatchObject({ kind: 'warn', message: '没能刷新，先显示上次的内容', action: { label: '重试' } })
  })
})

