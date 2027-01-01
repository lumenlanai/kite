// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import { useDecisionsStore } from '../../stores/decisions'
import { useFleetStore } from '../../stores/fleet'
import type { Machine } from '../../wire/view'
import type { DecisionView } from '../../wire/events'
import DecisionCard from './DecisionCard.vue'
import { installPluginHooks } from '@lumenlanai/kite-web/hooks'
import { resetAgentDisplays } from '../../util/agentDisplay'
import { storageSize } from '../../util/storageSize'
import { OpsApiError, opsApi } from '../../api/ops'
import { FlowApiError, flowsApi } from '../../api/flows'
import { dismissToast, useToasts } from '../../composables/useToast'
import { answerDecision, coreStorageCleanupApi, dismissDecision, retryDecision, DecisionApiError } from '../../api/decisions'
import { installTestSession } from '../../test/auth.fixture'
import { useSessionStore } from '../../stores/session'

const push = vi.hoisted(() => vi.fn())
vi.mock('vue-router', async (orig) => ({ ...(await orig<typeof import('vue-router')>()), useRouter: () => ({ push }) }))
vi.mock('../../api/decisions', async (orig) => ({ ...(await orig<typeof import('../../api/decisions')>()), answerDecision: vi.fn(), dismissDecision: vi.fn(), retryDecision: vi.fn() }))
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
      approval: { kind: 'start_member', subject: 'Login', actionId: 't1', actionTitle: 'Login', machine: 'PC-B', agent: 'codex', running: 1, max: 4 },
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
    // 开成员的卡：问法按种类出话，对象写会话名；取不到名字时用通用说法。事实另列在问题下面。
    const q = (d: DecisionView) => mount(DecisionCard, { props: { decision: d } }).get('[data-testid="decision-approval-question"]').text()
    expect(q(CLOSED[0].d)).toContain('session "Login"')
    locale.value = 'zh'
    expect(q(card({ id: 'ap_2', approval: { kind: 'start_member', subject: '登录', actionId: 't1', containerName: 'DSH 1', agent: 'deepseek', running: 0, max: 2 } }))).toContain('会话「登录」')
    expect(q(card({ id: 'ap_3', approval: { kind: 'start_member', actionId: 't1', running: 0, max: 2 } }))).toContain('这个会话')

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

    // 删电脑时勾选清除出的清除卡：没有云版卡体、也没注入清除钩子，核心网页自己也能确认，走核心接口、不走通用的 answer。
    const sc = card({ id: 'sc_grp', kind: 'storage_cleanup', storageCleanup: { id: 'sc_grp', mode: 'purge', state: 'previewed', items: [], group: { id: 'sc_grp', tickets: 2, items: 101, bytes: 1 } } as never })
    useDecisionsStore().items.push(sc)
    const confirm = vi.spyOn(coreStorageCleanupApi, 'confirm').mockResolvedValue({ id: 'sc_grp', mode: 'purge', state: 'executing', items: [] } as never)
    const calls = answer.mock.calls.length
    const sw = mount(DecisionCard, { props: { decision: sc } })
    expect(sw.text()).toContain('永久清除 101 条历史归档')
    expect(sw.findAll('[data-testid="decision-option"]')).toHaveLength(0)
    await sw.get('[data-testid="csc-confirm"]').trigger('click')
    expect(confirm).toHaveBeenCalledTimes(1)
    expect(confirm).toHaveBeenCalledWith('sc_grp', { idempotencyKey: 'card-sc_grp', acknowledgeReferences: false, mode: 'purge' })
    expect(answer.mock.calls.length).toBe(calls)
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
    expect(push).toHaveBeenCalledWith({ path: '/apps/ops', query: { connect: 'aliyun', card: 'mx_1' } })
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

