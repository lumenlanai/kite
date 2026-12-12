// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../i18n'
import type { AgentCatalogItem } from '../api/agentCatalog'
import { dismissToast, useToasts } from '../composables/useToast'
import type { AgentInfo } from '../wire/view'
import type { Machine, SupportedAgent } from '../wire/view'

const ALL = ['linux-x64', 'linux-arm64', 'darwin-x64', 'darwin-arm64', 'win-x64']
const catalog: AgentCatalogItem[] = [
  { vendor: 'claude-code', display: 'Claude Code', platforms: ALL, lockedVersion: '2.1.320', kind: 'archive', source: 'upstream' },
  { vendor: 'codex', display: 'Codex', platforms: ALL, lockedVersion: '0.170.0', kind: 'archive', source: 'mirror' },
  { vendor: 'opencode', display: 'OpenCode', platforms: ALL, lockedVersion: '2.0.32', kind: 'archive', source: 'mirror' },
  { vendor: 'deepseek-harness', display: 'DeepSeek', platforms: ALL, lockedVersion: '0.1.0', kind: 'archive', source: 'mirror' },
  { vendor: 'kimi', display: 'Kimi Code', platforms: ALL, lockedVersion: '1.4.0', kind: 'archive', source: 'mirror' },
  { vendor: 'qoder', display: 'Qoder', platforms: ALL, lockedVersion: '1.1.85', kind: 'npm_tree', source: 'upstream' },
  { vendor: 'copilot', display: 'GitHub Copilot CLI', platforms: ['linux-x64'], lockedVersion: '1.0.69', kind: 'npm_tree', source: 'upstream' },
]
let served: AgentCatalogItem[] | null = catalog
const install = vi.fn(async (_id: string, _agent: string) => {})
vi.mock('../api/machine', () => ({ requestAgentInstall: (id: string, agent: string) => install(id, agent) }))
vi.mock('../api/agentCatalog', async (orig) => ({ ...(await orig<typeof import('../api/agentCatalog')>()), fetchAgentCatalog: async () => served }))

import AgentInstallList from './AgentInstallList.vue'

const MB = 1024 * 1024
const row = (name: string, vendor: string, over: Partial<SupportedAgent> = {}): SupportedAgent => ({ name, vendor, display: name, installed: false, selfInstall: true, ...over })
// 电脑上报的真实形态：已装的带 installState=ready + installSource；锁定版本随 installVersion 下发。
const agents: SupportedAgent[] = [
  row('claude', 'claude-code', { installed: true, version: '2.1.320', installVersion: '2.1.320', installSource: 'managed', installState: 'ready' }),
  row('codex', 'codex', { installed: true, version: '0.160.0', installVersion: '0.170.0', installSource: 'managed', installState: 'ready' }),
  row('opencode', 'opencode', { installState: 'preparing', installProgress: { doneBytes: 42 * MB, totalBytes: 98 * MB } }),
  row('deepseek', 'deepseek-harness', { installState: 'failed', installReason: 'download_failed', installRetryAt: new Date(2026, 10, 8, 14, 5).getTime() }),
  row('qoder', 'qoder', { installed: true, version: '1.1.85', installVersion: '1.1.85', installSource: 'self', installState: 'ready' }),
  // 云鸢管不了、用户自己装的：agy 已装、grok 没装、codebuddy 已装但没报版本。
  row('agy', 'antigravity', { installed: true, version: '1.5.23', selfInstall: false }),
  row('grok', 'grok', { selfInstall: false }),
  row('codebuddy', 'codebuddy', { installed: true, selfInstall: false }),
]
// 系统装不了（安装表里 copilot 只有 linux-x64）、用户自己装了的一家。
const winCopilot = row('copilot', 'copilot', { installed: true, version: '1.0.69', installSource: 'self', installState: 'ready' })
// 自己添加的智能体：一个命令在、一个命令找不到了（电脑上报的 AgentInfo）。
const caps = { dispatchable: false, resume: false, joinRunningTurn: false, status: 'quiet' as const, permissionModes: null, unattendedWrite: false, imageGenerate: false, secretDelivery: false, acp: false }
const aider: AgentInfo = { name: 'custom:caider001', vendor: 'custom', state: 'idle', installed: true, tier: 'custom', caps, custom: { id: 'caider001', display: 'Aider', argv: ['aider', '--model', 'deepseek/deepseek-chat'] } }
const foo: AgentInfo = { name: 'custom:cfoo00002', vendor: 'custom', state: 'idle', installed: false, tier: 'custom', caps, custom: { id: 'cfoo00002', display: 'Foo', argv: ['foo-agent'] } }
const machine = (over: Partial<Machine> = {}): Machine => ({ id: 'm1', online: true, os: 'linux', owned: true, pending: 0, agents: [], supportedAgents: agents, ...over })
const mountList = async (m: Machine) => {
  const w = mount(AgentInstallList, { props: { machine: m }, attachTo: document.body })
  await flushPromises()
  return w
}
const state = (w: Awaited<ReturnType<typeof mountList>>, vendor: string) => w.get(`[data-testid="ail-state-${vendor}"]`).text()

