// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import type { Machine } from '../../wire/view'
import type { DecisionView } from '../../wire/events'
import DecisionCard from './DecisionCard.vue'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { resetAgentDisplays, setAgentDisplays } from '../../util/agentDisplay'
import { storageSize } from '../../util/storageSize'
import { OpsApiError, opsApi } from '../../api/ops'
import { dismissToast, useToasts } from '../../composables/useToast'
import { answerDecision, DecisionApiError } from '../../api/decisions'
import { installTestSession } from '../../test/auth.fixture'
import { useSessionStore } from '../../stores/session'

const push = vi.hoisted(() => vi.fn())
vi.mock('vue-router', async (orig) => ({ ...(await orig<typeof import('vue-router')>()), useRouter: () => ({ push }) }))
vi.mock('../../api/decisions', async (orig) => ({ ...(await orig<typeof import('../../api/decisions')>()), answerDecision: vi.fn() }))
vi.mock('../../api/ops', async (orig) => {
  const real = await orig<typeof import('../../api/ops')>()
  return { ...real, opsApi: { confirm: vi.fn(), reject: vi.fn() } }
})

// 云鸢自拟的五类封闭卡：选项按码出本语言的话、点下去回码；智能体自己发的卡没有码，原文显示、回原文。
// 夹具用库里存的中文原文 + 码（与 relay 的码表同顺序）。
const base = { status: 'pending', question: 'q', asker: { kind: 'session', name: 'Claude Code' }, createdAt: new Date().toISOString() } as const

function card(over: Partial<DecisionView>): DecisionView {
  return { ...base, ...over } as DecisionView
}

const CLOSED: { name: string; d: DecisionView; zh: string[]; en: string[] }[] = [
  {
    name: '同意才执行',
    d: card({
      id: 'ap_1', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'],
      approval: { kind: 'start_member', actionId: 't1', actionTitle: 'Login', machine: 'PC-B', agent: 'codex', running: 1, max: 4 },
    }),
    zh: ['同意', '不同意'],
    en: ['Allow', 'Decline'],
  },
  { name: '强制结束', d: card({ id: 'av_retro_1', options: ['先不结束', '强制结束'], optionCodes: ['force_end.keep_open', 'force_end.force'] }), zh: ['先不结束', '强制结束'], en: ['Not yet', 'End anyway'] },
  { name: '放弃条件', d: card({ id: 'av_drop_1', options: ['继续保留', '放弃这条'], optionCodes: ['criterion_drop.keep', 'criterion_drop.drop'] }), zh: ['继续保留', '放弃这条'], en: ['Keep it', 'Drop it'] },
  { name: '这次不做', d: card({ id: 'av_intake_1', options: ['这次不做', '继续安排'], optionCodes: ['intake.decline', 'intake.continue'] }), zh: ['这次不做', '继续安排'], en: ['Skip this time', 'Keep it planned'] },
  {
    name: '修改达成条件',
    d: card({
      id: 'cc_1', kind: 'criteria_change', options: ['同意修改', '不同意'], optionCodes: ['criteria_change.agree', 'criteria_change.reject'],
      criteria: { actionId: 't1', codename: 'Qx', changes: [] },
    }),
    zh: ['同意修改', '不同意'],
    en: ['Approve the change', 'Don’t approve'],
  },
  {
    name: '加大档案',
    d: card({
      id: 'av_dexp_1', kind: 'dossier_expand', options: ['先清理', '加大'], optionCodes: ['dossier_expand.cleanup', 'dossier_expand.approve'],
      dossierExpand: { actionId: 't1', codename: 'Qx', usedBytes: 120 << 20, limitBytes: 128 << 20, nextLimitBytes: 256 << 20, round: 0, largest: [], moreFiles: 0 },
    }),
    zh: ['先清理', `加大到 ${storageSize(256 << 20)}`],
    en: ['Clear files first', `Enlarge to ${storageSize(256 << 20)}`],
  },
]

function buttons(d: DecisionView) {
  const w = mount(DecisionCard, { props: { decision: d } })
  const sel = d.approval ? '[data-testid="decision-approve"],[data-testid="decision-decline"]' : '[data-testid="decision-option"]'
  return { w, btns: w.findAll(sel) }
}

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => { locale.value = 'zh'; resetAgentDisplays(); installPluginHooks([]) })

