// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { Machine } from '../wire/view'
import DeviceMachineMenu from './DeviceMachineMenu.vue'
import MachineUpdateDialog from './MachineUpdateDialog.vue'
import { MachineUpdateError, previewMachineUpdate } from '../api/machineUpdate'

vi.mock('vue-router', async (original) => ({
  ...await original<typeof import('vue-router')>(),
  useRoute: () => ({ query: {} }),
}))
vi.mock('../api/machineUpdate', async (original) => ({
  ...await original<typeof import('../api/machineUpdate')>(),
  previewMachineUpdate: vi.fn(),
}))

// 设备页电脑菜单里的「更新云鸢」：有没有这一项、点开时默认哪个安装时机，与卡片同一份判断（machineUpdateBadge）。
const machine = (over: Partial<Machine> = {}): Machine => ({
  id: 'm1', online: true, os: 'linux', owned: true, pending: 0, agents: [], updateHeld: true, upgradePendingTarget: 'v0.29.7', ...over,
})
const MENU = '更新云鸢'

async function open(m: Machine) {
  const w = mount(DeviceMachineMenu, { props: { open: true, x: 20, y: 20, machine: m }, attachTo: document.body })
  await flushPromises()
  const item = [...document.body.querySelectorAll<HTMLButtonElement>('.ctx-item')].find((b) => b.textContent?.includes(MENU))
  return { w, item }
}

describe('设备页电脑菜单里的「更新云鸢」', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('没开调试页的部署不出「调试」；确认框带上调用方给的后果', async () => {
    const labels = () => [...document.body.querySelectorAll('.ctx-item')].map((b) => b.textContent?.trim())
    const { w } = await open(machine())
    expect(labels()).toContain('调试页')
    await w.setProps({ debugEnabled: false, detachNote: '移除后无法自行重新接入' })
    expect(labels()).not.toContain('调试页')
    for (const label of ['轮换 token', '移除机器']) {
      ;[...document.body.querySelectorAll<HTMLElement>('.ctx-item')].find((b) => b.textContent?.includes(label))!.click()
      await flushPromises()
      expect(document.body.querySelector('.cd-lines')?.textContent).toContain('移除后无法自行重新接入')
      document.body.querySelector<HTMLElement>('.cd-cancel')!.click()
      await flushPromises()
    }
    w.unmount()
  })

  it('暂停自动更新时，空闲可以立即安装，忙时默认空闲时安装，未知状态无入口', async () => {
    const withItem: [Partial<Machine>, string][] = [
      [{ updateState: 'ready' }, 'now'],
      [{ updateState: 'idle' }, 'now'],
      [{ updateState: 'busy' }, 'when_idle'],
      [{ updateState: 'scheduled', updateHeld: true }, 'cancel'],
    ]
    for (const [over, mode] of withItem) {
      const m = machine(over)
      const { w, item } = await open(m)
      expect(item, JSON.stringify(over)).toBeTruthy()
      item!.click()
      expect(w.emitted('upgrade')![0]).toEqual([m, mode])
      w.unmount()
      document.body.innerHTML = ''
    }
    const preview = vi.mocked(previewMachineUpdate)
    const ready = {
      mode: 'when_idle' as const, machine: { id: 'm1', name: '电脑', targetVersion: 'v0.29.7' },
      sessions: [], activeRemoteCommands: [], expiresAt: '2026-12-17T09:00:00Z', confirmationToken: 'ticket',
    }
    const stale = new MachineUpdateError('preview_stale', 409, '预览已过期')
    let rejectFirst: (reason: unknown) => void = () => {}
    let rejectSecond: (reason: unknown) => void = () => {}
    preview.mockResolvedValueOnce(ready)
      .mockImplementationOnce(() => new Promise((_, reject) => { rejectFirst = reject }))
      .mockImplementationOnce(() => new Promise((_, reject) => { rejectSecond = reject }))
      .mockResolvedValue({ ...ready, mode: 'now' })
    const dialog = mount(MachineUpdateDialog, {
      props: { machine: machine({ updateState: 'busy' }), initialMode: 'when_idle' },
      attachTo: document.body,
    })
    await flushPromises()
    const find = (id: string) => document.querySelector<HTMLElement>(`[data-testid="${id}"]`)
    const structure = () => Array.from(find('update-body')!.children, (el) => el.className)
    const readyStructure = structure()
    expect(find('update-mode-when_idle')).toBeTruthy()
    find('update-mode-now')!.click()
    await flushPromises()
    const loadingStructure = structure()
    rejectFirst(stale)
    await flushPromises()
    expect(structure()).toEqual(loadingStructure)
    expect(find('update-stale')?.closest('.mud-head')).toBeTruthy()
    expect((find('update-confirm') as HTMLButtonElement).disabled).toBe(true)
    rejectSecond(stale)
    await flushPromises()
    expect(preview.mock.calls.slice(1)).toEqual([['m1', 'now'], ['m1', 'now']])
    expect(find('update-title')?.textContent).toContain('立即')
    expect(find('update-retry')?.textContent).toBe('重新预览')
    expect((find('update-confirm') as HTMLButtonElement).disabled).toBe(true)
    preview.mockResolvedValueOnce({ ...ready, mode: 'now' })
    find('update-retry')!.click()
    await flushPromises()
    expect(structure()).toEqual(readyStructure)
    dialog.unmount()
    preview.mockReset()

    const without: Partial<Machine>[] = [
      { updateState: 'unavailable', updateUnavailable: 'activity_unknown' },
      { updateState: 'unavailable', updateUnavailable: 'offline', online: false },
      { updateState: 'ready', owned: false },
      { updateState: 'installing' },
      { updateState: 'unavailable', updateUnavailable: 'paused' },
    ]
    for (const over of without) {
      const { w, item } = await open(machine(over))
      expect(item, JSON.stringify(over)).toBeUndefined()
      w.unmount()
      document.body.innerHTML = ''
    }
  })
})
