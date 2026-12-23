import type { useFleetStore } from '../stores/fleet'
import { mockBots, mockRuns } from '../components/bots/botsMock'
import type { useSessionStore } from '../stores/session'
import { useConnStore } from '../stores/conn'
import { useOpPasswordStore } from '../stores/opPassword'
import { DecisionApiError } from './decisions'
import {
  TaskApiError,
  type HandoffRequest,
  type HandoffResult,
  type CompanionStartRequest,
  type CompanionStartResult,
  type TaskHandoffView,
  type TaskRecordView,
  type EndBlocker,
  type EndCriterionItem,
  type MainReach,
} from './tasks'
import { locale } from '../i18n'
import { setAgentLooks } from '../util/agentDisplay'
import { buildMockEffortOptions, buildMockModelOptions, mockDeepseekCatalog } from './modelOptionsMock'
import { applyCriteriaProposal, codenameListItems, mockDossierUsage, mockExpandDossier, seedCodenameSessions } from './actionDossierMock'
import { overviewDecisionSeeds } from './actionOverviewMock'
import { mockActionAskDecisions, mockAnswerActionAsk } from './actionCenter'
import { config } from './config'
import { mockPersonalFeed, pluginMockData } from '@lumenlanai/kite-web/hooks'
import { MOCK_CI, MOCK_PRESETS } from './machinePurposesMock'
import { mockRunOptionRejection } from './validationFlags'
import { mockAgentKeyCards, mockPlanCards, mockUnavailableSources } from './gatesMock'
import { installSceneBasic, installSceneLong } from './agentInstallMock'
import { mockKeySupport } from './agentKeyMock'
import type { DecisionView, ReviewFocus, SessionWatchlist } from '../wire/events'
import type { Session } from '../wire/view'

// 演示数据按界面语言取一套：中文取前者、英文取后者。
const L = (zh: string, en: string) => (locale.value === 'en' ? en : zh)

// ?sessionSync=…：给在跑的 claude / codex 终端会话带上「暂停更新」（paused / still / reloadFail 来自会话快照；legacy 是旧版电脑的实时旧码）。
// 行动相关的会话是稍后才补进来的，所以过一会儿再补一次。
function seedMockSessionSync(fleet: ReturnType<typeof useFleetStore>, session: ReturnType<typeof useSessionStore>) {
  const mode = config.mockSessionSync
  if (!mode) return
  const apply = () => {
    const ids = fleet.sessions.filter((s) => s.running && s.tui && (s.vendor === 'claude-code' || s.vendor === 'codex')).map((s) => s.id)
    if (mode === 'legacy') {
      for (const id of ids) session.applyEvent({ type: 'session.error', payload: { sessionId: id, code: 'conversation_detached', message: '' } } as never)
      return
    }
    fleet.sessions = fleet.sessions.map((s) => (ids.includes(s.id) ? { ...s, syncState: 'paused' as const } : s))
  }
  apply()
  setTimeout(apply, 800)
}

// ?mockLaunch=1：两条行动带「由 X 发起」——登录页改版（已登记的应用码）与整理 v2.3 发布说明（没登记的应用码）。
function seedMockLaunch(fleet: ReturnType<typeof useFleetStore>) {
  if (!config.mockLaunch) return
  const codes: Record<string, string> = { t_login: 'lanlan-desktop', t_release: 'unknown-app' }
  const apply = () => {
    fleet.sessions = fleet.sessions.map((s) => {
      const code = s.task?.id ? codes[s.task.id] : undefined
      return code ? { ...s, launchClient: code } : s
    })
  }
  apply()
  setTimeout(apply, 800)
}

// ?mockTools=detached|one|two（仅 dev，视觉门与调试页用）：行动「登录页改版」里多一位 Claude 成员 s_tools。
// detached：云鸢工具没接上（页头胶囊），4 秒后接上（胶囊消失）；one：一项设置没生效（权限）；two：两项（权限 + 深度）。
// 开机即取值：进 /actions 后地址栏的 query 会被清掉。
const MOCK_TOOLS = import.meta.env.PROD ? '' : (new URLSearchParams(location.search).get('mockTools') ?? '')

// ?mockWatch=watching|paused|handoff|timer|many（仅 dev，视觉门用）：同一位成员 s_tools 答完一轮后在等观察 / 定时器，many 有 7 项（浮层翻页）。
const MOCK_WATCH = import.meta.env.PROD ? '' : (new URLSearchParams(location.search).get('mockWatch') ?? '')

function mockWatchlist(): SessionWatchlist | undefined {
  if (!MOCK_WATCH) return undefined
  const now = Date.now()
  const watch = (i: number, paused = false) => ({ id: `w_mock${i}`, label: `构建 ${i}`, state: paused ? 'paused' : 'running', deadlineAt: now + (30 + i) * 60_000, startedAt: now - 60_000, step: { k: 2, n: 3, label: '测试' }, progress: '已跑 40%', ...(paused ? { paused: true } : {}) })
  const timer = (i: number) => ({ id: `tm_mock${i}`, note: `回来看看 ${i}`, nextAt: now + (20 + i) * 60_000, maxWakes: 3, fired: 1 })
  const base = { sessionId: 's_tools', rev: 1, watches: [] as ReturnType<typeof watch>[], timers: [] as ReturnType<typeof timer>[], pendingWakes: 0 }
  if (MOCK_WATCH === 'watching') return { ...base, watches: [watch(1)] }
  if (MOCK_WATCH === 'paused') return { ...base, watches: [watch(1, true)] }
  if (MOCK_WATCH === 'handoff') return { ...base, pendingWakes: 1 }
  if (MOCK_WATCH === 'timer') return { ...base, timers: [timer(1)] }
  return { ...base, watches: [watch(1), watch(2), watch(3), watch(4)], timers: [timer(1), timer(2), timer(3)] }
}

function toolsMemberSession(base: Partial<Session>): Session {
  const en = locale.value === 'en'
  return { ...base, id: 's_tools', machineId: 'PC-A', title: en ? 'claude · sign-in copy' : 'claude · 登录页文案', tui: true, running: true, startedVia: 'mcp',
    dispatchedBy: { sessionId: 's_lead', name: 'Claude Code' }, task: { id: 't_login', title: en ? 'Sign-in page redesign' : '登录页改版', role: 'member' },
    ...(MOCK_TOOLS === 'detached' ? { toolsAttached: false } : {}),
    ...(MOCK_WATCH ? { phase: 'ready', phaseAt: Date.now(), watchlist: mockWatchlist() } : {}),
    startedAt: agoIso(6), updatedAt: agoIso(1) } as Session
}

function seedMockTools(fleet: ReturnType<typeof useFleetStore>, session: ReturnType<typeof useSessionStore>) {
  if (MOCK_TOOLS === 'detached') {
    setTimeout(() => { fleet.sessions = fleet.sessions.map((s) => (s.id === 's_tools' ? { ...s, toolsAttached: true } : s)) }, 4000)
    return
  }
  const details = MOCK_TOOLS === 'one' ? [{ code: 'permission', reason: 'not_supported' }]
    : MOCK_TOOLS === 'two' ? [{ code: 'permission', reason: 'not_supported' }, { code: 'effort', reason: 'version_too_old' }] : []
  if (!details.length) return
  session.applyEvent({ type: 'session.unapplied', payload: { sessionId: 's_tools', unappliedOptions: details.map((d) => d.code), unappliedDetails: details } } as never)
}

const BUILTIN_KEY_ISSUES: string[] = ['none', 'none_missing', 'none_verified', 'vault_key_unavailable', 'vault_storage_unconfigured', 'vault_locked']