describe('决策卡选项按码', () => {
  it('封闭卡在中英文下按码出文案，点选回码而不是回显示的话', async () => {
    const answer = vi.spyOn(useDecisionsStore(), 'answer').mockResolvedValue(true)
    for (const lang of ['zh', 'en'] as const) {
      locale.value = lang
      for (const c of CLOSED) {
        const { btns } = buttons(c.d)
        expect(btns.map((b) => b.text()), `${c.name}/${lang}`).toEqual(c[lang])
        await btns[1].trigger('click')
        expect(answer).toHaveBeenLastCalledWith(c.d.id, c.d.optionCodes![1])
      }
    }
    // 开成员的卡：智能体写显示名、不露标识；取不到显示名写「智能体」；开容器时目标是「容器：<名称>」。
    const q = (d: DecisionView) => mount(DecisionCard, { props: { decision: d } }).get('[data-testid="decision-approval-question"]').text()
    expect(q(CLOSED[0].d)).toBe('"Login" wants to start a member on "PC-B". Start it?')
    // 目录每次整表替换，后面的容器卡也从这一份查显示名。
    setAgentDisplays([
      { name: 'codex', vendor: 'codex', display: 'Codex' },
      { name: 'deepseek', vendor: 'deepseek-harness', display: 'DeepSeek Harness' },
    ])
    expect(q(CLOSED[0].d)).toBe('"Login" wants to start a Codex member on "PC-B". Start it?')
    locale.value = 'zh'
    expect(q(card({ id: 'ap_2', approval: { kind: 'start_member', actionId: 't1', actionTitle: '登录', containerName: 'DSH 1', agent: 'deepseek', running: 0, max: 2 } }))).toBe('「登录」想在「容器：DSH 1」上开一个 DeepSeek 成员，要开吗？')

    // 智能体提议添加自定义智能体：标题与正文逐字带电脑、名称与命令；两个按钮回服务端下发的码。
    const ca = card({
      id: 'ca_1', kind: 'custom_agent', options: ['确认', '取消'], optionCodes: ['approve', 'reject'],
      customAgent: { machineId: 'm1', machineName: 'PC-B', op: 'upsert', name: 'Aider', command: ['aider', '--model', 'deepseek/deepseek-chat'] },
    })
    const cw = mount(DecisionCard, { props: { decision: ca } })
    expect(cw.get('[data-testid="custom-agent-card-title"]').text()).toBe('要在「PC-B」上添加智能体「Aider」吗？')
    expect(cw.get('[data-testid="custom-agent-card-body"]').text()).toBe('启动命令：aider --model deepseek/deepseek-chat。它会像终端一样在这台电脑上运行。')
    expect(cw.findAll('button').map((b) => b.text())).toEqual(['不添加', '添加'])
    await cw.get('[data-testid="custom-agent-approve"]').trigger('click')
    expect(answer).toHaveBeenLastCalledWith('ca_1', 'approve')
    await cw.get('[data-testid="custom-agent-reject"]').trigger('click')
    expect(answer).toHaveBeenLastCalledWith('ca_1', 'reject')
  })

  it('智能体自己发的卡没有码：选项照原文显示，点选回原文', async () => {
    const answer = vi.spyOn(useDecisionsStore(), 'answer').mockResolvedValue(true)
    const d = card({ id: 'dec_agent', options: ['release/v0.27.1', 'main'] })
    for (const lang of ['zh', 'en'] as const) {
      locale.value = lang
      const { btns } = buttons(d)
      expect(btns.map((b) => b.text())).toEqual(['release/v0.27.1', 'main'])
      await btns[0].trigger('click')
      expect(answer).toHaveBeenLastCalledWith('dec_agent', 'release/v0.27.1')
    }
    // 这一版不认得的码：那一项回落原文，不把码漏到界面上。
    const odd = card({ id: 'av_drop_2', options: ['继续保留', '放弃这条'], optionCodes: ['criterion_drop.keep', 'future.code'] })
    expect(buttons(odd).btns.map((b) => b.text())).toEqual(['Keep it', '放弃这条'])
  })
})

