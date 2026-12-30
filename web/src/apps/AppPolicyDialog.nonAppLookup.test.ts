// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { config } from '../api/config'
import { pluginsApi } from '../api/plugins'
import OpsTierPicker from '../components/ops/OpsTierPicker.vue'
import { installTestAuth } from '../test/auth.fixture'
import { useAppsStore } from '../stores/apps'
import AppPolicyDialog from './AppPolicyDialog.vue'
import { cachedOpsPlugin, clearOpsPluginCache, lookupOpsPlugin, useHostOpen } from './hostOpen'
import { useAuthStore } from '../stores/auth'

const L = (zh: string, en = zh) => ({ zh, en })
const policy: Record<string, string> = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
const opsPlugin = (installId: string, serviceId: string, name = '阿里云') => ({
  installId, serviceId, kind: 'package', name: 'aliyun', displayName: L(name), description: L(''), category: 'ops',
  version: '1.1.0', source: 'official', scope: 'user', state: 'active', runOn: { kind: 'remote' }, credentialState: 'ready',
  permissions: { tools: [{ name: 'aliyun_start', label: L('开机'), risk: 'write' }], hosts: [], runOptions: [] },
  cards: [], editable: true, policy,
})
const appPlugin = (installId = 'ad_host_app') => ({
  installId, serviceId: `svc_${installId}`, kind: 'package', name: 'host', displayName: L('宿主应用'), description: L(''), category: 'other',
  version: '1.0.0', source: 'builtin', scope: 'user', state: 'active', runOn: { kind: 'remote' }, credentialState: 'none',
  permissions: { tools: [], hosts: [], runOptions: [], app: [{ id: 'ops_view', name: L('查看'), detail: L(''), state: 'allowed' }, { id: 'ops_act', name: L('操作'), detail: L(''), state: 'allowed' }] },
  cards: [], editable: true, app: { views: [{ name: 'main', title: L('主界面') }], entry: 'main', navDefault: 'shown', uses: [], opens: `/apps/${installId}` },
})

const reply = (status: number, data: unknown = {}) => ({
  ok: status < 400, status,
  headers: { get: (k: string) => (k.toLowerCase() === 'content-type' ? 'application/json' : null) },
  json: async () => data, text: async () => JSON.stringify(data), blob: async () => new Blob(['x']),
}) as unknown as Response

let wrapper: VueWrapper | undefined
let reqs: string[]
let held: Record<string, (() => void)[]> = {}
let server = policy
beforeEach(() => {
  config.mock = false
  installTestAuth('tok')
  setActivePinia(createPinia())
  clearOpsPluginCache()
  reqs = []
  held = {}
  server = policy
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const path = url.replace(/^\/api/, '')
    reqs.push(`${init?.method ?? 'GET'} ${path}`)
    if (held[path]) await new Promise<void>((go) => held[path]!.push(go))
    if (path === '/plugins/mcp_svc_nonapp_lookup') return reply(200, opsPlugin('ad_nonapp_policy_1', 'mcp_svc_nonapp_lookup'))
    if (path === '/plugins/ad_nonapp_policy_1') return reply(200, { ...opsPlugin('ad_nonapp_policy_1', 'mcp_svc_nonapp_lookup'), policy: server })
    if (path === '/plugins/ad_nonapp_policy_2' || path === '/plugins/mcp_svc_nonapp_lookup_2') return reply(200, opsPlugin('ad_nonapp_policy_2', 'mcp_svc_nonapp_lookup_2', '火山引擎'))
    return reply(404, { code: 'not_found' })
  }))
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})

it('运维权限弹框对非应用插件按 serviceId / installId 单条查询并独立轻缓存，不依赖 appsStore', async () => {
  // appsStore 只有带界面的应用：非应用运维插件不在里面。
  useAppsStore().setPlugins([appPlugin() as never])
  wrapper = mount(AppPolicyDialog, { props: { installId: 'ad_nonapp_policy_1' }, attachTo: document.body })
  await vi.waitFor(() => expect(document.querySelector('[data-testid="app-policy-dialog"]')).not.toBeNull())
  expect(document.querySelector('[data-testid="app-policy-dialog"]')!.textContent).toContain('「阿里云」允许做什么')
  expect(reqs).toEqual(['GET /plugins/ad_nonapp_policy_1'])

})

