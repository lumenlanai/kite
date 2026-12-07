// @vitest-environment jsdom
// 设备页「服务器」与「电脑」是同一种卡片：同一个 .dv-card，标题行右端是打开终端，状态行三态，底部是归属标签；
// 服务器没有的指标（CPU / 内存 / 磁盘 / 版本 / 智能体）不渲染（没有进度条）；下半部分只有登录方式与最近使用两行。
// 填密码或私钥的弹框里用户名只读，「修改」关掉本框、打开编辑弹框。
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import { locale, t } from '../../i18n'
import type { SSHServerView } from '../../wire/sshServers'

vi.mock('../../api/sshServers', async (orig) => ({ ...(await orig<typeof import('../../api/sshServers')>()), listSSHUsage: async (id: string) => ({ records: id === 'a' ? [{ sessionId: 's1', startedBy: 'u', operator: 'u', via: 'terminal', startedAt: Date.now() - 5 * 60_000, endedAt: null, endCode: '' }] : [] }) }))

import ServerHub from './ServerHub.vue'

const server = (id: string, over: Partial<SSHServerView> = {}): SSHServerView => ({
  serverId: id, name: `服务器${id}`, host: `${id}.example.com`, port: 22, username: 'ops', authMethod: 'password', scope: { kind: 'personal', label: '' }, state: 'active',
  credential: { method: 'password', rev: 1, updatedAt: 1 }, hostKey: { state: 'trusted', algorithm: 'ssh-ed25519', fingerprint: 'SHA256:x' },
  access: { manage: true, terminal: true, delegate: false }, version: 1, updatedAt: 1, ...over,
})

beforeEach(() => {
  locale.value = 'zh'
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
})
afterEach(() => {
  vi.unstubAllGlobals()
  document.body.innerHTML = ''
})

it('服务器列表是设备卡片网格', async () => {
  const router = createRouter({ history: createMemoryHistory(), routes: ['/devices', '/actions'].map((path) => ({ path, component: { render: () => null } })) })
  const initial = {
    servers: [
      server('a'),
      server('b', { credential: null, scope: { kind: 'team', teamId: 't1', label: '平台组' } }),
      server('c', { hostKey: { state: 'unverified' }, scope: { kind: 'org', label: '' } }),
    ],
  }
  const view = mount(ServerHub, { props: { initial }, global: { plugins: [createPinia(), router] }, attachTo: document.body })
  await flushPromises()
  const cards = view.findAll('[data-testid="ssh-card"]')
  expect(cards).toHaveLength(3)
  for (const c of cards) {
    expect(c.classes()).toContain('dv-card')
    expect(c.find('.dv-h .dv-ic .wb-ico').exists()).toBe(true)
    expect(c.find('.dv-h [data-testid="open-shell"]').exists()).toBe(true)
    expect(c.findAll('.dv-r')).toHaveLength(2)
    expect(c.find('.dv-r .bar, .dv-noagent').exists()).toBe(false)
    expect(c.text()).not.toMatch(/CPU|内存|磁盘/)
  }
  expect(cards.map((c) => c.find('.dv-id small').text())).toEqual(['ops@a.example.com:22', 'ops@b.example.com:22', 'ops@c.example.com:22'])
  expect(cards.map((c) => c.find('[data-testid="ssh-status"]').text())).toEqual([t('sshsrv.st.ready'), t('sshsrv.st.needKey'), t('sshsrv.st.needTrust')])
  expect(cards.map((c) => c.find('.dv-foot').text())).toEqual([t('sshsrv.scope.personal'), '平台组', t('sshsrv.scope.allTeams')])
  expect(cards.map((c) => c.find('[data-testid="ssh-card-auth"]').text())).toEqual([t('sshsrv.f.password'), t('sshsrv.f.password'), t('sshsrv.f.password')])
  expect(cards.map((c) => c.find('[data-testid="ssh-card-used"]').text())).toEqual([t('ago.min', { n: 5 }), t('sshsrv.card.neverUsed'), t('sshsrv.card.neverUsed')])

  await cards[1].trigger('click')
  await view.find('[data-testid="ssh-detail-cred"]').trigger('click')
  const cred = document.querySelector('[data-testid="ssh-cred-dialog"]')
  expect(cred?.querySelector('[data-testid="ssh-cred-user"]')?.textContent).toContain('ops')
  // 团队版会加载 team.css：其中的全局 `.sd` 是 8px 状态圆点。挂同款规则，弹框外壳不能带这个类名，否则会被压成圆点。
  const teamDot = document.createElement('style')
  teamDot.textContent = '.sd{width:8px;height:8px}'
  document.head.append(teamDot)
  expect(cred?.classList.contains('sd')).toBe(false)
  teamDot.remove()
  ;(cred?.querySelector('[data-testid="ssh-cred-user-edit"]') as HTMLElement).click()
  await flushPromises()
  expect(document.querySelector('[data-testid="ssh-cred-dialog"]')).toBeNull()
  expect(document.querySelector('[data-testid="ssh-edit-dialog"]')).not.toBeNull()
})