// A-C5①：名额卡（一台电脑因名额已满没能接入）：标题、数字副行与按钮；没有升级入口的版本、或不可升级的账号不出「升级套餐」；
// 上限为 0（团队版授权还没生效）不出数字。
describe('名额卡', () => {
  const quota = (over: Partial<NonNullable<DecisionView['machineQuota']>>) =>
    card({
      id: 'qf_1', kind: 'machine_quota', options: ['machine_quota.manage', 'machine_quota.upgrade', 'machine_quota.dismiss'],
      machineQuota: { hostname: 'rustdesk-sv', os: 'linux', reason: 'machine_quota_exceeded', maxMachines: 20, currentMachines: 20, upgradable: true, attemptAt: 1, ...over },
    })

  it('按名额渲染标题、数字与按钮，忽略走撤下接口', async () => {
    installPluginHooks([{ id: 'gate', usage: () => ({ isLocked: false, trafficBlocked: false, async refetch() {}, presentLimit() {} }) }])
    const dismiss = vi.spyOn(useDecisionsStore(), 'dismiss').mockResolvedValue(true)
    locale.value = 'en'
    const w = mount(DecisionCard, { props: { decision: { ...quota({}), webEntry: false } } })
    expect(w.get('[data-testid="mqc-title"]').text()).toBe("A computer couldn't connect")
    expect(w.get('[data-testid="mqc-sub"]').text()).toBe('rustdesk-sv (Linux) · Computer limit reached')
    expect(w.get('[data-testid="mqc-count"]').text()).toBe('20 of 20 computers connected')
    expect(w.findAll('button').map((b) => b.text())).toEqual(['Manage computers', 'Upgrade plan', 'Dismiss'])
    await w.get('[data-testid="mqc-dismiss"]').trigger('click')
    expect(dismiss).toHaveBeenCalledWith('qf_1')
    installTestSession(true)
    await nextTick()
    expect(w.findAll('button').map((b) => b.text())).toEqual(['Manage computers', 'Sign in again to continue'])

    expect(mount(DecisionCard, { props: { decision: quota({ upgradable: false }) } }).findAll('button').map((b) => b.text())).toEqual(['Manage computers', 'Dismiss'])
    const license = mount(DecisionCard, { props: { decision: quota({ maxMachines: 0, currentMachines: 0, upgradable: false, os: '' }) } })
    expect(license.get('[data-testid="mqc-sub"]').text()).toBe('rustdesk-sv · No active license')
    expect(license.get('[data-testid="mqc-count"]').text()).toBe('Ask your administrator to import a valid license.')
    expect(license.text()).not.toMatch(/\b0\b/)
  })
})

