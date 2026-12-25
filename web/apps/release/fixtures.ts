// 发布应用的示例数据：每个运行状态、每种停下原因各一次运行。
// 按状态、原因、授权状态建表，少写一项过不了类型检查。
// i18n-allow-block: 示例数据里的中文名称，不会出现在生产界面
import type {
  Flow, FlowAction, FlowBlocker, FlowDefinition, FlowEvent, FlowGrant, FlowGrantState, FlowPlan, FlowReason,
  FlowRun, FlowRunState, FlowStepState, FlowStepView, FlowVersion,
} from '../../src/wire/flows'

/** 有只能由本人做的动作 */
export type SampleRun = FlowRun & { needsUser?: boolean }
const L = (zh: string, en: string) => ({ zh, en })
const cny = (amountMinor: number) => ({ amountMinor, currency: 'CNY' })
const at = (min: number) => new Date(Date.now() + min * 60_000).toISOString()

const product = { id: 'example', name: '示例产品' }
const releaseSteps = [
  { stepId: 'exists', label: L('核对候选版本', 'Check the candidate'), kind: 'check' as const, risk: 'read' },
  { stepId: 'publish', label: L('触发发布工作流', 'Start the release workflow'), kind: 'tool' as const, risk: 'write' },
  { stepId: 'online', label: L('确认新版本已上线', 'Check the new version is live'), kind: 'check' as const, risk: 'read' },
  { stepId: 'notes', label: L('运行发布脚本', 'Run the release script'), kind: 'entry' as const, risk: 'write' },
]

export const definition: FlowDefinition = {
  schema: 1, product, kind: 'release',
  inputs: [{ id: 'version', label: L('版本', 'Version'), role: 'version', pattern: '^\\d+\\.\\d+\\.\\d+$' }],
  limits: { cost: cny(0), minutes: 60 },
  preflight: [{ id: 'exists', label: L('候选版本存在', 'Candidate exists'), check: { url: 'https://example.com/candidate.json', path: 'ok', equals: true } }],
  steps: [
    { id: 'publish', label: releaseSteps[1].label, kind: 'tool', tool: { plugin: 'code', name: 'run_workflow', args: { ref: { $join: ['v', { $input: 'version' }] } } }, timeoutSec: 60 },
    { id: 'online', label: releaseSteps[2].label, kind: 'check', check: { url: 'https://example.com/version', path: 'version', equals: { $input: 'version' }, everySec: 20 }, timeoutSec: 900 },
  ],
  undo: [],
  always: [],
}

export const releaseFlow: Flow = { flowId: 'flow_release', app: 'release', product, kind: 'release', name: '正式发布', version: 3, updatedAt: at(-600) }
export const environmentFlow: Flow = { flowId: 'flow_env', app: 'release', product, kind: 'environment', name: '验收环境', version: 1, updatedAt: at(-90) }
/** 还没有任何流程时的列表。 */
export const noFlows: Flow[] = []

export const currentVersion: FlowVersion = {
  flowId: releaseFlow.flowId, version: 3, digest: 'a'.repeat(64), note: '加了上线检查', author: { kind: 'agent', name: '发布助手' }, createdAt: at(-600), definition,
}

const releasePlan: FlowPlan = {
  planDigest: 'b'.repeat(64), flowId: releaseFlow.flowId, version: 3, inputs: { version: '0.54.0' },
  asks: [{ stepId: 'publish', label: releaseSteps[1].label, risk: 'write', serviceName: '代码仓', separate: false }],
  steps: releaseSteps,
  cap: { total: cny(0), compute: cny(0), disk: cny(0), traffic: cny(0), maxMinutes: 60, trafficBasis: L('', '') },
  keeps: [], blockers: [], releasedBefore: false, grantMatched: false,
  diff: { against: 2, steps: [{ stepId: 'online', label: releaseSteps[2].label, change: 'added', lines: ['+ 确认新版本已上线'] }], scripts: [] },
}

