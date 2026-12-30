// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { pluginsApi, type PluginView } from '../../api/plugins'
import PluginConfirmPane from './PluginConfirmPane.vue'
import PluginDetail from './PluginDetail.vue'
import { pluginMenu } from './pluginMenu'
import { pluginStatus, targetText } from './pluginText'

const view = (over: Partial<PluginView> = {}): PluginView => ({
  installId: 'ad_r', kind: 'package', name: 'reader', displayName: { zh: '读取器', en: 'Reader' }, description: { zh: '', en: '' },
  category: 'other', version: '1.0.0', source: 'official', scope: 'user', state: 'active', credentialState: 'none', cards: [], editable: true,
  runOn: { kind: 'machine', machineId: 'm1', machineIds: ['m1'] },
  permissions: { tools: [], hosts: [], runOptions: ['machine'], multiMachine: true }, ...over,
} as never)

beforeEach(() => { setActivePinia(createPinia()) })
afterEach(() => { vi.restoreAllMocks(); document.body.innerHTML = '' })

it('等电脑上线：说明在等、能停用；逐台状态带原因和待更新版本', () => {
  const waiting = view({ state: 'installing', code: 'waiting_machine' })
  expect(pluginStatus(waiting)).toMatchObject({ text: '等待电脑上线', dot: 'off' })
  expect(pluginMenu(waiting, () => {}).map((i) => i.testid)).toContain('plugin-disable')
  expect([
    targetText({ machineId: 'm', state: 'failed', code: 'prepare_timeout' }),
    targetText({ machineId: 'm', state: 'failed', code: 'some_internal_code' }),
    targetText({ machineId: 'm', state: 'waiting', pendingVersion: '1.1.0' }),
    targetText({ machineId: 'm', state: 'active', code: 'upgrade_timeout' }),
  ]).toEqual(['没装上：太久没有装好', '没装上', '上线后更新到 1.1.0', '可用，更新没成功'])
})

it('第三方多机应用能更改运行位置；电脑没有名字时不露编号', async () => {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:p(.*)*', component: { template: '<div />' } }] })
  const p = view({ source: 'third_party', runOn: { kind: 'machine', machineId: 'm1', machineIds: ['m1'], targets: [{ machineId: 'm_secret', state: 'active' }] } })
  const w = mount(PluginDetail, { props: { plugin: p }, global: { plugins: [router] } })
  await flushPromises()
  expect(w.find('[data-testid="plugin-change-run"]').exists()).toBe(true)
  expect(w.get('[data-testid="plugin-targets"]').text()).toContain('未命名的电脑')
  expect(w.text()).not.toContain('m_secret')
})

it('一台电脑都没有时不能选「所有电脑」保存；离线的电脑可以勾选', async () => {
  const machines = vi.spyOn(pluginsApi, 'machines').mockResolvedValue([])
  const empty = mount(PluginConfirmPane, { props: { kind: 'runOn', plugin: view() }, attachTo: document.body })
  await flushPromises()
  await empty.get('[data-testid="plugin-run-all"]').trigger('click')
  expect(empty.find('[data-testid="plugin-run-none"]').exists()).toBe(true)
  expect(empty.get('[data-testid="plugin-confirm-go"]').attributes('disabled')).toBeDefined()
  empty.unmount()

  machines.mockResolvedValue([{ id: 'm1', name: '台式机', online: true }, { id: 'm2', name: '笔记本', online: false }] as never)
  const set = vi.spyOn(pluginsApi, 'setState').mockResolvedValue(view())
  const w = mount(PluginConfirmPane, { props: { kind: 'runOn', plugin: view() }, attachTo: document.body })
  await flushPromises()
  await w.findAll('[data-testid="plugin-run-machines"] input')[1]!.setValue(true)
  await w.get('[data-testid="plugin-confirm-go"]').trigger('click')
  await flushPromises()
  expect(set).toHaveBeenCalledWith('ad_r', 'active', { kind: 'machine', machineIds: ['m1', 'm2'] })
})