// 判据 C9 / 决策卡：运维调用卡（mx_）——花钱的先报价、删除的先列清单，同意只执行一次；团队成员发起的由管理员批准；
// 连接卡只带「去连接」；结果只走浮层，卡本身在答复后撤下（不在卡下插提示）。
describe('运维调用卡', () => {
  const money = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
  const ops = (over: Partial<NonNullable<DecisionView['opsCall']>>) =>
    card({
      id: 'mx_1', kind: 'ops_call', options: [],
      opsCall: {
        callId: 'c1', serviceId: 'aliyun', serviceName: 'Aliyun', tool: 'run_instances', toolLabel: 'Create server', risk: 'cost', status: 'awaiting_confirmation', kind: 'call',
        who: { kind: 'agent', name: 'Claude Code' }, createdAt: '2026-12-09T00:00:00Z',
        preview: { summary: { zh: '创建一台云服务器', en: 'Create a server' }, lines: [{ zh: '2 核 4G · 东京', en: '2 vCPU 4G · Tokyo' }], quote: { unit: money(12), per: 'hour', monthlyEstimate: money(8640) }, previewHash: 'h1' },
        ...over,
      },
    })
  const toastTexts = () => useToasts().items.value.map((x) => x.message)

  it('报价卡同意只执行一次并出浮层、删除卡列清单、团队卡只写批准与驳回、连接卡带去连接', async () => {
    const decisions = useDecisionsStore()
    const forget = vi.spyOn(decisions, 'forget')
    vi.mocked(opsApi.confirm).mockResolvedValue({} as never)
    vi.mocked(opsApi.reject).mockResolvedValue({} as never)
    const before = useToasts().items.value.map((x) => x.id)
    for (const id of before) dismissToast(id)

    const quote = mount(DecisionCard, { props: { decision: ops({}) } })
    expect(quote.get('[data-testid="decision-card"]').attributes('data-kind')).toBe('ops_call')
    expect(quote.text()).toContain('创建一台云服务器')
    expect(quote.text()).toContain('¥0.12')
    expect(quote.text()).toContain('约 ¥86.40/月')
    expect(quote.text()).toContain('2 核 4G · 东京')
    expect(quote.findAll('button').map((b) => b.text())).toEqual(['不同意', '同意并创建'])
    await quote.get('[data-testid="ops-call-approve"]').trigger('click')
    await vi.waitFor(() => expect(opsApi.confirm).toHaveBeenCalledWith('c1', 'h1'))
    await vi.waitFor(() => expect(forget).toHaveBeenCalledWith('mx_1'))
    expect(toastTexts()).toEqual(['已同意，云鸢按这份报价创建一次，进度在设备列表里'])
    expect(quote.text()).not.toContain('已同意') // 结果只在浮层里说，卡面不插提示

    // 内容变了：同意被拒，卡撤下并用浮层说明，不回「已同意」。
    vi.mocked(opsApi.confirm).mockRejectedValueOnce(new OpsApiError('ops_preview_stale', 409))
    const stale = mount(DecisionCard, { props: { decision: ops({ callId: 'c2' }) } })
    await stale.get('[data-testid="ops-call-approve"]').trigger('click')
    await vi.waitFor(() => expect(toastTexts().at(-1)).toBe('目标已变化，请重新预览。'))

    const del = mount(DecisionCard, { props: { decision: ops({ risk: 'delete', preview: { summary: { zh: '释放云服务器 web-1', en: 'Release server web-1' }, lines: [], deletes: [{ kind: 'disk', name: 'sys-disk' }], keepsBilled: [{ kind: 'ip', name: '1.2.3.4', cost: money(500), costPer: 'month' }], previewHash: 'h2' }, priorUnknown: true }) } })
    expect(del.findAll('li').map((l) => l.text())).toEqual(['一起删掉：sys-disk', '留下并继续计费：1.2.3.4 · ¥5.00/月'])
    expect(del.get('[data-testid="ops-call-prior-unknown"]').text()).toBe('上一笔结局未知，请先到对方页面核对')
    expect(del.get('[data-testid="ops-call-approve"]').text()).toBe('同意删除')

    const team = mount(DecisionCard, { props: { decision: ops({ who: { kind: 'member', name: 'Alice' } }) } })
    expect(team.findAll('button').map((b) => b.text())).toEqual(['驳回', '批准'])
    expect(team.text()).toContain('成员 Alice · Aliyun')
    await team.get('[data-testid="ops-call-reject"]').trigger('click')
    await vi.waitFor(() => expect(opsApi.reject).toHaveBeenCalledWith('c1'))
    await vi.waitFor(() => expect(toastTexts().at(-1)).toBe('已驳回，已告诉Alice'))
    const settled = mount(DecisionCard, { props: { decision: ops({ who: { kind: 'member', name: 'Alice' }, settledBy: 'Bob' }) } })
    expect([settled.findAll('button').length, settled.text()]).toEqual([0, expect.stringContaining('已由 Bob 处理')])

    const connect = mount(DecisionCard, { props: { decision: { ...ops({ kind: 'connect', risk: 'write', catalogId: 'aliyun', preview: undefined, toolLabel: '连接 Aliyun' }), webEntry: false } } })
    expect(connect.findAll('button').map((b) => b.text())).toEqual(['不用了', '去连接'])
    await connect.get('[data-testid="ops-call-connect"]').trigger('click')
    expect(push).toHaveBeenCalledWith({ path: '/ops', query: { connect: 'aliyun', card: 'mx_1' } })
    // 受限登录：只换掉「去连接」，「不用了」照常能点；同样受限但没被标的卡不变。
    installTestSession(true)
    await nextTick()
    expect(connect.findAll('button').map((b) => b.text())).toEqual(['不用了', '重新登录后办理'])
    expect(mount(DecisionCard, { props: { decision: ops({}) } }).find('[data-testid="relogin"]').exists()).toBe(false)
    vi.mocked(opsApi.reject).mockClear()
    await connect.get('[data-testid="ops-call-reject"]').trigger('click')
    expect(vi.mocked(opsApi.reject).mock.calls).toEqual([['c1']])

    locale.value = 'en'
    expect(mount(DecisionCard, { props: { decision: ops({}) } }).findAll('button').map((b) => b.text())).toEqual(['Decline', 'Approve and create'])
  })
})

