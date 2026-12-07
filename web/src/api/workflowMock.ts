import { config } from './config'
import { buildMockModelOptions } from './modelOptionsMock'
import type {
  ActionTemplate,
  WorkflowEvent,
  WorkflowPlan,
  WorkflowReplyAction,
  WorkflowRun,
  WorkflowRunSummary,
  WorkflowTask,
} from './workflows'
import type { DecisionView } from '../wire/events'
import { workflowDecisionId, workflowReplyActions, workflowReplyNeedsNote } from '../util/workflowDecision'

// 受控工作流行动的 mock（只在 dev 的 mock 分支被调用，生产构建里 config.mock 是死常量 false）。
// 视觉门用 ?mock=1&wfmock=1 打开行动页即可看到下面几场典型行动：在跑 / 问你 / 等批计划 / 完成 / 失败。

const now = Date.now()
const at = (minutesAgo: number) => new Date(now - minutesAgo * 60_000).toISOString()

// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉
const builtinGuides = {
  planning: '你在为一场「受控工作流行动」写实施计划……（内置方法论全文由服务端下发）',
  implementing: '你是这场行动里的一名实施者。你只负责一个任务……',
  checkpoint: '你是这场行动的主持，现在是一个检查点……',
  qa: '你是这场行动的终检……',
}

const templates: ActionTemplate[] = [
  {
    id: 'builtin.superpowers.v1',
    name: '计划驱动开发（superpowers）',
    description: '主持先写出可逐条执行的详细计划，执行者每次只做一个任务，系统亲自跑验收命令，关键节点由主持检查纠偏，最后整体终检。',
    builtin: true,
    roles: {
      lead: { agent: 'codex', model: 'gpt-6-astra', effort: 'medium' },
      implementer: { agent: 'opencode', model: 'deepseek/deepseek-v4.1' },
      ui: { agent: 'claude', model: 'sonnet' },
      qa: { agent: '' },
      qaByLead: true,
    },
    policy: {
      planApproval: false, maxTaskAttempts: 2, prMode: 'per_task',
      taskTimeoutMinutes: 30, verifyCommandMinutes: 10, checkpointEvery: 0,
    },
    guides: builtinGuides,
    revision: 1,
  },
  {
    id: 'tpl_mock0001',
    name: '先过目再动手',
    description: '计划出来先给我看，批准了再执行。',
    builtin: false,
    basedOn: 'builtin.superpowers.v1',
    roles: {
      lead: { agent: 'claude', model: 'opus', effort: 'high' },
      implementer: { agent: 'opencode', model: 'deepseek/deepseek-v4.1' },
      ui: { agent: '' },
      qa: { agent: 'codex', model: 'gpt-6-astra', effort: 'high' },
      qaByLead: false,
    },
    policy: {
      planApproval: true, maxTaskAttempts: 3, prMode: 'per_task',
      taskTimeoutMinutes: 30, verifyCommandMinutes: 10, checkpointEvery: 2,
    },
    guides: { ...builtinGuides },
    revision: 2,
  },
]

function task(seq: number, title: string, extra: Partial<WorkflowTask> = {}): WorkflowTask {
  return {
    seq, title, kind: 'code', files: ['apps/report-cli/cmd/root.go'],
    body: `### 步骤\n\n- [ ] 写失败的测试\n- [ ] 实现\n- [ ] 跑测试\n\n\`\`\`go\nfunc TestRoot(t *testing.T) {}\n\`\`\``,
    verify: ['go test ./apps/report-cli/...'], planRevision: 1, status: 'pending', attempts: 0, ...extra,
  }
}

const verifyFail = {
  passed: false,
  at: at(3),
  results: [{
    command: 'go test ./apps/report-cli/...', exitCode: 1, durationMs: 8123,
    outputTail: '--- FAIL: TestLoginStoresToken (0.01s)\n    login_test.go:42: token file not written\nFAIL',
  }],
}

