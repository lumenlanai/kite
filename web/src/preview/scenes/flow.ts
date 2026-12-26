// 发布与验收环境：三种确认卡（与「等你决定」弹框同尺寸的框）、「允许智能体自己开始」弹框、停下后由本人处理的弹框的各种状态。
// 接口在这里换成示例数据；answer 指定点下去之后服务端怎么回，用来看提示出现前后布局不变。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { createMemoryHistory, createRouter } from 'vue-router'
import { defineComponent, getCurrentInstance, h, ref, type PropType } from 'vue'
import ToastHost from '../../components/ToastHost.vue'
import DecisionCard from '../../components/agentloop/DecisionCard.vue'
import FlowGrantDialog from '../../components/flows/FlowGrantDialog.vue'
import FlowSettleDialog from '../../components/flows/FlowSettleDialog.vue'
import { announceFlowRun } from '../../apps/flowRuns'
import { FlowApiError, flowsApi } from '../../api/flows'
import { syncHtmlLang } from '../../i18n'
import type { Scene } from '../main'
import type { DecisionView, LocalText } from '../../wire/events'
import type { FlowCard, FlowCardStep, FlowErrorResponse, FlowGrant, FlowGrantState, FlowRun, FlowRunCard } from '../../wire/flows'

const L = (zh: string, en: string): LocalText => ({ zh, en })
const cny = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
const at = (min: number) => new Date(Date.now() + min * 60_000).toISOString()
const en = () => new URLSearchParams(location.search).get('lang') === 'en'
const say = (x: LocalText) => (en() ? x.en : x.zh)
const product = { id: 'example', name: 'Example' }
const step = (stepId: string, label: LocalText, risk: string, more: Partial<FlowCardStep> = {}): FlowCardStep => ({ stepId, group: 'steps', label, kind: 'tool', risk, serviceName: 'Sample Cloud', separate: false, ...more })
const release: FlowRunCard = {
  action: 'run', runId: 'rn_release', planDigest: 'd1', product, kind: 'release', versionLabel: '0.54.0',
  cap: { total: cny(0), compute: cny(0), disk: cny(0), traffic: cny(0), maxMinutes: 0, trafficBasis: L('', '') },
  steps: [
    step('publish', L('触发发布工作流', 'Start the release workflow'), 'write'),
    step('notes', L('运行发布脚本', 'Run the release script'), 'write', { kind: 'entry' }),
    step('back', L('切回上一版', 'Switch back to the previous version'), 'write', { group: 'undo' }),
  ],
  machines: ['Workstation'], changes: 2, releasedBefore: false, expiresAt: at(1400),
}
const environment: FlowRunCard = {
  ...release, runId: 'rn_env', kind: 'environment', versionLabel: '0.54.1-rc1',
  cap: { total: cny(398), compute: cny(84), disk: cny(11), traffic: cny(236), maxMinutes: 180, trafficBasis: L('按 3 Mbps 跑满计', 'Assumes 3 Mbps the whole time') },
  steps: [
    step('boot', L('开一台云服务器', 'Create a server'), 'cost'),
    step('point', L('把验收域名指向它', 'Point the test domain at it'), 'write', { target: 'test.example.com' }),
    step('release', L('删除这台服务器', 'Delete the server'), 'delete', { group: 'always', deletes: { kinds: ['server', 'disk'], max: 2 }, separate: true }),
  ],
  deletes: { kinds: ['disk', 'server'], max: 2 }, machines: [], changes: undefined,
}
const run = (more: Partial<FlowRun> = {}): FlowRun => ({
  runId: 'rn_release', flowId: 'fl_1', app: 'release', product, kind: 'release', versionLabel: '0.54.0', state: 'running', rev: 2, by: { kind: 'me', name: '' }, ready: false, steps: [], spentEstimate: cny(0), eventsNext: 0, actions: [], needsUser: false,
  plan: {
    planDigest: 'd1', flowId: 'fl_1', version: 3, inputs: { version: '0.54.0' }, steps: [], cap: environment.cap, keeps: [], blockers: [], releasedBefore: false, grantMatched: false,
    asks: release.steps.map(({ stepId, label, risk, serviceName, target, separate }) => ({ stepId, label, risk, serviceName, target, separate })),
    diff: { against: 2, steps: [{ stepId: 'online', label: L('确认新版本已上线', 'Check the new version is live'), change: 'added', lines: ['+ GET https://example.com/version'] }], scripts: [{ path: 'scripts/publish.sh', patch: '@@ -1,2 +1,3 @@\n set -eu\n+./check-version.sh "$1"' }] },
  },
  ...more,
})
const card = (context: FlowCard, question: LocalText): DecisionView => ({ id: `fr_${context.action}`, kind: 'flow_run', status: 'pending', question: say(question), context: JSON.stringify(context), options: ['confirm', 'reject'], createdAt: at(-2), expiresAt: at(1400) }) as unknown as DecisionView
const grant = (state: FlowGrantState, usedRuns: number, days = 28): FlowGrant => ({ grantId: `gr_${state}`, flowId: 'fl_1', flowVersion: 3, baseRunId: 'rn_release', versions: '0.54.*', maxRuns: 10, usedRuns, cap: cny(398), expiresAt: at(days * 1440), state })

