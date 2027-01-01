// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia, type Pinia } from 'pinia'
import { dismissToast, useToasts } from '../../composables/useToast'
import { useWebCapsStore } from '../../stores/webCaps'
import type { OpsCatalogEntry, OpsConnection, OpsRisk, OpsToolView } from '../../wire/events'

// 判据：「添加服务」弹框里凭据一行先读保管应用里可用的凭据数量（选定服务时只发一次，切换服务取消上一次），
// 框里选好并允许后收到 bound，一行变成已选好；启用请求体恰好是绑定编号（云服务器类另带登录公钥）；
// 启用失败分三类：网络类可原样再点、绑定失效要重新选、待接入过期要从头再来；启用成功但权限没存上时只重试存权限。
// 框消息的形态取自密钥保管应用 frameEnvelope 对 bound 的输出（见 frameProtocol.test.ts）。
vi.mock('../../api/config', async (orig) => ({ ...(await orig<typeof import('../../api/config')>()), ecoProductUrl: () => 'https://keytail.example' }))
vi.mock('../../api/mcpServicesApi', async (orig) => {
  const real = await orig<typeof import('../../api/mcpServicesApi')>()
  return { ...real, mcpApi: { egressMachines: vi.fn(async () => []), opsCredentialCounts: vi.fn() } }
})
vi.mock('../../api/ops', async (orig) => {
  const real = await orig<typeof import('../../api/ops')>()
  return { ...real, opsApi: { begin: vi.fn(), discard: vi.fn(async () => undefined), activate: vi.fn(), setPolicy: vi.fn(), test: vi.fn(), connect: vi.fn(), catalog: vi.fn(), service: vi.fn() } }
})

import { McpApiError, mcpApi } from '../../api/mcpServicesApi'
import { OpsApiError, opsApi } from '../../api/ops'
import AddConnectionDialog from './AddConnectionDialog.vue'

const BINDING = 'mb_AbCdEf0123456789'
const tool = (name: string, zh: string, en: string, risk: OpsRisk): OpsToolView => ({ name, label: { zh, en }, risk })
// 工具取自服务目录里这两家的真实条目（节选）：权限档只列这家实际有的风险级别。
const entry = (id: string, name: string, fields: number, tools: OpsToolView[], cloudServers = false): OpsCatalogEntry => ({
  id, name: { zh: name, en: name }, blurb: { zh: '', en: '' }, source: 'kite', authKind: 'token', provides: [], tools, help: { zh: '', en: '' }, cloudServers,
  fields: Array.from({ length: fields }, (_, i) => ({ key: `f${i}`, label: { zh: `字段${i}`, en: `Field ${i}` }, secret: true })),
})
const cloudflare = entry('cloudflare', 'Cloudflare', 1, [
  tool('list_dns_records', '查看解析记录', 'List DNS records', 'read'),
  tool('create_dns_record', '添加解析记录', 'Create DNS record', 'write'),
  tool('delete_dns_record', '删除解析记录', 'Delete DNS record', 'delete'),
])
const aliyun = entry('aliyun', '阿里云', 2, [
  tool('list_resources', '查看资源', 'List resources', 'read'),
  tool('stop_server', '停止服务器', 'Stop server', 'write'),
  tool('create_server', '创建服务器', 'Create server', 'cost'),
  tool('release_server', '释放服务器', 'Release server', 'delete'),
], true)
const conn = (over: Partial<OpsConnection> = {}): OpsConnection => ({
  serviceId: 'svc_pending', catalogId: 'cloudflare', name: 'Cloudflare', account: 'acct', scope: 'user', health: 'ok', writeMode: 'direct',
  policy: { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }, policyEditable: true, ...over,
})
const counts = (matched: number, untagged: number) => ({ matched, untagged })
const countsMock = vi.mocked(mcpApi.opsCredentialCounts)

