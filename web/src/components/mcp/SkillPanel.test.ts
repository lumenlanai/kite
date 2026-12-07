// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { dismissToast, useToasts } from '../../composables/useToast'
import type { MCPToolMine, SkillDetail, SkillView } from '../../api/mcpServices'
import type { DecisionView } from '../../wire/events'

// 判据 C4（网页部分）：Skill 面板各状态；「使用说明」里用到的工具如实显示对本人的状态；待决卡片展示变更详情并只走本人确认。
const h = vi.hoisted(() => ({ skills: [] as SkillView[], answer: undefined as undefined | ((id: string, a: string) => Promise<unknown>) }))
vi.mock('../../api/mcpServicesApi', async (orig) => {
  const real = await orig<typeof import('../../api/mcpServicesApi')>()
  return {
    ...real,
    mcpApi: {
      effective: vi.fn(async () => ({ rev: '1', services: [], skills: structuredClone(h.skills) })),
      skill: vi.fn(async (id: string): Promise<SkillDetail> => ({ ...h.skills.find((s) => s.id === id)!, body: '## 评审习惯\n\n先看风险。\n\n<script>window.hacked = 1</script>' })),
      addSkill: vi.fn(async (input: { name: string }) => {
        if (input.name === 'taken') throw new real.McpApiError('skill_name_taken', 409, 'name')
        return {}
      }),
    },
  }
})
vi.mock('../../api/decisions', async (orig) => ({ ...(await orig<typeof import('../../api/decisions')>()), answerDecision: vi.fn((id: string, a: string) => h.answer!(id, a)) }))

import { DecisionApiError, answerDecision } from '../../api/decisions'
import { mcpApi } from '../../api/mcpServicesApi'
import { useDecisionsStore } from '../../stores/decisions'
import McpChangeCard from './McpChangeCard.vue'
import SkillChangeCard from './SkillChangeCard.vue'
import SkillPanel from './SkillPanel.vue'

const skill = (id: string, over: Partial<SkillView> = {}): SkillView => ({ id, name: id, title: `Skill ${id}`, summary: `About ${id}`, source: 'user', sourceName: 'Mine', state: 'enabled', effect: 'active', manageable: true, version: 1, toolRefs: [], ...over })
const mountPanel = async () => {
  const w = mount(SkillPanel, { global: { plugins: [createPinia()] } })
  await flushPromises()
  return w
}
const toasts = () => useToasts().items.value.map((x) => x.message)

beforeEach(() => { locale.value = 'zh'; setActivePinia(createPinia()); h.skills = [] })
afterEach(() => { vi.clearAllMocks(); document.body.innerHTML = ''; for (const t of useToasts().items.value) dismissToast(t.id) })

it('Skill 面板：四种生效状态的胶囊与副行，只有我自己的条目带 ⋯，中英都齐；「使用说明」把用到的工具状态如实列出，正文里的脚本被清洗掉', async () => {
  const mine: MCPToolMine[] = ['usable', 'needs_binding', 'needs_grant', 'granted', 'grant_revoked']
  h.skills = [
    skill('a', { toolRefs: [...mine.map((m, i) => ({ ref: `svc/tool${i}`, mine: m })), { ref: 'gone/x', mine: 'unknown' as const }] }),
    skill('b', { state: 'disabled', effect: 'disabled' }),
    skill('c', { source: 'org', sourceName: 'Org', effect: 'team_off', manageable: false }),
    skill('d', { source: 'team', sourceName: 'Design', effect: 'shadowed', shadowedBy: 'org', manageable: false }),
  ]
  const w = await mountPanel()
  const row = (id: string) => w.get(`[data-testid="skill-row-${id}"]`)
  expect(['a', 'b', 'c', 'd'].map((id) => row(id).get('[data-testid="skill-pill"]').text())).toEqual(['已生效', '已停用', '团队未启用', '未生效'])
  expect(row('d').get('[data-testid="skill-sub"]').text()).toBe('与组织的同名 Skill 重名，以组织的为准')
  expect(['a', 'b', 'c', 'd'].map((id) => row(id).find('[data-testid="skill-more"]').exists())).toEqual([true, true, false, false])
  expect(row('d').text()).not.toContain('Design') // 来源只写「团队」，不显示团队名

  await row('a').get('[data-testid="skill-guide"]').trigger('click')
  await flushPromises()
  const body = w.get('[data-testid="skill-guide-body"]')
  expect(body.get('h2').text()).toBe('评审习惯')
  expect(body.find('script').exists()).toBe(false)
  const pills = () => w.findAll('[data-testid="skill-tool-pill"]').map((p) => p.text())
  expect(pills()).toEqual(['可用', '需先绑定账号', '需另行授权', '已授权', '授权已撤销', '找不到这个工具'])
  locale.value = 'en'
  await nextTick()
  expect(pills()).toEqual(['Available', 'Connect account first', 'Needs permission', 'Permitted', 'Permission revoked', 'Tool not found'])
  await w.get('[data-testid="skill-guide-close"]').trigger('click')
  expect(w.find('[data-testid="skill-guide-dialog"]').exists()).toBe(false)
  expect(['a', 'b', 'c', 'd'].map((id) => row(id).get('[data-testid="skill-pill"]').text())).toEqual(['Active', 'Turned off', 'Not enabled for team', 'Not active'])
})

