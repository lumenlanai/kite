// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { kite } from '../api/ws'
import { useAsideState } from '../composables/useAsideState'
import type { Session } from '../wire/view'
import SessionAside from './SessionAside.vue'

// 对话页右栏的「对话」页签：任何对话里页签下面都直接是原有各节（Git 状态等），
// 轻量行动的成员、协理对话也一样，不再多出「成员动态提醒」「本批进度」两张卡。
const base = { id: 's1', machineId: 'm1', agent: 'claude', vendor: 'claude-code', kind: 'agent', tui: true, running: false }
const lightMember = { ...base, action: { kind: 'light', id: 'act_light' }, task: { id: 'task_light' } } as unknown as Session
const coordinator = { ...base, task: { id: 'task_coord', codename: '牵线', coordinator: true, lane: 'K1' }, action: { kind: 'coded', id: 'act_coord' } } as unknown as Session
const STUBS = { MachineFilesPanel: true, SessionFilePanel: true, ActionRenameDialog: true }

// jsdom 没有排版：按按钮的 data-testid 给 offsetLeft / offsetWidth 一套固定值，用来核对滑块摆到了选中的那个页签上。
const POS: Record<string, [number, number]> = { 'aside-tab-files': [2, 40], 'aside-tab-session': [44, 52] }
function stubTabLayout() {
  const pick = (el: HTMLElement) => POS[el.getAttribute('data-testid') ?? '']
  vi.spyOn(HTMLElement.prototype, 'offsetLeft', 'get').mockImplementation(function (this: HTMLElement) { return pick(this)?.[0] ?? 0 })
  vi.spyOn(HTMLElement.prototype, 'offsetWidth', 'get').mockImplementation(function (this: HTMLElement) { return pick(this)?.[1] ?? 0 })
  vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockImplementation(function (this: HTMLElement) { return pick(this) ? 24 : 0 })
}

describe('对话页右栏', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.spyOn(kite, 'requestGitStatus').mockImplementation(() => {})
  })

  it('右栏：轻量行动成员与协理对话都没有「成员动态提醒」「本批进度」两张卡、页签下第一节是 Git 状态；页签滑块跟着选中的页签走，收起态没有滑块', async () => {
    stubTabLayout()
    useAsideState().setAsideTab('session')
    for (const session of [lightMember, coordinator]) {
      const w = mount(SessionAside, { props: { session }, global: { stubs: STUBS } })
      await flushPromises()
      expect(w.find('[data-testid="aov-member-alerts"]').exists()).toBe(false)
      expect(w.find('[data-testid="batch-board-row"]').exists()).toBe(false)
      expect(w.get('.aside-session').element.firstElementChild?.getAttribute('data-section')).toBe('git')
      w.unmount()
    }

    // 页签滑块：摆在选中的页签上（位置、宽高取自按钮），点另一个页签就挪过去；收起态不渲染。
    const aside = useAsideState()
    const w = mount(SessionAside, { props: { session: lightMember }, global: { stubs: STUBS } })
    await flushPromises()
    const ind = () => w.get('[data-testid="aside-tab-ind"]')
    expect(ind().attributes('style')).toContain('translate(44px, 0px)')
    expect(ind().attributes('style')).toContain('width: 52px')
    await w.get('[data-testid="aside-tab-files"]').trigger('click')
    await flushPromises()
    expect(ind().attributes('style')).toContain('translate(2px, 0px)')
    expect(ind().attributes('style')).toContain('width: 40px')
    expect(w.get('[data-testid="aside-tab-files"]').classes()).toContain('on')
    aside.toggleAsideCollapsed()
    await flushPromises()
    expect(w.find('[data-testid="aside-tab-ind"]').exists()).toBe(false)
    aside.toggleAsideCollapsed()
    w.unmount()
  })
})