const mountDialog = async (props: Record<string, unknown>) => {
  const w = mount(AddConnectionDialog, { props: { catalog: [cloudflare, aliyun], ...props }, global: { plugins: [pinia] }, attachTo: document.body })
  await flushPromises()
  return w
}
const q = (id: string) => document.querySelector(`[data-testid="${id}"]`) as HTMLElement
const click = async (el: Element | null) => {
  ;(el as HTMLElement).click()
  await flushPromises()
}
const row = () => q('ops-add-cred')
const state = () => row().getAttribute('data-state')
const toasts = () => useToasts().items.value.map((x) => x.message)
const frameUrl = () => new URL((document.querySelector('iframe') as HTMLIFrameElement).getAttribute('src') ?? '')
const hash = () => new URLSearchParams(frameUrl().hash.slice(1))
// 框发来一条消息：来源、通道号、版本都对（通道号取自框地址的 # 片段）。
const frameMsg = async (data: Record<string, unknown>) => {
  const iframe = document.querySelector('iframe') as HTMLIFrameElement
  window.dispatchEvent(new MessageEvent('message', { data: { v: 1, ch: hash().get('ch'), ...data }, origin: 'https://keytail.example', source: iframe.contentWindow }))
  await flushPromises()
}
const bound = (credentialId = 'c_prod') => frameMsg({ type: 'result', outcome: 'bound', bindingId: BINDING, credentialId })