function baseRun(id: string, title: string, extra: Partial<WorkflowRun>): WorkflowRun {
  return {
    id, title, goal: '给命令行工具加 report 子命令，支持登录、开一轮、上传证据。',
    status: 'executing', template: templates[0], machineId: 'PC-A', repo: '~/work/report-cli',
    worktree: `~/work/report-cli/.kite/worktrees/${id}`, actionDir: `~/work/report-cli/.kite/cache/action/${id}`,
    baseBranch: 'main', baseCommit: '4f2a9c1e7b', integrationBranch: `kite/${id}`, hasOrigin: true,
    planRevision: 1, tasks: [], createdAt: at(50), updatedAt: at(1), version: 7, ...extra,
  }
}

const planFor = (tasks: WorkflowTask[]): WorkflowPlan => ({
  revision: 1, origin: 'initial', title: '给命令行加 report 子命令',
  goal: '在 CLI 里提供 report 子命令', architecture: '新增 cmd/report 包，复用现有登录与上传客户端。',
  globalConstraints: ['Go 1.25，不引入新依赖', '所有用户可见输出中英双语', '不在日志里打印 token'],
  reviewFocus: ['token 过期时的提示', '上传中断后的续传', '空证据目录', '非交互终端', '代理环境'],
  tasks, createdAt: at(45),
})

const runningTasks = [
  task(1, '定义 report 子命令骨架', {
    status: 'done', attempts: 1, commit: '9b1c2d3e4f', agent: 'opencode', model: 'deepseek/deepseek-v4.1',
    prUrl: 'https://github.com/example-org/report-cli/pull/131',
    report: { status: 'DONE', summary: '加了 report 根命令与 --help 文案，测试通过。', body: '## 改动\n- cmd/report/root.go\n- cmd/report/root_test.go' },
    lastVerify: { passed: true, at: at(30), results: [{ command: 'go test ./apps/report-cli/...', exitCode: 0, durationMs: 6400, outputTail: 'ok' }] },
    startedAt: at(40), finishedAt: at(30),
  }),
  task(2, '登录并保存凭据', {
    status: 'running', attempts: 2, agent: 'opencode', model: 'deepseek/deepseek-v4.1', startedAt: at(20),
    feedback: '上一次系统跑验收命令没有全部通过', lastVerify: verifyFail, checkpointAfter: true,
    report: { status: 'DONE', summary: '实现了登录命令。' },
  }),
  task(3, '开一轮质检', { checkpointAfter: false }),
  task(4, '上传证据的进度界面', { kind: 'ui' }),
]

const runs: WorkflowRun[] = [
  baseRun('wf_mockrunning01', '给命令行加 report 子命令', {
    status: 'executing', tasks: runningTasks, plan: planFor(runningTasks),
  }),
  baseRun('wf_mockwaiting01', '给审计页加导出', {
    status: 'waiting_user', resumeStatus: 'checkpoint', updatedAt: at(8),
    tasks: [task(1, '导出接口', { status: 'done', attempts: 1, commit: 'aa11bb22cc' }), task(2, '导出按钮')],
    pending: { kind: 'ask_user', question: '导出格式用 CSV 还是 Excel？两种都做会多一个依赖。', taskSeq: 1, since: at(8) },
  }),
  baseRun('wf_mockapprove01', '重写安装脚本', {
    status: 'awaiting_approval', updatedAt: at(12), template: templates[1],
    tasks: [task(1, '拆出平台探测'), task(2, 'Windows 分支'), task(3, 'macOS 分支')],
    pending: { kind: 'approve_plan', since: at(12) },
  }),
  baseRun('wf_mockdone01', 'README 安装命令改对', {
    status: 'completed', updatedAt: at(200), finishedAt: at(200), finalPrUrl: 'https://github.com/lumenlanai/kite/pull/1120',
    tasks: [task(1, '改 README', {
      status: 'done', attempts: 1, commit: 'c0ffee1234', prUrl: 'https://github.com/lumenlanai/kite/pull/1119',
      report: { status: 'DONE', summary: '改了两处安装命令。' },
    })],
    qa: { verdict: 'pass', summary: '安装命令已与发布脚本一致。', findings: [], at: at(201) },
  }),
  baseRun('wf_mockfailed01', '迁移到新的对象存储', {
    status: 'failed', updatedAt: at(400), finishedAt: at(400), errorCode: 'aborted_by_lead',
    finalNote: '目标里的对象存储桶在这台机器上没有访问权限，继续下去只会反复失败。',
    tasks: [task(1, '探测存储', { status: 'failed', attempts: 2, lastVerify: verifyFail })],
  }),
]

