// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { locale } from '../i18n'
import { useUiModeStore } from '../stores/uiMode'
import { useSessionStore } from '../stores/session'
import { dismissToast, useToasts } from '../composables/useToast'
import { unappliedLines } from '../util/unapplied'
import type { Session } from '../wire/view'
import SessionStage from './SessionStage.vue'
import ChatView from './chat/ChatView.vue'

// 极客模式页头的「换成对话模式」：走统一的切换函数；失败只留一句中性的话（可关），入口还在，键盘焦点回终端。
const focus = vi.fn()
const TerminalStub = { name: 'TerminalView', template: '<div data-testid="stub-terminal" />', setup: (_: unknown, { expose }: { expose: (o: object) => void }) => expose({ refit: () => {}, focus }) }
const STUBS = {
  TerminalView: TerminalStub, AttachPip: true, TermInputRecovery: true, DeliveryNotice: true, LoginHelpDialog: true, PopupMenu: true, ConfirmDialog: true,
}
const session = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: true } as unknown as Session
const PopupStub = { name: 'PopupMenu', props: ['items', 'open'], template: '<div />' }
const mountStage = (chatSwitch: boolean, barTarget?: HTMLElement) =>
  mount(SessionStage, { props: { session, chatSwitch, barTarget }, global: { stubs: { ...STUBS, PopupMenu: PopupStub } } })

beforeEach(() => {
  setActivePinia(createPinia())
  useUiModeStore().mode = 'geek'
  locale.value = 'zh'
  focus.mockClear()
  vi.spyOn(kite, 'requestHistory').mockImplementation(() => {})
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); locale.value = 'zh' })