/** 打开验收环境的确认卡内容。 */
export const environmentPlan: FlowPlan = {
  ...releasePlan, flowId: environmentFlow.flowId, version: 1, inputs: { version: '0.54.1-rc1' }, diff: undefined,
  asks: [
    { stepId: 'boot', label: L('开一台云服务器', 'Create a server'), risk: 'cost', serviceName: '示例云', cap: cny(330), separate: false },
    { stepId: 'point', label: L('把验收域名指向它', 'Point the test domain at it'), risk: 'write', serviceName: '示例域名', target: 'test.example.com', separate: false },
    { stepId: 'release', label: L('关闭时删除这台服务器', 'Delete the server when done'), risk: 'delete', serviceName: '示例云', separate: false },
  ],
  steps: [
    { stepId: 'boot', label: L('开一台云服务器', 'Create a server'), kind: 'tool', risk: 'cost' },
    { stepId: 'point', label: L('把验收域名指向它', 'Point the test domain at it'), kind: 'tool', risk: 'write' },
    { stepId: 'ready', label: L('等候选版本部署好', 'Wait for the candidate to deploy'), kind: 'check', risk: 'read' },
    { stepId: 'hold', label: L('交出地址并保持打开', 'Keep it open'), kind: 'hold', risk: 'read' },
    { stepId: 'release', label: L('关闭时删除这台服务器', 'Delete the server when done'), kind: 'tool', risk: 'delete' },
  ],
  cap: { total: cny(330), compute: cny(84), disk: cny(10), traffic: cny(236), maxMinutes: 180, trafficBasis: L('按 3 Mbps 跑满计', 'Assumes 3 Mbps the whole time') },
  keeps: [L('网络与安全组留着下次用', 'The network and security group are kept for next time')],
}

/** 中间有一步要你点头。 */
const askingPlan: FlowPlan = { ...environmentPlan, steps: environmentPlan.steps.map((s) => (s.stepId === 'ready' ? { ...s, label: L('看过候选版本，可以继续', 'Looked at the candidate and ready to go on'), kind: 'confirm' as const } : s)) }

const stepViews = (plan: FlowPlan, current: number, state: FlowStepState): FlowStepView[] =>
  plan.steps.map((step, i) => ({
    stepId: step.stepId, label: step.label, kind: step.kind,
    state: i < current ? 'done' : i === current ? state : 'pending',
    attempt: i <= current ? 1 : 0,
    startedAt: i <= current ? at(-6 + i) : undefined,
    finishedAt: i < current ? at(-5 + i) : undefined,
  }))

function run(state: FlowRunState, patch: Partial<SampleRun> = {}, stepState: FlowStepState = 'running', current = 2): SampleRun {
  const plan = patch.plan ?? releasePlan
  const environment = plan.flowId === environmentFlow.flowId
  return {
    runId: `run_${state}`, flowId: plan.flowId, app: 'release', product, kind: environment ? 'environment' : 'release',
    versionLabel: plan.inputs.version, state, rev: 5, startedAt: at(-6), by: { kind: 'me', name: '' }, ready: false, plan,
    steps: stepViews(plan, current, stepState), spentEstimate: cny(0), deadline: at(54), eventsNext: 3, actions: [], needsUser: false,
    ...patch,
  }
}

const allDone = (plan: FlowPlan) => ({ steps: stepViews(plan, plan.steps.length, 'done'), finishedAt: at(-1) })