it('重新打开取最新权限：别处收紧的「删除」不会被首帧旧缓存写回去', async () => {
  const open = async () => {
    wrapper?.unmount()
    wrapper = mount(AppPolicyDialog, { props: { installId: 'ad_nonapp_policy_1' }, attachTo: document.body })
    await flushPromises()
  }
  await open()
  // 另一台设备或智能体把「删除」改成了「关闭」。
  server = { ...policy, delete: 'off' }
  held['/plugins/ad_nonapp_policy_1'] = []
  await open()
  const picker = () => wrapper!.findComponent(OpsTierPicker)
  // 首帧用缓存垫着，读到最新之前不让改。
  expect(picker().props('readonly')).toBe(true)
  expect(picker().props('modelValue')).toMatchObject({ delete: 'ask' })
  held['/plugins/ad_nonapp_policy_1']!.splice(0).forEach((go) => go())
  await flushPromises()
  expect(picker().props('readonly')).toBe(false)
  picker().vm.$emit('update:modelValue', { ...picker().props('modelValue'), write: 'ask' })
  await flushPromises()
  const save = vi.spyOn(pluginsApi, 'setPolicy').mockImplementation(async (p, next) => ({ ...p, policy: next }))
  document.querySelector<HTMLElement>('[data-testid="app-policy-save"]')!.click()
  await flushPromises()
  expect(save.mock.calls[0]![1]).toMatchObject({ write: 'ask', delete: 'off' })
  save.mockRestore()
})

it('换目标时更早发出的查询回来不覆盖新目标（targetId 核对）', async () => {
  held['/plugins/ad_nonapp_policy_1'] = []
  wrapper = mount(AppPolicyDialog, { props: { installId: 'ad_nonapp_policy_1' }, attachTo: document.body })
  await vi.waitFor(() => expect(held['/plugins/ad_nonapp_policy_1']!.length).toBe(1))
  await wrapper.setProps({ installId: 'ad_nonapp_policy_2' })
  await vi.waitFor(() => expect(document.querySelector('[data-testid="app-policy-dialog"]')?.textContent).toContain('火山引擎'))
  held['/plugins/ad_nonapp_policy_1']!.splice(0).forEach((go) => go())
  await flushPromises()
  expect(document.querySelector('[data-testid="app-policy-dialog"]')!.textContent).toContain('火山引擎')
  expect(document.querySelector('[data-testid="app-policy-dialog"]')!.textContent).not.toContain('阿里云')
})

it('运维缓存按账号隔离，clear 后失效，跨号在途结果不回写', async () => {
  const auth = useAuthStore()
  auth.user = { id: 'u_a' } as never
  expect(await lookupOpsPlugin('ad_nonapp_policy_2')).toBeTruthy()
  expect(cachedOpsPlugin('mcp_svc_nonapp_lookup_2')).toBeTruthy()
  expect(reqs).toEqual(['GET /plugins/ad_nonapp_policy_2'])
  clearOpsPluginCache()
  expect(cachedOpsPlugin('ad_nonapp_policy_2')).toBeUndefined()
  await lookupOpsPlugin('ad_nonapp_policy_2')
  expect(reqs).toEqual(['GET /plugins/ad_nonapp_policy_2', 'GET /plugins/ad_nonapp_policy_2'])

  auth.user = { id: 'u_b' } as never
  expect(cachedOpsPlugin('ad_nonapp_policy_2')).toBeUndefined()

  auth.user = { id: 'u_a' } as never
  held['/plugins/ad_nonapp_policy_1'] = []
  const pending = lookupOpsPlugin('ad_nonapp_policy_1')
  await vi.waitFor(() => expect(held['/plugins/ad_nonapp_policy_1']!.length).toBe(1))
  auth.user = { id: 'u_c' } as never
  held['/plugins/ad_nonapp_policy_1']!.splice(0).forEach((go) => go())
  expect(await pending).toBeUndefined()
  expect(cachedOpsPlugin('ad_nonapp_policy_1')).toBeUndefined()
})

it('host.open ops.policy 按 serviceId 单条查询并打开弹框', async () => {
  const host = useAppsStore()
  host.setPlugins([appPlugin() as never])
  let api!: ReturnType<typeof useHostOpen>
  const Harness = defineComponent({
    setup() {
      api = useHostOpen({ push: () => {}, here: () => ({ path: '/', query: {} }), app: () => ({ installId: 'ad_host_app', name: 'host', title: 'Host', canOpen: [] }) })
      return () => null
    },
  })
  wrapper = mount(Harness)
  const opened = api.open('ops.policy', { serviceId: 'mcp_svc_nonapp_lookup_2' })!
  expect(opened).not.toBeNull()
  await vi.waitFor(() => expect(api.dialog.value).toMatchObject({ kind: 'policy', installId: 'ad_nonapp_policy_2' }))
  expect(reqs).toEqual(['GET /plugins/mcp_svc_nonapp_lookup_2'])
  api.close()
  expect(await opened).toEqual({ changed: false })
})