it('新建 Skill：正文超 64 KB 时说明贴在正文下并禁止保存；重名说明贴在名称下；保存成功只弹浮层', async () => {
  const w = await mountPanel()
  expect(w.get('[data-testid="skill-empty"]').text()).toBe('还没有 Skill。把常用做法写成 Skill，你的智能体会在合适的时候照着做。')
  await w.get('[data-testid="skill-add"]').trigger('click')
  await w.get('[data-testid="skill-field-name"]').setValue('taken')
  await w.get('[data-testid="skill-field-title"]').setValue('评审习惯')
  await w.get('[data-testid="skill-field-summary"]').setValue('先看风险')
  await w.get('[data-testid="skill-field-body"]').setValue('x'.repeat(64 * 1024 + 1))
  expect(w.get('[data-testid="skill-err-body"]').text()).toBe('正文太长，请控制在 64 KB 内。')
  expect(w.get('[data-testid="skill-save"]').attributes('disabled')).toBeDefined()

  await w.get('[data-testid="skill-field-body"]').setValue('1. 先看风险')
  await w.get('[data-testid="skill-dialog"]').trigger('submit')
  await flushPromises()
  expect(w.get('[data-testid="skill-err-name"]').text()).toBe('已有同名 Skill，换个名称。')

  await w.get('[data-testid="skill-field-name"]').setValue('review-habit')
  await w.get('[data-testid="skill-dialog"]').trigger('submit')
  await flushPromises()
  expect(mcpApi.addSkill).toHaveBeenLastCalledWith({ scope: 'user', name: 'review-habit', title: '评审习惯', summary: '先看风险', body: '1. 先看风险', toolRefs: [] })
  expect(w.find('[data-testid="skill-dialog"]').exists()).toBe(false)
  expect(toasts()).toEqual(['已新建 评审习惯'])
})

const card = (over: Partial<DecisionView>): DecisionView => ({ id: 'mc_1', kind: 'mcp_change', status: 'pending', question: '', asker: { kind: 'agent', name: 'Claude Code' }, createdAt: new Date().toISOString(), ...over })