// 用原型同款数据 seed 各 store，让 web 在 relay 未连时也能渲染出与原型一致的画面。
// 仅 mock 模式（dev 默认 / ?mock=1）启用；prod 走真实 relay 推送。
export function seedMock(
  fleet: ReturnType<typeof useFleetStore>,
  session: ReturnType<typeof useSessionStore>,
) {
  // 新账号桩（?mockFleet=empty）：一台机器、一个会话都没有。
  if (config.mockFleet === 'empty') {
    fleet.applySnapshot({ online: 0, running: 0, pending: 0, machines: [], sessions: [] })
    return
  }
  // 版本自己的设备与会话（内网团队版：设备页只有工作空间——本人的 + 分享来的，不放个人电脑）。
  const own = pluginMockData().fleet?.()
  if (own) {
    fleet.applySnapshot({ online: own.machines.length, running: own.running, pending: 0, machines: own.machines, sessions: own.sessions })
    return
  }
  const day = '2026-06-16T'
  const nowMs = Date.now()
  const connA = new Date(nowMs - (2 * 3600 + 14 * 60) * 1000).toISOString() // 在线 2h14m
  const nowIso = new Date(nowMs).toISOString()
  const connB = new Date(nowMs - 26 * 3600 * 1000).toISOString() // 在线 1d2h
  const connD = new Date(nowMs - 47 * 60 * 1000).toISOString() // 在线 47m
  // 演示用：电脑上报的能力（完整档）。
const mockCaps = { dispatchable: true, resume: true, joinRunningTurn: true, status: 'full' as const, permissionModes: [] as string[] | null, unattendedWrite: true, imageGenerate: false, secretDelivery: false, acp: false }
const GB = 1024 ** 3
  const seenC = new Date(nowMs - 12 * 60 * 1000).toISOString() // 离线 12m
  // ?mockFleet=replaced（或带 ?mockIdentity=）：PC-A 重装过，留下几条同名的离线旧记录（其中一条已停用、一条名字很长），
  // 看设备页「可能是被替换的旧电脑」一组，以及移除 / 合并到新电脑。
  const withOld = config.mockFleet === 'replaced' || !!config.mockIdentity
  const oldAgo = (h: number) => new Date(nowMs - h * 3600_000).toISOString()
  const oldPc = (id: string, over: Record<string, unknown>) => ({
    id, hostname: 'studio-pc', os: 'windows', online: false, owned: true, mentionable: true, pending: 0,
    daemonVersion: '0.24.2', agents: [{ name: 'claude', vendor: 'claude-code', state: 'idle' as const, detail: 'last active' }], ...over,
  })
  // ?mockUpdate=frozen：自动更新已暂停时的几种在线电脑——没有对话 / 对话都空闲 / 一轮在跑，外加一台离线的；PC-B 是还不知道对话情况的那种。
  const frozen = config.updateMock === 'frozen'
  const fzPc = (id: string, over: Record<string, unknown>) => ({
    id, os: 'linux', online: true, owned: true, mentionable: true, pending: 0, connectedAt: connD,
    daemonVersion: '0.29.2', daemonStartedAt: connD, shellAllowed: true, workspace: '~/work', agents: [],
    updateHeld: true, upgradePendingTarget: 'v0.29.7', ...over,
  })
  fleet.applySnapshot({
    online: 3,
    running: 1,
    pending: 2,
    machines: [
      {
        id: 'PC-A',
        ...(withOld ? { hostname: 'studio-pc', displayName: '书房电脑' } : {}), // i18n-allow: dev-only sample name
        // 设备用途：PC-A 是开发机 + CI 机（一台多个）；PC-B 不指定；PC-C 是生产机（不派活）；PC-D 视 ?mockFleet=kindUnknown 读不到。
        purposes: [{ ...MOCK_PRESETS[0]! }, { ...MOCK_CI }],
        dispatchable: true,
        os: 'windows',
        online: true,
        owned: true,
        mentionable: true,
        // 这台电脑的终端可用（PC-B 本机关掉了终端、PC-C 未上报，状态齐全供自验）。
        // ?mockFleet=shellUnknown：PC-A 的云鸢版本较旧、看不出终端是否可用（视觉门看未上报的状态）。
        // ?mockFleet=shellLocalOff / shellUpdate：PC-A 的终端不可用，原因分别是本机关掉了、云鸢需要更新（机器设置「终端」段三态视觉门用）。
        ...(config.mockFleet === 'shellUnknown'
          ? {}
          : config.mockFleet === 'shellLocalOff'
            ? { shellEnabled: false, shellOffReason: 'local_off' as const }
            : config.mockFleet === 'shellUpdate'
              ? { shellEnabled: false, shellOffReason: 'update_required' as const }
              : { shellEnabled: true }),
        workspace: '/home/me/work/myrepo',
        pending: 0,
        connectedAt: connA,
        daemonVersion: '0.24.4',
        daemonStartedAt: connA,
        // 资源占用：Windows 多个盘符，D: 已超 85%（演示单盘告警；旧口径只看 C: 会漏掉它）。
        metrics: {
          cpuPercent: 23, memUsedPercent: 62, diskUsedPercent: 91, at: nowIso,
          disks: [
            { mount: 'C:', label: L('系统', 'System'), totalBytes: 476 * GB, usedBytes: 214 * GB, usedPercent: 45 },
            { mount: 'D:', label: L('素材库', 'Assets'), totalBytes: 1862 * GB, usedBytes: 1695 * GB, usedPercent: 91 },
            { mount: 'E:', totalBytes: 932 * GB, usedBytes: 140 * GB, usedPercent: 15 },
          ],
        },
        customAgentsRev: 2,
        defaultAgent: 'codex', // [B9] 演示该机默认 agent（机器设置持久化）：新建终端/委派预选 + 标「默认」
        // 可见 agents = 允许(A) ∩ 已装(I)：只列能真正驱动的。
        agents: [
          { name: 'claude', vendor: 'claude-code', installed: true, version: '2.1.205', state: 'run', detail: L('编译中', 'Compiling'), conversation: { vendor: 'claude-code', version: '2.1.205', supported: true, features: ['conv.page.v1'] }, caps: { ...mockCaps, permissionModes: ['default', 'manual', 'acceptEdits', 'plan', 'dontAsk', 'bypassPermissions'] } },
          { name: 'codex', vendor: 'codex', installed: true, version: '0.142.5', state: 'idle', detail: L('空闲', 'Idle'), conversation: { vendor: 'codex', version: '0.142.5', supported: false, reason: 'version_unverified' }, caps: { ...mockCaps, permissionModes: ['default', 'manual', 'readOnly', 'fullAccess'] } },
          // 通用档（演示）：只能直接对话；第二个是电脑上找不到命令的样子。
          { name: 'custom:caider001', vendor: 'custom', installed: true, state: 'idle' as const, detail: L('空闲', 'Idle'), tier: 'custom' as const, custom: { id: 'caider001', display: 'Aider', argv: ['aider', '--model', 'deepseek/deepseek-chat'] }, caps: { ...mockCaps, dispatchable: false, resume: false, joinRunningTurn: false, status: 'quiet' as const, permissionModes: null } },
          { name: 'custom:cfoo00002', vendor: 'custom', installed: false, state: 'idle' as const, detail: '', tier: 'custom' as const, custom: { id: 'cfoo00002', display: 'Goose', argv: ['foo-agent'] }, caps: { ...mockCaps, dispatchable: false, resume: false, joinRunningTurn: false, status: 'quiet' as const, permissionModes: null } },
          // ?mockModel=copilot（仅 dev，视觉门用）：多一家不开放选模型的智能体，模型栏不该出现。
          ...(config.mockModelMode === 'copilot'
            ? [{ name: 'copilot', vendor: 'copilot', installed: true, version: '1.0.69', state: 'idle' as const, detail: L('空闲', 'Idle') }]
            : []),
          // ?mockModel=deepseekTwo|deepseekOne（仅 dev，视觉门用）：这台电脑装了 DeepSeek，模型取值是带服务商的 JSON 数组（两家 / 一家服务商）。
          ...(config.mockModelMode.startsWith('deepseek')
            ? [{ name: 'deepseek', vendor: 'deepseek', installed: true, version: '0.9.0', state: 'idle' as const, detail: L('空闲', 'Idle') }]
            : []),
          ...(config.mockModelMode.startsWith('opencode')
            ? [{
                name: 'opencode', vendor: 'opencode', installed: true, version: config.mockModelMode.startsWith('opencodeV1') ? '1.19.4' : '2.2.6', state: 'idle' as const, detail: L('空闲', 'Idle'),
                caps: { ...mockCaps, perModelEfforts: true }, // 深度按模型取：网页据此判断，不再写死智能体名
                // 2.x 对话页可用；1.x 如实回答「这个版本用不了对话模式」（原因码 version_unsupported）。
                conversation: config.mockModelMode.startsWith('opencodeV1')
                  ? { vendor: 'opencode', version: '1.19.4', supported: false, reason: 'version_unsupported' }
                  : { vendor: 'opencode', version: '2.2.6', supported: true, features: ['conv.page.v1'] },
              }]
            : []),
        ],
        // 三集合下发：A=allowedAgents（claude+codex），S⋈I=supportedAgents（claude/codex 已装、
        // copilot 已装但未允许、opencode/qoder/trae/kimi 未装）——供「可驱动智能体」弹窗三态正交展示。
        allowedAgents: config.mockModelMode.startsWith('opencode') ? ['claude', 'codex', 'opencode'] : ['claude', 'codex'],
        supportedAgents: [
          // claude 报得出可选模型与思考深度（起 PTY 问它自己问来的），
          // codex 两项都报不出——束策略里前者给下拉、后者请用户按它认的写法填。
          {
            name: 'claude', vendor: 'claude-code', display: 'Claude Code', installed: true, version: '2.1.205',
            models: ['opus[1m]', 'fable', 'sonnet', 'haiku'],
            efforts: ['low', 'medium', 'high', 'xhigh', 'max'],
          },
          // 评审稿：codex 也按它自己的档位报上来（minimal / low / medium / high / xhigh）。
          // ?mockFleet=manyEfforts：Codex 报满 7 档（连同「默认」共 8 档），看思考深度选择器在档位最多时的样子。
          { name: 'codex', vendor: 'codex', display: 'Codex', installed: true, version: '0.142.5', models: ['gpt-6.1-sol', 'gpt-6.1-sol-mini'], efforts: config.mockFleet === 'manyEfforts' ? ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] : ['minimal', 'low', 'medium', 'high', 'xhigh'] },
          // ?mockModel=opencode|opencodeOld|opencodeV1（仅 dev，视觉门用）：这台电脑装了 OpenCode，看起会话弹框里深度的几种样子。
          config.mockModelMode.startsWith('opencode')
            ? {
                name: 'opencode', vendor: 'opencode', display: 'OpenCode', installed: true, version: config.mockModelMode.startsWith('opencodeV1') ? '1.19.4' : '2.2.6',
                // 与设备页「编码工具」同一份事实：自己装的、低于锁定版本（2.2.6）时那一行有换成云鸢维护版本的按钮。
                ...(config.mockModelMode.startsWith('opencodeV1') ? { installSource: 'self' as const, installVersion: '2.2.6', installState: 'ready' as const } : {}),
                models: config.mockModelMode === 'opencodeOneGroup'
                  ? ['opencode/deepseek-v4.1-flash-free', 'opencode/mimo-v2.6-flash-free', 'opencode/glm-5-flash-free']
                  : [
                      'opencode/deepseek-v4.1-flash-free', 'opencode/mimo-v2.6-flash-free', 'opencode/glm-5-flash-free',
                      'deepseek/deepseek-v4.1', 'deepseek/deepseek-v4.1-flash',
                      'zai-coding-plan/glm-5.3', 'zai-coding-plan/glm-5.3-flash', 'zai-coding-plan/glm-5.3-air',
                      'openrouter/anthropic/claude-sonnet-5-5', // 模型名本身带斜杠：只按第一个斜杠分出厂商
                    ],
              }
            : { name: 'opencode', vendor: 'opencode', display: 'OpenCode', installed: false },
          ...(config.mockModelMode.startsWith('deepseek')
            ? [{
                name: 'deepseek', vendor: 'deepseek', display: 'DeepSeek', installed: true, version: '0.9.0', models: mockDeepseekCatalog().map((m) => m.id),
                // 加 ?mockKey=none（_missing / _verified）|vault_key_unavailable|vault_storage_unconfigured：这一行带上密钥状态（云鸢自己保存密钥的那几种），
                // 厂商名用接入程序真实上报的 deepseek-harness，「编码工具」列表才配得上这一行、显示密钥行。
                ...(BUILTIN_KEY_ISSUES.includes(config.mockKey) ? { vendor: 'deepseek-harness', keySupport: mockKeySupport() } : {}),
              }]
            : []),
          { name: 'copilot', vendor: 'copilot', display: 'GitHub Copilot CLI', installed: true, version: '1.0.69', ttyOnly: true },
          { name: 'qoder', vendor: 'qoder', display: 'Qoder', installed: false, ttyOnly: true },
          { name: 'trae', vendor: 'trae', display: 'Trae', installed: false, ttyOnly: true },
          { name: 'kimi', vendor: 'kimi', display: 'Kimi Code', installed: false, ttyOnly: true },
          { name: 'codebuddy', vendor: 'codebuddy', display: 'CodeBuddy Code', installed: false, ttyOnly: true },
        ],
        // ?mockFleet=install：设备页「编码工具」区——这台电脑上七家各处在一种状态（视觉门 / 支给用户看用）。
        ...(config.mockFleet.startsWith('install') ? { supportedAgents: installSceneBasic(nowMs, config.mockFleet) } : {}),
      },
      {
        id: 'PC-B',
        os: 'linux',
        online: true,
        owned: true,
        mentionable: true,
        // 一直有会话在跑、更新在等：通知「有一台电脑在等更新」点进来直接弹它的「现在更新」确认。
        upgradePendingTarget: 'v0.25.1',
        // ?mockFleet=deliveryOld：这台电脑的接入程序太旧、收不到对话里的消息，看新建里的「需更新」与发送被拒的说明。
        ...(config.mockFleet === 'deliveryOld' ? { deliveryNeedsUpdate: true } : {}),
        connectedAt: connB,
        daemonVersion: '0.24.4',
        daemonStartedAt: connB,
        metrics: {
          cpuPercent: 88, memUsedPercent: 41, diskUsedPercent: 58, at: nowIso,
          disks: [{ mount: '/', totalBytes: 457 * GB, usedBytes: 265 * GB, usedPercent: 58 }],
        },
        shellAllowed: true,
        // 这台电脑在本机关掉了终端：从 PC-A 会话发起接入时默认目标即本机 → Shell 目标置灰 + 原因可见（自验用）。
        shellEnabled: false,
        shellOffReason: 'local_off' as const,
        // ?mockFleet=machineSettings：设备设置弹框里两种少见的状态（视觉门 / 支给用户看用）——
        // 这台电脑没有系统钥匙串；这台电脑上的云鸢太旧、还认不出其中一家智能体（有更新在等）。
        ...(config.mockFleet === 'machineSettings'
          ? {
              credFileFallback: true,
              allowedAgents: ['claude', 'trae'],
              supportedAgents: [
                { name: 'claude', vendor: 'claude-code', display: 'Claude Code', installed: true, version: '2.1.205', detection: 'probed' as const },
                { name: 'opencode', vendor: 'opencode', display: 'OpenCode', installed: false, detection: 'probed' as const },
                { name: 'trae', vendor: 'trae', display: 'Trae', installed: false, ttyOnly: true, detection: 'not_probed' as const },
              ],
            }
          : {}),
        workspace: '~/work/myrepo',
        workspaces: ['/home/me/work', '/srv/repos'],
        pending: 1,
        agents: [{ name: 'claude', vendor: 'claude-code', state: 'wait', detail: L('等审批', 'Awaiting approval'), conversation: { vendor: 'claude-code', version: '2.1.205', supported: true, features: ['conv.page.v1'] } }],
      },
      {
        id: 'PC-C',
        purposes: [{ ...MOCK_PRESETS[2]! }],
        dispatchable: false,
        online: false,
        owned: true,
        mentionable: true,
        workspace: '',
        pending: 0,
        lastSeen: seenC,
        daemonVersion: '0.24.3',
        daemonStartedAt: new Date(nowMs - 3 * 86400_000).toISOString(),
        // 离线机上次的指标不该再显示（此刻的占用谁也不知道）。
        metrics: { cpuPercent: 5, memUsedPercent: 30, diskUsedPercent: 40, at: seenC },
        agents: [{ name: 'claude', vendor: 'claude-code', state: 'idle', detail: L('上次活动', 'Last active') }],
        // 这台离线机上次连上来时报过一份清单。束策略里**不能**拿它当此刻的事实
        // 机器现在不在线，那份清单可能早就变了。
        supportedAgents: [
          {
            name: 'claude', vendor: 'claude-code', display: 'Claude Code', installed: true, version: '2.1.101',
            models: ['sonnet'],
            efforts: ['low', 'high'],
          },
        ],
      },
      {
        id: 'PC-D',
        // ?mockFleet=kindUnknown：模拟 relay 暂时读不到这台电脑的用途（视觉门 / 支给用户看用）；平时不指定用途。
        ...(config.mockFleet === 'kindUnknown' ? { purposesUnknown: true, dispatchable: false } : {}),
        os: 'linux',
        online: true,
        owned: true,
        mentionable: true,
        shellAllowed: true,
        shellEnabled: true, // 终端可用：接管观察×Shell 的自验目标（PC-B 本机关掉了终端、不可选）
        workspace: '/home/me/lab/very-long-project-directory-name/services/gateway',
        connectedAt: connD,
        daemonVersion: '0.24.4',
        daemonStartedAt: connD,
        // 八块盘：右栏只显示最满的 4 块，其余折起来点开看。
        metrics: {
          cpuPercent: 12, memUsedPercent: 36, diskUsedPercent: 88, at: nowIso,
          disks: [
            { mount: '/', totalBytes: 457 * GB, usedBytes: 265 * GB, usedPercent: 58 },
            { mount: '/home', totalBytes: 931 * GB, usedBytes: 819 * GB, usedPercent: 88 },
            { mount: '/data/very-long-mount-name/archive-2024', totalBytes: 3726 * GB, usedBytes: 1490 * GB, usedPercent: 40 },
            { mount: '/mnt/backup', totalBytes: 1862 * GB, usedBytes: 1117 * GB, usedPercent: 60 },
            { mount: '/mnt/media', totalBytes: 7452 * GB, usedBytes: 6707 * GB, usedPercent: 90 },
            { mount: '/mnt/scratch', totalBytes: 477 * GB, usedBytes: 24 * GB, usedPercent: 5 },
            { mount: '/srv/repos', totalBytes: 932 * GB, usedBytes: 466 * GB, usedPercent: 50 },
            { mount: '/var/lib/models', totalBytes: 1863 * GB, usedBytes: 372 * GB, usedPercent: 20 },
          ],
        },
        pending: 0,
        // ?mockFleet=install：九家的长列表，失败原因覆盖最长的几句与一个认不出的原因码。
        ...(config.mockFleet.startsWith('install') ? { supportedAgents: installSceneLong() } : {}),
        // 智能体很多、名字很长：卡片上只显示放得下的几个再加「+N」，不换行、不撑高。
        agents: [
          { name: 'claude', vendor: 'claude-code', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'codex', vendor: 'codex', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'opencode', vendor: 'opencode', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'copilot', vendor: 'copilot', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'codebuddy-internal', vendor: 'codebuddy', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'kimi-code-long-name', vendor: 'kimi', state: 'idle', detail: L('空闲', 'Idle') },
          { name: 'qoder', vendor: 'qoder', state: 'idle', detail: L('空闲', 'Idle') },
        ],
      },
      // 分享给我的机：owned=false → 接入弹框隐藏 Shell 目标、仅可接管 agent。
      {
        id: 'demo-node',
        os: 'linux',
        online: true,
        owned: false,
        mentionable: false,
        sharedFrom: { phoneMasked: '138****6420' },
        workspace: '~/kite',
        workspaces: ['/home/us/kite'],
        pending: 0,
        agents: [{ name: 'claude', vendor: 'claude-code', state: 'idle', detail: L('空闲', 'Idle') }],
      },
      ...(frozen
        ? [
            fzPc('FZ-READY', { updateState: 'ready' }),
            fzPc('FZ-IDLE', { updateState: 'idle', updateIdleSessions: 2, upgradeBlockersKnown: true, upgradeBlockers: [], upgradeWaitingSessions: 0 }),
            fzPc('FZ-BUSY', { updateState: 'busy', upgradeBlockersKnown: true, upgradeBlockers: [{ sessionId: 's_fz_1', reason: 'active' as const }], upgradeWaitingSessions: 1 }),
            fzPc('FZ-OFFLINE', { online: false, updateState: 'unavailable', updateUnavailable: 'offline', lastSeen: seenC }),
          ]
        : []),
      // i18n-allow-block: dev-only sample machines (replaced / retired old computers).
      ...(withOld
        ? [
            oldPc('PC-OLD-1', { displayName: '书房电脑', offlineSince: oldAgo(52) }),
            oldPc('PC-OLD-2', { displayName: '书房电脑（重装前）', offlineSince: oldAgo(130), daemonVersion: '0.23.9' }),
            oldPc('PC-OLD-3', { displayName: '书房电脑旧记录——重装系统之前用了很久的那一台办公电脑，名字特别特别长用来检查省略', offlineSince: oldAgo(300) }),
            oldPc('PC-OLD-4', { hostname: 'lab-box', displayName: '实验室主机', retired: true, os: 'linux', offlineSince: oldAgo(24) }),
          ]
        : []),
      // i18n-allow-block-end
    ],
    sessions: [
      {
        id: 's_demo',
        machineId: 'PC-A',
        agent: 'claude',
        vendor: 'claude-code',
        // i18n-allow-block: dev-only sample titles (derived from the first prompt, like real sessions).
        title: 'claude · 更新 README 的接入步骤',
        model: 'claude-opus-5-5',
        effort: 'high',
        workspace: '~/work/myrepo',
        running: true,
        startedAt: day + '11:40:00',
        updatedAt: day + '12:10:00',
      },
      // 同机同 agent 的第二个并发会话——演示会话 tab 栏并列（WS-E 多终端）。
      {
        id: 's_demo2',
        machineId: 'PC-A',
        agent: 'claude',
        vendor: 'claude-code',
        title: 'claude · 整理文档目录',
        model: 'claude-sonnet-5-5',
        effort: 'medium',
        workspace: '~/work/docs',
        running: true,
        startedAt: day + '12:02:00',
        updatedAt: day + '12:08:00',
      },
      // 记忆整理会话：视觉门要验得到「一排标签里一眼认出它」——
      // 它长得跟普通会话一模一样，而它是唯一一个会去改你记忆的会话。
      // purpose 是 relay 权威判定后下发的，mock 直接给终值。
      {
        id: 's_mem',
        machineId: 'PC-A',
        agent: 'claude',
        vendor: 'claude-code',
        model: 'claude-opus-5-5',
        workspace: '~/work/myrepo',
        running: true,
        purpose: 'memory-govern',
        startedAt: day + '12:06:00',
        updatedAt: day + '12:11:00',
      },
      // 真·交互 TUI 会话：mock 下渲染真实 TerminalView + xterm，供重挂拼接
      //（快照/晚到/尺寸锚定）的 Chrome E2E 经 __KITE_MOCK__ 注入 term.output / term.snapshot 时序取证。
      {
        id: 's_tui',
        machineId: 'PC-A',
        agent: 'codex',
        vendor: 'codex',
        title: 'codex · 补上 main.go 里被忽略的错误',
        // i18n-allow-block-end
        model: 'gpt-6.1-sol',
        effort: 'medium',
        workspace: '~/work/myrepo',
        running: true,
        tui: true,
        startedAt: day + '12:05:00',
        updatedAt: day + '12:10:00',
      },
      // 评审稿 v4：PC-A 上凑满 7 个在跑的会话，看行动「设备」页签一个会话一行、不折成一串。
      {
        id: 's_demo3',
        machineId: 'PC-A',
        agent: 'claude',
        vendor: 'claude-code',
        // i18n-allow-block: dev-only sample title.
        title: 'claude · 给设置页补上快捷键说明',
        // i18n-allow-block-end
        model: 'claude-sonnet-5-5',
        effort: 'high',
        workspace: '~/work/myrepo',
        running: true,
        tui: true,
        startedAt: day + '12:12:00',
        updatedAt: day + '12:14:00',
      },
      ...agentLoopSessions(),
    ],
  })
  // 对话中途换模型：真服务端对「真 TUI + claude / codex + 清单读得出」的会话报 switchModel.available，当前模型取自 runtimeOptions。
  for (const x of fleet.sessions) {
    // OpenCode 2.x 对话中也能换模型（调试页只在 ?mockModel=opencode* 且不是 1.x 时给）。
    const oc2 = x.agent === 'opencode' && config.mockModelMode.startsWith('opencode') && !config.mockModelMode.startsWith('opencodeV1')
    if (!x.tui || x.endedAt || !(['claude', 'codex'].includes(x.agent) || oc2)) continue
    const m = fleet.machines.find((mm) => mm.id === x.machineId)
    x.switchModel = { available: true, ...(m && !m.online ? { blocked: 'machine_offline' as const } : {}) }
    if (x.model) x.runtimeOptions = { model: x.model, ...(x.effort ? { effort: x.effort } : {}), source: 'startup', at: x.startedAt }
  }
  // ?permDemo=<场景>（仅 dev）：对话中换权限的各种状态。
  const permDemo = new URLSearchParams(location.search).get('permDemo')
  if (permDemo) void import('./mockPermission').then((m) => m.seedPermission(permDemo))
  // 接入程序随心跳报的「拦住自更新的事项」：示例里每台电脑上在跑的会话都算（和真实一样，数字与弹框列表读同一份）。
  for (const m of fleet.machines) {
    if (!m.online || m.id.startsWith('FZ-')) continue
    m.upgradeBlockersKnown = true
    m.upgradeBlockers = fleet.sessionsOf(m.id, null).filter((x) => x.running).map((x) => ({ sessionId: x.id, reason: 'active' as const }))
    m.upgradeWaitingSessions = m.upgradePendingTarget ? m.upgradeBlockers.length : undefined
  }
  // 电脑更新的几种处境（?mockUpdate=，见 api/config.ts）：落在 PC-B 上——它本来就有更新在等。默认是「有对话在忙」。
  const updB = fleet.machines.find((m) => m.id === 'PC-B')
  if (updB && updB.upgradePendingTarget) {
    const scene = config.updateMock
    const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
    const open = updB.upgradeBlockers?.length ?? 0
    updB.updateState = 'busy'
    updB.updateStateSince = ago(3 * 3600_000)
    updB.updateWaitingSince = ago(3 * 3600_000)
    if (scene === 'idle') {
      updB.updateState = 'idle'
      updB.updateStateSince = ago(40 * 60_000)
      updB.updateIdleSessions = open
      updB.upgradeWaitingSessions = 0
      updB.upgradeBlockers = []
    } else if (scene === 'scheduled') {
      updB.updateState = 'scheduled'
      updB.updateScheduledUntil = new Date(Date.now() + 20 * 3600_000).toISOString()
    } else if (scene === 'installing') {
      updB.updateState = 'installing'
      updB.updateStateSince = ago(2 * 60_000)
    } else if (scene === 'manual' || scene === 'paused' || scene === 'bad') {
      updB.updateState = 'unavailable'
      updB.updateUnavailable = scene === 'manual' ? 'connector_too_old' : scene === 'paused' ? 'paused' : 'bad_version'
    } else if (scene === 'none') {
      // 对照：这台电脑没有任何更新相关的事（视觉门量卡片高度用）。
      updB.updateState = undefined
      updB.updateWaitingSince = undefined
      updB.upgradePendingTarget = undefined
    } else if (scene === 'held') {
      // 自动更新已暂停：在线那台（PC-B，两个对话在工作）与离线那台（PC-C）都带「有新版本」，PC-D 已是最新、什么都不显示。
      updB.updateHeld = true
      updB.upgradeBlockersKnown = true
      updB.upgradeBlockers = [{ sessionId: 's_held_1', reason: 'active' }, { sessionId: 's_held_2', reason: 'active' }]
      updB.upgradeWaitingSessions = 2
      const updC = fleet.machines.find((m) => m.id === 'PC-C')
      if (updC) Object.assign(updC, { updateHeld: true, upgradePendingTarget: 'v0.25.1', updateState: 'busy' })
    } else if (scene === 'frozen') {
      // 自动更新已暂停：这台还没报对话情况（如临时起的云主机）；另四台见上面的 FZ-*。
      Object.assign(updB, { updateHeld: true, updateState: 'unavailable', updateUnavailable: 'activity_unknown', upgradeBlockersKnown: false, upgradeBlockers: [], upgradeWaitingSessions: undefined, updateWaitingSince: undefined })
    } else if (scene === 'partial') {
      updB.updateState = undefined
      updB.updateWaitingSince = undefined
      updB.upgradePendingTarget = undefined
      updB.updateLastRun = { runId: 'run_mock', target: 'v0.25.1', finishedAt: ago(60 * 60_000), outcome: 'updated', notReopened: 2 }
    }
  }
  // ?mockUpgrade=1：前三台电脑依次处在「升级中 / 升级失败 / 已回滚」（设备页与机群视图读同一份状态；视觉门看三种形态）。
  if (typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockUpgrade') === '1') {
    const states: { status: string; detail?: string }[] = [{ status: 'upgrading' }, { status: 'failed', detail: '下载没有完成' }, { status: 'rolled-back', detail: 'upgrade.rolledBack.crashLoop' }]
    fleet.machines.filter((m) => m.online).slice(0, 3).forEach((m, i) => { m.upgradeStatus = states[i]!.status; m.upgradeDetail = states[i]!.detail })
  }
  seedAgentLoopMenus(session)
  // 视觉场景和 README 截图按登记表取各家图标（生产来自 /agents/supported）。
  const showAgentIcons = new URLSearchParams(location.search).get('mockAgentIcons') === '1'
  if (showAgentIcons || config.mockFleet === 'agentmarks' || config.overviewMock.scene.startsWith('office')) seedAgentMarkLooks()
  // 与生产一致：fleet.snapshot 到达后用它给会话仓对账「运行中 / 挂起」；
  // 不对账的话终端把每个会话都当成没在跑，敲键没有任何反应，调试页上看不到「连不上」的提示。
  session.reconcileFleetSessions(fleet.sessions)

  // 会话流（对齐 session.html）。
  session.running['s_demo'] = true
  session.running['s_demo2'] = true
  session.rows['s_demo2'] = [
    { kind: 'user', text: '把 README 的接入步骤更新成最新的一键命令。' },
    { kind: 'tool', glyph: '●', toolKind: 'read', target: 'README.md' },
    { kind: 'delta', text: '已对齐到 curl … | sh 的一键接入，顺手补了 Windows 的 PowerShell 版。' },
  ]
  session.rows['s_demo'] = [
    { kind: 'user', text: '照这张报错改一下，几处 error 被忽略了。', shot: { name: 'terminal-error.png' } },
    { kind: 'tool', glyph: '●', toolKind: 'read', target: 'src/main.go' },
    { kind: 'tool', glyph: '✎', toolKind: 'edit', target: 'src/main.go' },
    { kind: 'delta', text: '三处忽略的返回值都补了错误处理，跑一遍测试看有没有漏的。' },
  ]
  session.running['s_tui'] = true

  // E2E 注入口（仅 mock 模式加载本模块）：把 store 句柄挂到 window，让 Chrome E2E
  // 走真实 store 路径投递 term.output / term.snapshot.response 时序（重挂拼接取证）。prod 死常量
  // config.mock=false 不会动态 import 本模块，零泄漏面。
  //
  // 补挂 opPassword：收口风险 2（challenge 与设置弹框的层叠）需要在**真浏览器**里
  // 看真实层叠，而 challenge 的常规入口（安全 tab 的按钮）在 mock 下根本渲不出来——
  // getOpPwStatus() 里的 ensureAccessToken() 在**发请求之前**就抛「无可用 access token」，
  // 故原设想的 `page.route` fulfill 状态接口**拦不到任何东西**（没有请求可拦）。
  // 挂上 store 后，E2E 用 runChallenge() 走**真实 store → 真实组件 → 真实 CSS** 打开 challenge，
  // 被测的「层叠」本身分毫不掺假；掺假的只是「怎么打开它」——而那恰恰是被无 relay 挡死的那一段。
  seedMockSessionSync(fleet, session)
  seedMockLaunch(fleet)
  seedMockTools(fleet, session)
  ;(window as unknown as { __KITE_MOCK__?: object }).__KITE_MOCK__ = {
    fleet,
    session,
    opPassword: useOpPasswordStore(),
    // 视觉门要看「连接正常」下的智能体额度（mock 没有真 WS onopen，默认一直是未连接）。
    conn: useConnStore(),
  }
  void installMockTaskScreens()
}