// 发布与验收环境的三种卡：各说清同意的是什么；答复只带这张卡自己的摘要；收下不等于继续了，按回来的运行说。
describe('发布与验收环境的确认卡', () => {
  const cny = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
  const L = (zh: string) => ({ zh, en: zh })
  const step = (more: object) => ({ stepId: 's', group: 'steps', kind: 'tool', serviceName: '示例云', separate: false, ...more })
  const run = {
    action: 'run', runId: 'rn_1', planDigest: 'own', product: { id: 'shop', name: 'Shop' }, kind: 'environment', versionLabel: '1.2.3',
    cap: { total: cny(398), compute: cny(64), disk: cny(31), traffic: cny(236), maxMinutes: 180, trafficBasis: L('按 3 Mbps 跑满计') },
    steps: [step({ label: L('开机'), risk: 'cost' }), step({ label: L('指向域名'), risk: 'write', target: 'a.example.com' }), step({ label: L('脚本'), kind: 'entry', risk: 'write' }), step({ group: 'always', label: L('删机器'), risk: 'delete', separate: true })],
    deletes: { kinds: ['disk', 'server'], max: 2 }, machines: ['build-box'], releasedBefore: false,
  }
  const show = async (context: object) => {
    const w = mount(DecisionCard, { props: { decision: card({ id: `fr_${Math.random()}`, kind: 'flow_run', question: '问句', options: ['confirm', 'reject'], context: JSON.stringify(context) }) } })
    await vi.waitFor(() => w.get('.dc-question'))
    return w
  }
  const rows = (w: VueWrapper) => Object.fromEntries(w.findAll('[data-row]').map((r) => [r.attributes('data-row'), r.findAll('dd > span').map((x) => x.text())]))
  const labels = (w: VueWrapper) => w.findAll('.fd-btns button').map((b) => b.text())

  it('三种卡各写清内容与按钮，再发一次多问一句', async () => {
    const env = await show(run)
    expect(env.get('.fd-total').text()).toBe('¥3.98')
    expect(rows(env)).toEqual({
      spend: [], close: ['服务器最多开 3 小时'], create: ['开机'], delete: ['最多 2 个：磁盘、云服务器', '删机器（结束时）'], change: ['指向域名 · a.example.com'],
      script: ['脚本', '在电脑 build-box 上运行，能做的事与你在那台电脑上的权限相同'], separate: ['删机器：到时由 示例云 的批准人确认'], diff: ['第一次使用这份步骤'],
    })
    expect(labels(env)).toEqual(['不打开', '打开'])
    const again = await show({ ...run, kind: 'release', releasedBefore: true, changes: 0, cap: { ...run.cap, total: cny(0), maxMinutes: 0 }, steps: [], deletes: undefined, machines: [] })
    expect([again.get('.dc-question').text(), rows(again), labels(again)]).toEqual(['Shop 1.2.3 已经发布过，确定再发一次吗？', { diff: ['与上次成功时相同'] }, ['不发布', '再发一次']])
    expect(labels(await show({ ...run, action: 'confirm', stepId: 's' }))).toEqual(['停止', '继续'])
    expect(labels(await show({ action: 'request_undo', runId: 'rn_1', planDigest: 'own' }))).toEqual(['不退回', '退回'])
  })

  it('答复带这张卡的摘要；收下但仍停着、内容变了、已经结束，都不说成功；手机上照样能答，打不开控制台时不给去处', async () => {
    const back = (more: object) => ({ runId: 'rn_1', app: 'release', product: run.product, state: 'running', plan: { planDigest: 'of-run' }, actions: [], ...more }) as never
    const decide = vi.spyOn(flowsApi, 'decide')
    vi.spyOn(flowsApi, 'run').mockResolvedValue(back({ state: 'stale' }))
    vi.spyOn(useDecisionsStore(), 'load').mockResolvedValue(undefined)
    const confirm = { ...run, action: 'confirm', stepId: 's' }
    const answer = async (context: object, which: 'yes' | 'no') => {
      for (const x of useToasts().items.value) dismissToast(x.id)
      const w = await show(context)
      await w.get(`[data-testid="flow-card-${which}"]`).trigger('click')
      await vi.waitFor(() => expect(useToasts().items.value).toHaveLength(1))
      return useToasts().items.value.map((x) => [x.kind, x.message, x.action?.label])[0]
    }
    decide.mockResolvedValueOnce(back({}))
    expect(await answer(confirm, 'yes')).toEqual(['info', '已继续', undefined])
    expect(decide.mock.calls).toEqual([['rn_1', 'own', true]])
    decide.mockResolvedValueOnce(back({ state: 'paused', code: 'step_timed_out', actions: ['retry', 'stop'] }))
    expect(await answer(confirm, 'yes')).toEqual(['error', '确认得太晚，这一次停下了', '去看看'])
    decide.mockResolvedValueOnce(back({ state: 'paused', code: 'needs_person', current: { stepId: 's' }, actions: ['stop'] }))
    expect(await answer(confirm, 'yes')).toEqual(['error', '没有生效，请再试一次', undefined])
    decide.mockResolvedValueOnce(back({ state: 'rejected' }))
    expect(await answer(run, 'no')).toEqual(['info', '这次不打开', undefined])
    decide.mockRejectedValueOnce(new FlowApiError('flow_plan_stale', { changed: ['plugin'] }))
    expect(await answer(run, 'yes')).toEqual(['error', '内容有变化，需要重新确认', '重新预览'])
    vi.mocked(flowsApi.run).mockResolvedValueOnce(back({ state: 'stopped' }))
    decide.mockRejectedValueOnce(new FlowApiError('flow_plan_stale'))
    expect(await answer(confirm, 'yes')).toEqual(['error', '这一次已经停止', undefined])
    decide.mockRejectedValueOnce(new FlowApiError('flow_run_ended', { state: 'undone' }))
    expect(await answer(confirm, 'yes')).toEqual(['error', '这一次已经退回', undefined])
    vi.stubGlobal('innerWidth', 390)
    window.dispatchEvent(new Event('resize'))
    installPluginHooks([{ id: 'phone-app', shells: { zhaoye: { render: () => null } } }])
    decide.mockClear().mockResolvedValueOnce(back({ state: 'paused', code: 'step_timed_out', actions: ['retry', 'stop'] }))
    expect(await answer(run, 'yes')).toEqual(['error', '确认得太晚，这一次停下了', undefined])
    expect(decide.mock.calls).toEqual([['rn_1', 'own', true]])
    vi.unstubAllGlobals()
    window.dispatchEvent(new Event('resize'))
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

// 统一发卡（D-UNI）：卡面按种类和做法出话，认不出的显示服务端的问题原文；答复之后卡片留在原位翻成结局，点「知道了」才收起。
// 预期文案都是这里写死的固定字符串，不用被测的翻译函数生成。
describe('统一发卡', () => {
  type Approval = NonNullable<DecisionView['approval']>
  const ap = (id: string, a: Partial<Approval> & Pick<Approval, 'kind'>, over: Partial<DecisionView> = {}): DecisionView =>
    card({ id, question: '服务端写的问题原文', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'], approval: { actionId: '', running: 0, max: 0, ...a }, ...over })
  const shown = (d: DecisionView) => {
    const w = mount(DecisionCard, { props: { decision: d } })
    return { w, question: w.get('[data-testid="decision-approval-question"]').text(), facts: w.findAll('[data-testid="decision-approval-facts"] li').map((li) => li.text()) }
  }

  const ROWS: { name: string; d: DecisionView; zh: [string, string[]]; en: [string, string[]] }[] = [
    {
      name: '建群',
      d: ap('ap_g1', { kind: 'group_add_member', variant: 'create', subject: 'Release', facts: [{ code: 'groupNew', params: { name: 'Web', agent: 'Claude Code', path: '/work/web' } }, { code: 'groupJoin', params: { name: 'Api' } }] }),
      zh: ['想新建群组「Release」并把下面的对话拉进来，同意吗？', ['新开对话：Web（Claude Code，目录 /work/web）', '拉进已有对话：Api']],
      en: ['Wants to create group "Release" and bring in the conversations below. Allow it?', ['New conversation: Web (Claude Code, folder /work/web)', 'Existing conversation: Api']],
    },
    {
      name: '加人',
      d: ap('ap_g2', { kind: 'group_add_member', variant: 'add', subject: 'Release', facts: [{ code: 'groupJoin', params: { name: 'Api' } }] }),
      zh: ['想把下面的对话加进群组「Release」，同意吗？', ['拉进已有对话：Api']],
      en: ['Wants to add the conversations below to group "Release". Allow it?', ['Existing conversation: Api']],
    },
    {
      name: '继续原对话',
      d: ap('ap_c1', { kind: 'action_resume', variant: 'continue', subject: 'Login', facts: [{ code: 'sameMain', params: { name: 'Host A' } }] }),
      zh: ['想让会话「Login」用原来的主持对话接着做，要继续吗？', ['接着用原来的主持对话「Host A」，不新开']],
      en: ['Wants session "Login" to carry on with its original host conversation. Continue?', ['Keeps using the original host conversation "Host A"']],
    },
    {
      name: '取消重启',
      d: ap('ap_r1', { kind: 'machine_restart', variant: 'cancel', subject: 'MacBook', facts: [{ code: 'scheduled', params: { when: '23:00' } }] }),
      zh: ['想取消「MacBook」已安排的重启，要取消吗？', ['已安排：23:00']],
      en: ['Wants to cancel the restart scheduled on "MacBook". Cancel it?', ['Scheduled: 23:00']],
    },
    {
      name: '新建能改文件的自动',
      d: ap('ap_b1', { kind: 'bot_write', variant: 'create', subject: 'Tidy', machine: 'PC-A', agent: 'Grok', triggers: [{ kind: 'daily', time: '04:00' }], brief: 'Clean /tmp' }),
      zh: ['想新建自动「Tidy」，让它改文件、运行命令，同意吗？', ['可能有安全风险：它会直接改动或删除这台电脑上的文件、运行命令，过程中不再问你。', '在 PC-A 上用 Grok，每天 04:00 跑一次', '要它做的事：\nClean /tmp']],
      en: ['Wants to create automation "Tidy" that can change files and run commands. Allow it?', ['Possible security risk: it can change or delete files on this computer and run commands without asking you.', 'Runs Grok on PC-A. Every day at 04:00', 'What it will do:\nClean /tmp']],
    },
    {
      name: '跳过版本',
      d: ap('ap_u1', { kind: 'machine_update', variant: 'skip', subject: 'MacBook', facts: [{ code: 'skipVersion', params: { version: '0.51.0' } }] }),
      zh: ['想跳过「MacBook」这次的新版本，同意吗？', ['跳过的版本：0.51.0，之后的新版本照常提醒']],
      en: ['Wants to skip this new version on "MacBook". Allow it?', ['Version skipped: 0.51.0. Later versions are offered as usual']],
    },
    {
      // 这一版页面不认得的种类，或认得种类却没有这个做法：显示服务端写的问题原文，不套用别的种类的说法；认不出的事实码不画。
      name: '认不出的种类',
      d: ap('ap_x1', { kind: 'brand_new_kind', subject: 'Login', facts: [{ code: 'brandNewFact' }] }),
      zh: ['服务端写的问题原文', []],
      en: ['服务端写的问题原文', []],
    },
    {
      name: '认不出的做法',
      d: ap('ap_x2', { kind: 'machine_restart', variant: 'brand_new_variant', subject: 'MacBook' }),
      zh: ['服务端写的问题原文', []],
      en: ['服务端写的问题原文', []],
    },
  ]

  it('每种操作按自己的问法出话，事实逐条列在下面，认不出的显示原问题', () => {
    for (const lang of ['zh', 'en'] as const) {
      locale.value = lang
      for (const row of ROWS) {
        const got = shown(row.d)
        expect([got.question, got.facts], `${row.name}/${lang}`).toEqual(row[lang])
      }
    }
  })

  it('已同意但没能确认是否生效：原位写明可能已生效，给「重试」与「知道了」', async () => {
    const retry = vi.spyOn(useDecisionsStore(), 'retryApproval').mockResolvedValue(true)
    const unknown = ap('ap_k1', { kind: 'machine_update', variant: 'now', subject: 'MacBook', outcome: { status: 'unknown', attempt: 1 } }, { status: 'answered' })
    const zh = mount(DecisionCard, { props: { decision: unknown } })
    expect(zh.get('[data-testid="decision-approval-state"]').text()).toBe('已同意，但没能确认是否生效：可能已经生效，请到对应的页面看一眼。点重试会先核对，已生效的不会重复做。')
    expect(zh.findAll('button').map((b) => b.text())).toEqual(['重试', '知道了'])
    await zh.get('[data-testid="decision-approval-retry"]').trigger('click')
    expect(retry).toHaveBeenCalledWith('ap_k1')
    locale.value = 'en'
    const en = mount(DecisionCard, { props: { decision: unknown } })
    expect(en.get('[data-testid="decision-approval-state"]').text()).toBe("Approved, but we couldn't confirm it took effect. It may already have — check the related page. Retry checks first and won't repeat what's done.")
    // 正在执行时不给「知道了」可点。
    const applying = mount(DecisionCard, { props: { decision: ap('ap_k2', { kind: 'machine_update', variant: 'now', outcome: { status: 'applying', attempt: 1 } }, { status: 'answered' }) } })
    expect(applying.get('[data-testid="decision-approval-state"]').text()).toBe('Approved, carrying it out…')
    expect(applying.get('[data-testid="decision-approval-ack"]').attributes('disabled')).toBeDefined()
  })

  it('答复、撤下、重试之后卡都留在原位翻成结局，旧尝试的迟到推送不盖掉新结局，点「知道了」才收起', async () => {
    const store = useDecisionsStore()
    const pending = ap('ap_s1', { kind: 'machine_update', variant: 'now', subject: 'MacBook', facts: [{ code: 'version', params: { from: '0.50.0', to: '0.51.0' } }] }, { status: 'pending' })
    const settle = (outcome: Approval['outcome'], over: Partial<DecisionView> = {}): DecisionView => ({ ...pending, status: 'answered', approval: { ...pending.approval!, outcome }, ...over })
    const row = () => store.items.find((x) => x.id === 'ap_s1')
    const outcomeOf = () => row()?.approval?.outcome

    // 同意：接口先回「执行中」，卡留着；结局由推送送到，仍在原位。
    store.applyUpdate(pending)
    vi.mocked(answerDecision).mockResolvedValueOnce(settle({ status: 'applying', attempt: 1 }))
    await store.answer('ap_s1', 'approval.approve')
    expect(outcomeOf()).toEqual({ status: 'applying', attempt: 1 })
    store.applyUpdate(settle({ status: 'failed', code: 'machine_offline', retryable: true, attempt: 1 }))
    expect(outcomeOf()?.status).toBe('failed')

    // 重试：回带新尝试号的整张卡；迟到的第 1 次失败推送不能盖掉第 2 次的结局。
    vi.mocked(retryDecision).mockResolvedValueOnce(settle({ status: 'applying', attempt: 2 }))
    expect(await store.retryApproval('ap_s1')).toBe(true)
    expect(outcomeOf()).toEqual({ status: 'applying', attempt: 2 })
    store.applyUpdate(settle({ status: 'applied', attempt: 2 }))
    store.applyUpdate(settle({ status: 'failed', code: 'machine_offline', retryable: true, attempt: 1 }))
    expect(outcomeOf()).toEqual({ status: 'applied', attempt: 2 })

    // 点「知道了」才离开。
    store.acknowledge('ap_s1')
    expect(row()).toBeUndefined()

    // 不同意与「不需要了」同样原位翻成结局。
    const other = (id: string) => ({ ...pending, id })
    store.applyUpdate(other('ap_s2'))
    vi.mocked(answerDecision).mockResolvedValueOnce({ ...other('ap_s2'), status: 'answered', approval: { ...pending.approval!, outcome: { status: 'declined', attempt: 0 } } })
    await store.answer('ap_s2', 'approval.decline')
    expect(store.items.find((x) => x.id === 'ap_s2')?.approval?.outcome?.status).toBe('declined')
    store.applyUpdate(other('ap_s3'))
    vi.mocked(dismissDecision).mockResolvedValueOnce({ ...other('ap_s3'), status: 'withdrawn', withdrawnBy: 'user' })
    await store.dismiss('ap_s3')
    expect(store.items.find((x) => x.id === 'ap_s3')?.status).toBe('withdrawn')
    const gone = mount(DecisionCard, { props: { decision: store.items.find((x) => x.id === 'ap_s3')! } })
    expect(gone.get('[data-testid="decision-approval-state"]').text()).toBe('你已撤下，这次不执行。')
  })

  // C4：授权卡写清电脑范围。
  it('机器留空签的授权卡写「你自己的所有电脑，包括之后接入的」，不写在线', () => {
    const d = ap('ap_gr1', { kind: 'dispatch_grant', subject: 'Login', facts: [{ code: 'grantMachinesAll' }] })
    locale.value = 'zh'
    const zh = shown(d)
    expect(zh.question).toBe('想让会话「Login」在下面的范围内派成员时不再逐个问你，同意吗？')
    expect(zh.facts).toEqual(['电脑：你自己的所有电脑，包括之后接入的；别人共享给你的不算'])
    locale.value = 'en'
    expect(shown(d).facts).toEqual(['Computers: all of your own, including ones you add later; not ones shared with you'])
  })

  it('显式列了机器的授权卡写「只限」哪几台', () => {
    const d = (names: string) => ap('ap_gr2', { kind: 'dispatch_grant', subject: 'Login', facts: [{ code: 'grantMachines', params: { names } }] })
    locale.value = 'zh'
    expect(shown(d('MacBook、ubuntu')).facts).toEqual(['电脑：只限 MacBook、ubuntu'])
    locale.value = 'en'
    expect(shown(d('MacBook, ubuntu')).facts).toEqual(['Computers: only MacBook, ubuntu'])
  })
})

// C3：提问卡的「要定的点」。
describe('提问卡要定的点', () => {
  const points = [
    { point: '先发测试环境，还是直接发生产？', recommend: '先发测试环境', basis: ['这次改了登录流程', '多等半天'] },
    { point: '要不要给截图打码？', recommend: '打码后再发', basis: ['报告会发到外部群'] },
  ]
  const ask = (over: Partial<DecisionView> = {}) =>
    card({ id: 'dec_brief', question: '这次发布怎么走？', context: '扁平全文：1. 先发测试环境……', brief: { points, note: '补充：旧版本仍可回滚' }, ...over })

  it('一挂载就看到每一点和推荐，依据默认收起、按点展开；补充说明取 brief.note', async () => {
    const w = mount(DecisionCard, { props: { decision: ask() } })
    expect(w.findAll('[data-testid="decision-brief-point"]').map((p) => p.find('.dc-pt').text())).toEqual(['先发测试环境，还是直接发生产？', '要不要给截图打码？'])
    expect(w.findAll('[data-testid="decision-brief-recommend"]').map((r) => r.text())).toEqual(['推荐：先发测试环境', '推荐：打码后再发'])
    expect(w.find('[data-testid="decision-brief-basis"]').exists()).toBe(false)
    await w.findAll('[data-testid="decision-brief-basis-toggle"]')[1].trigger('click')
    expect(w.findAll('[data-testid="decision-brief-basis"]').map((b) => b.text())).toEqual(['报告会发到外部群'])
    expect(w.find('[data-testid="decision-context"]').exists()).toBe(false)
    await w.get('[data-testid="decision-context-toggle"]').trigger('click')
    expect(w.get('[data-testid="decision-context"]').text()).toBe('补充：旧版本仍可回滚')
    expect(w.text()).not.toContain('扁平全文')
  })

  it('多条时只给「都按推荐」，点下回 brief.accept；输入框提示怎么改某一条', async () => {
    const answer = vi.spyOn(useDecisionsStore(), 'answer').mockResolvedValue(true)
    const w = mount(DecisionCard, { props: { decision: ask() } })
    expect(w.findAll('[data-testid="decision-option"]').map((b) => b.text())).toEqual(['都按推荐'])
    expect(w.get('[data-testid="decision-input"]').attributes('placeholder')).toBe('要改哪一条，直接写「第 2 条改成…」')
    await w.get('[data-testid="decision-option"]').trigger('click')
    expect(answer).toHaveBeenLastCalledWith('dec_brief', 'brief.accept')
  })

  it('一条带选项时推荐项带标签；没有 brief 的旧卡仍是「看背景」', () => {
    const one = mount(DecisionCard, { props: { decision: ask({ options: ['先发测试环境', '直接发生产'], brief: { points: [points[0]] } }) } })
    expect(one.findAll('[data-testid="decision-option"]').map((b) => b.text().replace(/\s+/g, ''))).toEqual(['先发测试环境推荐', '直接发生产'])
    expect(one.findAll('[data-testid="decision-option-recommended"]')).toHaveLength(1)
    const old = mount(DecisionCard, { props: { decision: ask({ brief: undefined }) } })
    expect(old.find('[data-testid="decision-brief"]').exists()).toBe(false)
    expect(old.get('[data-testid="decision-context-toggle"]').text()).toContain('看背景')
  })
})

describe('应用发起的确认卡：卡头写应用的名称，不说成智能体', () => {
  const appCard = (title: string, asker: Partial<DecisionView['asker']> = {}) => card({
    id: 'ap_app', kind: 'ask', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'],
    asker: { kind: 'agent', name: '', ...asker } as DecisionView['asker'],
    approval: { kind: 'app_action', variant: 'container_stop', subject: '甲', actionId: '', running: 0, max: 0, app: { title, thirdParty: true } },
  })
  for (const [lang, named, unnamed, agent] of [['zh', '运维 问你', '应用 问你', '智能体'], ['en', '运维 asks', 'An app asks', 'An agent']] as const) {
    it(`${lang}：有名称写名称，没名称写「应用」`, () => {
      locale.value = lang
      for (const [title, want] of [[' 运维 ', named], ['', unnamed], ['  ', unnamed]] as const) {
        const head = mount(DecisionCard, { props: { decision: appCard(title) } }).get('.dc-asker').text()
        expect(head).toBe(want)
        expect(head).not.toContain(agent)
      }
    })
    it(`${lang}：不是应用发起、又没有名字的卡仍写智能体`, () => {
      locale.value = lang
      const w = mount(DecisionCard, { props: { decision: card({ id: 'q_1', kind: 'ask', asker: { kind: 'agent', name: '' } as DecisionView['asker'] }) } })
      expect(w.get('.dc-asker').text()).toContain(agent)
    })
  }
  it('发起人自己有名字时仍用它的名字', () => {
    expect(mount(DecisionCard, { props: { decision: appCard('运维', { name: '整理电脑' }) } }).get('.dc-asker').text()).toBe('整理电脑 问你')
  })
})