// 组件与用例共用同一个 pinia：用例里打开的「保管应用」能力要被组件读到。
let pinia: Pinia
beforeEach(() => {
  pinia = createPinia()
  setActivePinia(pinia)
  useWebCapsStore().mcpCredentialVault = true
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.mocked(opsApi.service).mockReset().mockImplementation(async (id) => ({ ...(id === 'aliyun' ? aliyun : cloudflare), version: '1.2.0', previewHash: `ph-${id}` }))
  vi.mocked(opsApi.begin).mockReset().mockResolvedValue({ serviceId: 'svc_pending', serverTargetId: 'srv_1' })
  vi.mocked(opsApi.activate).mockReset().mockResolvedValue(conn())
  vi.mocked(opsApi.setPolicy).mockReset().mockResolvedValue(conn())
  vi.mocked(opsApi.test).mockReset().mockResolvedValue(conn())
  countsMock.mockReset().mockImplementation(async (_id, credentialId) => ({
    counts: counts(2, 1),
    ...(credentialId ? { item: { id: credentialId, name: '生产令牌', fit: 'matched' as const } } : {}),
  }))
  for (const x of useToasts().items.value) dismissToast(x.id)
})
afterEach(() => {
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

it('Cloudflare：先读数量（只发一次）→ 框里选好并允许 → 一行变成已选好 → 启用请求体恰好是绑定编号', async () => {
  const w = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('matched')
  expect(row().textContent).toContain('2 份Cloudflare凭据可以直接用')
  expect(countsMock).toHaveBeenCalledTimes(1)
  expect(countsMock.mock.calls[0].slice(0, 2)).toEqual(['cloudflare', undefined])

  await click(q('ops-add-vault'))
  expect(opsApi.begin).toHaveBeenCalledTimes(1)
  const url = frameUrl()
  expect([url.pathname, url.searchParams.get('service'), url.searchParams.get('type'), url.searchParams.get('targetId'), url.searchParams.get('name')]).toEqual(['/embed/mcp/bind', 'cloudflare', 'api_token', 'svc_pending', 'Cloudflare'])
  expect(hash().get('cap')).toBe('ops-choose.1')
  expect(hash().has('cred')).toBe(false) // 没有建议时不带预选编号
  // 查询串只有这几项：凭据编号与检索词都不进查询串。
  expect([...url.searchParams.keys()]).toEqual(['service', 'type', 'targetId', 'name', 'theme', 'lang'])

  await bound()
  expect(q('ops-add-vault-dialog')).toBeNull()
  expect(state()).toBe('picked')
  expect(row().textContent).toContain('生产令牌') // 名称再问一次得到（只有名称，没有值）
  expect(countsMock.mock.calls.at(-1)?.slice(0, 2)).toEqual(['cloudflare', 'c_prod'])

  await click(q('ops-add-connect'))
  expect(opsApi.activate).toHaveBeenCalledTimes(1)
  expect(opsApi.activate).toHaveBeenCalledWith('svc_pending', { keytailBindingId: BINDING })
  expect(q('ops-add-test')).not.toBeNull()
  // 「运维」应用经 host.open 打开这个弹框，宿主靠这两个信号给应用回「有没有改动」：完成 = connected + close，应用只拿到一个布尔值
  await vi.waitFor(() => expect(q('ops-add-done')).not.toBeNull())
  await click(q('ops-add-done'))
  expect([w.emitted('connected'), w.emitted('close')?.length, w.emitted('refresh')]).toEqual([[['cloudflare']], 1, undefined])
  w.unmount()
})

it('云服务器登录密钥那一步的框不接受 bound：收到就直接丢弃', async () => {
  const w = await mountDialog({ preset: 'aliyun' })
  await click(q('ops-add-vault'))
  await bound() // 选择那一步收下
  expect(state()).toBe('pickedServer')
  await click(q('ops-add-vault')) // 继续 → 服务器那一步
  expect(frameUrl().pathname).toBe('/embed/server/new')
  await bound('c_other')
  expect(q('ops-add-vault-dialog')).not.toBeNull() // 没有被当成结果
  w.unmount()
})

it('阿里云：bound 后还差登录密钥 → 继续 → 拿到公钥 → 启用请求体是绑定编号加公钥；中途可返回重新选', async () => {
  const w = await mountDialog({ preset: 'aliyun' })
  expect(row().textContent).toContain('阿里云凭据')
  await click(q('ops-add-vault'))
  await bound()
  expect(state()).toBe('pickedServer')
  expect(row().textContent).toContain('还差一步')
  expect(q('ops-add-connect').hasAttribute('disabled')).toBe(true)

  await click(q('ops-add-vault')) // 「继续」
  const url = frameUrl()
  expect([url.pathname, url.searchParams.get('target'), url.searchParams.get('mode')]).toEqual(['/embed/server/new', 'srv_1', 'create'])
  await click(q('ops-add-vault-back')) // 返回上一步：回到选择那一步，原绑定保留
  expect(frameUrl().pathname).toBe('/embed/mcp/bind')
  expect(state()).toBe('pickedServer')
  await click(document.querySelector('.acd.kt .acd-x:last-child'))
  await click(q('ops-add-vault'))
  expect(frameUrl().pathname).toBe('/embed/server/new')

  const key = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExample'
  await frameMsg({ type: 'result', outcome: 'saved', bindingId: 'sb_Abcdefghijkl', publicKey: key })
  expect(state()).toBe('picked')
  await click(q('ops-add-connect'))
  expect(opsApi.activate).toHaveBeenCalledWith('svc_pending', { keytailBindingId: BINDING, serverPublicKey: key })
  w.unmount()
})

it('智能体建议的凭据：带着编号核对一次，还可用就在行里提示并预选；已不可用则按普通状态显示并浮层提示', async () => {
  const suggested = { id: 'c_prod', name: '生产令牌', fit: 'matched' as const }
  const w = await mountDialog({ preset: 'cloudflare', presetCredential: suggested })
  expect(countsMock).toHaveBeenCalledTimes(1)
  expect(countsMock.mock.calls[0].slice(0, 2)).toEqual(['cloudflare', 'c_prod'])
  expect(state()).toBe('suggested')
  expect(row().textContent).toContain('生产令牌')
  await click(q('ops-add-vault'))
  expect(hash().get('cred')).toBe('c_prod') // 预选编号只在 # 片段里
  expect(frameUrl().search).not.toContain('c_prod')
  // 只核对、没连上就关掉：不发 connected / refresh（应用那边回 changed:false），待接入的连接被丢弃
  await click(document.querySelector('.acd-h .acd-x:last-child'))
  expect([w.emitted('connected'), w.emitted('refresh'), w.emitted('close')?.length]).toEqual([undefined, undefined, 1])
  expect(opsApi.discard).toHaveBeenCalledWith('svc_pending')
  vi.mocked(opsApi.discard).mockClear()
  w.unmount()

  document.body.innerHTML = ''
  countsMock.mockResolvedValueOnce({ counts: counts(1, 0), item: null })
  const gone = await mountDialog({ preset: 'cloudflare', presetCredential: suggested })
  expect(state()).toBe('matched')
  expect(toasts()).toContain('建议的凭据已不可用，请重新选一份')
  await click(q('ops-add-vault'))
  expect(hash().has('cred')).toBe(false)
  gone.unmount()
})

it('读取凭据数量：失败可重试；没连上保管应用、当前版本不支持各有一句；没有可用的就引导新建', async () => {
  countsMock.mockRejectedValueOnce(new McpApiError('mcp_vault_unreachable', 503))
  const w = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('failed')
  expect(toasts()).toContain('密钥保管应用暂时没有响应')
  await click(q('ops-add-cred-retry'))
  expect(state()).toBe('matched')
  w.unmount()

  document.body.innerHTML = ''
  countsMock.mockRejectedValueOnce(new McpApiError('ops_vault_not_connected', 409))
  const off = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('notConnected')
  off.unmount()

  document.body.innerHTML = ''
  countsMock.mockRejectedValueOnce(new McpApiError('ops_credentials_unsupported', 404))
  const old = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('generic')
  expect(row().textContent).toContain('选择或新建凭据')
  old.unmount()

  document.body.innerHTML = ''
  countsMock.mockResolvedValueOnce({ counts: counts(0, 0) })
  const none = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('none')
  expect(q('ops-add-vault').textContent).toContain('新建或选择')
  none.unmount()

  document.body.innerHTML = ''
  countsMock.mockResolvedValueOnce({ counts: counts(0, 3) })
  const untagged = await mountDialog({ preset: 'cloudflare' })
  expect(state()).toBe('untagged')
  expect(row().textContent).toContain('3 份没写平台的凭据')
  untagged.unmount()
})

it('切换服务：上一次没回来的计数被取消，晚到的结果不会盖掉新的', async () => {
  let late: (v: { counts: { matched: number; untagged: number } }) => void = () => {}
  countsMock.mockReset()
  countsMock.mockImplementationOnce(() => new Promise((resolve) => { late = resolve }))
  countsMock.mockResolvedValue({ counts: counts(1, 0) })
  const w = await mountDialog({})
  const options = document.querySelectorAll('[data-testid="ops-cat-option"]')
  await click(options[0])
  expect(state()).toBe('loading')
  const first = countsMock.mock.calls[0]
  await click(document.querySelector('.acd-h .acd-x')) // 返回选服务
  await click(document.querySelectorAll('[data-testid="ops-cat-option"]')[1])
  expect(countsMock).toHaveBeenCalledTimes(2)
  expect(first[0]).toBe('cloudflare')
  expect((first[2] as AbortSignal).aborted).toBe(true)
  expect(state()).toBe('matched')
  late({ counts: counts(9, 9) })
  await flushPromises()
  expect(row().textContent).toContain('1 份')
  expect(row().textContent).not.toContain('9 份')

  // 单项同理：切走之后才回来的旧资料不盖掉新的。
  let old: (v: OpsCatalogEntry) => void = () => {}
  vi.mocked(opsApi.service).mockImplementationOnce(() => new Promise((resolve) => { old = resolve }))
  for (const i of [0, 1]) {
    await click(q('ops-add-back'))
    await click(document.querySelectorAll('[data-testid="ops-cat-option"]')[i])
  }
  old(cloudflare)
  await flushPromises()
  expect(document.querySelector('.acd-h h2')!.textContent).toContain('阿里云')
  w.unmount()
})

it('启用失败：网络类原样再点；绑定失效回到重新选；待接入过期从头再来', async () => {
  const w = await mountDialog({ preset: 'cloudflare' })
  await click(q('ops-add-vault'))
  await bound()

  // 网络类：保持已选好，再点一次连接，请求体不变。
  vi.mocked(opsApi.activate).mockRejectedValueOnce(new OpsApiError('network'))
  await click(q('ops-add-connect'))
  expect(toasts()).toContain('没连上，再点一次连接试试')
  expect(state()).toBe('picked')
  await click(q('ops-add-connect'))
  expect(opsApi.activate).toHaveBeenCalledTimes(2)
  expect(vi.mocked(opsApi.activate).mock.calls[1]).toEqual(vi.mocked(opsApi.activate).mock.calls[0])
  w.unmount()

  // 绑定失效：清掉已选，回到按数量显示的状态，重新读一次数量。
  document.body.innerHTML = ''
  const gone = await mountDialog({ preset: 'cloudflare' })
  await click(q('ops-add-vault'))
  await bound()
  const before = countsMock.mock.calls.length
  vi.mocked(opsApi.activate).mockRejectedValueOnce(new OpsApiError('mcp_credential_gone', 409))
  await click(q('ops-add-connect'))
  expect(toasts()).toContain('这份凭据已不能用，请重新选一份')
  expect(state()).toBe('matched')
  expect(countsMock.mock.calls.length).toBeGreaterThan(before)
  gone.unmount()

  // 待接入过期：清空待接入，下一次打开框重新建。
  document.body.innerHTML = ''
  vi.mocked(opsApi.begin).mockClear()
  const expired = await mountDialog({ preset: 'cloudflare' })
  await click(q('ops-add-vault'))
  await bound()
  vi.mocked(opsApi.activate).mockRejectedValueOnce(new OpsApiError('mcp_service_not_found', 404))
  await click(q('ops-add-connect'))
  expect(toasts()).toContain('这次接入等太久了，请重新选一下')
  expect(state()).toBe('matched')
  await click(q('ops-add-vault'))
  expect(opsApi.begin).toHaveBeenCalledTimes(2)
  expired.unmount()
})

it('已启用但权限没存上：显示已连接，只重试存权限，不再启用', async () => {
  const w = await mountDialog({ preset: 'cloudflare' })
  await click(q('ops-add-vault'))
  await bound()
  // 打开框之后又改了写入档：启用后要补存一次。
  await click(document.querySelector('[data-testid="ops-tier-write"] [data-m="ask"]'))
  vi.mocked(opsApi.setPolicy).mockRejectedValueOnce(new OpsApiError('network'))
  await click(q('ops-add-connect'))
  expect(toasts()).toContain('服务已连上，权限设置没保存')
  expect(state()).toBe('connected')
  expect(q('ops-add-connect').textContent).toContain('再保存一次')

  await click(q('ops-add-connect'))
  expect(opsApi.activate).toHaveBeenCalledTimes(1)
  expect(opsApi.setPolicy).toHaveBeenCalledTimes(2)
  expect(q('ops-add-test')).not.toBeNull()
  w.unmount()
})

it('过期的待接入不再被当成可用：连接已启用后关弹框要告诉页面刷新', async () => {
  const w = await mountDialog({ preset: 'cloudflare' })
  await click(q('ops-add-vault'))
  await bound()
  await click(document.querySelector('[data-testid="ops-tier-write"] [data-m="ask"]'))
  vi.mocked(opsApi.setPolicy).mockRejectedValueOnce(new OpsApiError('network'))
  await click(q('ops-add-connect'))
  await click(document.querySelector('.acd-h .acd-x:last-child'))
  expect(w.emitted('connected')).toEqual([['cloudflare']])
  expect(opsApi.discard).not.toHaveBeenCalled() // 已启用的连接不能被当成待接入删掉
  w.unmount()
})

it('没有现成列表：只取名称与来源，选中才取那一项；各自重试；提交带回看过的版本与确认值；换凭据全程带连接编号', async () => {
  useWebCapsStore().mcpMachineEgress = true
  const [list, one, machines, begin] = [vi.mocked(opsApi.catalog), vi.mocked(opsApi.service), vi.mocked(mcpApi.egressMachines), vi.mocked(opsApi.begin)]
  machines.mockClear()
  const items = [{ id: 'cloudflare', name: cloudflare.name, blurb: cloudflare.blurb, source: 'official' as const }, { id: 'aliyun', name: aliyun.name, blurb: aliyun.blurb }]
  list.mockReset().mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(items)
  const w = await mountDialog({ catalog: undefined })
  expect(q('ops-add-list').getAttribute('data-state')).toBe('failed')
  await click(q('ops-add-list-retry'))
  expect(list.mock.calls).toEqual([[false], [true]])
  const options = [...document.querySelectorAll('[data-testid="ops-cat-option"]')]
  expect(options.map((o) => [o.querySelector('b')!.textContent, o.querySelector('small')!.textContent])).toEqual([['Cloudflare', '官方提供的接入方式'], ['阿里云', '']])
  expect([one.mock.calls.length, machines.mock.calls.length]).toEqual([0, 0])

  one.mockRejectedValueOnce(new OpsApiError('plugin_unavailable', 503))
  await click(options[1])
  expect([one.mock.calls, q('ops-add-entry')?.getAttribute('data-state'), machines.mock.calls.length]).toEqual([[['aliyun', { refresh: false }]], 'failed', 0])
  await click(q('ops-add-entry-retry'))
  expect([one.mock.calls.length, one.mock.lastCall, list.mock.calls.length, machines.mock.calls.length]).toEqual([2, ['aliyun', { refresh: true }], 2, 1])
  // 提交后被告知有变化：浮层说明，重取这一项，再提交带新的确认值。
  begin.mockRejectedValueOnce(new OpsApiError('plugin_preview_stale', 409))
  one.mockResolvedValueOnce({ ...aliyun, version: '1.3.0', previewHash: 'ph-new' })
  await click(q('ops-add-vault'))
  expect(toasts()).toContain('插件刚刚有了变化，请重新看一遍再确认。')
  await click(q('ops-add-vault'))
  expect(begin.mock.calls.map(([x]) => [x.catalogId, x.version, x.previewHash])).toEqual([['aliyun', '1.2.0', 'ph-aliyun'], ['aliyun', '1.3.0', 'ph-new']])
  w.unmount()

  for (const m of [list, one, machines, countsMock]) m.mockClear()
  const old = conn({ serviceId: 'svc_old', catalogId: 'aliyun', policy: { read: 'direct', write: 'ask', cost: 'ask', delete: 'ask', unrated: 'ask' } })
  begin.mockResolvedValueOnce({ serviceId: 'svc_old' })
  const again = await mountDialog({ catalog: undefined, preset: 'aliyun', replacement: old })
  await click(q('ops-add-vault'))
  await bound()
  expect([list.mock.calls.length, machines.mock.calls.length, one.mock.calls]).toEqual([0, 0, [['aliyun', { serviceId: 'svc_old', refresh: false }]]])
  expect(countsMock.mock.calls.map((x) => [x[1], x[4]])).toEqual([[undefined, 'svc_old'], ['c_prod', 'svc_old']])
  expect(begin.mock.lastCall![0]).toMatchObject({ catalogId: 'aliyun', replaceServiceId: 'svc_old', policy: old.policy })
  expect(begin.mock.lastCall![0]).not.toHaveProperty('previewHash')
  again.unmount()
})