// ── 等你决定 / 智能体在做的事的 mock ──────────────────────────────────────────────
// 「我的会话」里多一个领队会话（它派出了两个会话），再加一个已接入的智能体派出的两个：
// 一个停下来等你选（带选项）、一个做完了一轮、一个在跑并报进展、一个已结束；外加两件等你决定的事
// （一件带选项、一件只能自由答且背景很长）。en 界面用英文数据，视觉门才能断言界面上没有混入中文。
//
// 验收口（sessionStorage 'kite.validation.agentloop'）：'empty' = 全都没有（看空态）；
// 'fail' = 待决列表拉取失败（看出错提示与重试）。只在 dev 的 mock 分支存在。
function agentLoopMode(): string {
  // ?inbox=views / focus：只看「想请你看的页面」，要你决定的与停下来的会话都不出。
  if (config.mockInbox === 'views' || config.mockInbox === 'focus') return 'empty'
  try {
    return sessionStorage.getItem('kite.validation.agentloop') ?? ''
  } catch {
    return ''
  }
}

function agoIso(minutes: number): string {
  return new Date(Date.now() - minutes * 60_000).toISOString()
}

const AGENT_LOOP_COPY = {
  zh: {
    leadTitle: 'claude · 整理登录页改版',
    taskLogin: '登录页改版',
    taskRelease: '整理 v2.3 发布说明',
    taskCleanup: '清理旧的构建脚本',
    gCl1: '找出 scripts/ 里已经没人调用的脚本',
    nCl1: '找到 9 个没人调用的脚本，清单放在 PR #1176 描述里。',
    gCl2: '删掉这 9 个脚本并跑一遍 CI',
    nCl2: '删完了，CI 全绿，PR #1177 已开。',
    brief:
      '你现在是任务「清理旧的构建脚本」的主对话。\n\n目标：清掉 scripts/ 里没人调用的构建脚本，CI 保持全绿。\n已定：只删 scripts/legacy-* 与 scripts/old-*；release-*.sh 一律不动。\n进展：「找出没人调用的脚本」已完成（9 个，见 PR #1176）。\n未决：「删掉这 9 个脚本并跑 CI」还在做。\n下一步：等它的结果；两个 PR 都绿了就请用户合并。\n需要细节时可以读原主对话的内容（会话 s_cl_m1）。',
    relMain: 'claude · 发布说明',
    gRel: '核对 v2.3 的变更清单，标出需要写进说明的条目',
    nRel: '变更清单核完了：47 条里 12 条要写进说明，已按模块分好组。',
    remoteAgent: '规划助手',
    g1: '把登录页的表单校验改成提交时统一提示',
    g2: '对齐登录页样式',
    n2: '登录页样式已更新，预览截图见 PR。',
    g3: '为计费接口补齐错误码对照表并写进文档，覆盖所有 4xx 与 5xx 分支，附带每个码给用户看的提示建议',
    n3: '已读完 12 个接口，正在补错误码对照表（约完成 60%），预计还要二十分钟。',
    g4: '清理过期的构建缓存',
    g5: '整理接口文档的目录结构',
    n4: '清理了 3.2 GB 构建缓存，这一轮结束。',
    menuPrompt: '要运行 pnpm test 吗？',
    menu: ['可以，运行', '可以，这次会话里都不用再问', '不要，告诉它换个做法'],
    q1: '登录页改版要不要一起把「记住我」去掉？',
    o1: ['去掉', '保留，默认不勾选', '保留，默认勾选'],
    q2: '计费错误码里「额度不足」和「套餐到期」要不要给用户分成两条不同的提示？如果分开，第二条要不要直接带上续费入口？',
    c2:
      '现状：两种情况现在都显示同一句「暂时无法使用，请稍后再试」，用户分不清是自己用完了还是套餐过期。\n\n' +
      '我查了最近 30 天的工单：「额度不足」相关 41 条，「套餐到期」相关 17 条，其中 9 条用户以为是服务故障。\n\n' +
      '可选做法：\n1. 分两条提示，第二条带续费入口；\n2. 分两条提示，都不带入口，只说清楚原因；\n3. 维持一条，但把原因写进详情。\n\n' +
      '我倾向第 1 种，但续费入口会出现在错误提示里，想先问你的意见。',
    goal2: '为计费接口补齐错误码对照表',
    taskLong: '把邮件应用的邮件通知接进云鸢的通知中心，让用户能在设置里按邮箱逐个开关提醒，并且在手机上也能直接点开原邮件',
    gLong1: '核对通知中心在窄屏上的邮件卡片，确认长主题、长发件人和附件名都不会撑破卡片',
    nLong1: '窄屏三种长文本都核过了，附件名过长时会在中间省略，截图已放进报告。',
  },
  en: {
    leadTitle: 'claude · Tidy up the login page refresh',
    taskLogin: 'Login page refresh',
    taskRelease: 'v2.3 release notes',
    taskCleanup: 'Remove old build scripts',
    gCl1: 'Find scripts/ entries nothing calls anymore',
    nCl1: 'Found 9 unused scripts; the list is in the PR #1176 description.',
    gCl2: 'Delete those 9 scripts and run CI',
    nCl2: 'Deleted them; CI is green and PR #1177 is open.',
    brief:
      'You now lead the task "Remove old build scripts".\n\nGoal: remove unused build scripts under scripts/ and keep CI green.\nSettled: only scripts/legacy-* and scripts/old-*; never touch release-*.sh.\nProgress: "Find unused scripts" is done (9 of them, see PR #1176).\nOpen: "Delete those 9 scripts and run CI" is still running.\nNext: wait for it; once both PRs are green, ask the user to merge.\nRead the old lead (session s_cl_m1) if you need detail.',
    relMain: 'claude · release notes',
    gRel: 'Check the v2.3 change list and mark what belongs in the notes',
    nRel: 'Checked the change list: 12 of 47 entries need a line in the notes, grouped by area.',
    remoteAgent: 'Planning assistant',
    g1: 'Validate the login form once on submit instead of per field',
    g2: 'Match the login page to the new design',
    n2: 'Updated the login page styles. Preview screenshots are in the PR.',
    g3: 'Document every billing API error code, covering all 4xx and 5xx branches, with suggested user-facing wording for each code',
    n3: 'Read 12 of the endpoints and filling in the error table (about 60% done). Roughly twenty more minutes.',
    g4: 'Clean up stale build caches',
    g5: 'Reorganize the API docs folder structure',
    n4: 'Freed 3.2 GB of build caches. This round is finished.',
    menuPrompt: 'Run pnpm test?',
    menu: ['Yes, run it', 'Yes, and don\'t ask again this session', 'No, ask it to try another way'],
    q1: 'Should the login refresh also remove "Remember me"?',
    o1: ['Remove it', 'Keep it, unchecked by default', 'Keep it, checked by default'],
    q2: 'Should "out of quota" and "plan expired" show two different messages? If so, should the second one link straight to renewal?',
    c2:
      'Today both cases show the same line, "Temporarily unavailable, try again later", so people can\'t tell whether they ran out or their plan lapsed.\n\n' +
      'Support tickets from the last 30 days: 41 about running out of quota, 17 about an expired plan; 9 of those people thought the service was down.\n\n' +
      'Options:\n1. Two messages, the second links to renewal;\n2. Two messages, no links, just a clear reason;\n3. Keep one message and put the reason in the details.\n\n' +
      'I lean towards option 1, but it puts a renewal link inside an error message, so I wanted to check with you first.',
    goal2: 'Document billing API error codes',
    taskLong: 'Bring mail alerts into the notification center, let people switch reminders on or off for each mailbox in settings, and open the original message straight from their phone',
    gLong1: 'Check mail cards in the notification center on narrow screens so long subjects, senders and attachment names never break the card',
    nLong1: 'Checked all three kinds of long text on narrow screens. Long attachment names are shortened in the middle; screenshots are in the report.',
  },
}
function agentLoopCopy() {
  return AGENT_LOOP_COPY[locale.value === 'en' ? 'en' : 'zh']
}

function longActionSessions(c: ReturnType<typeof agentLoopCopy>, base: Partial<Session>): Session[] {
  const longDir = '/home/you/worktree/web-platform-release-work/apps/notification-center/src/components/mail-cards'
  const task = { id: 't_long', title: c.taskLong }
  return [
    { ...base, id: 's_long_main', machineId: 'PC-A', title: 'claude · mail-cards', tui: true, running: true, startedVia: 'web', model: 'claude-opus-5-5', effort: 'xhigh',
      workspace: longDir, task: { ...task, role: 'main' }, context: { used: 151_000, window: 200_000, at: agoIso(1) },
      startedAt: agoIso(70), updatedAt: agoIso(2) },
    { ...base, id: 's_long_w1', machineId: 'PC-B', agent: 'codex', vendor: 'codex', title: 'codex · mail-cards', tui: true, running: true, model: 'gpt-6.1-sol', effort: 'high',
      workspace: longDir, dispatchedBy: { sessionId: 's_long_main', name: 'claude' }, task: { ...task, role: 'member' },
      goal: c.gLong1, lastNotice: { kind: 'progress', text: c.nLong1, at: agoIso(6) }, startedAt: agoIso(60), updatedAt: agoIso(6) },
    { ...base, id: 's_long_w2', machineId: 'PC-B', agent: 'codex', vendor: 'codex', title: 'codex · mail-settings', tui: true, running: false,
      workspace: longDir, dispatchedBy: { sessionId: 's_long_main', name: 'claude' }, task: { ...task, role: 'member' },
      goal: c.taskLong, lastNotice: { kind: 'done', text: c.nLong1, at: agoIso(30) }, startedAt: agoIso(65), updatedAt: agoIso(30), endedAt: agoIso(30) },
  ] as Session[]
}

// i18n-allow-block: 只在 mock 分支使用的示例行动，生产构建会摇掉
const NAV_ZERO_ID = 't_nav_zero'
const NAV_ZERO_CN_ID = 't_nav_zero_cn'
function navLightSessions(base: Partial<Session>): Session[] {
  const en = locale.value === 'en'
  return [
    { ...base, id: 's_nav_l1', machineId: 'PC-A', title: en ? 'claude · tidy notes' : 'claude · 整理笔记', tui: true, running: true, startedVia: 'web',
      workspace: '~/work/notes', action: { id: 't_nav_l1', kind: 'light', role: 'main' }, task: { id: 't_nav_l1', title: en ? 'Tidy meeting notes' : '整理会议纪要', role: 'main' },
      context: { used: 38_000, window: 200_000, at: agoIso(1) }, startedAt: agoIso(25), updatedAt: agoIso(2) },
    { ...base, id: 's_nav_l2', machineId: 'PC-B', agent: 'codex', vendor: 'codex', title: en ? 'codex · quick script' : 'codex · 小脚本', tui: true, running: false, startedVia: 'web',
      endedAt: agoIso(40), resumable: true,
      workspace: '~/work/scripts', action: { id: 't_nav_l2', kind: 'light', role: 'main' }, task: { id: 't_nav_l2', title: en ? 'Rename export script' : '改导出脚本的名字', role: 'main' },
      startedAt: agoIso(90), updatedAt: agoIso(40) },
  ] as Session[]
}
// 一条 OpenCode 会话（?mockOc=…）：同一条会话上看深度确认的几种结果与「云鸢工具没有接上」。
function openCodeStateSession(base: Partial<Session>): Session {
  const en = locale.value === 'en'
  const state = config.mockOcState
  return { ...base, id: 's_oc_state', machineId: 'PC-A', agent: 'opencode', vendor: 'opencode', title: en ? 'opencode · tidy notes' : 'opencode · 整理笔记', tui: true, running: true, startedVia: 'web',
    // 与真实后端同形：effort 是启动时的请求值；实际档位只在插件读回成功后进 runtimeOptions.effort（确认中 / 被拒绝时没有）。
    model: 'opencode/deepseek-v4.1-flash-free', effort: 'high',
    ...(state === 'confirmed' || state === 'detached' ? { runtimeOptions: { model: 'opencode/deepseek-v4.1-flash-free', effort: 'high', source: 'opencode_readback' as const, at: agoIso(1) } } : {}),
    ...(state === 'detached' ? { effortState: 'confirmed' as const, toolsAttached: false } : { effortState: state as 'requested' | 'confirmed' | 'rejected' }),
    workspace: '~/work/notes', action: { id: 't_oc_state', kind: 'light', role: 'main' }, task: { id: 't_oc_state', title: en ? 'Tidy meeting notes' : '整理会议纪要', role: 'main' },
    startedAt: agoIso(12), updatedAt: agoIso(1) } as Session
}
// 别的账号发起的单纯会话（?mockForeign=1）：会话在你的电脑上看得见，行动归发起人，所以 task.foreign 为真。
function foreignSession(base: Partial<Session>): Session {
  const en = locale.value === 'en'
  return { ...base, id: 's_foreign', machineId: 'PC-A', title: en ? 'claude · review notes' : 'claude · 看一下笔记', tui: true, running: true, startedVia: 'web',
    workspace: '~/work/notes', action: { id: 't_foreign', kind: 'light', role: 'main' },
    task: { id: 't_foreign', title: en ? 'Review shared notes' : '看一下共享的笔记', role: 'main', foreign: true },
    startedAt: agoIso(20), updatedAt: agoIso(3) } as Session
}
function navZeroItem() {
  const en = locale.value === 'en'
  return { id: NAV_ZERO_ID, title: en ? 'Collect release feedback' : '收集发布反馈', status: 'active', createdAt: agoIso(35), members: 0, running: 0, waiting: 0 }
}
// 带代号、进行中、一个对话都没有的行动（对话页的页头和列表行都要和没有代号的零对话行动一样安静）。
function navZeroCodenameItem() {
  const en = locale.value === 'en'
  return { id: NAV_ZERO_CN_ID, title: en ? 'Gather user stories' : '收集用户故事', codename: en ? 'Stories' : '故事集', status: 'active', createdAt: agoIso(50), members: 0, running: 0, waiting: 0 }
}

