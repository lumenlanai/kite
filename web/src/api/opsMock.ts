// 运维页的示例数据（只在开发环境的示例页里用：地址带 opsDemo=1，生产包里这个文件不会被引入）。
// 数据与视觉门脚本里拦截的那一份同形：两家连好的云（一家费用正常、一家读不到）、三十台资源、几条操作记录。
// 页面右下角的小面板可以切「云版（凭据保管）/ 个人版（直接填写）」与凭据保管里「0 份 / 2 份」凭据，切完刷新生效。
// i18n-allow-block: 示例数据里的中文名称，不会出现在生产界面
import type { OpsCallView, OpsCatalogEntry, OpsConnection, OpsPolicy, OpsResource } from '../wire/events'
import { isMockAutomationCall, markBotConfirmAnswered } from './mockFeed'

const L = (zh: string, en: string) => ({ zh, en })
const money = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
const TOOLS = [
  { name: 'list', label: L('查看', 'View'), risk: 'read' },
  { name: 'edit', label: L('修改', 'Edit'), risk: 'write' },
  { name: 'make', label: L('开服务器', 'Create'), risk: 'cost' },
  { name: 'rm', label: L('删除', 'Delete'), risk: 'delete' },
]
const entry = (id: string, name: string, provides: string[], tools: unknown[]) => ({
  id, name: L(name, name), blurb: L('示例云厂商', 'A sample cloud'), source: 'kite', authKind: 'token',
  fields: [{ key: 'token', label: L('令牌', 'Token'), secret: true }], provides, tools, help: L('', ''),
}) as unknown as OpsCatalogEntry
const CATALOG = [
  entry('cloud_a', 'Cloud A', ['billing', 'resources', 'activity'], TOOLS),
  entry('cloud_b', 'Cloud B', ['billing', 'resources', 'activity'], TOOLS.slice(0, 2)),
  entry('cloud_c', 'Cloud C', ['billing', 'resources', 'activity'], TOOLS),
]
const ROWS: OpsResource[] = Array.from({ length: 30 }, (_, i) => ({
  id: `i-${i}`, kind: 'server', name: `web-${i}`, state: i % 3 === 1 ? 'stopped' : 'running', region: i % 2 ? 'cn-shanghai' : 'cn-hangzhou',
  detail: i % 3 === 1 ? '' : '2 核 4 GiB', actions: i % 3 === 1 ? ['start', 'release'] : ['stop'],
})) as unknown as OpsResource[]
let policy: OpsPolicy = { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }
const fetchedAt = () => new Date().toISOString()
const connA = (): OpsConnection => ({
  serviceId: 'svc_cloud_a', catalogId: 'cloud_a', name: 'Cloud A', account: 'ops-main', scope: 'user', health: 'ok', writeMode: 'direct', policyEditable: true, policy,
  billing: {
    status: 'ok', balance: money(123456), monthToDate: money(25800), forecast: money(61200), lastMonth: money(58900), fetchedAt: fetchedAt(),
    items: [{ label: '云服务器', amount: money(18400) }, { label: '磁盘', amount: money(5200) }, { label: '流量', amount: money(2200) }],
  },
  resources: { status: 'ok', total: ROWS.length, rows: ROWS.slice(0, 12), next: 'c2', fetchedAt: fetchedAt() },
}) as unknown as OpsConnection
const connB = (): OpsConnection => ({
  serviceId: 'svc_cloud_b', catalogId: 'cloud_b', name: 'Cloud B', account: 'sub-b', scope: 'user', health: 'partial', writeMode: 'ask', policyEditable: true,
  policy: { read: 'direct', write: 'ask', cost: 'ask', delete: 'ask', unrated: 'ask' },
  billing: { status: 'permission_denied', fetchedAt: fetchedAt() },
  resources: { status: 'ok', total: 3, rows: ROWS.slice(0, 3).map((r, i) => ({ ...r, id: `b-${i}`, name: `batch-${i}`, region: 'ap-southeast-1' })), fetchedAt: fetchedAt() },
}) as unknown as OpsConnection
const call = (id: string, tool: string, label: string, risk: string, status: string, who: OpsCallView['who'], min: number, svc = 'svc_cloud_a', name = 'Cloud A'): OpsCallView => ({
  callId: id, serviceId: svc, serviceName: name, tool, toolLabel: label, risk, status, kind: 'call', who, createdAt: ago(min),
}) as unknown as OpsCallView
const CALLS: OpsCallView[] = [
  call('c1', 'stop_server', '停止 web-3', 'write', 'succeeded', { kind: 'agent', name: '运维助手', actionName: '清理闲置机器' }, 12),
  call('c2', 'make', '开 2 核 4 GiB 云服务器', 'cost', 'awaiting_confirmation', { kind: 'agent', name: '运维助手', actionName: '扩容测试环境' }, 35),
  call('c3', 'list', '查看服务器列表', 'read', 'succeeded', { kind: 'agent', name: '巡检', actionName: '每日巡检' }, 90),
  call('c4', 'rm', '删除磁盘 d-17', 'delete', 'rejected', { kind: 'me', name: '我' }, 200),
  call('c5', 'start_server', '启动 web-1', 'write', 'succeeded', { kind: 'me', name: '我' }, 460),
  call('c6', 'edit', '修改安全组规则', 'write', 'failed', { kind: 'agent', name: '运维助手', actionName: '收紧安全组' }, 1200),
]