const Frame = defineComponent({
  props: { decision: { type: Object as PropType<DecisionView>, default: undefined }, grant: Boolean, settle: { type: Object as PropType<FlowRun>, default: undefined } },
  setup(props) {
    syncHtmlLang()
    getCurrentInstance()!.appContext.app.use(createRouter({ history: createMemoryHistory(), routes: [{ path: '/:rest(.*)*', component: { render: () => null } }] }))
    // 与「等你决定」牌堆里的卡同宽同高
    const width = innerWidth <= 560 ? 'calc(100vw - 96px)' : 'min(440px,calc(100vw - 120px))'
    const open = ref(true)
    return () => h('div', [
      props.decision ? h('div', { 'data-testid': 'decision-frame', style: `width:${width};height:clamp(340px,calc(100dvh - 200px),430px)` }, [h(DecisionCard, { decision: props.decision })]) : null,
      props.grant ? h(FlowGrantDialog, { runId: 'rn_release' }) : null,
      props.settle && open.value ? h(FlowSettleDialog, { run: props.settle, onClose: () => { open.value = false } }) : null,
      h(ToastHost),
    ])
  },
})
const wait = () => new Promise((r) => setTimeout(r, 300))
const refuse = (body: Partial<FlowErrorResponse>) => async (): Promise<never> => { await wait(); throw new FlowApiError(body.code!, body) }
const decided = (context: FlowCard, question: LocalText, answer: () => Promise<FlowRun> = async () => { await wait(); return run() }) => ({
  props: { decision: card(context, question) },
  seed: () => { Object.assign(flowsApi, { run: async () => run(), decide: answer }) },
})
const flow = async () => ({ current: { definition: { undo: [{ id: 'back' }], always: [{ id: 'release' }] } } }) as never
const environmentRun = () => run({ kind: 'environment', state: 'succeeded', versionLabel: '0.54.1-rc1', plan: { ...run().plan!, asks: environment.steps.map(({ stepId, label, risk, serviceName, target }) => ({ stepId, label, risk, serviceName, target, separate: false })) } })
const granting = (grants: FlowGrant[], add: () => Promise<FlowGrant> = async () => { await wait(); return grant('active', 0) }) => ({
  props: { grant: true },
  seed: () => { Object.assign(flowsApi, { run: async () => (grants.length ? run({ state: 'succeeded' }) : environmentRun()), flow, grants: async () => ({ grants }), grant: add, revoke: async () => { await wait(); return { ...grants[0]!, state: 'revoked' } } }) },
})
// 停下后由本人处理。after 是点下去或有更新之后的运行；refused 指定被拒的码；live 是过几秒自己变。
const halted = (label: LocalText, reason: LocalText, actions: FlowRun['actions'], more: Partial<FlowRun> = {}): FlowRun => run({
  state: 'paused', code: 'result_unknown', actions, ...more,
  current: { stepId: 'publish', label, kind: 'tool', state: 'unknown', reason, index: 2, total: 4, actions, needsUser: false, ...more.current },
})
const switching = L('切换到新版本', 'Switch to the new version')
const unsure = L('不确定这一步有没有生效', 'We can’t tell if this step took effect')
const switchPlan = { ...run().plan!, asks: [{ stepId: 'publish', label: switching, risk: 'write', serviceName: 'Sample Cloud', separate: false, preview: { summary: L('修改域名指向', 'Point a domain'), lines: [L('www.example.com 指向 203.0.113.8', 'www.example.com to 203.0.113.8')], previewHash: '' } }] }
const judging = halted(switching, unsure, ['applied', 'not_applied', 'stop'], { plan: switchPlan })
const env: Partial<FlowRun> = { kind: 'environment', versionLabel: '0.54.1-rc1', plan: environmentRun().plan }
const closing = (stepId: string, label: LocalText, reason: LocalText): FlowRun['steps'][number] => ({ stepId, label, kind: 'tool', state: 'failed', reason, attempt: 2 })
const lost = L('这一步没有成功', 'This step didn’t succeed')
const removing = L('删除这台服务器', 'Delete the server')
const cleaning = halted(removing, lost, ['retry', 'handled'], {
  ...env, state: 'cleanup_failed', code: 'step_failed', steps: [closing('back', L('把验收域名改回去', 'Point the test domain back'), lost), closing('release', removing, L('Sample Cloud 现在不能用', 'Sample Cloud isn’t available right now'))],
  current: { stepId: 'release', label: removing, kind: 'tool', state: 'failed', reason: lost, index: 0, total: 0, actions: [], needsUser: false },
})
const unreachable = halted(L('保持打开', 'Keep it open'), L('连不上Sample Cloud，没法确认服务器是否已关闭', 'Can’t reach Sample Cloud to check that the server is off'), ['console_checked'], { ...env, state: 'finishing', code: 'vendor_unreachable' })
const checked = halted(L('开一台云服务器', 'Create a server'), L('不确定服务器有没有开成，正在核对', 'Checking whether the server was created'), ['stop'], { ...env, rev: 3 })
const settling = (shown: FlowRun, after: FlowRun = run({ rev: 3 }), refused = '', live = false) => ({
  props: { settle: shown },
  seed: () => {
    Object.assign(flowsApi, { run: async () => after, control: async () => { await wait(); if (refused) throw new FlowApiError(refused); return after } })
    if (live) setTimeout(() => announceFlowRun({ runId: after.runId, rev: after.rev, state: after.state }), 4000)
  },
})
const releaseAsk = L('要发布 Example 0.54.0 吗？', 'Release Example 0.54.0?')
const environmentAsk = L('要打开 Example 0.54.1-rc1 的验收环境吗？', 'Open the test environment for Example 0.54.1-rc1?')
const confirm: FlowCard = { action: 'confirm', runId: 'rn_release', planDigest: 'd2', product, kind: 'release', versionLabel: '0.54.0', stepId: 'sure', label: L('核对候选版本', 'Check the candidate'), expiresAt: at(30) }
const confirmAsk = L('Example 0.54.0：核对候选版本，继续吗？', 'Example 0.54.0: check the candidate. Continue?')
const scene: Scene = {
  component: Frame,
  cases: {
    release: decided(release, releaseAsk),
    again: decided({ ...release, releasedBefore: true, changes: 0 }, releaseAsk),
    environment: decided(environment, environmentAsk),
    // 步骤特别多，放不下才滚动
    many: decided({ ...environment, steps: Array.from({ length: 5 }, () => environment.steps).flat() }, environmentAsk),
    confirm: decided(confirm, confirmAsk),
    undo: decided({ action: 'request_undo', runId: 'rn_release', planDigest: 'd3' }, L('要把 Example 0.54.0 退回吗？', 'Roll back Example 0.54.0?')),
    // 点下去之后仍停着、没生效、内容变了
    'confirm-late': decided(confirm, confirmAsk, async () => { await wait(); return run({ state: 'paused', code: 'step_timed_out', actions: ['retry', 'stop'] }) }),
    'release-offline': decided(release, releaseAsk, refuse({ code: 'flow_unavailable' })),
    'release-stale': decided(release, releaseAsk, refuse({ code: 'flow_plan_stale', changed: ['plugin'] })),
    settle: settling(judging),
    'settle-cleanup': settling(cleaning, { ...cleaning, state: 'finishing', actions: [], rev: 3 }),
    'settle-console': settling(unreachable, { ...unreachable, state: 'stopped', current: undefined, actions: [], rev: 3 }),
    'settle-retry': settling(halted(switching, lost, ['retry', 'stop'], { code: 'step_failed', plan: switchPlan })),
    'settle-none': settling(checked),
    'settle-ended': settling(run({ state: 'succeeded' })),
    // 点下去：刚好变了、没发成功；不点：过 4 秒自己核对出结果
    'settle-conflict': settling(judging, { ...judging, rev: 3, current: { ...judging.current!, stepId: 'notes', label: L('更新发布说明', 'Update the release notes'), index: 3 } }, 'flow_rev_conflict'),
    'settle-failed': settling(judging, judging, 'flow_unavailable'),
    'settle-live': settling(judging, undefined, '', true),
    grant: granting([]),
    'grant-bad': granting([], refuse({ code: 'flow_invalid', problems: [{ stepId: '', field: 'versions', code: 'invalid' }] })),
    'grant-refused': granting([], refuse({ code: 'flow_grant_unavailable', reason: 'not_approver', serviceName: 'Sample Cloud' })),
    'grant-list': granting([grant('active', 2), { ...grant('changed', 2), versions: '0.53.*' }, { ...grant('used_up', 10), versions: '0.52.*' }, { ...grant('expired', 4, -1), versions: '0.51.*' }, { ...grant('revoked', 1), versions: '0.50.*' }]),
  },
}
export default scene
// i18n-allow-block-end