// ?mockFleet=agentmarks（仅 dev）：一个代号行动里主对话 + 九个成员各占一种状态 + 一个交接前的主对话，外加一个「在跑」的轻量行动。
// 阶段字段与生产一致（phase / phaseWaiting / runId，另带 phaseAt）；图标与动作由 seedAgentMarkLooks 登记（生产来自 /agents/supported）。
// i18n-allow-block: 只在 mock 分支使用的示例行动，生产构建会摇掉
function agentMarksSessions(): Session[] {
  const task = { id: 't_marks', codename: '标识', title: '智能体标识' }
  const at = Date.now() - 60_000
  const mk = (n: number, agent: string, vendor: string, lane: string, over: Partial<Session> = {}): Session =>
    ({ id: `s_mark_${n}`, machineId: 'PC-A', agent, vendor, workspace: '~/work/myrepo', title: `${agent} · ${lane}`, tui: true, running: true, startedVia: 'mcp',
      phase: 'ready', phaseWaiting: false, phaseAt: at, runId: `run_mark_${n}`, dispatchedBy: { sessionId: 's_mark_main', name: 'Claude Code' },
      task: { ...task, role: 'member', lane }, action: { id: 't_marks', kind: 'codename', role: 'member' }, goal: `${lane} 的一件事`,
      startedAt: agoIso(60), updatedAt: agoIso(n), ...over }) as Session
  return [
    mk(0, 'claude', 'claude-code', 'MAIN', { id: 's_mark_main', dispatchedBy: undefined, phase: 'turn_running', task: { ...task, role: 'main' }, action: { id: 't_marks', kind: 'codename', role: 'main' }, goal: undefined }),
    mk(1, 'claude', 'claude-code', 'WAIT', { phase: 'turn_running', phaseWaiting: true }),
    mk(2, 'codex', 'codex', 'STOP', { modelStop: { at: agoIso(2), vendor: 'codex', class: 'general', code: 'quota' } }),
    mk(3, 'opencode', 'opencode', 'FAIL', { phase: 'turn_failed' }),
    mk(4, 'gemini', 'gemini-cli', 'WORK', { phase: 'turn_running' }),
    mk(5, 'agy', 'antigravity', 'BOOT', { phase: 'preparing' }),
    mk(6, 'deepseek', 'deepseek-harness', 'BACK', { backgroundShells: 2 }),
    mk(7, 'grok', 'grok', 'DONE'),
    mk(8, 'qwen-code', 'qwen-code', 'AWAY', { suspendedAt: agoIso(3) }),
    mk(9, 'copilot', 'copilot', 'OVER', { running: false, phase: 'ended', endedAt: agoIso(5) }),
    mk(10, 'claude', 'claude-code', 'OLD', { running: false, phase: 'ended', endedAt: agoIso(90), task: { ...task, role: 'former' } }),
    mk(11, 'claude', 'claude-code', 'LIGHT', { id: 's_mark_light', title: 'claude · 整理笔记', dispatchedBy: undefined, phase: 'turn_running', goal: undefined,
      task: { id: 't_marks_light', title: '整理会议纪要', role: 'main' }, action: { id: 't_marks_light', kind: 'light', role: 'main' } }),
  ]
}
// i18n-allow-block-end
// 与 /agents/supported 同口径的图标与动作登记（mock 没有接口）。
export function seedAgentMarkLooks(): void {
  setAgentLooks([
    { vendor: 'claude-code', icon: 'claude-code', motion: 'bloom' }, { vendor: 'codex', icon: 'codex', iconMono: true, motion: 'spin' },
    { vendor: 'opencode', icon: 'opencode', iconMono: true }, { vendor: 'gemini-cli', icon: 'gemini-cli', motion: 'twinkle' },
    { vendor: 'antigravity', icon: 'antigravity' }, { vendor: 'deepseek-harness', icon: 'deepseek-harness', motion: 'sway' },
    { vendor: 'grok', motion: 'spin' }, { vendor: 'qwen-code', motion: 'spin' }, { vendor: 'copilot', motion: 'waddle' },
  ])
}

function agentLoopSessions(): Session[] {
  if (agentLoopMode() === 'empty') return []
  const c = agentLoopCopy()
  const base = { vendor: 'claude-code', agent: 'claude', workspace: '~/work/myrepo', startedVia: 'mcp' }
  const lead = { sessionId: 's_lead', name: 'Claude Code' }
  const remote = { credential: true, name: c.remoteAgent }
  return [
    // 行动代号（牵线 J4）：牵线进行中，星河没人主持。
    ...seedCodenameSessions(),
    // 新导航演示（仅 ?mockNav=1）：两条轻量行动，各一个会话。
    ...(config.mockNav ? navLightSessions(base) : []),
    // 成员的云鸢工具与没生效的设置（仅 ?mockTools=…）。
    ...(MOCK_TOOLS || MOCK_WATCH ? [toolsMemberSession(base)] : []),
    // OpenCode 的深度确认状态（仅 ?mockOc=…）。
    ...(config.mockOcState ? [openCodeStateSession(base)] : []),
    // 别的账号发起的单纯会话（仅 ?mockForeign=1）。
    ...(config.mockForeign ? [foreignSession(base)] : []),
    // 行动侧栏的智能体标识（仅 ?mockFleet=agentmarks）。
    ...(config.mockFleet === 'agentmarks' ? agentMarksSessions() : []),
    // 会话页头的长文本场景（仅 ?mockLong=1）：没有代号、目标是一整句、目录很长的行动。
    ...(config.mockLongAction ? longActionSessions(c, base) : []),
    // 我的会话：领队（我自己起的，它派出了 s_w1 / s_w2）。
    {
      ...base,
      id: 's_lead',
      machineId: 'PC-B',
      title: c.leadTitle,
      tui: true,
      running: true,
      startedVia: 'web',
      task: { id: 't_login', title: c.taskLogin, role: 'main' },
      model: 'claude-sonnet-5-5',
      context: { used: 164_000, window: 200_000, at: agoIso(1) },
      startedAt: agoIso(50),
      updatedAt: agoIso(3),
    },
    // 已结束的陪同行动（进「历史」）：交接过一次，两个任务对话都做完了。
    { ...base, id: 's_cl_m1', machineId: 'PC-B', title: 'claude · cleanup', tui: true, running: false, startedVia: 'web',
      task: { id: 't_cleanup', title: c.taskCleanup, role: 'former' }, resumable: true,
      startedAt: agoIso(300), updatedAt: agoIso(220), endedAt: agoIso(220) },
    { ...base, id: 's_cl_m2', machineId: 'PC-B', title: 'claude · cleanup', tui: true, running: false, startedVia: 'web',
      task: { id: 't_cleanup', title: c.taskCleanup, role: 'main' },
      startedAt: agoIso(221), updatedAt: agoIso(170), endedAt: agoIso(170) },
    { ...base, id: 's_cl_w1', machineId: 'PC-A', agent: 'codex', vendor: 'codex', title: 'codex · scripts', tui: true, running: false,
      dispatchedBy: { sessionId: 's_cl_m1', name: 'claude' }, task: { id: 't_cleanup', title: c.taskCleanup, role: 'member' },
      goal: c.gCl1, lastNotice: { kind: 'done', text: c.nCl1, at: agoIso(250) },
      startedAt: agoIso(290), updatedAt: agoIso(248), endedAt: agoIso(248) },
    { ...base, id: 's_cl_w2', machineId: 'PC-A', agent: 'codex', vendor: 'codex', title: 'codex · scripts', tui: true, running: false,
      dispatchedBy: { sessionId: 's_cl_m1', name: 'claude' }, task: { id: 't_cleanup', title: c.taskCleanup, role: 'member' },
      goal: c.gCl2, lastNotice: { kind: 'done', text: c.nCl2, at: agoIso(180) },
      startedAt: agoIso(245), updatedAt: agoIso(178), endedAt: agoIso(178) },
    // 主对话已经结束的任务：交接按钮常显（没人主持了）。
    {
      ...base,
      id: 's_rel_main',
      machineId: 'PC-A',
      title: c.relMain,
      tui: true,
      running: false,
      endedAt: agoIso(20),
      startedVia: 'web',
      task: { id: 't_release', title: c.taskRelease, role: 'main' },
      resumable: true,
      startedAt: agoIso(140),
      updatedAt: agoIso(20),
    },
    {
      ...base,
      id: 's_rel_w1',
      machineId: 'PC-A',
      tui: true,
      title: 'claude · changelog',
      running: true,
      dispatchedBy: { sessionId: 's_rel_main', name: c.relMain },
      task: { id: 't_release', title: c.taskRelease, role: 'member' },
      goal: c.gRel,
      notifyDispatcher: { enabled: true, state: 'offline' },
      lastNotice: { kind: 'done', text: c.nRel, at: agoIso(18) },
      startedAt: agoIso(100),
      updatedAt: agoIso(18),
    },
    // 机器离线（挂起）的任务对话：结束行动时不能立刻收起，等机器上线后再收。
    {
      ...base,
      id: 's_rel_w2',
      machineId: 'PC-B',
      tui: true,
      title: 'claude · notes',
      running: false,
      suspendedAt: agoIso(12),
      dispatchedBy: { sessionId: 's_rel_main', name: c.relMain },
      task: { id: 't_release', title: c.taskRelease, role: 'member' },
      goal: c.gCl1,
      startedAt: agoIso(95),
      updatedAt: agoIso(12),
    },
    {
      ...base,
      id: 's_w1',
      machineId: 'PC-A',
      agent: 'codex',
      vendor: 'codex',
      tui: true,
      title: 'codex · myrepo',
      running: true,
      blocked: true,
      dispatchedBy: lead,
      task: { id: 't_login', title: c.taskLogin, role: 'member' },
      goal: c.g1,
      notifyDispatcher: { enabled: true, state: 'outdated' },
      startedAt: agoIso(30),
      updatedAt: agoIso(2),
    },
    {
      ...base,
      id: 's_w2',
      machineId: 'PC-B',
      tui: true,
      title: 'claude · myrepo',
      running: true,
      dispatchedBy: lead,
      task: { id: 't_login', title: c.taskLogin, role: 'member' },
      goal: c.g2,
      context: { used: 92_000, window: 200_000, at: agoIso(4) },
      ref: 'PR #1180',
      notifyDispatcher: { enabled: true, state: 'delivered', at: agoIso(4) },
      lastNotice: { kind: 'done', text: c.n2, at: agoIso(4) },
      startedAt: agoIso(40),
      updatedAt: agoIso(4),
    },
    {
      ...base,
      id: 's_w3',
      machineId: 'PC-D',
      tui: true,
      title: 'claude · billing',
      running: true,
      dispatchedBy: remote,
      goal: c.g3,
      ref: 'plan-item-42',
      lastNotice: { kind: 'progress', text: c.n3, at: agoIso(7) },
      startedAt: agoIso(65),
      updatedAt: agoIso(7),
    },
    // 停下来、但网页认不出选项的会话（不进「等你决定」牌堆；会话列表里仍标「等待输入」）——视觉门对照用。
    {
      ...base,
      id: 's_w5',
      machineId: 'PC-D',
      tui: true,
      title: 'claude · docs',
      running: true,
      blocked: true,
      dispatchedBy: remote,
      goal: c.g5,
      startedAt: agoIso(50),
      updatedAt: agoIso(3),
    },
    {
      ...base,
      id: 's_w4',
      machineId: 'PC-D',
      tui: true,
      title: 'claude · cache',
      running: false,
      endedAt: agoIso(90),
      dispatchedBy: remote,
      goal: c.g4,
      lastNotice: { kind: 'done', text: c.n4, at: agoIso(91) },
      startedAt: agoIso(130),
      updatedAt: agoIso(90),
    },
  ]
}

function seedAgentLoopMenus(session: ReturnType<typeof useSessionStore>) {
  if (agentLoopMode() === 'empty') return
  const c = agentLoopCopy()
  session.applyTermMenu({
    sessionId: 's_w1',
    menuId: 'mock-menu-1',
    style: 'numbered',
    prompt: c.menuPrompt,
    options: c.menu.map((label, index) => ({ index, key: String(index + 1), label })),
    highlightIndex: 0,
  })
}

// ?cc=（仅 dev）：「等你决定」里放一张主持申请改达成条件的卡（见 api/config.ts 的 useOverviewMock）；
// unknown = 一张这一版页面不认得的新种类。带了 ?cc= 就只放这一张，方便逐个看。
// i18n-allow-block: 只在 mock 分支使用的示例申请，生产构建会摇掉；两套语言各写一份
function seedCriteriaDecisions(cc: string): DecisionView[] {
  const en = locale.value === 'en'
  if (cc === 'unknown') {
    return [{ id: 'dec_mock_future', kind: 'poll_v9', status: 'pending', question: '', asker: { kind: 'agent', name: en ? 'Planner' : '规划智能体' }, createdAt: agoIso(5) }]
  }
  const many = cc === 'pending'
  const row = (op: 'add' | 'edit' | 'remove' | 'reorder', from?: [string, string?], to?: [string, string?], id = '') => ({
    op, id, ...(from ? { from: { title: from[0], detail: from[1] } } : {}), ...(to ? { to: { title: to[0], detail: to[1] } } : {}),
  })
  const changes = en
    ? [
        row('add', undefined, ['Every page passes the wide, narrow, light and dark checks', 'Checked on real data at 1600, 1280 and phone widths.'], 'c_new1'),
        row('edit', ['New accounts can use mail on first sign-in'], ['New accounts can use mail, projects and keys on first sign-in'], 'c1'),
        row('edit', ['Wake word works', 'It wakes to your own voice.'], ['Wake word works', 'It wakes to your own voice and stays quiet during normal talk.'], 'c2'),
        row('remove', ['Release notes are posted by hand'], undefined, 'c3'),
        row('reorder', ['Opening other products needs no sign-in'], ['Opening other products needs no sign-in'], 'c4'),
        ...(many
          ? [
              row('add', undefined, ['Each new capability comes with a guide an agent can follow end to end'], 'c_new2'),
              row('edit', ['Releases roll out on their own'], ['One click rolls a release out, or back']),
              row('remove', ['Old settings page is kept for a while']),
            ]
          : []),
      ]
    : [
        row('add', undefined, ['各页在真实数据上通过宽屏与窄屏、浅色与深色的检查', '在 1600、1280 和手机宽度上逐页核对。'], 'c_new1'),
        row('edit', ['新账号第一次登录就能用邮件'], ['新账号第一次登录就能用邮件、项目和密钥'], 'c1'),
        row('edit', ['唤醒词能用', '你本人说话能叫醒。'], ['唤醒词能用', '你本人说话能叫醒，日常聊天里不会误唤醒。'], 'c2'),
        row('remove', ['发布说明靠手动贴'], undefined, 'c3'),
        row('reorder', ['打开各独立产品不再登录'], ['打开各独立产品不再登录'], 'c4'),
        ...(many
          ? [
              row('add', undefined, ['每项新能力都有智能体能照着走通的使用说明'], 'c_new2'),
              row('edit', ['发布达到门槛后自动推进'], ['发布达到门槛后点一次，推进到完成或退回']),
              row('remove', ['旧设置页再保留一段时间']),
            ]
          : []),
      ]
  return [
    {
      id: 'cc_mock1', kind: 'criteria_change', status: 'pending', question: '修改这个会话的达成条件？', options: ['同意修改', '不同意'], optionCodes: ['criteria_change.agree', 'criteria_change.reject'],
      context: en ? 'Last night’s review showed three criteria overlap, and two are too vague to check. I merged them and added the page check we agreed on.' : '昨晚复核发现有三条条件互相重叠、两条写得太虚没法检查，我合并了它们，并把我们说好的逐页检查补了进来。',
      sessionId: 's_qx_main', machineId: 'PC-B', sessionTitle: en ? 'Qianxian host' : '牵线主持', asker: { kind: 'session', name: en ? 'claude · Qianxian' : 'claude · 牵线' },
      createdAt: agoIso(7), expiresAt: new Date(Date.now() + 6 * 24 * 3600_000).toISOString(),
      criteria: { actionId: 't_qx', codename: en ? 'Qianxian' : '牵线', criteriaRev: 4, reason: en ? 'Last night’s review showed three criteria overlap.' : '昨晚复核发现有三条条件互相重叠。', changes },
    },
  ]
}