type Mode = 'cloud' | 'personal'
export function opsDemoOn(): boolean {
  try {
    const u = new URLSearchParams(location.search)
    if (u.get('opsDemo') === '1') sessionStorage.setItem('kite.opsDemo', '1')
    return sessionStorage.getItem('kite.opsDemo') === '1'
  } catch {
    return false
  }
}
export const demoMode = (): Mode => (sessionStorage.getItem('kite.opsDemo.mode') === 'personal' ? 'personal' : 'cloud')
export const demoCreds = (): 0 | 2 => (new URLSearchParams(location.search).get('mcpVault') === 'empty' ? 0 : 2)
export function setDemoMode(m: Mode) {
  sessionStorage.setItem('kite.opsDemo.mode', m)
  location.reload()
}
export function setDemoCreds(n: 0 | 2) {
  const u = new URL(location.href)
  if (n === 0) u.searchParams.set('mcpVault', 'empty')
  else u.searchParams.delete('mcpVault')
  location.assign(u.toString())
}

/** 自动化预览里那张示例确认卡（mx_mock_auto…）：同意 / 不同意只在本地结清，不走网络。 */
export const isMockAutomationCallPath = (path: string): boolean => /^\/ops\/calls\/([^/]+)\/(confirm|reject)$/.test(path) && isMockAutomationCall(path.split('/')[3])

export function mockOps(method: string, path: string, body: unknown): unknown {
  if (isMockAutomationCallPath(path)) {
    markBotConfirmAnswered()
    return {}
  }
  if (path.startsWith('/ops/catalog')) return { entries: CATALOG }
  if (path.startsWith('/ops/overview')) return { connections: [connA(), connB()] }
  if (path.endsWith('/policy') && method === 'PATCH') {
    policy = { ...policy, ...((body as { policy?: OpsPolicy }).policy ?? {}) }
    return connA()
  }
  if (path.startsWith('/ops/calls')) {
    const sid = new URLSearchParams(path.split('?')[1] ?? '').get('serviceId')
    return { calls: sid && sid !== 'svc_cloud_a' ? [] : CALLS }
  }
  if (path.includes('/svc_cloud_b/resources')) return { status: 'ok', total: 3, rows: connB().resources?.rows ?? [], fetchedAt: fetchedAt() }
  if (path.includes('/resources')) return { status: 'ok', total: ROWS.length, rows: path.includes('cursor=') ? ROWS.slice(12) : ROWS.slice(0, 12), next: path.includes('cursor=') ? undefined : 'c2', fetchedAt: fetchedAt() }
  if (path === '/ops/connections' && method === 'POST') return connA()
  return {}
}
// i18n-allow-block-end