// W5：生产上撑破布局的那种任务书——行内代码里是一整条函数签名，代码块里是一条很长的命令。
const longBody = [
  '## 已核实接口',
  '',
  '- `internal/kiteapp/client.go`：现有方法包括 `Exchange(ctx context.Context, code, verifier string, desc ConnectionDesc) (connectionID, secret string, err error)`、`RotateCredential(ctx context.Context, secret string, update CredentialUpdate) error`。',
  '',
  '```sh',
  "rg -n 'func CompileCLIActionSpec|func .*Validate|func TranslateCLIResult|type QualityFinding|ItemBlocked' apps/review-server/internal/reldomain/cli_spec.go apps/review-server/internal/reldomain/cli_result.go apps/review-server/internal/qcdomain/finding.go",
  '```',
].join('\n')

const longVerify = {
  passed: false,
  at: at(6),
  results: [{
    command: "rg -n '^func \\\\(c \\\\*Client\\\\) (Exchange|RotateCredential|Disconnect)\\\\(' apps/review-server/internal/kiteapp/client.go",
    exitCode: 127, durationMs: 4,
    outputTail: "sh: 1: rg: not found while running rg -n '^func (c *Client) (Exchange|RotateCredential|Disconnect)(' apps/review-server/internal/kiteapp/client.go in the worktree root",
  }],
}

runs.push(
  baseRun('wf_mocklongbody1', '验收检查经云鸢委托跑完', {
    status: 'executing', updatedAt: at(2),
    tasks: [
      task(1, '核对委托前置能力', { status: 'failed', attempts: 1, body: longBody, lastVerify: longVerify }),
      task(2, '实现云鸢委托客户端', { status: 'running', attempts: 1, body: longBody, agent: 'codex', model: 'gpt-6-luna' }),
    ],
  }),
  baseRun('wf_mockblocked01', '验收检查经云鸢委托跑完', {
    status: 'waiting_user', resumeStatus: 'planning', updatedAt: at(3),
    pending: {
      kind: 'plan_blocked', since: at(3),
      question: '目标说要复用验收应用里已有的云鸢委托客户端，但查下来它并不存在：现有客户端只管授权连接，代码里写明不许派活。要把补齐委托客户端纳入这次吗？',
    },
  }),
  baseRun('wf_mockstalled01', '清理两仓已合并分支', {
    status: 'waiting_user', resumeStatus: 'executing', updatedAt: at(4),
    tasks: [task(1, '列出已合并分支', { status: 'done', attempts: 1, commit: 'ab12cd34ef' })],
    pending: { kind: 'stalled', since: at(4) },
  }),
)

const events: WorkflowEvent[] = [
  { seq: 1, at: at(50), kind: 'created' },
  { seq: 2, at: at(49), kind: 'prepared', data: { branch: 'kite/wf_mockrunning01', base: 'main' } },
  { seq: 3, at: at(45), kind: 'plan_ready', data: { revision: '1', tasks: '4' } },
  { seq: 4, at: at(40), kind: 'task_started', data: { task: '1', attempt: '1', agent: 'opencode' } },
  { seq: 5, at: at(30), kind: 'task_done', data: { task: '1', pr: 'https://github.com/example-org/report-cli/pull/131' } },
  { seq: 6, at: at(29), kind: 'checkpoint', data: { afterTask: '1', reason: 'first_task', decision: 'continue' } },
  { seq: 7, at: at(20), kind: 'task_started', data: { task: '2', attempt: '1', agent: 'opencode' } },
  { seq: 8, at: at(12), kind: 'task_verified', data: { task: '2', passed: 'false' } },
  { seq: 9, at: at(11), kind: 'task_retry', data: { task: '2', attempt: '1' } },
  { seq: 10, at: at(10), kind: 'task_started', data: { task: '2', attempt: '2', agent: 'opencode' } },
]
// i18n-allow-block-end