// 换档卡只收决定（设计 SM-D I1/I3，判据 C4、C5）：受理即离开；受理前被拒时卡放回原位；结论只由帧触发、只认本页发起的那一次。
describe('换档卡', () => {
  const mode = card({
    id: 'sm_1', kind: 'secret_mode', options: ['secret_mode.switch:auto', 'secret_mode.dismiss'],
    secretMode: { sessionId: 's_1', sessionTitle: 'Fix deploy', machineId: 'PC-B', machineName: 'PC-B', agent: 'claude-code', name: 'TOKEN', reason: 'permission_mode', currentMode: 'bypassPermissions', modes: [{ mode: 'auto', label: 'auto' }], recommended: 'auto', resumable: true },
  })
  const toastTexts = () => useToasts().items.value.map((x) => x.message)
  const pick = async () => {
    for (const id of useToasts().items.value.map((x) => x.id)) dismissToast(id)
    const decisions = useDecisionsStore()
    decisions.items.push({ ...mode })
    const w = mount(DecisionCard, { props: { decision: mode } })
    await w.get('[data-testid="smc-switch"]').trigger('click')
    return { decisions, w }
  }

  it('受理前被拒：卡留在原位可再选，浮层说原因，不出现「正在切换」', async () => {
    // manual 与 attended 是同一个叫法，只留一个按钮：推荐的优先，否则留排在前面的，提交它原来的值。
    useFleetStore().machines = [{ id: 'PC-B', agents: [{ name: 'claude', vendor: 'claude-code', caps: { permissionModeInfo: [
      { mode: 'attended', kind: 'ask' }, { mode: 'auto', kind: 'auto' }, { mode: 'manual', kind: 'ask' },
    ] } }] }] as unknown as Machine[]
    const answered = vi.spyOn(useDecisionsStore(), 'answer').mockResolvedValue(true)
    for (const [recommended, shown, submitted] of [['auto', ['auto', 'attended'], 'attended'], ['manual', ['manual', 'auto'], 'manual']] as const) {
      const options = ['attended', 'auto', 'manual'].map((m) => `secret_mode.switch:${m}`)
      const listed = mount(DecisionCard, { props: { decision: card({ ...mode, options, secretMode: { ...mode.secretMode!, recommended } }) } }).findAll('[data-testid="smc-switch"]')
      expect(listed.map((b) => b.attributes('data-mode'))).toEqual(shown)
      await listed.find((b) => b.attributes('data-mode') === submitted)!.trigger('click')
      expect(answered).toHaveBeenLastCalledWith('sm_1', `secret_mode.switch:${submitted}`)
    }
    answered.mockRestore()
    vi.mocked(answerDecision).mockRejectedValueOnce(new DecisionApiError('switch_in_progress', 409))
    const { decisions, w } = await pick()
    await vi.waitFor(() => expect(toastTexts()).toEqual(['「Fix deploy」没能换模式：这个对话正在换模式，等它换好再说。']))
    expect(decisions.items.map((x) => x.id)).toEqual(['sm_1'])
    expect(decisions.isBusy('sm_1')).toBe(false)
    expect(w.text()).not.toContain('正在切换')
  })

  it('受理即离开；结论浮层等帧到了才弹，别的切换编号不弹', async () => {
    vi.mocked(answerDecision).mockResolvedValueOnce({ ...mode, status: 'answered' } as DecisionView)
    const { decisions } = await pick()
    expect(decisions.items.some((x) => x.id === 'sm_1')).toBe(false)
    await vi.waitFor(() => expect(toastTexts()).toHaveLength(1))
    expect(toastTexts()[0]).toMatch(/^「Fix deploy」正在换成「.+」模式，换好会告诉你。$/)
    const session = useSessionStore()
    const frame = { sessionId: 's_1', switchId: 'k1', mode: 'auto', from: 'bypassPermissions', at: 1 }
    session.applyPermissionSwitch({ ...frame, state: 'switching' })
    session.applyPermissionSwitch({ ...frame, switchId: 'k2', state: 'failed', code: 'switch_reverted' })
    expect(toastTexts()).toHaveLength(1)
    session.applyPermissionSwitch({ ...frame, state: 'switched', at: 2 })
    expect(toastTexts()).toHaveLength(2)
    expect(toastTexts()[1]).toMatch(/^「Fix deploy」已换成「.+」模式，会接着刚才的事继续。$/)
    session.applyPermissionSwitch({ ...frame, state: 'failed', code: 'switch_reverted', at: 3 })
    expect(toastTexts()).toHaveLength(2)
  })
})