// 云鸢自拟的封闭决策卡（选项按码出话；视觉门 / 支给用户看用）：?mockChoices=1 时在「等你决定」里多给五类卡各一张，
// 另有一张智能体自己发的卡（没有 optionCodes，选项照原文显示）。库里存的选项永远是中文原文（与 relay 一致），语言只影响显示。
// 与 relay 的码表同一份对应：前缀 → [码, 存库原文]。
// i18n-allow-block: 只在 mock 分支使用的示例卡，生产构建会摇掉；存库原文本来就是中文
const MOCK_RELAY_CHOICES: Record<string, [string, string][]> = {
  ap_: [['approval.approve', '同意'], ['approval.decline', '不同意']],
  av_retro_: [['force_end.keep_open', '先不结束'], ['force_end.force', '强制结束']],
  av_drop_: [['criterion_drop.keep', '继续保留'], ['criterion_drop.drop', '放弃这条']],
  av_intake_: [['intake.decline', '这次不做'], ['intake.continue', '继续安排']],
  cc_: [['criteria_change.agree', '同意修改'], ['criteria_change.reject', '不同意']],
  av_reopen_: [['intake_reopen.reopen', '重新分拣'], ['intake_reopen.keep', '先不改']],
  av_dexp_: [['dossier_expand.cleanup', '先清理'], ['dossier_expand.approve', '加大']],
}
function mockChoiceFamily(id: string): [string, string][] | null {
  const prefix = Object.keys(MOCK_RELAY_CHOICES).find((p) => id.startsWith(p))
  return prefix ? MOCK_RELAY_CHOICES[prefix] : null
}
function mockChoiceCard(id: string, family: [string, string][], question: string, extra: Partial<DecisionView> = {}): DecisionView {
  return {
    id, status: 'pending', question, options: family.map((c) => c[1]), optionCodes: family.map((c) => c[0]),
    sessionId: 's_lead', machineId: 'PC-B', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(3), ...extra,
  }
}
// ?dossier=（仅 dev）：主持请你加大「牵线」会话档案的那张卡，占用最多的文件取自示例。
function seedDossierExpandCards(): DecisionView[] {
  if (!config.dossierMock) return []
  const u = mockDossierUsage()
  if (!u.nextLimitBytes) return []
  const en = locale.value === 'en'
  const MIB = 1 << 20
  return [{
    ...mockChoiceCard('av_dexp_mock', MOCK_RELAY_CHOICES.av_dexp_, 'server fallback', { createdAt: agoIso(3), expiresAt: new Date(Date.now() + 7 * 86400_000).toISOString() }),
    kind: 'dossier_expand',
    dossierExpand: {
      actionId: 't_qx', codename: en ? 'Qianxian' : '牵线', usedBytes: u.usedBytes, limitBytes: u.limitBytes, nextLimitBytes: u.nextLimitBytes, round: 0,
      largest: [
        { path: '报告/QX/证据/窄屏截图-全量.zip', bytes: 52 * MIB, versions: 1 },
        { path: '报告/QX/证据/回放日志.txt', bytes: 31 * MIB, versions: 4 },
        { path: '报告/QX/证据/首屏录屏.mp4', bytes: 24 * MIB, versions: 1 },
        { path: '报告/QX/证据/对比图.png', bytes: 9 * MIB, versions: 2 },
        { path: '报告/QX/证据/性能采样.json', bytes: 3 * MIB, versions: 1 },
      ],
      moreFiles: 7,
      reason: en ? 'Screenshots from the narrow-screen pass are about to be added.' : '窄屏那一轮的截图马上要补进来。',
    },
  }]
}
function seedChoiceCards(): DecisionView[] {
  if (typeof location === 'undefined' || new URLSearchParams(location.search).get('mockChoices') !== '1') return []
  const en = locale.value === 'en'
  const c = agentLoopCopy()
  const cc = seedCriteriaDecisions('applied')[0]
  return [
    {
      ...mockChoiceCard('ap_mock_choice', MOCK_RELAY_CHOICES.ap_, 'server fallback', { createdAt: agoIso(2), expiresAt: new Date(Date.now() + 110 * 60_000).toISOString() }),
      approval: { kind: 'start_member', actionId: 't_login', actionTitle: c.taskLogin, machine: 'PC-B', agent: 'codex', goal: c.g1, running: 4, max: 4 },
    },
    mockChoiceCard('av_retro_mock_choice', MOCK_RELAY_CHOICES['av_retro_'], en ? 'End this session now without a review?' : '不做复盘，现在就结束这场会话吗？', { createdAt: agoIso(4) }),
    mockChoiceCard('av_drop_mock_choice', MOCK_RELAY_CHOICES['av_drop_'], en ? 'Drop the criterion “Every page passes the narrow-screen check”?' : '要放弃达成条件「每个页面都通过窄屏检查」吗？', { createdAt: agoIso(5) }),
    mockChoiceCard('av_intake_mock_choice', MOCK_RELAY_CHOICES['av_intake_'], en ? 'Skip the new request “Add an export button” this time?' : '新增的要求「加一个导出按钮」这次先不做吗？', { createdAt: agoIso(6) }),
    { ...cc, id: 'cc_mock_choice', createdAt: agoIso(7) },
    {
      id: 'dec_mock_agent_choice', status: 'pending', question: en ? 'Which branch should the fix go to?' : '这个修复要提到哪条分支？', options: ['release/v0.27.1', 'main'],
      sessionId: 's_lead', machineId: 'PC-B', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(8),
    },
  ]
}
// i18n-allow-block-end

// ?decisionKinds=1（仅 dev）：再加一张改条件、一张发布请求、一张这一版不认得的种类。
function seedKindsDecisions(): DecisionView[] {
  const en = locale.value === 'en'
  return [
    ...seedCriteriaDecisions('applied'),
    {
      id: 'rlc_mock_1', kind: 'release', status: 'pending', question: '', asker: { kind: 'agent', name: '' }, createdAt: agoIso(3),
      release: { ask: 'confirm', runId: 'r_mock_1', product: 'kite', displayName: en ? 'Kite' : '云鸢', version: 'v0.22.0' },
    },
    ...seedCriteriaDecisions('unknown'),
    {
      id: 'sv_mock_1', kind: 'server_access', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(2), expiresAt: new Date(Date.now() + 28 * 60_000).toISOString(),
      sessionTitle: en ? 'Fix the login timeout' : '修复登录超时', serverAccess: { action: 'command', detail: '', serverId: 'srv_mock_prod', serverName: en ? 'Production East' : '生产-华东', command: 'systemctl status nginx', cwd: '/var/www', commandDigest: 'sha256:mock' },
    },
    {
      id: 'sv_mock_2', kind: 'server_access', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(2), expiresAt: new Date(Date.now() + 28 * 60_000).toISOString(),
      sessionTitle: en ? 'Fix the login timeout' : '修复登录超时', serverAccess: { action: 'set_mode', detail: 'full', serverId: 'srv_mock_prod', serverName: en ? 'Production East' : '生产-华东', command: '', cwd: '', commandDigest: 'sha256:mock' },
    },
    {
      id: 'sv_mock_3', kind: 'server_access', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(2), expiresAt: new Date(Date.now() + 28 * 60_000).toISOString(),
      sessionTitle: en ? 'Fix the login timeout' : '修复登录超时', serverAccess: { action: 'convert', detail: 'to_server', serverId: 'srv_mock_prod', serverName: en ? 'Production East' : '生产-华东', command: '', cwd: '', commandDigest: 'sha256:mock' },
    },
    {
      id: 'sv_mock_4', kind: 'server_access', status: 'pending', question: '', asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(2), expiresAt: new Date(Date.now() + 28 * 60_000).toISOString(),
      sessionTitle: en ? 'Fix the login timeout' : '修复登录超时', serverAccess: { action: 'rescue', detail: '', serverId: 'srv_mock_prod', serverName: en ? 'Production East' : '生产-华东', command: '', cwd: '', commandDigest: 'sha256:mock' },
    },
  ]
}
// i18n-allow-block-end

// 密钥请求卡（kind=secret，视觉门 / 支给用户看用）：?mockSecrets=1 时在「等你决定」里多给几张——
// 新密钥（交给会话）、外部智能体想更换值（只保存、有同名提醒）、删除提议，以及一张时间已到的（显示已过期）。
// 点「去粘贴」打开的粘贴框里是密钥保管应用的嵌入页，本机没有密钥保管应用，8 秒后出退路。
// i18n-allow-block: 只在 mock 分支使用的示例请求，生产构建会摇掉
function seedSecretCards(): DecisionView[] {
  if (typeof location === 'undefined' || new URLSearchParams(location.search).get('mockSecrets') !== '1') return []
  const en = locale.value === 'en'
  const card = (id: string, minutes: number, left: number, secret: NonNullable<DecisionView['secret']>, extra: Partial<DecisionView> = {}): DecisionView => ({
    id, kind: 'secret', status: 'pending', question: secret.name, asker: { kind: secret.source.externalAgentName ? 'agent' : 'session', name: secret.source.sessionName },
    createdAt: agoIso(minutes), expiresAt: new Date(Date.now() + left * 60_000).toISOString(), secret, ...extra,
  })
  return [
    card('sr_mock_p1', 4, 26, {
      kind: 'provide', cardStatus: 'pending', name: en ? 'Cloudflare deploy token' : 'Cloudflare 发布令牌', purpose: en ? 'Deploy the website to the edge' : '部署官网到边缘节点',
      environment: 'prod', envVar: 'CLOUDFLARE_API_TOKEN', deliver: true, source: { sessionId: 's-mock-1', sessionName: en ? 'Website release' : '官网发布', machine: 'ubuntu' },
    }, { sessionId: 's-mock-1', machineId: 'ubuntu' }),
    card('sr_mock_p2', 9, 41, {
      kind: 'rotate', cardStatus: 'pending', name: en ? 'Stripe test key' : 'Stripe 测试密钥', environment: 'test', deliver: false, sameNameElsewhere: true,
      source: { sessionName: '', externalAgentName: 'ci-bot' },
    }),
    card('sr_mock_p3', 15, 12, {
      kind: 'delete', cardStatus: 'pending', name: en ? 'GitHub Actions deploy key' : 'GitHub Actions 部署密钥', purpose: en ? 'No longer used since the pipeline moved' : '流水线迁移后不再使用',
      environment: 'prod', deliver: false, source: { sessionId: 's-mock-2', sessionName: en ? 'Pipeline cleanup' : '流水线清理', machine: 'mac' },
    }, { sessionId: 's-mock-2', machineId: 'mac' }),
    card('sr_mock_p5', 6, 34, {
      kind: 'provide', cardStatus: 'pending', name: en ? 'Cloudflare deploy token (saved)' : 'Cloudflare 发布令牌（已保存）', purpose: en ? 'Deploy the website to the edge' : '部署官网到边缘节点',
      environment: 'prod', envVar: 'CLOUDFLARE_API_TOKEN', deliver: true, usesSaved: true, sameNameElsewhere: true,
      source: { sessionId: 's-mock-1', sessionName: en ? 'Website release' : '官网发布', machine: 'ubuntu' },
    }, { sessionId: 's-mock-1', machineId: 'ubuntu' }),
    card('sr_mock_p4', 40, -1, {
      kind: 'provide', cardStatus: 'pending', name: en ? 'OpenAI dev key' : 'OpenAI 开发用', environment: 'dev', envVar: 'OPENAI_API_KEY', deliver: true,
      source: { sessionId: 's-mock-3', sessionName: en ? 'Prompt tuning' : '提示词调优', machine: 'ubuntu' },
    }, { sessionId: 's-mock-3', machineId: 'ubuntu' }),
  ]
}
// i18n-allow-block-end

let mockDecisions: DecisionView[] | null = null
function seedDecisions(): DecisionView[] {
  if (config.overviewMock.cc) return seedCriteriaDecisions(config.overviewMock.cc)
  if (agentLoopMode() === 'empty') return []
  const c = agentLoopCopy()
  // 视觉门「多条时的滚动」：sessionStorage kite.validation.agentloop=many 时多给几件长问题。
  const extra: DecisionView[] =
    agentLoopMode() === 'many'
      ? Array.from({ length: 7 }, (_, i) => ({
          id: `dec_mock_many_${i + 1}`,
          status: 'pending' as const,
          question: `${c.q2}（${i + 1}）`.repeat(i % 3 === 0 ? 2 : 1),
          options: i % 2 === 0 ? c.o1 : undefined,
          context: i % 2 === 1 ? c.c2 : undefined,
          asker: { kind: 'agent' as const, name: c.remoteAgent },
          goal: c.goal2,
          createdAt: agoIso(20 + i),
        }))
      : []
  // 视觉门：?mockApproval=1 时多给两件「同意才执行」的决定（主对话想开成员 / 想调高同时路数）。
  const approvals: DecisionView[] =
    typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockApproval') === '1'
      ? [
          {
            id: 'ap_mock_start', status: 'pending', question: 'server fallback', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'], sessionId: 's_lead', machineId: 'PC-B',
            asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(2), expiresAt: new Date(Date.now() + 110 * 60_000).toISOString(),
            approval: { kind: 'start_member', actionId: 't_login', actionTitle: c.taskLogin, machine: 'PC-B', agent: 'codex', goal: c.g1, running: 4, max: 4 },
          },
          {
            id: 'ap_mock_raise', status: 'pending', question: 'server fallback', options: ['同意', '不同意'], optionCodes: ['approval.approve', 'approval.decline'], sessionId: 's_lead', machineId: 'PC-B',
            asker: { kind: 'session', name: 'Claude Code' }, createdAt: agoIso(5), expiresAt: new Date(Date.now() + 100 * 60_000).toISOString(),
            approval: { kind: 'raise_concurrency', actionId: 't_login', actionTitle: c.taskLogin, running: 10, max: 10, to: 14 },
          },
        ]
      : []
  // ?decisionKinds=1（仅 dev）：几种不常见的卡放在一起看。
  const kinds = typeof location !== 'undefined' && new URLSearchParams(location.search).get('decisionKinds') === '1' ? seedKindsDecisions() : []
  // ?ov=（行动概览示例）：主持为等你的待办发的决策卡，分路行上的小入口点开就落到这里。
  const ovCards: DecisionView[] = config.overviewMock.scene
    ? overviewDecisionSeeds(config.overviewMock.scene, locale.value === 'en' ? 'en' : 'zh').map((d) => ({
        id: d.id, status: 'pending' as const, question: d.question, sessionId: 's_qx_main', taskId: 't_qx', machineId: 'PC-B', sessionTitle: 'claude · 牵线',
        asker: { kind: 'session' as const, name: 'Claude Code' }, createdAt: d.createdAt,
      }))
    : []
  return [
    ...ovCards,
    ...approvals,
    ...seedDossierExpandCards(),
    ...seedChoiceCards(),
    ...extra,
    ...seedSecretCards(),
    ...(pluginMockData().decisions?.() ?? []),
    ...kinds,
    {
      id: 'dec_mock_1',
      status: 'pending',
      question: c.q1,
      options: c.o1,
      sessionId: 's_lead',
      machineId: 'PC-B',
      sessionTitle: c.leadTitle,
      asker: { kind: 'session', name: 'Claude Code' },
      createdAt: agoIso(6),
    },
    {
      id: 'dec_mock_2',
      status: 'pending',
      question: c.q2,
      context: c.c2,
      asker: { kind: 'agent', name: c.remoteAgent },
      goal: c.goal2,
      createdAt: agoIso(12),
      expiresAt: new Date(Date.now() + 50 * 60_000).toISOString(),
    },
  ]
}

function mockDelay<T>(v: T, ms = 150): Promise<T> {
  return new Promise((r) => setTimeout(() => r(v), ms))
}