describe('设备页「编码工具」区', () => {
  beforeEach(() => {
    locale.value = 'zh'
    setActivePinia(createPinia())
    install.mockClear()
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('五态各说各的话、给各自的按钮；电脑没上报的那家按未安装补一行，系统装不了的不出现；自己装的其它家只读', async () => {
    const w = await mountList(machine())
    expect(state(w, 'claude-code')).toBe('已安装 2.1.320')
    expect(w.find('[data-testid="ail-action-claude-code"]').exists()).toBe(false)
    expect(state(w, 'codex')).toBe('可升级到 0.170.0')
    expect(w.get('[data-testid="ail-action-codex"]').text()).toBe('升级')
    expect(state(w, 'opencode')).toBe('正在安装… 已下载 42 MB / 98 MB（42%）')
    expect(w.find('[data-testid="ail-action-opencode"]').exists()).toBe(false)
    expect(state(w, 'deepseek-harness')).toBe('没装上：网络不通或下载源暂时连不上')
    expect(w.get('[data-testid="ail-action-deepseek-harness"]').text()).toBe('重试')
    expect(w.get('[data-testid="ail-retry-deepseek-harness"]').text()).toBe('14:05 会自动再试一次')
    expect(state(w, 'kimi')).toBe('未安装')
    expect(w.get('[data-testid="ail-action-kimi"]').text()).toBe('安装')
    expect(state(w, 'qoder')).toBe('已安装 1.1.85（你自己装的）')
    expect(w.get('[data-testid="ail-managed-qoder"]').text()).toBe('改用云鸢维护的版本')
    expect(w.find('[data-testid="ail-row-copilot"]').exists()).toBe(true)
    const win = await mountList(machine({ os: 'windows' }))
    expect(win.find('[data-testid="ail-row-copilot"]').exists()).toBe(false)

    // 云鸢管不了、用户自己装的（安装表外的家、系统装不了的家）：排在安装表各行之后，只读、没有按钮；没装的不列。
    expect(w.findAll('.ail-row').slice(-2).map((r) => r.attributes('data-vendor'))).toEqual(['antigravity', 'codebuddy'])
    expect(state(w, 'antigravity')).toBe('已安装 1.5.23（你自己装的）')
    expect(state(w, 'codebuddy')).toBe('已安装（你自己装的）')
    expect(w.find('[data-testid="ail-row-grok"]').exists()).toBe(false)
    expect(w.find('[data-testid="ail-action-antigravity"],[data-testid="ail-managed-antigravity"],[data-testid="ail-managed-codebuddy"]').exists()).toBe(false)
    const winOwn = await mountList(machine({ os: 'windows', supportedAgents: [...agents, winCopilot] }))
    expect(state(winOwn, 'copilot')).toBe('已安装 1.0.69（你自己装的）')
    expect(winOwn.find('[data-testid="ail-managed-copilot"]').exists()).toBe(false)
    // 安装表读不到：能代装的家照旧有按钮，其余已装的仍是只读行。
    served = null
    const noCatalog = await mountList(machine())
    served = catalog
    expect(noCatalog.find('[data-testid="ail-row-kimi"]').exists()).toBe(false)
    expect(noCatalog.get('[data-testid="ail-action-codex"]').text()).toBe('升级')
    expect(state(noCatalog, 'antigravity')).toBe('已安装 1.5.23（你自己装的）')
    expect(noCatalog.find('[data-testid="ail-action-antigravity"]').exists()).toBe(false)

    // 自己添加的智能体：名称 + 「自定义」标签 + 命令 + 更多；命令找不到时副行换成一句话、没有安装按钮；末尾是「添加其它智能体」。
    const mine = await mountList(machine({ agents: [aider, foo], customAgentsRev: 3 }))
    const row = mine.get('[data-testid="car-row-caider001"]')
    expect(row.text()).toContain('Aider')
    expect(row.get('[data-testid="car-tag"]').text()).toBe('自定义')
    expect(mine.get('[data-testid="car-sub-caider001"]').text()).toBe('aider --model deepseek/deepseek-chat')
    expect(mine.get('[data-testid="car-sub-cfoo00002"]').text()).toBe('找不到这个命令')
    expect(mine.get('[data-testid="car-row-cfoo00002"]').find('button:not([data-testid^="car-more"])').exists()).toBe(false)
    expect(mine.find('[data-testid="car-more-caider001"]').exists()).toBe(true)
    expect(mine.get('[data-testid="car-add"]').text()).toContain('添加其它智能体')
    // 电脑不支持自定义智能体（服务端没带版本号）：已存的项照列，没有添加入口。
    expect((await mountList(machine({ agents: [aider] }))).find('[data-testid="car-add"]').exists()).toBe(false)
    // 被分享的人：自定义项照常列出，没有「更多」，也没有添加入口。
    const shared = await mountList(machine({ owned: false, agents: [aider] }))
    expect(shared.find('[data-testid="car-row-caider001"]').exists()).toBe(true)
    expect(shared.find('[data-testid="car-more-caider001"]').exists()).toBe(false)
    expect(shared.find('[data-testid="car-add"]').exists()).toBe(false)
  })

  it('英文界面不混中文；没有下载大小的家只说「正在安装…」', async () => {
    locale.value = 'en'
    const w = await mountList(machine({ supportedAgents: [...agents.slice(0, 2), row('qoder', 'qoder', { installState: 'preparing' }), row('opencode', 'opencode', { installState: 'preparing', installProgress: { doneBytes: 5 * MB, totalBytes: 0 } }), row('kimi', 'kimi', { installState: 'updating', installProgress: { doneBytes: 98 * MB, totalBytes: 98 * MB } }), ...agents.slice(5)] }))
    expect(state(w, 'codex')).toBe('Update to 0.170.0 available')
    expect(state(w, 'antigravity')).toBe('Installed 1.5.23 (installed by you)')
    expect(state(w, 'codebuddy')).toBe('Installed (installed by you)')
    expect(state(w, 'qoder')).toBe('Installing…')
    expect(state(w, 'opencode')).toBe('Installing… 5 MB downloaded')
    expect(state(w, 'kimi')).toBe('Installing… download complete')
    expect(w.find('.ail-bar').exists()).toBe(false)
    expect(w.get('[data-testid="ail-kept"]').text()).toBe("Conversations in progress aren't affected; new ones use the new version.")
    expect(w.text()).not.toMatch(/[一-鿿]/)
  })

  it('离线电脑整区折叠成一句话，不给任何按钮', async () => {
    const w = await mountList(machine({ online: false }))
    expect(w.get('[data-testid="ail-offline"]').text()).toBe('电脑在线时可以安装编码工具')
    expect(w.findAll('button')).toHaveLength(0)

    // 添加入口离线或没放行终端时置灰：悬停与点按都说原因，点按走角落浮层，列表里的行与文字一点不变。
    for (const [over, why] of [[{ online: false }, '电脑在线时才能添加'], [{ shellEnabled: false }, '这台电脑在本机关掉了终端，不能添加']] as const) {
      for (const item of [...useToasts().items.value]) dismissToast(item.id)
      const m = await mountList(machine({ ...over, agents: [aider], customAgentsRev: 0 }))
      const add = m.get('[data-testid="car-add"]')
      expect(add.attributes('aria-disabled')).toBe('true')
      expect(add.attributes('title')).toBe(why)
      const before = m.html()
      await add.trigger('click')
      expect(useToasts().items.value.map((x) => x.message)).toEqual([why])
      expect(document.body.querySelector('[data-testid="custom-agent-dialog"]')).toBeNull()
      expect(m.html()).toBe(before)
    }
  })

  it('没见过的原因码落兜底；磁盘不够说还需要多少；界面不漏原因码', async () => {
    const w = await mountList(machine({
      supportedAgents: [
        row('claude', 'claude-code', { installState: 'failed', installReason: 'brand_new_reason_code' }),
        row('codex', 'codex', { installState: 'failed', installReason: 'disk_space', installNeedBytes: 612 * MB }),
        row('opencode', 'opencode', { installState: 'failed', installReason: 'permission_denied' }),
      ],
    }))
    expect(state(w, 'claude-code')).toBe('没装上：安装没有完成')
    expect(state(w, 'codex')).toBe('没装上：磁盘空间不够，还需要 612 MB')
    expect(state(w, 'opencode')).toBe('没装上：没有写入权限，云鸢没法在这台电脑上保存它')
    expect(w.text()).not.toMatch(/brand_new|permission_denied|disk_space|lock_mismatch/)
  })

  it('点升级：发一次安装请求，这一行马上变成正在安装且不能再点；请求被拒就地说原因', async () => {
    const w = await mountList(machine())
    await w.get('[data-testid="ail-action-codex"]').trigger('click')
    expect(install).toHaveBeenCalledWith('m1', 'codex')
    expect(state(w, 'codex')).toBe('正在安装…')
    expect(w.find('[data-testid="ail-action-codex"]').exists()).toBe(false)
    install.mockRejectedValueOnce(new Error('这台电脑现在不在线，上线后再安装'))
    await w.get('[data-testid="ail-action-kimi"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-testid="ail-note-kimi"]').text()).toBe('这台电脑现在不在线，上线后再安装')
    expect(w.get('[data-testid="ail-action-kimi"]').text()).toBe('安装')
  })

  it('自己装的：先说清后果再确认，确认后走同一个安装请求', async () => {
    const w = await mountList(machine())
    await w.get('[data-testid="ail-managed-qoder"]').trigger('click')
    const box = document.body.querySelector('[role="alertdialog"]')!
    expect(box.textContent).toContain('之后这台电脑上的 Qoder 用云鸢维护的版本；你自己装的那份不会被改动，登录状态照常可用。')
    expect(install).not.toHaveBeenCalled()
    ;(box.querySelector('.cd-confirm') as HTMLButtonElement).click()
    await flushPromises()
    expect(install).toHaveBeenCalledWith('m1', 'qoder')
  })
})
