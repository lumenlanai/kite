// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { Machine } from '../wire/view'
import DeviceMachineMenu from './DeviceMachineMenu.vue'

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

  it('暂停自动更新时：没有对话 / 对话空闲 / 有对话在忙 / 还不知道对话的在线电脑都有这一项且默认立即安装，已排队的点开是取消排队；离线、别人的、正在安装的没有', async () => {
    const withItem: [Partial<Machine>, string][] = [
      [{ updateState: 'ready' }, 'now'],
      [{ updateState: 'idle' }, 'now'],
      [{ updateState: 'busy' }, 'now'],
      [{ updateState: 'unavailable', updateUnavailable: 'activity_unknown' }, 'now'],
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
    const without: Partial<Machine>[] = [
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