// ── 想请你看一眼的页面（kind=view，与真接口同形）──
//
// ?inbox= 决定给几件：不带 = 2 件；decisions = 没有页面；views = 3 件；mixed = 4 件；many = 7 件；focus = 1 件、评审重点满额（8 条）且每条都很长；
// legacy = 对端是旧版本（响应不带 kinds，网页只剩提问，页面类降级）。
// 验收口（sessionStorage 'kite.validation.viewOpen'）：slow = 打开要等很久（看「打开中」）、busy = 别处正在打开、
// gone = 已经过期、forbidden = 没有权限、traffic = 流量用完。只在 dev 的 mock 分支存在。
// i18n-allow-block: 只在 mock 分支使用的示例请求，生产构建会摇掉
function viewsLegacy(): boolean {
  if (config.mockInbox === 'legacy') return true
  try {
    return sessionStorage.getItem('kite.validation.viewsLegacy') === '1'
  } catch {
    return false
  }
}
function mockViewOpenMode(): string {
  try {
    return sessionStorage.getItem('kite.validation.viewOpen') ?? ''
  } catch {
    return ''
  }
}
function viewDecision(id: string, row: { machine: string; agent: string; title: string; port: number; path: string; note?: string; focus?: ReviewFocus; minutes: number }, extra: Partial<DecisionView> = {}): DecisionView {
  return {
    id, kind: 'view', status: 'pending', question: row.title, asker: { kind: 'session', name: row.agent },
    machineId: row.machine, createdAt: agoIso(row.minutes), expiresAt: new Date(Date.now() + (24 * 60 - row.minutes) * 60_000).toISOString(),
    view: { port: row.port, path: row.path, title: row.title, note: row.note || undefined, reviewFocus: row.focus, machineId: row.machine, machineLabel: row.machine, agent: row.agent, revision: 1 },
    ...extra,
  }
}
let mockViews: DecisionView[] | null = null
function seedViews(): DecisionView[] {
  const inbox = config.mockInbox
  if (inbox === 'decisions' || viewsLegacy()) return []
  const en = locale.value === 'en'
  const rows = en
    ? [
        { machine: 'ubuntu', agent: 'claude', title: 'Settings redesign', port: 5173, path: '/settings', note: 'Check the spacing and the selected state in the left column', focus: { items: [{ text: 'Spacing and selected state in the left column', path: '/settings' }, { text: 'Switch to dark mode: is the divider line still visible', path: '/settings?theme=dark' }, { text: 'Narrow screen: do the tabs wrap or get cut off' }] }, minutes: 2 },
        { machine: 'mac', agent: 'codex', title: 'Spec preview', port: 8765, path: '/product/spec/main.html', note: 'Review the layout of chapter three in the draft', focus: { items: [{ text: 'Chapter three: do the tables fit the page width' }, { text: 'Headings: is the level order consistent' }] }, minutes: 9 },
        { machine: 'ubuntu', agent: 'claude', title: 'Checkout page', port: 3000, path: '/checkout', note: 'The coupon block is done, take a look', minutes: 26 },
        { machine: 'PC-B', agent: 'opencode', title: 'Volume slider', port: 5441, path: '/devices', minutes: 70 },
        { machine: 'ubuntu', agent: 'claude', title: 'Login page dark mode', port: 5174, path: '/login', note: 'Compare the button contrast in dark mode', minutes: 95 },
        { machine: 'mac', agent: 'codex', title: 'Report export', port: 4000, path: '/reports/weekly', note: 'Check that the table header stays put when scrolling', minutes: 130 },
        { machine: 'PC-B', agent: 'claude', title: 'Onboarding video', port: 5311, path: '/welcome', minutes: 180 },
      ]
    : [
        { machine: 'ubuntu', agent: 'claude', title: '设置页改版', port: 5173, path: '/settings', note: '看一下左栏的间距和选中态', focus: { items: [{ text: '左栏的间距和选中态', path: '/settings' }, { text: '切到深色：分隔线还看不看得见', path: '/settings?theme=dark' }, { text: '窄屏下标签会不会换行或被截断' }] }, minutes: 2 },
        { machine: 'mac', agent: 'codex', title: '规格预览', port: 8765, path: '/product/spec/main.html', note: '审核规格草稿第三章的排版', focus: { items: [{ text: '第三章：表格有没有超出页宽' }, { text: '各级标题的层级顺序是否一致' }] }, minutes: 9 },
        { machine: 'ubuntu', agent: 'claude', title: '结算页', port: 3000, path: '/checkout', note: '优惠券那块改完了，看一眼', minutes: 26 },
        { machine: 'PC-B', agent: 'opencode', title: '音量滑条', port: 5441, path: '/devices', minutes: 70 },
        { machine: 'ubuntu', agent: 'claude', title: '登录页深色模式', port: 5174, path: '/login', note: '对比一下深色下按钮的对比度', minutes: 95 },
        { machine: 'mac', agent: 'codex', title: '报表导出', port: 4000, path: '/reports/weekly', note: '滚动时表头是否固定住', minutes: 130 },
        { machine: 'PC-B', agent: 'claude', title: '新手引导视频', port: 5311, path: '/welcome', minutes: 180 },
      ]
  const n = !inbox ? 2 : inbox === 'many' ? 7 : inbox === 'views' ? 3 : 4
  const longFocus = en
    ? { machine: 'ubuntu', agent: 'claude', title: 'Order management rebuild', port: 5173, path: '/orders', note: 'The order list, refund flow and export are all rebuilt: please go through them in this order', focus: { items: [
        { text: 'The first column of the order list is sorted by order time, newest first, and stays that way after changing the page size or the filter', path: '/orders?sort=time' },
        { text: 'Refunded orders show 0.00 in the amount column instead of a blank cell, and the amount column stays right-aligned at every width', path: '/orders?status=refunded&page=2' },
        { text: 'On a narrow screen the table scrolls sideways inside its own box and never pushes the whole page wider than the screen' },
        { text: 'The export button is disabled while an export is running and the progress text never overlaps the button label in either language', path: '/orders/export' },
        { text: 'The empty state for a filter with no results explains how to clear the filter and the clear button is reachable by keyboard', path: '/orders?status=none' },
        { text: 'Dark mode: the row hover colour, the selected row colour and the divider lines are all clearly different from each other' },
        { text: 'The order detail drawer closes with Escape and returns focus to the row that opened it', path: '/orders/A-1003' },
        { text: 'Switching the language while the drawer is open keeps the scroll position and does not reload the list' },
      ] }, minutes: 3 }
    : { machine: 'ubuntu', agent: 'claude', title: '订单管理改版', port: 5173, path: '/orders', note: '订单列表、退款流程和导出都重做了，请按下面的顺序过一遍', focus: { items: [
        { text: '订单列表第一列按下单时间倒序排，换每页条数或换筛选条件之后仍然保持倒序', path: '/orders?sort=time' },
        { text: '退款单的金额列显示 0.00 而不是空白，金额列在任何宽度下都保持右对齐', path: '/orders?status=refunded&page=2' },
        { text: '窄屏下表格在自己的框里横向滚动，不会把整个页面撑得比屏幕还宽' },
        { text: '导出进行中按钮置灰，进度文字在中英文下都不会盖住按钮上的字', path: '/orders/export' },
        { text: '筛选没有结果时的空状态要说明怎么清掉筛选条件，清除按钮用键盘也够得着', path: '/orders?status=none' },
        { text: '深色模式下：行悬停色、选中行颜色、分隔线三者之间要能明显区分开' },
        { text: '订单详情抽屉按 Esc 能关，关掉后焦点回到打开它的那一行', path: '/orders/A-1003' },
        { text: '抽屉打开时切换语言，滚动位置保持不动，列表也不重新加载' },
      ] }, minutes: 3 }
  const live = inbox === 'focus'
    ? [viewDecision('vw_mock_focus', longFocus)]
    : rows.slice(0, n).map((r, i) => viewDecision(`vw_mock_${i + 1}`, r))
  const done = en
    ? [
        viewDecision('vw_mock_end_1', { machine: 'mac', agent: 'claude', title: 'Home page motion', port: 5173, path: '/', note: 'Check the pacing of the motion', minutes: 300 }, { status: 'answered', answeredAt: agoIso(240), answeredBy: 'user' }),
        viewDecision('vw_mock_end_2', { machine: 'mac', agent: 'codex', title: 'Reports page', port: 4000, path: '/reports', minutes: 26 * 60 }, { status: 'withdrawn', withdrawnBy: 'user', resolvedAt: agoIso(25 * 60) }),
        viewDecision('vw_mock_end_3', { machine: 'ubuntu', agent: 'claude', title: 'Pricing table', port: 5180, path: '/pricing', minutes: 25 * 60 }, { status: 'expired', resolvedAt: agoIso(60) }),
        viewDecision('vw_mock_end_4', { machine: 'mac', agent: 'codex', title: 'Invoice list', port: 4100, path: '/invoices', minutes: 8 * 60 }, { status: 'withdrawn', withdrawnBy: 'asker', resolvedAt: agoIso(7 * 60) }),
      ]
    : [
        viewDecision('vw_mock_end_1', { machine: 'mac', agent: 'claude', title: '首页动效', port: 5173, path: '/', note: '看动效节奏', minutes: 300 }, { status: 'answered', answeredAt: agoIso(240), answeredBy: 'user' }),
        viewDecision('vw_mock_end_2', { machine: 'mac', agent: 'codex', title: '报表页', port: 4000, path: '/reports', minutes: 26 * 60 }, { status: 'withdrawn', withdrawnBy: 'user', resolvedAt: agoIso(25 * 60) }),
        viewDecision('vw_mock_end_3', { machine: 'ubuntu', agent: 'claude', title: '价格表', port: 5180, path: '/pricing', minutes: 25 * 60 }, { status: 'expired', resolvedAt: agoIso(60) }),
        viewDecision('vw_mock_end_4', { machine: 'mac', agent: 'codex', title: '发票列表', port: 4100, path: '/invoices', minutes: 8 * 60 }, { status: 'withdrawn', withdrawnBy: 'asker', resolvedAt: agoIso(7 * 60) }),
      ]
  return [...live, ...done]
}
// i18n-allow-block-end

function viewApiError(code: string, status: number, reason = ''): Promise<never> {
  return Promise.reject(new DecisionApiError(code, status, reason))
}

// api/decisions.ts 在 dev mock 下改走这里（与真接口同形：只回 DecisionView 或抛带码的错误）。
export const mockDecisionsApi = {
  list(status: 'pending' | 'all'): Promise<DecisionView[]> {
    if (!mockPersonalFeed()) return mockDelay([]) // 团队版不喂个人版的待决项
    if (agentLoopMode() === 'fail') return Promise.reject(new DecisionApiError('network', 0))
    mockDecisions ??= seedDecisions()
    // 密钥填写卡（?mockGates=keyFill）放在这一份里：卡里保存后，填写卡按真接口一样回读 /decisions?status=all 翻成已完成。
    const out = [...mockDecisions, ...mockAgentKeyCards(), ...mockBotConfirmCards()].filter((d) => status === 'all' || d.status === 'pending').map((d) => ({ ...d }))
    return mockDelay(out)
  },
  async listInbox(status: 'pending' | 'all'): Promise<{ decisions: DecisionView[]; viewsSupported: boolean; accessComplete: boolean; unavailableSources: string[] }> {
    if (!mockPersonalFeed()) return { decisions: [], viewsSupported: true, accessComplete: true, unavailableSources: [] }
    const asks = await mockDecisionsApi.list(status)
    if (viewsLegacy()) return { decisions: asks, viewsSupported: false, accessComplete: false, unavailableSources: [] }
    mockViews ??= seedViews()
    const views = mockViews.filter((d) => status === 'all' || d.status === 'pending').map((d) => ({ ...d, view: d.view && { ...d.view } }))
    const actionAsks = mockActionAskDecisions()
    const workflows = status === 'pending' ? await (await import('./workflowMock')).mockWorkflowApi.decisions() : []
    // 授权类卡（?access=）：终态与真 relay 一样以不带原文的帧推回 store。
    const { mockAccessApi } = await import('./accessDecisionMock')
    const { useDecisionsStore } = await import('../stores/decisions')
    const store = useDecisionsStore()
    mockAccessApi.setFrameSink((d) => store.applyUpdate(d))
    // 视觉门用（仅 dev mock）：页面里把一张卡当作 decision.updated 帧推进来，量它出现前后其它卡有没有被挤动；推进来的卡也能答。
    if (typeof window !== 'undefined')
      (window as unknown as { __KITE_MOCK_PUSH_DECISION__?: (d: DecisionView) => void }).__KITE_MOCK_PUSH_DECISION__ = (d) => {
        if (!mockDecisions?.some((x) => x.id === d.id)) mockDecisions?.push({ ...d })
        store.applyUpdate(d)
      }
    const access = mockAccessApi.list(status)
    const identity = config.mockIdentity ? (await import('./machineIdentityMock')).mockIdentityApi.cards().filter((d) => status === 'all' || d.status === 'pending') : []
    const mcpCards = config.mockMcpCards ? (await import('./mcpServicesMock')).mockMcp.cards().filter((d) => status === 'all' || d.status === 'pending') : []
    const plans = [...mockPlanCards(), ...(pluginMockData().inboxCards?.() ?? [])].filter((d) => status === 'all' || d.status === 'pending')
    return { decisions: [...asks, ...views, ...actionAsks, ...workflows, ...access, ...identity, ...mcpCards, ...plans], viewsSupported: true, accessComplete: true, unavailableSources: mockUnavailableSources() }
  },
  async retry(id: string): Promise<DecisionView | null> {
    mockDecisions ??= seedDecisions()
    const d = mockDecisions.find((x) => x.id === id)
    if (!d?.approval?.outcome?.retryable) throw new DecisionApiError('decision_not_retryable', 409)
    d.approval = { ...d.approval, outcome: { status: 'applied' } }
    return mockDelay({ ...d })
  },
  listEnded() {
    if (!mockPersonalFeed()) return mockDelay([])
    mockViews ??= seedViews()
    const out = mockViews.filter((d) => d.status !== 'pending' && d.view).map((d) => {
      const v = d.view!
      return {
        id: d.id, machineId: v.machineId, machineLabel: v.machineLabel || v.machineId, agent: v.agent, port: v.port, path: v.path, title: v.title,
        note: v.note, createdAt: d.createdAt, handledAt: d.answeredAt || d.resolvedAt,
        outcome: (d.status === 'answered' ? 'opened' : d.status === 'expired' ? 'expired' : d.withdrawnBy === 'asker' ? 'withdrawn' : 'ignored') as 'opened' | 'ignored' | 'withdrawn' | 'expired',
      }
    })
    return mockDelay(out)
  },
  async open(id: string, path?: string) {
    mockViews ??= seedViews()
    const v = mockViews.find((x) => x.id === id)
    const mode = mockViewOpenMode()
    if (mode === 'slow') await mockDelay(0, 600_000)
    if (!v) return viewApiError('not_found', 404)
    if (mode === 'busy') return viewApiError('view.busy', 409)
    if (mode === 'forbidden') return viewApiError('forbidden', 403)
    if (mode === 'traffic') return viewApiError('tunnel.traffic_limit', 402)
    if (mode === 'gone' || v.status === 'expired') return viewApiError('view.gone', 410, 'expired')
    if (v.status === 'withdrawn') return viewApiError('view.gone', 410, 'withdrawn')
    const already = v.status === 'answered'
    if (!already) Object.assign(v, { status: 'answered', answeredAt: new Date().toISOString(), answeredBy: 'user', answer: 'opened' })
    const page = v.view!
    const url = `https://kite-debug-mock${page.port}.example.com`
    const now = Date.now()
    const tunnel = {
      id: `mock-${page.port}`, machineId: page.machineId, machineLabel: page.machineLabel, port: page.port, title: page.title, path: page.path, agent: page.agent,
      url, openUrl: url + (page.path ?? ''), enterUrl: `${url}/__kite/enter?t=mock${path || page.path ? `&next=${encodeURIComponent(path || page.path || '')}` : ''}`,
      createdAt: new Date(now).toISOString(), expiresAt: new Date(now + 2 * 3600_000).toISOString(),
    }
    return mockDelay({ decision: { ...v }, tunnel, already })
  },
  /** 展示回报的回声：与 relay 一样，首次写下 surfacedAt（revision 不变）再广播最新的一条。 */
  async surface(id: string): Promise<DecisionView | null> {
    mockViews ??= seedViews()
    const v = mockViews.find((x) => x.id === id)
    if (!v || v.status !== 'pending') return null
    if (!v.surfacedAt) v.surfacedAt = new Date().toISOString()
    return mockDelay({ ...v, view: v.view && { ...v.view } }, 50)
  },
  async answer(id: string, answer: string): Promise<DecisionView> {
    if (id.startsWith('mc_') || id.startsWith('sk_')) return mockDelay(await (await import('./mcpServicesMock')).mockMcp.answerCard(id, answer))
    if (id.startsWith('aq_')) {
      const done = mockAnswerActionAsk(id, answer)
      if (!done) throw new DecisionApiError('decision_not_pending', 409)
      return mockDelay(done)
    }
    mockDecisions ??= seedDecisions()
    const d = mockDecisions.find((x) => x.id === id)
    if (!d) return Promise.reject(new DecisionApiError('decision_not_found', 404))
    if (d.status !== 'pending') return Promise.reject(new DecisionApiError('decision_not_pending', 409, '', { ...d }))
    // 与服务端一致：封闭卡的答复收码或旧中文原文，库里存原文、视图另带 answerCode；封闭卡收到别的文字回 400。
    const family = d.optionCodes?.length ? mockChoiceFamily(d.id) : null
    let stored = answer
    let answerCode: string | undefined
    if (family) {
      const hit = family.find(([code, label]) => answer === code || answer === label)
      if (!hit && !d.id.startsWith('cc_')) return Promise.reject(new DecisionApiError('decision_choice_invalid', 400))
      if (hit) [answerCode, stored] = hit
    }
    Object.assign(d, { status: 'answered', answer: stored, ...(answerCode ? { answerCode } : {}), answeredAt: new Date().toISOString(), answeredBy: 'user' })
    if (d.kind === 'dossier_expand' && answerCode === 'dossier_expand.approve') mockExpandDossier()
    if (d.kind === 'criteria_change' && d.criteria) {
      // 与服务端一致：答复恰为第一个选项才应用；?cc=stale 时模拟「申请之后条件被改过」。
      const agree = stored === d.options?.[0]
      const outcome = !agree ? 'rejected' : config.overviewMock.cc === 'stale' ? 'stale' : 'applied'
      d.criteria = { ...d.criteria, outcome }
      if (outcome === 'applied') applyCriteriaProposal(d.id, d.criteria.changes)
    }
    return mockDelay({ ...d, criteria: d.criteria && { ...d.criteria } })
  },
  dismiss(id: string): Promise<DecisionView> {
    mockViews ??= seedViews()
    const v = mockViews.find((x) => x.id === id)
    if (v) {
      if (v.status !== 'pending') return Promise.reject(new DecisionApiError('decision_not_pending', 409))
      Object.assign(v, { status: 'withdrawn', withdrawnBy: 'user', resolvedAt: new Date().toISOString() })
      return mockDelay({ ...v })
    }
    mockDecisions ??= seedDecisions()
    const d = mockDecisions.find((x) => x.id === id)
    if (!d) return Promise.reject(new DecisionApiError('decision_not_found', 404))
    if (d.status !== 'pending') return Promise.reject(new DecisionApiError('decision_not_pending', 409))
    d.status = 'withdrawn'
    return mockDelay({ ...d })
  },
}


