// @vitest-environment jsdom
// C6 文件区的根：不限目录的机器默认显示会话目录（不是机器默认工作目录那一盘），能切到别的盘、能回到会话目录，
// Windows 形态的路径整段不分大小写；配了允许目录的机器只能在其内切换，会话目录在范围外时说一句。
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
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