export const runsByState: Record<FlowRunState, SampleRun> = {
  awaiting_approval: run('awaiting_approval', { startedAt: undefined, steps: stepViews(releasePlan, 0, 'pending'), actions: ['stop'] }),
  running: run('running', { actions: ['pause', 'stop'] }),
  paused: run('paused', { code: 'by_user', actions: ['resume', 'stop'] }),
  finishing: run('finishing', { outcome: 'stopped' }),
  succeeded: run('succeeded', allDone(releasePlan)),
  failed: { ...stopped('step_failed', [], { state: 'failed', finishedAt: at(-1) }, 'failed', 2, ['这一步没有成功', 'This step didn’t succeed']), runId: 'run_failed' },
  undone: run('undone', { finishedAt: at(-1) }, 'failed'),
  stopped: run('stopped', { finishedAt: at(-1) }, 'skipped'),
  rejected: run('rejected', { startedAt: undefined, finishedAt: at(-1), steps: stepViews(releasePlan, 0, 'skipped') }),
  expired: run('expired', { startedAt: undefined, finishedAt: at(-1), steps: stepViews(releasePlan, 0, 'skipped') }),
  stale: run('stale', { startedAt: undefined, finishedAt: at(-1), steps: stepViews(releasePlan, 0, 'skipped') }),
  cleanup_failed: run('cleanup_failed', { plan: environmentPlan, outcome: 'failed', releaseAt: at(120), actions: [], needsUser: true }, 'failed', 4),
}

/** 停下的那一步带原因码与服务端给的说明。 */
function stopped(
  code: FlowReason, actions: FlowAction[], patch: Partial<SampleRun> = {}, stepState: FlowStepState = 'failed',
  current = 1, reason?: [string, string], next?: [string, string],
): SampleRun {
  const out = run(patch.state ?? 'paused', { code, actions, ...patch }, stepState, current)
  out.runId = `run_${code}`
  out.steps = out.steps.map((step, i) => (i === current ? { ...step, code, reason: reason && L(...reason), next: next && L(...next) } : step))
  return out
}

const env = { plan: environmentPlan, releaseAt: at(95), spentEstimate: cny(12) }

/** 原因都是服务端给的整句，带上服务名；能点的动作是服务端给应用的那几种，只能本人做的不在里面。 */
export const runsByReason: Record<FlowReason, SampleRun> = {
  step_failed: stopped('step_failed', ['retry', 'stop'], {}, 'failed', 1, ['这一步没有成功', 'This step didn’t succeed']),
  step_timed_out: stopped('step_timed_out', ['retry', 'stop'], {}, 'failed', 2, ['等了太久没有结果', 'This took too long']),
  check_mismatch: stopped('check_mismatch', ['retry', 'stop'], {}, 'failed', 2, ['检查结果与预期不符', 'The check didn’t match what was expected']),
  result_unknown: stopped('result_unknown', ['stop'], { needsUser: true }, 'unknown', 1, ['不确定这一步有没有生效', 'We can’t tell if this step took effect']),
  over_budget: stopped('over_budget', ['resume', 'stop'], env, 'pending', 0, ['价格超过了你同意的上限', 'The price is above the limit you agreed to']),
  price_unknown: stopped('price_unknown', ['resume', 'stop'], env, 'pending', 0, ['查不到价格', 'Price not available']),
  plugin_changed: stopped('plugin_changed', ['resume', 'stop'], {}, 'pending', 1, ['代码仓 更新过，需要重新确认', 'Code host was updated. Please confirm again']),
  dependency_blocked: stopped('dependency_blocked', ['resume', 'stop'], {}, 'pending', 1, ['代码仓 现在不能用', 'Code host isn’t available right now']),
  target_not_owned: stopped('target_not_owned', ['stop'], env, 'failed', 4, ['要删除的不是这次新建的，没有删除', 'This wasn’t created in this run, so it wasn’t deleted']),
  policy_denied: stopped('policy_denied', ['resume', 'stop'], {}, 'pending', 1, ['你关闭了这项权限', 'You turned this permission off'], ['改权限', 'Change permission']),
  machine_offline: stopped('machine_offline', ['resume', 'stop'], {}, 'running', 3, ['工作站 不在线', 'Workstation is offline']),
  script_mismatch: stopped('script_mismatch', ['resume', 'stop'], {}, 'pending', 3, ['脚本与你确认的不一致', 'The script differs from the one you confirmed']),
  resource_lost: stopped('resource_lost', [], { ...env, state: 'finishing' }, 'failed', 3, ['服务器被示例云收回了', 'Example Cloud took the server back'], ['重新打开', 'Open again']),
  needs_person: stopped('needs_person', ['retry', 'stop'], {}, 'failed', 3, ['需要你处理', 'Needs you']),
  by_user: stopped('by_user', ['resume', 'stop'], {}, 'pending'),
  by_agent: stopped('by_agent', ['resume', 'stop'], {}, 'pending'),
  vendor_unreachable: stopped('vendor_unreachable', [], { ...env, needsUser: true, state: 'finishing', releaseAt: at(-15) }, 'running', 4, ['连不上示例云，没法确认服务器是否已关闭', 'Can’t reach Example Cloud to check that the server is off']),
  release_overdue: stopped('release_overdue', [], { ...env, state: 'finishing', releaseAt: at(-15) }, 'running', 4, ['服务器过了 17:20 还没关闭，请到示例云控制台关闭', 'The server is still on after 17:20. Turn it off in the Example Cloud console']),
}