// ── 陪同行动（任务 → 主对话 → 任务对话）与交接的 mock ──────────────────────────────────
// 交接 / 新建陪同行动直接改机群快照里的会话（与 relay 推来的新快照同形）；
// ?migrate=1：6 秒后让「我的会话」里的 s_demo2 派出一个任务对话，看它自动升为主对话、迁进行动。
let mockSeq = 0
const MOCK_SCREEN: Record<'zh' | 'en', string[]> = {
  zh: [
    '\x1b[1m✻ Claude Code\x1b[0m',
    '',
    '\x1b[2m> \x1b[0m先把登录页的校验和样式拆成两个任务对话，我这边盯着整体进度。',
    '',
    '\x1b[36m●\x1b[0m 已派出「把登录页的表单校验改成提交时统一提示」（PC-A · codex）',
    '\x1b[36m●\x1b[0m 已派出「对齐登录页样式」（PC-B · claude）',
    '\x1b[36m●\x1b[0m 在后台等它们的进展…',
    '',
    '\x1b[2m────────────────────────────────────────────\x1b[0m',
    '\x1b[2m> \x1b[0m',
  ],
  en: [
    '\x1b[1m✻ Claude Code\x1b[0m',
    '',
    '\x1b[2m> \x1b[0mSplit the login validation and styling into two task conversations; I will keep an eye on the whole.',
    '',
    '\x1b[36m●\x1b[0m Started "Validate the login form once on submit" (PC-A · codex)',
    '\x1b[36m●\x1b[0m Started "Match the login page to the new design" (PC-B · claude)',
    '\x1b[36m●\x1b[0m Waiting for their updates in the background…',
    '',
    '\x1b[2m────────────────────────────────────────────\x1b[0m',
    '\x1b[2m> \x1b[0m',
  ],
}

async function stores() {
  const [{ useFleetStore }, { useSessionStore }] = await Promise.all([import('../stores/fleet'), import('../stores/session')])
  return { fleet: useFleetStore(), session: useSessionStore() }
}

function patchSessions(fleet: ReturnType<typeof useFleetStore>, fn: (list: Session[]) => Session[]) {
  fleet.sessions = fn(fleet.sessions.map((s) => ({ ...s })))
}
export const patchMockSessions = patchSessions

// 终端画面：mock 没有 daemon，选中一个任务里的会话时塞一屏示意字节，免得右栏一片黑。
export async function installMockTaskScreens() {
  const { watch } = await import('vue')
  const { fleet, session } = await stores()
  watch(
    () => fleet.selectedSessionId,
    (sid) => {
      const s = fleet.sessions.find((x) => x.id === sid)
      if (!sid || !s?.task || !s.tui) return
      setTimeout(() => {
        const lines = MOCK_SCREEN[locale.value === 'en' ? 'en' : 'zh']
        session.applyTermOutputBytes(sid, new TextEncoder().encode('\x1b[2J\x1b[H' + lines.join('\r\n')), ++mockSeq)
      }, 400)
    },
  )
  if (typeof location !== 'undefined' && new URLSearchParams(location.search).get('migrate') === '1') {
    setTimeout(() => {
      const zh = locale.value !== 'en'
      patchSessions(fleet, (list) => {
        const me = list.find((x) => x.id === 's_demo2')
        if (!me) return list
        const title = me.title?.trim() || (zh ? '更新 README 接入步骤' : 'Update README setup steps')
        me.task = { id: 't_readme', title, role: 'main' }
        me.tui = true
        me.context = { used: 38_000, window: 200_000, at: new Date().toISOString() }
        const now = new Date().toISOString()
        return [
          ...list,
          {
            id: 's_readme_w1',
            machineId: me.machineId,
            agent: 'codex',
            vendor: 'codex',
            workspace: me.workspace,
            title: 'codex · docs',
            tui: true,
            running: true,
            startedVia: 'mcp',
            dispatchedBy: { sessionId: me.id, name: title },
            task: { id: 't_readme', title, role: 'member' },
            goal: zh ? '把 Windows 的 PowerShell 一键命令也核对一遍' : 'Check the Windows PowerShell one-liner too',
            startedAt: now,
            updatedAt: now,
          },
        ]
      })
    }, 6000)
  }
}

const mockHandoffs: Record<string, TaskHandoffView[]> = {}

const endedTaskRecords = new Map<string, TaskRecordView>()
/** 改名 / 补代号（mock）：已结束行动的记录标题跟着变；返回此刻的记录（没有则 undefined）。 */
export function renameMockTaskRecord(taskId: string, title?: string): TaskRecordView | undefined {
  const r = endedTaskRecords.get(taskId)
  if (r && title !== undefined) r.title = title
  return r
}
// 历史里的三种真实形态（行动记录改版的视觉门）：十几个对话、三个对话、对话都已移除。
{
  const at = (min: number) => agoIso(60 * 30 - min)
  const en = locale.value === 'en'
  const tt = (zh: string, enText: string) => (en ? enText : zh)
  const big = Array.from({ length: 16 }, (_, i) => ({
    sessionId: `s_hw_${i}`, role: 'member', goal: en ? `Item ${i + 1}: check one step of the device firmware and Wi-Fi setup` : `第 ${i + 1} 项：核对设备固件与配网流程的一个环节`, machineName: i % 2 ? 'ubuntu' : 'studio-mac', agent: 'codex',
    startedAt: at(i < 10 ? 5 + i : 120 + i), endedAt: at(200 + i), running: false, removed: i < 3,
    lastNotice: { kind: 'done', text: i === 3
      ? tt('新版本已经上线，设备已换成正式固件。你方便时在设备上恢复出厂设置，然后按扫码连热点 → 填家里 Wi-Fi → 等配对码 → 在云鸢里绑定到你的账号这个顺序走一遍，回来说一声"开始测"即可。', 'The new version is live and the device now runs the release firmware. When convenient, factory-reset the device, then go through it in this order: scan the code to join its hotspot → enter your home Wi-Fi → wait for the pairing code → bind it to your account in Kite. Come back and say "start testing".')
      : i === 9 ? tt('授权页 https://app.example.com/agent-auth?code=ABCD-2345 已发给你，v0.14.16 的回滚包也留着', 'The authorization page https://app.example.com/agent-auth?code=ABCD-2345 has been sent to you, and the v0.14.16 rollback package is kept too')
      : tt(`第 ${i + 1} 项做完了，没有遗留`, `Item ${i + 1} is done with nothing left over`), at: at(190 + i) },
    archiveId: i === 3 ? 'ar_hw_3' : undefined,
  }))
  endedTaskRecords.set('t_hw', {
    id: 't_hw', title: tt('Codex 在桌面设备上的会话', 'Codex session on the desk device'), status: 'ended', endReason: 'done', createdAt: at(0), endedAt: at(234),
    summary: tt('两个版本都上线了，设备换成正式固件并完成配网。\n\n剩下的：等你在家里网络下实测一轮；授权页的配对码 24 小时内有效。', 'Both versions are live, and the device now runs the release firmware and is on Wi-Fi.\n\nWhat is left: a test round on your home network; the pairing code on the authorization page is valid for 24 hours.'),
    handoffs: [{ at: at(60), fromSessionId: 's_hw_m1', toSessionId: 's_hw_m2', by: 'user', briefSource: 'self', brief: tt('你现在是主对话。已定：先上线再换固件。', 'You are now the main conversation. Decided: go live first, then switch the firmware.') }],
    outputs: [{ kind: 'version', value: 'v0.15.0' }, { kind: 'version', value: 'v0.2.0' }, { kind: 'link', value: 'https://app.example.com/agent-auth?code=ABCD-2345' }, { kind: 'version', value: 'v0.14.16' }],
    members: [{ sessionId: 's_hw_m2', role: 'main', title: tt('Codex 在桌面设备上的会话', 'Codex session on the desk device'), machineName: 'ubuntu', agent: 'claude', startedAt: at(0), endedAt: at(234), running: false, removed: true }, ...big],
  })
  endedTaskRecords.set('t_projects', {
    id: 't_projects', title: 'claude · Projects', status: 'ended', endReason: 'sessions_ended', createdAt: at(300), endedAt: at(352), handoffs: [], outputs: [{ kind: 'path', value: 'docs/milestones/v0.16.0/README.md' }],
    members: [
      { sessionId: 's_pj_m', role: 'main', title: 'claude · Projects', machineName: 'ubuntu', agent: 'claude', startedAt: at(300), endedAt: at(352), running: false },
      { sessionId: 's_pj_1', role: 'member', goal: tt('整理里程碑待决项', 'Tidy open items in the milestone'), machineName: 'ubuntu', agent: 'codex', startedAt: at(305), endedAt: at(340), running: false, lastNotice: { kind: 'done', text: tt('已写进 docs/milestones/v0.16.0/README.md', 'Written into docs/milestones/v0.16.0/README.md'), at: at(339) } },
      { sessionId: 's_pj_2', role: 'member', goal: tt('核对生产存量', 'Check the production inventory'), machineName: 'ubuntu', agent: 'codex', startedAt: at(306), endedAt: at(350), running: false },
    ],
  })
  // 牵线 H-4：结束后在等机器上线才收起的对话——一个云鸢判为已结束、机器离线（可现在移除），一个挂起中的（只能等）。
  endedTaskRecords.set('t_offline', {
    id: 't_offline', title: tt('核对 Mac mini 上的配网脚本', 'Check the Wi-Fi setup script on the Mac mini'), status: 'ended', endReason: 'done', createdAt: at(380), endedAt: at(420), handoffs: [],
    summary: tt('脚本核对完了，两处小问题已修。', 'The script is checked and two small issues are fixed.'), outputs: [],
    members: [
      { sessionId: 's_of_m', role: 'main', title: tt('核对 Mac mini 上的配网脚本', 'Check the Wi-Fi setup script on the Mac mini'), machineName: 'ubuntu', agent: 'claude', startedAt: at(380), endedAt: at(420), running: false, removed: true },
      { sessionId: 's_of_1', role: 'member', goal: tt('在 Mac mini 上跑配网脚本', 'Run the Wi-Fi setup script on the Mac mini'), machineName: 'mac-mini', agent: 'codex', startedAt: at(385), endedAt: at(405), running: false, waitingOnline: true, removeNow: true, lastNotice: { kind: 'done', text: tt('脚本在 Mac mini 上跑通了。', 'The script runs on the Mac mini.'), at: at(404) } },
      { sessionId: 's_of_2', role: 'member', goal: tt('核对 Mac mini 的网络设置', 'Check the network settings on the Mac mini'), machineName: 'mac-mini', agent: 'codex', startedAt: at(386), running: false, waitingOnline: true },
    ],
  })
  // C29 视觉门：已结束的单纯会话，结束原因与收尾记录都是 Markdown（取自「打磨」收尾记录的形态）。
  endedTaskRecords.set('t_polish', {
    id: 't_polish', title: tt('打磨', 'Polish'), status: 'ended', endReason: 'done', createdAt: at(420), endedAt: at(470), handoffs: [], outputs: [],
    endNote: tt('**全部做完**，没有遗留项。\n\n- 页面都在 1568 与 390 两个宽度看过\n- 中英文案都核对过', '**All done**, nothing left over.\n\n- Every page was checked at 1568 and 390 wide\n- Chinese and English copy were both checked'),
    summary: tt('本轮打磨已收尾。\n\n收尾记录如下：\n\n# 打磨收尾记录\n\n## 做成了什么\n\n- **单纯会话**只留会话级操作\n  - 结束一步到位\n- **最近进展**挪到第一行\n\n## 还差什么\n\n- 等你在手机上看一眼', 'This round of polish is wrapped up.\n\nWrap-up notes:\n\n# Polish wrap-up\n\n## What got done\n\n- **Plain sessions** keep only session-level actions\n  - Ending takes one step\n- **Latest progress** moves to the first line\n\n## What is left\n\n- A quick look on your phone'),
    members: [{ sessionId: 's_pol_m', role: 'main', title: tt('打磨', 'Polish'), machineName: 'ubuntu', agent: 'claude', startedAt: at(420), endedAt: at(470), running: false }],
  })
  endedTaskRecords.set('t_empty', { id: 't_empty', title: tt('投放后新发现一个问题，没在这版修：转交里列的那三条没有跟着变成失败，因为情况不同', 'A problem found after rollout, not fixed in this version: the three handed-over items did not turn into failures, because the cases differ'), status: 'active', createdAt: at(400), handoffs: [], outputs: [], members: [] })
}
// ?mockEnd 在页面刚打开时读一次：之后路由会换掉地址栏的查询串。
// blocked = 条件没闭合 + 缺复盘；full = 档案满了只剩跳过一条路；update = 主对话那台电脑需要更新；
// expired = 第一次确认超时；waiting = 结束后有对话等电脑上线；down = 第一次取预览时服务连不上；reach = 预览之后主对话才收不到消息。
const mockEndScene = typeof location !== 'undefined' ? new URLSearchParams(location.search).get('mockEnd') : null
const mockEndTickets = new Map<string, { reason:string; note:string; close:string[]; summary?: string; force?: boolean }>()
interface MockEndState { items: EndCriterionItem[]; retro: 'missing' | 'full' | 'ok'; downOnce: boolean; expiredOnce: boolean; reachLost: boolean; version: number }
const mockEndStates = new Map<string, MockEndState>()
function mockEndState(taskId: string): MockEndState {
  let st = mockEndStates.get(taskId)
  if (!st) {
    const blocked = mockEndScene === 'blocked'
    st = {
      items: blocked ? [
        { id: 'crit_a', kind: 'local', title: '登录页在手机上能正常使用', state: 'active', progress: 40, version: 3, reason: 'criterion_unmet', actions: ['mark_met', 'drop', 'handoff'] },
        { id: 'robin:p1:m2:C3', kind: 'robin', title: '支付回调全部走新通道', projectId: 'p1', milestoneId: 'm2', code: 'C3', reason: 'criterion_unclosed', actions: ['view_source', 'remove_ref', 'recheck'] },
        { id: 'robin:p1:m2:C9', kind: 'robin', projectId: 'p1', milestoneId: 'm2', code: 'C9', reason: 'criterion_ref_missing', actions: ['remove_ref'] },
        { id: 'robin:p1:m3:C1', kind: 'robin', title: '灰度三天无报错', projectId: 'p1', milestoneId: 'm3', code: 'C1', reason: 'criterion_source_unavailable', actions: ['recheck'] },
      ] : [],
      retro: blocked ? 'missing' : mockEndScene === 'full' ? 'full' : 'ok',
      downOnce: mockEndScene === 'down', expiredOnce: mockEndScene === 'expired', reachLost: mockEndScene === 'reach', version: 0,
    }
    mockEndStates.set(taskId, st)
  }
  return st
}
function mockEndBlockers(st: MockEndState): EndBlocker[] {
  const out: EndBlocker[] = []
  if (st.items.length) out.push({ code: 'action_criteria_open', items: st.items, actions: ['recheck'] })
  if (st.retro === 'missing') out.push({ code: 'retro_required', path: '报告/复盘.md', missing: ['花费', '派活策略评估'], actions: ['open_retro', 'ask_main_write_retro', 'recheck'] })
  if (st.retro === 'full') out.push({ code: 'retro_dossier_full', actions: ['recheck'] })
  return out
}
function mockMainReach(): MainReach {
  if (mockEndScene === 'update' || mockEndScene === 'pending') return { canAsk: false, reason: 'main_update_required', machineId: 'm_ws', machineName: 'Workstation' }
  return { canAsk: true }
}
/** ?mockStarting=N：给示例行动 t_login 造 N 个「正在启动」的占位（还没有实时会话）。 */
function mockStartingIds(id: string): string[] {
  if (id !== 't_login' || typeof location === 'undefined') return []
  const n = Number(new URLSearchParams(location.search).get('mockStarting')) || 0
  return Array.from({ length: n }, (_, i) => `s_starting_${i + 1}`)
}

// ?mockFleet=history（仅 dev）：重度账号——已结束的行动记录很多（最新 20 条随列表来，另外 55 条按页取）；
// ?mockFleet=history-fail 让第一次取下一页失败、点「重试」后成功。
const MOCK_ENDED_TASKS = 75
let mockEndedTasksFailedOnce = false
async function mockEndedTasksPage(after: string, base: { status?: string }[]): Promise<{ items: unknown[]; next: string }> {
  const ended = base.filter((it) => it.status === 'ended')
  const from = after.startsWith('mock:') ? Number(after.slice(5)) || 0 : 0
  if (from > 0) {
    await new Promise((r) => setTimeout(r, 450))
    if (config.mockFleet === 'history-fail' && !mockEndedTasksFailedOnce) {
      mockEndedTasksFailedOnce = true
      throw new Error('mock')
    }
  }
  const to = Math.min(from + 20, MOCK_ENDED_TASKS)
  const titles = ['整理发布说明', '核对中英文案', '排查流量面板的分页问题', '给归档页加搜索', '重构会话列表的取数']
  const items = Array.from({ length: to - from }, (_, k) => {
    const i = from + k
    const at = new Date(Date.UTC(2026, 9, 18, 12) - i * 5 * 3600 * 1000).toISOString()
    return { id: `tk_mock_hist_${String(i).padStart(3, '0')}`, title: `${titles[i % titles.length]} ${i + 1}`, status: 'ended', createdAt: at, endedAt: at, members: 2, running: 0, waiting: 0 }
  })
  return { items: from === 0 ? [...ended, ...items] : items, next: to < MOCK_ENDED_TASKS ? `mock:${to}` : '' }
}