it('待决卡片：登记卡列完整地址与工具、删除卡写明删除的绑定数、Skill 修改卡对照改前改后；确认只走一次并按结果原位翻面', async () => {
  const register = card({ mcpChange: { op: 'create', scope: 'user', scopeName: '我的', name: 'crm', displayName: '客户资料库', endpoint: 'https://crm.example.test/mcp?tenant=a', authKind: 'oauth', previewHash: 'h1', tools: [{ name: 'report.write', access: 'grant', readOnly: false, before: { name: 'report.write', access: 'open', readOnly: true } }] } })
  const pinia = createPinia() // 几张卡共用一个 store，确认后原位翻面才看得到
  const w = mount(McpChangeCard, { props: { decision: register }, global: { plugins: [pinia] } })
  expect(w.get('[data-testid="mcc-kind"]').text()).toBe('MCP 服务变更')
  expect(w.get('[data-testid="mcc-question"]').text()).toBe('Claude Code 想登记 MCP 服务「客户资料库」')
  expect(w.get('[data-testid="mcd-endpoint"]').text()).toBe('https://crm.example.test/mcp?tenant=a')
  expect(w.get('[data-testid="mcd-auth"]').text()).toBe('网页登录授权')
  expect(w.get('[data-testid="mcd-tools"]').text()).toContain('需单独授权')
  expect(w.get('[data-testid="mcd-tools"]').text()).toContain('原为：可用 · 只读')

  const store = useDecisionsStore()
  store.applyUpdate(register)
  const settled = (result: object, status: DecisionView['status'] = 'answered'): DecisionView => ({ ...register, status, mcpChange: { ...register.mcpChange!, result: result as never } })
  h.answer = async () => settled({ status: 'applied' })
  await w.get('[data-testid="mcc-confirm"]').trigger('click')
  await flushPromises()
  expect(answerDecision).toHaveBeenCalledTimes(1)
  expect(answerDecision).toHaveBeenCalledWith('mc_1', 'confirm')
  await w.setProps({ decision: store.items.find((x) => x.id === 'mc_1')! })
  expect(w.get('[data-testid="mcc-note"]').text()).toBe('已完成，改动已生效。')
  expect(w.find('[data-testid="mcc-confirm"]').exists()).toBe(false)
  expect(w.get('[data-testid="mcc-got-it"]').text()).toBe('知道了')
  await w.setProps({ decision: settled({ status: 'failed', code: 'decision_stale' }) })
  expect(w.get('[data-testid="mcc-note"]').text()).toBe('内容在你确认前已经变了，请让智能体重新发起。')

  const del = card({ id: 'mc_2', mcpChange: { op: 'delete', scope: 'user', scopeName: '我的', name: 'docs', displayName: '文档中心', endpoint: 'https://docs.example.test/mcp', deletes: { bindings: 3, grants: 2 }, previewHash: 'h2' } })
  const wd = mount(McpChangeCard, { props: { decision: del }, global: { plugins: [pinia] } })
  expect(wd.get('[data-testid="mcd-deletes"]').text()).toBe('将删除 3 位成员的绑定，并清除 2 项工具授权')

  const update = card({ id: 'sk_1', kind: 'skill_change', skillChange: { op: 'update', scope: 'user', scopeName: '我的', name: 'review-habit', title: '评审习惯', summary: 's', body: '1. 先看风险\n2. 再看风格', bodyBefore: '1. 先看风险', previewHash: 'h3' } })
  const ws = mount(SkillChangeCard, { props: { decision: update }, global: { plugins: [pinia] } })
  expect([ws.get('[data-testid="skd-before"]').text(), ws.get('[data-testid="skd-after"]').text()]).toEqual(['1. 先看风险', '1. 先看风险\n2. 再看风格'])
  const create = card({ id: 'sk_2', kind: 'skill_change', skillChange: { op: 'create', scope: 'user', scopeName: '我的', name: 'x', title: 'X', summary: 's', body: '全文第一行\n全文第二行', previewHash: 'h4' } })
  const wc = mount(SkillChangeCard, { props: { decision: create }, global: { plugins: [pinia] } })
  expect(wc.get('[data-testid="skd-body"]').text()).toBe('全文第一行\n全文第二行')

  // 指定成员：只显示名字、人多折叠、卡片不露 id；只发给成员时标题不留空；覆盖超过 3 组时其余并成一行。
  const names = ['张三', '李四', '王五', '赵六', '钱七', '孙八', '周九', '吴十', '郑一', '冯二', '陈三', '褚四']
  const shadowMembers = [['后端组', 3], ['前端组', 2], ['数据组', 4], ['测试组', 1], ['运维组', 2]].map(([team, count]) => ({ team: String(team), count: Number(count) }))
  const publish = (over: object) => card({ id: 'mc_3', mcpChange: { op: 'publish', scope: 'org', scopeName: '组织', name: 'reports', displayName: '报表', previewHash: 'h5', ...over } as never })
  const wp = mount(McpChangeCard, { props: { decision: publish({ audience: ['平台组'], audienceMembers: names, memberIds: ['mem_1'], shadowMembers }) }, global: { plugins: [pinia] } })
  expect(wp.get('[data-testid="mcd-audience-members"]').text()).toBe('张三、李四等 12 人')
  expect(wp.get('[data-testid="mcd-audience-members"]').attributes('title')).toBe(names.join('、'))
  expect(wp.get('[data-testid="mcc-question"]').text()).toMatch(/想把「报表」发布给 平台组、张三、李四等 12 人$/)
  expect(wp.text()).not.toContain('mem_1')
  expect(wp.findAll('[data-testid="mcd-shadow-members"]').map((x) => x.text())).toEqual(['将覆盖：后端组 中 3 人的同名服务', '将覆盖：前端组 中 2 人的同名服务', '将覆盖：数据组 中 4 人的同名服务'])
  expect(wp.get('[data-testid="mcd-shadow-members-more"]').text()).toBe('另有 2 个团队中的 3 人也将改用组织的同名服务')
  const only = mount(McpChangeCard, { props: { decision: publish({ audienceMembers: names.slice(0, 3) }) }, global: { plugins: [pinia] } })
  expect(only.get('[data-testid="mcc-question"]').text()).toMatch(/想把「报表」发布给 张三、李四、王五$/)
  locale.value = 'en'
  await nextTick()
  expect(wp.get('[data-testid="mcd-audience-members"]').text()).toBe('张三, 李四 and 10 others')
  locale.value = 'zh'
  const wm = mount(SkillChangeCard, { props: { decision: card({ id: 'sk_3', kind: 'skill_change', skillChange: { op: 'skill_publish', scope: 'org', scopeName: '组织', name: 'weekly', title: '周报', summary: 's', publish: 'optional', audienceMembers: names, previewHash: 'h6' } }) }, global: { plugins: [pinia] } })
  expect(wm.get('[data-testid="skd-members"]').text()).toBe('张三、李四等 12 人')

  // 服务端把卡收成「内容变了」：409 带着现状，卡原位翻面，不当错误弹。
  store.applyUpdate(del)
  h.answer = async () => { throw new DecisionApiError('decision_stale', 409, '', { ...del, status: 'answered', mcpChange: { ...del.mcpChange!, result: { status: 'failed', code: 'decision_stale' } } }) }
  await wd.get('[data-testid="mcc-reject"]').trigger('click')
  await flushPromises()
  expect(store.items.find((x) => x.id === 'mc_2')!.status).toBe('answered')
  expect(useToasts().items.value).toHaveLength(0)
})