describe('极客模式页头换成对话模式', () => {
  it('不能挂对话流的会话没有入口；有入口时点它走统一切换，失败留一句可关的话并把焦点还给终端，英文界面不混中文', async () => {
    expect(mountStage(false).find('[data-testid="stage-to-chat"]').exists()).toBe(false)

    const store = useUiModeStore()
    const choose = vi.spyOn(store, 'choose').mockImplementation(async () => {
      store.saveError = 'failed'
      return false
    })
    const w = mountStage(true)
    const btn = w.get('[data-testid="stage-to-chat"]')
    expect(btn.text()).toBe('换成对话模式')
    await btn.trigger('click')
    await flushPromises()
    expect(choose).toHaveBeenCalledWith('easy')
    expect(w.get('[data-testid="stage-mode-note"]').text()).toContain('没有保存成功')
    expect(w.get('[data-testid="stage-mode-note"]').text()).not.toMatch(/failed|conflict|uiMode/)
    expect(focus).toHaveBeenCalledTimes(1)
    expect(w.get('[data-testid="stage-to-chat"]').attributes('disabled')).toBeUndefined()
    expect(w.find('[data-testid="session-kill-action"]').exists()).toBe(false) // 在跑的会话页头没有「关闭对话」

    await w.get('[data-testid="stage-mode-note-close"]').trigger('click')
    expect(w.find('[data-testid="stage-mode-note"]').exists()).toBe(false)

    locale.value = 'en'
    await flushPromises()
    expect(w.get('[data-testid="stage-to-chat"]').text()).toBe('Switch to Chat mode')

    // 页头放不下（窄屏）：收进「更多」，排第一位
    vi.stubGlobal('ResizeObserver', class { constructor(private cb: () => void) {} observe() { this.cb() } disconnect() {} })
    const host = document.createElement('div')
    host.className = 'ch'
    const bar = document.createElement('div')
    host.appendChild(bar)
    document.body.appendChild(host)
    const narrow = mountStage(true, bar)
    await flushPromises()
    expect(narrow.find('[data-testid="stage-to-chat"]').exists()).toBe(false)
    const items = narrow.getComponent({ name: 'PopupMenu' }).props('items') as { testid: string }[]
    expect(items[0]?.testid).toBe('stage-to-chat')
    expect(items.map((i) => i.testid)).not.toContain('session-kill-action') // 「更多」里也没有
    host.remove()
    vi.unstubAllGlobals()
    locale.value = 'zh' // 上面英文断言之后切回中文

    // OpenCode 1.x 的对话页（只显示终端的那一块）：能在设备页改用云鸢维护的版本时多说一句、给主按钮「去设备页」+ 次按钮「换成极客模式」；
    // 够不着这个办法时仍是「这个智能体只能在极客模式里使用」。英文界面不混中文。
    const chat = (availability: 'managedVersion' | 'terminalOnly') =>
      mount(ChatView, {
        props: { entries: [], agent: 'OpenCode', load: 'ready', availability, loadDiff: async () => '', loadEditDiff: async () => '', loadSubtask: async (id: string) => ({ sessionId: 's', actionId: id, ok: true, epoch: 'e', rev: 1, items: [] }) },
        // 前面挂着的页头还会跟着语言重画：沿用同一份桩，免得它们重画时挂出真的终端。
        global: { stubs: { ...STUBS, PopupMenu: PopupStub, RouterLink: true } },
      })
    const managed = chat('managedVersion')
    expect(managed.get('[data-testid="chat-managed-version"]').text()).toBe('这台电脑上的 OpenCode 版本较旧，用不了对话模式。在设备页的「编码工具」里升级后，新开的对话就能用。')
    expect(managed.get('[data-testid="chat-to-tools"]').text()).toBe('去设备页')
    expect(managed.get('[data-testid="chat-to-geek"]').text()).toBe('换成极客模式')
    await managed.get('[data-testid="chat-to-tools"]').trigger('click')
    await managed.get('[data-testid="chat-to-geek"]').trigger('click')
    expect(managed.emitted('openTools')).toHaveLength(1)
    expect(managed.emitted('geek')).toHaveLength(1)
    // 窄屏换行时「对话模式」「编码工具」不许拆开：这两个词各自被包成不断行的一段。
    expect(managed.findAll('.chv-keep').map((e) => e.text())).toEqual(['对话模式', '设备页', '编码工具'])
    const plain = chat('terminalOnly')
    expect(plain.find('[data-testid="chat-managed-version"]').exists()).toBe(false)
    expect(plain.find('[data-testid="chat-to-tools"]').exists()).toBe(false)
    expect(plain.get('[data-testid="chat-terminal-only"]').text()).toContain('这个智能体只能在极客模式里使用')
    locale.value = 'en'
    await flushPromises()
    expect(managed.get('[data-testid="chat-managed-version"]').text()).toBe("OpenCode on this computer is too old for Chat mode. Update it in Coding tools on the Devices page, and new chats will be able to use it.")
    expect(managed.get('[data-testid="chat-to-tools"]').text()).toBe('Go to Devices')
    expect(managed.get('[data-testid="chat-terminal-only"]').text()).not.toMatch(/[一-鿿]/)

    locale.value = 'zh' // 上面最后一段停在英文界面
    // 终端对话也弹「没生效」浮层：起会话带来未生效项时在角落弹一次（不占位），再挂一份不重复弹。
    const toasts = useToasts()
    for (const item of [...toasts.items.value]) dismissToast(item.id)
    useSessionStore().unapplied.s1 = { value: { options: ['permission'], details: [{ code: 'permission', reason: 'not_supported' }] }, added: 1 }
    mountStage(false)
    await flushPromises()
    expect(toasts.items.value.map((item) => item.message)).toEqual(['没生效：权限设置（这个智能体不支持）'])
    expect(toasts.items.value[0].action).toBeUndefined()
    mountStage(false)
    await flushPromises()
    expect(toasts.items.value).toHaveLength(1)
    // F-MCP-J7：旧电脑把云鸢工具没接上报成「没生效」时不弹浮层、不出行（工具连接看页头）。
    for (const item of [...toasts.items.value]) dismissToast(item.id)
    useSessionStore().applyEvent({ type: 'session.unapplied', payload: { sessionId: 's1', unappliedOptions: ['kite_tools'], unappliedDetails: [{ code: 'kite_tools', reason: 'not_ready_first_turn' }] } } as never)
    await flushPromises()
    expect(toasts.items.value).toHaveLength(0)
    expect(unappliedLines(useSessionStore().unapplied.s1?.value)).toEqual(['没生效：权限设置（这个智能体不支持）'])
  })
})