export const mockTasksApi = {
  async request(path: string, body?: unknown): Promise<unknown> {
    const { fleet } = await stores()
    const taskId = decodeURIComponent(path.split('/')[1] || '')
    const sessions = fleet.sessions.filter(s => s.task?.id === taskId)
    if (path.startsWith('?state=')) {
      // 列表分页（?state=open|ended[&after=]）：演示数据都在第一页，没有更早的已结束行动。
      const all = ((await mockTasksApi.request('')) as { tasks: { status?: string }[] }).tasks
      const params = new URLSearchParams(path.slice(1))
      const wantEnded = params.get('state') === 'ended'
      if (wantEnded && config.mockFleet.startsWith('history')) return mockEndedTasksPage(params.get('after') || '', all)
      return { items: all.filter((it) => (it.status === 'ended') === wantEnded) }
    }
    if (!path) {
      // 内网团队版：只有会话自己的任务，不带个人版的归档行动与代号行动。
      const team = !mockPersonalFeed()
      const ids = new Set([...fleet.sessions.map(s => s.task?.id).filter((id): id is string => !!id), ...(team ? [] : endedTaskRecords.keys())])
      const zeroItems = config.mockNav && !team ? [navZeroItem(), navZeroCodenameItem()].filter((it) => !endedTaskRecords.has(it.id)) : []
      const codenameItems = team ? [] : codenameListItems()
      const codenameIds = new Set(codenameItems.map((it) => it.id as string))
      return { tasks: [...zeroItems, ...codenameItems, ...[...ids].filter(id => !codenameIds.has(id)).map(id => {
        const all = fleet.sessions.filter(s => s.task?.id === id)
        const r = endedTaskRecords.get(id)
        return { id, title: r?.title || all[0]?.task?.title || '', status: r || !all.some(s => s.running) ? 'ended' : 'active', createdAt: all[0]?.startedAt || new Date().toISOString(), endedAt:r?.endedAt, members: r?.members?.length || all.length, running:all.filter(s=>s.running && s.task?.role === 'member').length, starting: mockStartingIds(id).length, startingSessionIds: mockStartingIds(id), waiting:all.filter(s=>s.running && s.blocked && s.task?.role === 'member').length }
      })] }
    }
    if (path.endsWith('/end-preview')) {
      const st = mockEndState(taskId)
      if (st.downOnce) { st.downOnce = false; throw new TaskApiError('request_unavailable', 503) }
      // 与真服务端同口径：可收起的是行动里仍在会话列表中的全部对话（在跑与否），默认全收。
      const stateOf = (s: Session) => s.suspendedAt && !s.endedAt ? 'offline' : s.running ? 'running' : s.resumable ? 'resumable' : 'closed'
      const rows = sessions.map(s=>({sessionId:s.id,role:s.task?.role,title:s.title,goal:s.goal,machineName:'Workstation',agent:s.agent,running:s.running,state:stateOf(s),defaultClose:true}))
      const blockers = mockEndBlockers(st)
      return { taskId,title:sessions[0]?.task?.title || (taskId === NAV_ZERO_ID ? navZeroItem().title : taskId === NAV_ZERO_CN_ID ? navZeroCodenameItem().title : ''),status:blockers.length ? 'blocked' : 'ready',canEnd:!blockers.length,blockers,mainReach:mockMainReach(),previewDigest:`mock-${st.version}`,sessions:rows,...(mockEndScene === 'pending' ? { endPendingFailed: { reason: 'main_update_required' } } : {}) }
    }
    if (path.endsWith('/end/ask-retro')) {
      // 主对话「写好了」：下一次核对时复盘那道门就过了。
      mockEndState(taskId).retro = 'ok'
      return { status: 'asked' }
    }
    const resolveAt = path.match(/\/criteria\/([^/]+)\/resolve$/)
    if (resolveAt) {
      const st = mockEndState(taskId)
      st.items = st.items.filter((it) => it.id !== decodeURIComponent(resolveAt[1])); st.version++
      return { ok: true }
    }
    if (path.endsWith('/criterion-refs/remove')) {
      const ref = body as { projectId: string; milestoneId: string; code: string }
      const st = mockEndState(taskId)
      st.items = st.items.filter((it) => !(it.projectId === ref.projectId && it.milestoneId === ref.milestoneId && it.code === ref.code)); st.version++
      return { ok: true }
    }
    if (path.endsWith('/end')) {
      const input = body as { reason:string;note:string;close:string[];summary?:string;force?:boolean;confirmationToken?:string }
      const st = mockEndState(taskId)
      if (!input.confirmationToken) {
        if (st.reachLost && input.summary === 'self') throw new TaskApiError('main_unreachable', 409, { reason: 'main_offline', mainReach: { canAsk: false, reason: 'main_offline', machineName: 'Workstation' } })
        const blockers = input.force ? [] : mockEndBlockers(st)
        if (blockers.length) throw new TaskApiError('action_criteria_open', 409, { blockers, mainReach: mockMainReach() })
        const ticket=crypto.randomUUID();mockEndTickets.set(ticket,input);return {confirmationToken:ticket,status:'confirmation_required'}
      }
      const req=mockEndTickets.get(input.confirmationToken)
      if (!req) throw new TaskApiError('invalid_confirmation', 409)
      if (st.expiredOnce) { st.expiredOnce = false; mockEndTickets.delete(input.confirmationToken); throw new TaskApiError('confirmation_expired', 409) }
      const record = await mockTasksApi.record(taskId)
      record.status='ended'; record.endedAt=new Date().toISOString();record.endReason=req.reason;record.endNote=req.note
      // 与真服务端一致：先回结束；勾选的对话随后在后台收起（先「正在收起」，停止后从列表移除、记录里留着），
      // 机器离线的不立刻收，标「机器离线，上线后自动收起」；没勾选的保留、离开这条行动。
      const tidy = new Set(req.close)
      const offlineIds = new Set(sessions.filter(x => tidy.has(x.id) && x.suspendedAt && !x.endedAt).map(x => x.id))
      record.members = (record.members ?? []).map(m => offlineIds.has(m.sessionId) ? { ...m, waitingOnline:true } : tidy.has(m.sessionId) ? { ...m, tidying:true } : m)
      endedTaskRecords.set(taskId,record)
      patchSessions(fleet, (list) => list.map(x => tidy.has(x.id) ? { ...x, task: x.task && { ...x.task, tidy: offlineIds.has(x.id) ? 'offline' as const : 'tidying' as const } } : x.task?.id === taskId ? { ...x, task: undefined } : x))
      // ?mockTidy=failed：扮演有一个对话没能收起（视觉门看「仍在会话列表里」那一种状态）。
      const failFirst = typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockTidy') === 'failed'
      setTimeout(() => {
        const stored = endedTaskRecords.get(taskId)
        const stuck = failFirst ? [...tidy].find(id => !offlineIds.has(id)) : undefined
        if (stored) stored.members = (stored.members ?? []).map(m => m.tidying ? (m.sessionId === stuck ? { ...m, tidying:false, notTidied:true } : { ...m, tidying:false, running:false, removed:true }) : m)
        patchSessions(fleet, (list) => list.filter(x => !(tidy.has(x.id) && !offlineIds.has(x.id) && x.id !== stuck)).map(x => x.id === stuck && x.task ? { ...x, task: { ...x.task, tidy: undefined } } : x))
      }, 2500)
      const waiting = [...offlineIds]
      return mockEndScene === 'waiting' ? {status:'ended',waitingOnline:waiting.length ? waiting : ['s_mock_offline_1','s_mock_offline_2']} : {status:'ended'}
    }
    throw new Error('not_found')
  },
  async removeMemberNow(taskId: string, sessionId: string): Promise<void> {
    await mockDelay(null)
    const record = endedTaskRecords.get(taskId)
    if (record) record.members = (record.members ?? []).map(m => m.sessionId === sessionId ? { ...m, waitingOnline: false, removeNow: false, removed: true } : m)
  },
  async record(taskId: string): Promise<TaskRecordView> {
    await mockDelay(null)
    // ?mockRecord=fail|notmine：记录接口读不到（视觉门看统一失败态；fail 点「重试」仍失败，notmine 回 404 不给重试）。
    if (config.mockRecord === 'fail') throw new TaskApiError('request_unavailable', 503)
    if (config.mockRecord === 'notmine') throw new TaskApiError('not_found', 404)
    const c = agentLoopCopy()
    const seeded: TaskHandoffView[] =
      taskId === 't_cleanup'
        ? [{ at: agoIso(221), fromSessionId: 's_cl_m1', toSessionId: 's_cl_m2', by: 'user', briefSource: 'self', brief: c.brief }]
        : []
    if (endedTaskRecords.has(taskId)) return JSON.parse(JSON.stringify(endedTaskRecords.get(taskId)!)) as TaskRecordView
    if (/^tk_mock_hist_\d+$/.test(taskId) && config.mockFleet.startsWith('history')) {
      // 历史分组里的演示行动：一个主对话，会话号对应 mockSessionHistory 里的已结束会话。
      const n = Number(taskId.slice(-3))
      const titles = ['整理发布说明', '核对中英文案', '排查流量面板的分页问题', '给归档页加搜索', '重构会话列表的取数']
      const title = `${titles[n % titles.length]} ${n + 1}`
      const endedAt = new Date(Date.UTC(2026, 9, 18, 12) - n * 5 * 3600 * 1000).toISOString()
      const startedAt = new Date(Date.parse(endedAt) - 3600 * 1000).toISOString()
      return { id: taskId, title, handoffs: [], status: 'ended', createdAt: startedAt, endedAt, outputs: [],
        members: [{ sessionId: `mock_hist_${String(n).padStart(3, '0')}`, role: 'main', title, machineName: 'Workstation', agent: 'claude', startedAt, endedAt, running: false }] } as TaskRecordView
    }
    if (config.mockNav && taskId === NAV_ZERO_ID) return { id: taskId, title: navZeroItem().title, handoffs: [], status: 'active', createdAt: navZeroItem().createdAt, members: [], outputs: [] } as TaskRecordView
    if (config.mockNav && taskId === NAV_ZERO_CN_ID) return { id: taskId, title: navZeroCodenameItem().title, codename: navZeroCodenameItem().codename, handoffs: [], status: 'active', createdAt: navZeroCodenameItem().createdAt, members: [], outputs: [] } as TaskRecordView
    const { fleet } = await stores()
    const all = fleet.sessions.filter(s => s.task?.id === taskId)
    return { id: taskId, title: all[0]?.task?.title || '', handoffs: [...seeded, ...(mockHandoffs[taskId] ?? [])],
      status: all.some(s=>s.running) ? 'active' : 'ended', createdAt:all[0]?.startedAt,
      endedAt:all.some(s=>s.running) ? undefined : all.map(s=>s.endedAt || s.updatedAt).sort().at(-1),
      members:all.map(s=>({sessionId:s.id,role:s.task?.role || 'member',title:s.title,goal:s.goal,machineName:'Workstation',agent:s.agent,startedAt:s.startedAt,endedAt:s.endedAt,running:s.running,lastNotice:s.lastNotice})),outputs:[] }

  },
  async handoff(taskId: string, req: HandoffRequest): Promise<HandoffResult> {
    await mockDelay(null)
    const { fleet } = await stores()
    const all = fleet.sessions.filter((s) => s.task?.id === taskId)
    const main = all.find((s) => s.task?.role === 'main')
    if (!main) throw new TaskApiError('task_not_found', 404)
    if (req.brief === 'self') {
      // 原主对话「整理完」交接说明后自己交接：mock 里 4 秒后按直接交接的结果落下。
      setTimeout(() => void mockTasksApi.handoff(taskId, { ...req, brief: 'relay' }), 4000)
      return { status: 'asked' }
    }
    const now = new Date().toISOString()
    const title = main.task?.title || main.title || ''
    let successorId = typeof req.successor === 'object' ? req.successor.sessionId : `s_${taskId}_${++mockSeq}`
    patchSessions(fleet, (list) => {
      for (const s of list) {
        if (s.id === main.id) {
          s.task = { ...s.task!, role: 'former' }
          if (req.closePrevious && s.running) {
            s.running = false
            s.endedAt = now
          }
        }
        if (typeof req.successor === 'object' && s.id === successorId) s.task = { ...s.task!, role: 'main' }
      }
      if (req.successor === 'new') {
        list.push({
          id: successorId,
          machineId: main.machineId,
          agent: main.agent,
          vendor: main.vendor,
          workspace: main.workspace,
          title: locale.value === 'en' ? `${title} · continued` : `${title} · 接手`,
          tui: true,
          running: true,
          startedVia: 'web',
          task: { id: taskId, title, role: 'main' },
          context: { used: 9_000, window: 200_000, at: now },
          startedAt: now,
          updatedAt: now,
        })
      }
      return list
    })
    ;(mockHandoffs[taskId] ??= []).push({
      at: now,
      fromSessionId: main.id,
      toSessionId: successorId,
      by: 'user',
      briefSource: 'relay',
      brief: agentLoopCopy().brief,
    })
    return { status: 'started', sessionId: successorId, previousClosed: req.closePrevious }
  },
  async startCompanion(req: CompanionStartRequest): Promise<CompanionStartResult> {
    await mockDelay(null)
    // ?mockDefaults=noMachine：扮演账号下没有在线的电脑（接口回 409 no_online_machine，行动没有创建），给视觉门看新建弹框里的那句话。
    if (typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockDefaults') === 'noMachine') throw new TaskApiError('no_online_machine', 409)
    const { fleet } = await stores()
    // 视觉门夹具：服务端拒绝所选的模型 / 思考深度（见 validationFlags.ts）。
    const fixtureRejected = mockRunOptionRejection(req.model, req.effort)
    if (fixtureRejected) throw new TaskApiError(fixtureRejected, 400)
    // 思考深度按合同校验：只认这台机器上这一家自报的清单，清单外 → effort_unsupported。
    // 陪同只收交互启动核实过写法的两家（与真服务端 interactiveEffortOptions 同口径）。
    const reported = ['claude', 'codex'].includes(req.agent)
      ? fleet.activeMachines.find((m) => m.id === req.machineId)?.supportedAgents?.find((a) => a.name === req.agent)?.efforts ?? []
      : []
    if (req.agent === 'opencode' && req.effort) {
      // OpenCode 的档位按模型取：只给深度不给模型 → effort_requires_model；该模型没有这一档 → effort_unsupported。
      if (!req.model) throw new TaskApiError('effort_requires_model', 400)
      const byModel = buildMockEffortOptions(fleet.activeMachines).find((o) => o.machineId === req.machineId && o.agent === 'opencode')?.modelEfforts
      if (!(byModel?.[req.model] ?? []).includes(req.effort)) throw new TaskApiError('effort_unsupported', 400)
    } else if (req.effort && !reported.includes(req.effort)) throw new TaskApiError('effort_unsupported', 400)
    // 模型同口径：只认清单里的值，清单外 → invalid_model；机器上的云鸢太旧 → model_upgrade_required。
    if (req.model) {
      const row = buildMockModelOptions(fleet.activeMachines).find((o) => o.machineId === req.machineId && o.agent === req.agent)
      if (row?.upgradeRequired) throw new TaskApiError('model_upgrade_required', 409)
      if (!row?.models.includes(req.model)) throw new TaskApiError('invalid_model', 400)
    }
    // ?mockEffort=ignore：扮演还不认这个字段的老服务端（不回显 effective），给视觉门看「没生效」的提示。
    const ignoreEffort = typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockEffort') === 'ignore'
    const n = ++mockSeq
    const taskId = `t_cmp_${n}`
    const sessionId = `s_cmp_${n}`
    if (req.memberGrant) (await import('./actionGrantMock')).mockActionGrant.seed(taskId)
    const now = new Date().toISOString()
    // 带代号起的行动以代号为名（真服务端同口径）；不带代号就用目标的前几个字。
    const codename = req.codename?.trim() ?? ''
    const title = codename || (req.goal.length > 24 ? `${req.goal.slice(0, 24)}…` : req.goal)
    patchSessions(fleet, (list) => [
      ...list,
      {
        id: sessionId,
        machineId: req.machineId,
        agent: req.agent,
        vendor: req.agent === 'claude' ? 'claude-code' : req.agent,
        workspace: req.workspace,
        title: `${req.agent} · ${title}`,
        tui: true,
        running: true,
        startedVia: 'web',
        task: { id: taskId, title, role: 'main' },
        action: { id: taskId, kind: codename ? 'codename' : 'light', ...(codename ? { codename } : {}), role: 'main' },
        context: { used: 4_000, window: 200_000, at: now },
        startedAt: now,
        updatedAt: now,
      },
    ])
    if (ignoreEffort) return { taskId, taskKey: `task:${taskId}`, sessionId }
    // ?mockDefaults=fail：扮演账号的新行动默认没套上（行动照常起来），给视觉门看那一句交代。
    const defaultsFail = typeof location !== 'undefined' && new URLSearchParams(location.search).get('mockDefaults') === 'fail'
    return {
      taskId, taskKey: `task:${taskId}`, sessionId, effective: { agent: req.agent, effort: req.effort ?? '', ...(req.model ? { model: req.model } : {}) },
      ...(defaultsFail ? { defaultsNotApplied: { code: 'no_online_machine', effective: { approvalMode: 'ask' as const, maxConcurrent: 10 } } } : {}),
    }
  },
}

// 自动化在你不在时想做的事（信息架构预览）：走运维的同一张确认卡（mx_），来源行写自动化与那一次运行。
let botConfirmAnswered = false
export function markBotConfirmAnswered(): void { botConfirmAnswered = true }
export function isMockAutomationCall(callId: string): boolean { return callId.startsWith('mx_mock_auto') }
function mockBotConfirmCards(): DecisionView[] {
  if (botConfirmAnswered) return []
  const en = locale.value === 'en'
  const bot = mockBots().find((x) => x.id === 'bot_branch')
  const run = bot ? mockRuns(bot).find((r) => r.confirms?.some((c) => c.state === 'pending')) : undefined
  if (!bot || !run) return []
  const expiresAt = new Date(Date.parse(run.at) + 24 * 3600_000).toISOString()
  return [{
    id: 'mx_mock_auto_1', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'agent', name: bot.name }, createdAt: run.at, expiresAt,
    opsCall: {
      callId: 'mx_mock_auto_1', serviceId: 'github', serviceName: 'GitHub', tool: 'delete_branches', toolLabel: en ? 'Delete branches' : '删除分支', risk: 'delete', status: 'awaiting_confirmation', kind: 'call',
      who: { kind: 'automation', name: bot.name, botId: bot.id, runId: run.id, runAt: run.at },
      preview: { summary: { zh: '删除 3 个已合入的远端分支', en: 'Delete 3 merged remote branches' }, lines: ['task/v0.46.2-mig-rollback', 'task/v0.46-ops-spot', 'forward/v0.46.5-to-v0.47.2'].map((x) => ({ zh: x, en: x })), previewHash: 'mock' },
      createdAt: run.at, expiresAt,
    },
  }]
}