/** 不靠原因码区分的几种样子。 */
export const environmentRuns = {
  /** 已打开，停在「保持打开」这一步。 */
  open: run('running', { ...env, address: 'https://test.example.com', actions: ['pause', 'end_hold', 'stop'] }, 'running', 3),
  /** 停在请你确认的那一步。 */
  asking: stopped('needs_person', ['stop'], { ...env, plan: askingPlan }, 'running', 2),
  /** 有人请求退回，等你答复。 */
  undoAsked: run('running', { decisionId: 'fr_example', actions: ['pause', 'stop'] }),
  /** 已关闭。 */
  closed: run('succeeded', { ...env, ...allDone(environmentPlan) }),
  /** 正在停止，等在途的一步返回。 */
  stopping: run('finishing', { ...env, outcome: 'stopped' }, 'running', 1),
  /** 开机结果不明：可能还有一台开着。 */
  maybeOn: run('finishing', { ...env, code: 'result_unknown', outcome: 'stopped' }, 'unknown', 0),
  /** 过了释放时刻，正在确认已关。 */
  checkingOff: run('finishing', { ...env, code: 'result_unknown', releaseAt: at(-3) }, 'unknown', 0),
}

const blocker = (code: string, zh: string, en: string, next?: FlowBlocker['next']): FlowBlocker => ({ code, reason: L(zh, en), next })

/** 预检没过：不出确认卡。 */
export const blockedPlan: FlowPlan = {
  ...environmentPlan,
  blockers: [
    blocker('sold_out', '这个地区暂时没有可用的服务器', 'No servers available in this region right now'),
    blocker('site_unsupported', '这里不能直接打开验收环境', 'Test environments can’t be opened here', { kind: 'enter_address' }),
    blocker('clock_skew', '云鸢服务器的时间不准，请联系管理员校准', 'The Kite server’s clock is off. Ask your administrator to correct it'),
    blocker('flow_run_active', '0.54.0 正在进行', '0.54.0 is in progress', { kind: 'open_run', params: { runId: 'run_running' } }),
  ],
}
/** 同一版本发过，再发要多问一句。 */
export const releasedBeforePlan: FlowPlan = { ...releasePlan, releasedBefore: true }

const grant = (state: FlowGrantState, usedRuns: number, expiresDays: number): FlowGrant => ({
  grantId: `grant_${state}`, flowId: releaseFlow.flowId, flowVersion: 3, baseRunId: 'run_succeeded', versions: '0.54.*',
  maxRuns: 10, usedRuns, cap: cny(0), expiresAt: at(expiresDays * 1440), state,
})

export const grantsByState: Record<FlowGrantState, FlowGrant> = {
  active: grant('active', 2, 28),
  changed: grant('changed', 2, 28),
  used_up: grant('used_up', 10, 20),
  expired: grant('expired', 4, -1),
  revoked: grant('revoked', 1, 10),
}

export const events: FlowEvent[] = [
  { seq: 1, at: at(-6), stepId: 'exists', level: 'info', text: 'ok' },
  { seq: 2, at: at(-5), stepId: 'publish', level: 'info', text: 'workflow started' },
  { seq: 3, at: at(-4), stepId: 'online', level: 'info', text: 'version 0.53.0, waiting for 0.54.0' },
]