// ?mockWorkflows=many（仅 dev）：在示例之外再造 63 场已结束的行动，历史分组滚到底按页取（每页 20）；
// ?mockWorkflows=many-fail 让第一次取下一页失败、点「重试」后成功。
const MANY_MODE = import.meta.env.DEV && typeof location !== 'undefined' ? new URLSearchParams(location.search).get('mockWorkflows') ?? '' : ''
const MOCK_ENDED_PAGE = 20
// i18n-allow-block: mock 样本，只在 dev 的 mock 分支存在，生产构建会摇掉
if (MANY_MODE === 'many' || MANY_MODE === 'many-fail') {
  const endings: Array<[WorkflowRun['status'], string]> = [['completed', '改好了'], ['failed', '没做成'], ['cancelled', '已停止']]
  for (let i = 0; i < 63; i++) {
    const [status, label] = endings[i % 3]
    runs.push(baseRun(`wf_mockhist${String(i).padStart(3, '0')}`, `历史会话 ${i + 1} · ${label}`, {
      status, updatedAt: at(600 + i * 7), finishedAt: at(600 + i * 7),
      tasks: [task(1, '一件事', { status: status === 'completed' ? 'done' : 'failed', attempts: 1 })],
    }))
  }
}
// i18n-allow-block-end
let failNextEndedPage = MANY_MODE === 'many-fail'

function summary(run: WorkflowRun): WorkflowRunSummary {
  return {
    id: run.id, title: run.title, status: run.status, machineId: run.machineId,
    templateName: run.template.name,
    tasksDone: run.tasks.filter((item) => item.status === 'done').length,
    tasksTotal: run.tasks.filter((item) => item.status !== 'superseded').length,
    pendingKind: run.pending?.kind, createdAt: run.createdAt, updatedAt: run.updatedAt, finishedAt: run.finishedAt,
  }
}

// 停下来等你的那一步投成「等你决定」里的一张卡（与 relay 的 workflowDecisionOf 同形）。
function decisionOf(run: WorkflowRun): DecisionView {
  const pending = run.pending!
  const actions = workflowReplyActions(pending.kind)
  const task = pending.taskSeq ? run.tasks.find((item) => item.seq === pending.taskSeq) : undefined
  const steps = pending.kind === 'approve_plan' ? (run.plan?.tasks ?? run.tasks).map((item) => item.title) : undefined
  return {
    id: workflowDecisionId(run.id, pending), kind: 'workflow', status: 'pending',
    question: pending.question ?? '', asker: { kind: 'agent', name: run.title }, createdAt: pending.since,
    workflow: {
      runId: run.id, runTitle: run.title, pendingKind: pending.kind, pendingCode: pending.code, taskSeq: pending.taskSeq,
      taskTitle: task?.title, actions, noteRequired: actions.filter((action) => workflowReplyNeedsNote(pending.kind, action)),
      planTitle: pending.kind === 'approve_plan' ? run.plan?.title : undefined, planSteps: steps,
    },
  }
}

function waiting(run: WorkflowRun): boolean {
  return (run.status === 'waiting_user' || run.status === 'awaiting_approval') && !!run.pending
}

function find(id: string): WorkflowRun {
  const run = runs.find((item) => item.id === id)
  if (!run) throw new Error('workflow_not_found')
  return run
}

export const mockWorkflowApi = {
  async creationOptions() {
    // 与真服务端同形：能力标识 + 各机器各智能体可选深度（按机群快照里自报的清单，陪同只收
    // 交互启动核实过写法的两家）。?mockEffort=old 扮演还不支持本合同的老服务端（没有这两项）。
    const old = typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockEffort') === 'old'
    if (old) return {}
    const { useFleetStore } = await import('../stores/fleet')
    const effortOptions = useFleetStore().activeMachines.flatMap((m) =>
      (m.supportedAgents ?? [])
        .filter((a) => a.installed)
        .map((a) => ({
          machineId: m.id, agent: a.name, online: m.online,
          companion: ['claude', 'codex'].includes(a.name) ? [...(a.efforts ?? [])] : [],
        })),
    )
    // ?mockModel=none：扮演还不认模型合同的服务端（没有 task.model 能力、没有 modelOptions）。
    const noModel = config.mockModelMode === 'none'
    return {
      capabilities: ['task.effort', 'workflow.replyPendingGuard', 'task.handoffExpectedMain', ...(noModel ? [] : ['task.model'])],
      effortOptions,
      ...(noModel ? {} : { modelOptions: buildMockModelOptions(useFleetStore().activeMachines) }),
    }
  },
  async listRuns(state: 'open' | 'ended', after = '') {
    // 示例行动只在 ?wfmock=1（或 ?mockWorkflows=many）时出现。
    const shown = runs.filter(() => config.workflowMock || MANY_MODE !== '')
    const terminal = (run: WorkflowRun) => run.status === 'completed' || run.status === 'failed' || run.status === 'cancelled'
    const byNewest = (a: WorkflowRun, b: WorkflowRun) => (a.updatedAt < b.updatedAt ? 1 : a.updatedAt > b.updatedAt ? -1 : b.id.localeCompare(a.id))
    if (state === 'open') return { items: shown.filter((run) => !terminal(run)).sort(byNewest).map(summary), next: '' }
    const ended = shown.filter(terminal).sort(byNewest)
    // 翻页要有一点耗时，视觉门才看得到「加载中」（只在 many 场景）。
    if (after && MANY_MODE !== '') await new Promise((r) => setTimeout(r, 450))
    if (after && failNextEndedPage) {
      failNextEndedPage = false
      throw new Error('mock_ended_page_failed')
    }
    const start = after ? ended.findIndex((run) => run.id === after) + 1 : 0
    const page = ended.slice(start, start + MOCK_ENDED_PAGE)
    const more = start + MOCK_ENDED_PAGE < ended.length
    return { items: page.map(summary), next: more ? page[page.length - 1].id : '' }
  },
  async get(id: string) {
    return { run: structuredClone(find(id)), events: id === 'wf_mockrunning01' ? structuredClone(events) : [] }
  },
  async plans(id: string) {
    const run = find(id)
    return run.plan ? [structuredClone(run.plan)] : []
  },
  async cancel(id: string) {
    const run = find(id)
    run.status = 'cancelled'
    run.errorCode = 'aborted_by_user'
    run.pending = undefined
    return structuredClone(run)
  },
  async decisions(): Promise<DecisionView[]> {
    return runs.filter((run) => (config.workflowMock || run.id.startsWith('wf_mocknew')) && waiting(run)).map(decisionOf)
  },
  async answerDecision(id: string, action: string, note: string): Promise<DecisionView> {
    const { DecisionApiError } = await import('./decisions')
    const run = runs.find((item) => waiting(item) && workflowDecisionId(item.id, item.pending!) === id)
    if (!run) throw new DecisionApiError('decision_not_pending', 409)
    const kind = run.pending!.kind
    if (!workflowReplyActions(kind).includes(action)) throw new DecisionApiError('invalid_reply', 400)
    if (workflowReplyNeedsNote(kind, action) && !note.trim()) throw new DecisionApiError('note_required', 400)
    await mockWorkflowApi.reply(run.id, action as WorkflowReplyAction, note)
    return {
      id, kind: 'workflow', status: 'answered', question: '', asker: { kind: 'agent', name: run.title }, createdAt: new Date().toISOString(),
      answer: action, answeredAt: new Date().toISOString(), answeredBy: 'user', workflow: { runId: run.id, runTitle: run.title, pendingKind: kind },
    }
  },
  async reply(id: string, action: WorkflowReplyAction, _note: string) {
    const run = find(id)
    if (action === 'abort') {
      run.status = 'cancelled'
      run.errorCode = 'aborted_by_user'
    } else {
      run.status = 'executing'
    }
    run.pending = undefined
    return structuredClone(run)
  },
}
