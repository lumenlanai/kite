import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useSessionStore } from './session'
import type { Frame } from '../wire/events'

// 开 shell 门失败会触发操作密码层查状态（getOpPwStatus）——打桩避免真 fetch；其余导出照旧（单测装的公网长尾会读到）。
vi.mock('../api/opPassword', async (orig) => ({
  ...(await orig<object>()),
  getOpPwStatus: vi.fn().mockResolvedValue({ hasPin: true, required: true }),
  setOpPassword: vi.fn(),
  verifyOpPassword: vi.fn(),
}))

beforeEach(() => setActivePinia(createPinia()))
afterEach(() => vi.useRealTimers())

describe('session store applyEvent', () => {
  it('session.error(op_password_required)（开 shell 门）→ 拦截、不冒全局错误横幅', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'session.error',
      payload: { code: 'op_password_required', message: '开 shell 需验证操作密码' },
    } as Frame)
    expect(s.globalError).toBe('') // 被拦去弹操作密码层，不当普通错误横幅
  })

  it('带 requestId 的操作密码错误交给创建面板续跑，不重复打开全局挑战', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'session.error',
      payload: { requestId: 'start-tab', code: 'op_password_required', message: '开 shell 需验证操作密码' },
    } as Frame)
    expect(s.globalError).toBe('')
  })

  it('shows permission startup failure without leaking CLI diagnostics', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.error', payload: {
      sessionId: '', code: 'permission_mode_cli_unsupported',
      message: 'codex -a untrusted approval_policy', stderrTail: '/private/config.toml',
    } } as Frame)
    expect(s.globalError).toContain('审批方式')
    expect(s.globalError).not.toMatch(/untrusted|approval_policy|config.toml/)
    expect(s.errorCode).toBe('permission_mode_cli_unsupported')
  })

  it('merges consecutive turn.delta into one row', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'turn.delta', payload: { sessionId: 's1', text: '补上' } } as Frame)
    s.applyEvent({ type: 'turn.delta', payload: { sessionId: 's1', text: '错误处理' } } as Frame)
    const rows = s.rowsOf('s1')
    expect(rows).toHaveLength(1)
    expect(rows[0]).toMatchObject({ kind: 'delta', text: '补上错误处理' })
  })

  it('maps tool.call to a tool row with glyph + toolKind（label 改为渲染期 i18n 翻译）', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'tool.call',
      payload: { sessionId: 's1', kind: 'edit', target: 'src/main.go' },
    } as Frame)
    const row = s.rowsOf('s1')[0]
    // label 不再存死字符串；行里只留语义 toolKind，人读标签走 t('kind.edit')。
    expect(row).toMatchObject({ kind: 'tool', glyph: '✎', toolKind: 'edit', target: 'src/main.go' })
  })

  // 旧会话页的内联审批 / 提问卡已删：这三类帧不再落成会话流里的行（审批回到终端原生，提问走对话页）。
  it('permission.request / question.request / permission.auto 不落成会话流行', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'permission.request', payload: { reqId: 'r1', sessionId: 's1', action: 'Bash', command: 'rm -rf build/', danger: true } } as Frame)
    s.applyEvent({ type: 'question.request', payload: { reqId: 'q1', sessionId: 's1', questions: [{ text: 'pick', options: [{ label: 'staging' }] }] } } as Frame)
    s.applyEvent({ type: 'permission.auto', payload: { sessionId: 's1', action: 'Bash', command: 'go test', decision: 'allow-once' } } as unknown as Frame)
    expect(s.rowsOf('s1')).toEqual([])
  })

  it('tracks running on started/done', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    expect(s.isRunning('s1')).toBe(true)
    s.applyEvent({ type: 'session.done', payload: { sessionId: 's1' } } as Frame)
    expect(s.isRunning('s1')).toBe(false)
  })

  // CLI 选项菜单直播态：非空 term.menu 设 menuOf、空选项清空、切会话 / 会话结束清。
  it('applyTermMenu：按钮条只留普通项；多选题与只剩特殊行的菜单不出按钮', () => {
    setActivePinia(createPinia())
    const s = useSessionStore()
    const opt = (index: number, label: string, kind?: 'free_text' | 'chat' | 'submit') => ({ index, label, ...(kind ? { kind } : {}) })
    s.applyTermMenu({ sessionId: 's1', menuId: 'm1', style: 'numbered', highlightIndex: 0, options: [opt(0, 'A'), opt(1, 'B'), opt(2, '', 'free_text'), opt(3, 'Chat about this', 'chat')] })
    expect(s.menuOf('s1')?.options.map((o) => o.label)).toEqual(['A', 'B'])
    s.applyTermMenu({ sessionId: 's1', menuId: 'm2', style: 'numbered', highlightIndex: 0, multi: true, options: [opt(0, 'A'), opt(1, 'Submit', 'submit')] })
    expect(s.menuOf('s1')).toBeNull()
    s.applyTermMenu({ sessionId: 's1', menuId: 'm3', style: 'numbered', highlightIndex: 0, options: [opt(0, '', 'free_text')] })
    expect(s.menuOf('s1')).toBeNull()
  })

  it('applyTermMenu sets menuOf and empty options clear it', () => {
    const s = useSessionStore()
    s.applyTermMenu({
      sessionId: 's1',
      menuId: 'm1',
      style: 'numbered',
      prompt: 'Proceed?',
      highlightIndex: -1,
      options: [
        { index: 0, key: '1', label: 'Yes' },
        { index: 1, key: '2', label: 'No' },
      ],
    })
    expect(s.menuOf('s1')?.menuId).toBe('m1')
    expect(s.menuOf('s1')?.options.length).toBe(2)
    // 空选项帧（菜单消失 / stale）→ 清空。
    s.applyTermMenu({ sessionId: 's1', menuId: '', style: 'numbered', highlightIndex: -1, options: [] })
    expect(s.menuOf('s1')).toBeNull()
  })

  it('clearMenu and session.done clear current menu (no stale chips)', () => {
    const s = useSessionStore()
    s.applyTermMenu({
      sessionId: 's1',
      menuId: 'm1',
      style: 'arrow',
      highlightIndex: 0,
      options: [{ index: 0, label: 'Dark' }],
    })
    expect(s.menuOf('s1')).not.toBeNull()
    s.clearMenu('s1')
    expect(s.menuOf('s1')).toBeNull()
    // 会话结束亦清。
    s.applyTermMenu({
      sessionId: 's1',
      menuId: 'm2',
      style: 'arrow',
      highlightIndex: 0,
      options: [{ index: 0, label: 'Light' }],
    })
    s.applyEvent({ type: 'session.done', payload: { sessionId: 's1' } } as Frame)
    expect(s.menuOf('s1')).toBeNull()
  })

  it('menuOf is null for unknown/null session', () => {
    const s = useSessionStore()
    expect(s.menuOf('nope')).toBeNull()
    expect(s.menuOf(null)).toBeNull()
  })

  // turn.done = 一轮完成、会话仍存活：不清 running、不落 ended 行（不只读）。
  // 修前每轮 result 被当 session.done → 会话「说一句就结束」。
  it('turn.done keeps the session running and does NOT append an ended row', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    s.applyEvent({ type: 'turn.delta', payload: { sessionId: 's1', text: 'pong' } } as Frame)
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's1', code: 'success' } } as Frame)
    // 会话仍存活（Composer 继续可用、不切只读）。
    expect(s.isRunning('s1')).toBe(true)
    // 不应落 ended 终止行（只有真正 session.done 才落）。
    const rows = s.rowsOf('s1')
    expect(rows.some((r) => r.kind === 'ended')).toBe(false)
    const usage = { ...s.usageOf('s1') }
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's1', generation: 'local' } } as Frame)
    expect(s.activityPhaseOf('s1')).toBe('running')
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's1', generation: 'local', code: 'no_agent_turn' } } as Frame)
    expect(s.activityPhaseOf('s1')).toBeUndefined()
    expect(s.usageOf('s1')).toEqual(usage)
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's1', generation: 'next' } } as Frame)
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's1', generation: 'local', code: 'no_agent_turn' } } as Frame)
    expect(s.activityPhaseOf('s1')).toBe('running')
    expect(s.usageOf('s1')).toEqual(usage)
    // 真正结束才只读。
    s.applyEvent({ type: 'session.done', payload: { sessionId: 's1', code: 'closed' } } as Frame)
    expect(s.isRunning('s1')).toBe(false)
    expect(s.rowsOf('s1').some((r) => r.kind === 'ended')).toBe(true)
  })

  // turn.done 携用量 → 记录快照 + 累计 token；snapshot 字段取最新一轮。
  it('records usage from turn.done and accumulates token totals across turns', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    // 第一个 turn 带用量。
    s.applyEvent({
      type: 'turn.done',
      payload: {
        sessionId: 's1',
        code: 'success',
        totalCostUsd: 0.125088,
        contextWindow: 1000000,
        contextUsed: 29633,
        usage: { inputTokens: 4579, outputTokens: 4, cacheReadTokens: 15626, cacheCreationTokens: 9428 },
      },
    } as Frame)
    let u = s.usageOf('s1')
    expect(u.reported).toBe(true)
    expect(u.turns).toBe(1)
    expect(u.totalCostUsd).toBe(0.125088)
    expect(u.contextWindow).toBe(1000000)
    expect(u.contextUsed).toBe(29633)
    expect(u.inputTokens).toBe(4579)
    expect(u.cacheReadTokens).toBe(15626)
    expect(u.cumulativeInputTokens).toBe(4579)
    expect(u.cumulativeOutputTokens).toBe(4)

    // 第二个 turn：快照字段覆盖为最新，cumulative 累加。
    s.applyEvent({
      type: 'turn.done',
      payload: {
        sessionId: 's1',
        code: 'success',
        totalCostUsd: 0.21,
        contextWindow: 1000000,
        contextUsed: 50000,
        usage: { inputTokens: 6000, outputTokens: 120, cacheReadTokens: 30000, cacheCreationTokens: 0 },
      },
    } as Frame)
    u = s.usageOf('s1')
    expect(u.turns).toBe(2)
    expect(u.totalCostUsd).toBe(0.21) // 覆盖为最新（claude total_cost_usd 已是会话累计）
    expect(u.contextUsed).toBe(50000) // 当前占用取最新
    expect(u.inputTokens).toBe(6000) // 最新 turn 快照
    expect(u.cumulativeInputTokens).toBe(4579 + 6000)
    expect(u.cumulativeOutputTokens).toBe(4 + 120)
  })

  // turn.done 无 usage（codex/opencode / 旧 daemon）：只累计 turns，不污染 token。
  it('turn.done without usage only bumps turn count (no token pollution)', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's1', code: 'idle' } } as Frame)
    const u = s.usageOf('s1')
    expect(u.reported).toBe(false)
    expect(u.turns).toBe(1)
    expect(u.cumulativeInputTokens).toBe(0)
    expect(u.contextWindow).toBe(0)
  })

  // 未收尾任何 turn 的会话：usageOf 返回零值快照（turns=0，UI 据此不显面板）。
  it('usageOf returns an empty snapshot before any turn completes', () => {
    const s = useSessionStore()
    expect(s.usageOf('s1').reported).toBe(false)
    expect(s.usageOf('s1').turns).toBe(0)
    expect(s.usageOf(null).turns).toBe(0)
  })

  // WS-5：session.done 落终止行（已结束只读回看时一眼可见）。
  it('session.done appends an ended terminal row with code', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    s.applyEvent({
      type: 'session.done',
      payload: { sessionId: 's1', code: 'machine_offline', message: '客户机离线' },
    } as Frame)
    const list = s.rowsOf('s1')
    const last = list[list.length - 1]
    expect(last?.kind).toBe('ended')
    if (last?.kind === 'ended') expect(last.code).toBe('machine_offline')
  })

  // WS-5 修 F2：session.error 带 sessionId → 进会话流 error 行（不被空 sid 守卫丢）。
  it('session.error with sessionId pushes an error row (with stderr tail)', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'session.error',
      payload: { sessionId: 's1', code: 'not_found', message: 'claude 未找到', stderrTail: 'command not found' },
    } as Frame)
    const row = s.rowsOf('s1')[0]
    expect(row.kind).toBe('error')
    if (row.kind === 'error') expect(row.text).toContain('claude 未找到')
  })

  // WS-5 修 F2：起会话失败、sessionId 为空的 session.error 不被丢弃，落全局错误。
  it('session.error without sessionId surfaces a global error (not dropped)', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'session.error',
      payload: { code: 'not_found', message: 'claude 未找到 / 未登录 / 启动失败' },
    } as Frame)
    expect(s.globalError).toContain('claude 未找到')
    // 起会话成功后清掉横幅。
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's2' } } as Frame)
    expect(s.globalError).toBe('')
  })

  // session.error 记下错误 code（横幅据此给可操作指南）；session.started 与 dismissError 一并清空。
  it('session.error records errorCode; started & dismissError clear both message and code', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'session.error',
      payload: { code: 'agent_not_logged_in', message: 'claude 未登录' },
    } as Frame)
    expect(s.errorCode).toBe('agent_not_logged_in')
    expect(s.globalError).toContain('claude 未登录')
    // 起会话成功清 message + code。
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's9' } } as Frame)
    expect(s.errorCode).toBe('')
    expect(s.globalError).toBe('')
    // 无 code 的错误：errorCode 落空串（回落纯文本展示）。
    s.applyEvent({ type: 'session.error', payload: { message: '崩了' } } as Frame)
    expect(s.errorCode).toBe('')
    expect(s.globalError).toContain('崩了')
    // dismissError 手动关：两者一并清空。
    s.applyEvent({ type: 'session.error', payload: { code: 'no_bin', message: 'claude 未找到' } } as Frame)
    expect(s.errorCode).toBe('no_bin')
    s.dismissError()
    expect(s.errorCode).toBe('')
    expect(s.globalError).toBe('')
  })

  // 起会话失败横幅残留修复：真 TUI 会话起来走字节流通道、未必触发 session.started
  // → 起会话失败设的 globalError 不被 session.started 清，会话成功后横幅仍挂着。
  // 修：会话出现成功活动迹象（term.output 字节流 / term.snapshot 补屏）时清掉 globalError（+ code）。
  it('term.output 字节流到达 → 清掉残留的起会话失败横幅（P1-4 / AC-13）', () => {
    const s = useSessionStore()
    // 先制造一条「起会话失败、无 sid」的全局横幅。
    s.applyEvent({ type: 'session.error', payload: { code: 'agent_not_logged_in', message: 'claude 未登录' } } as Frame)
    expect(s.globalError).toContain('claude 未登录')
    expect(s.errorCode).toBe('agent_not_logged_in')
    // 该会话起来后走真 TUI 字节流（**未发 session.started**，模拟 PTY 镜像直出字节）→ 横幅应被清。
    const b64 = btoa('\x1b[2J') // 一段真实 PTY 字节（清屏序列），dataB64 非空即视为有活动
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's1', dataB64: b64, seq: 1 } } as Frame)
    expect(s.globalError).toBe('')
    expect(s.errorCode).toBe('')
  })

  it('term.snapshot 补屏同样清掉残留的起会话失败横幅（P1-4 / AC-13）', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.error', payload: { code: 'no_bin', message: 'claude 未找到' } } as Frame)
    expect(s.globalError).toContain('claude 未找到')
    // 重连补屏回包（dataB64 非空 = 终端已有内容、会话活着）→ 清横幅。
    s.applyEvent({ type: 'term.snapshot.response', payload: { sessionId: 's1', dataB64: btoa('hi'), lastSeq: 7 } } as Frame)
    expect(s.globalError).toBe('')
    expect(s.errorCode).toBe('')
  })

  it('term.output 空 dataB64 不误清横幅（无字节 = 无活动迹象）', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.error', payload: { code: 'no_bin', message: 'claude 未找到' } } as Frame)
    // dataB64 缺省（无真实字节）→ 不当作活动迹象，横幅保留。
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's1', seq: 1 } } as Frame)
    expect(s.globalError).toContain('claude 未找到')
  })

  it('clearStartupBanner 幂等清空 message + code（起新会话请求复用此口）', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.error', payload: { code: 'pty_spawn_failed', message: '启动失败' } } as Frame)
    expect(s.globalError).toContain('启动失败')
    s.clearStartupBanner()
    expect(s.globalError).toBe('')
    expect(s.errorCode).toBe('')
    // 再调一次不抛、保持清空（幂等）。
    s.clearStartupBanner()
    expect(s.globalError).toBe('')
  })

  // [修 #13] session.suspended：进「离线·重连中」态（isSuspended=true、running=false），不落 ended 行；
  // session.started 复活清挂起；session.done 真结束清挂起 + 落 ended。
  it('session.suspended marks reconnectable (not ended), resumes on started, clears on done', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    expect(s.isRunning('s1')).toBe(true)

    s.applyEvent({ type: 'session.suspended', payload: { sessionId: 's1', code: 'machine_offline' } } as Frame)
    expect(s.isSuspended('s1')).toBe(true)
    expect(s.isRunning('s1')).toBe(false)
    expect(s.rowsOf('s1').some((r) => r.kind === 'ended')).toBe(false) // 不落 ended 行（别于 session.done）

    // 复活（daemon 回来重发 session.started）→ 清挂起、恢复 running。
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    expect(s.isSuspended('s1')).toBe(false)
    expect(s.isRunning('s1')).toBe(true)

    // 再挂起后真结束（超 TTL daemon 没回）→ 清挂起、落 ended。
    s.applyEvent({ type: 'session.suspended', payload: { sessionId: 's1', code: 'machine_offline' } } as Frame)
    s.applyEvent({ type: 'session.done', payload: { sessionId: 's1', code: 'machine_offline' } } as Frame)
    expect(s.isSuspended('s1')).toBe(false)
    expect(s.rowsOf('s1').some((r) => r.kind === 'ended')).toBe(true)
  })

  // WS-5：needsHistory 仅当「已结束 + 无行 + 未拉过」时为真（点开空 transcript 才拉历史）。
  it('needsHistory true only for empty, ended, not-yet-requested session', () => {
    const s = useSessionStore()
    expect(s.needsHistory('s1')).toBe(true)
    // 拉过一页（占位游标）后不再拉。
    s.applyHistoryPage('s1', [], 0)
    expect(s.needsHistory('s1')).toBe(false)
    // 有行的会话不再拉历史（已有实时帧）。
    s.applyEvent({ type: 'turn.delta', payload: { sessionId: 's2', text: 'hi' } } as Frame)
    expect(s.needsHistory('s2')).toBe(false)
  })

  // WS-5 修双回放：在跑会话不拉历史（靠 live + snapshot 回放，避免与 history 双回放重复）。
  it('needsHistory false for a running session (live + snapshot covers it)', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'session.started', payload: { sessionId: 's1' } } as Frame)
    // 起会话即 running；此时即便 transcript 为空也不拉历史。
    expect(s.isRunning('s1')).toBe(true)
    s.rowsOf('s1').length = 0 // started 只置 running、未必有行
    expect(s.needsHistory('s1')).toBe(false)
  })

  // WS-5 修 major B：applyHistoryPage 回灌帧并推进续拉游标；多页拼成完整 transcript。
  it('applyHistoryPage replays frames and advances the continuation cursor', () => {
    const s = useSessionStore()
    // 第一页：两条 delta + 游标推到 2。
    s.applyHistoryPage(
      's1',
      [
        { type: 'turn.delta', payload: { sessionId: 's1', text: 'a' } } as Frame,
        { type: 'tool.call', payload: { sessionId: 's1', kind: 'read', target: 'x.go' } } as Frame,
      ],
      2,
    )
    expect(s.historyCursorOf('s1')).toBe(2)
    expect(s.historyStarted('s1')).toBe(true)
    // 第二页（续拉）：再来一条，游标推到 5；行按序追加、不丢首页。
    s.applyHistoryPage('s1', [{ type: 'turn.delta', payload: { sessionId: 's1', text: 'b' } } as Frame], 5)
    expect(s.historyCursorOf('s1')).toBe(5)
    const rows = s.rowsOf('s1')
    // 两条 delta 合并成一行（a+b 间夹了 tool 行，故 delta 不连续→两行）。
    expect(rows.map((r) => r.kind)).toEqual(['delta', 'tool', 'delta'])
  })
})

describe('session.kill 请求状态', () => {
  it('accepted 只进入等待；30 秒未完成转结果未确认；迟到 done 再收敛完成', async () => {
    vi.useFakeTimers()
    const s = useSessionStore()
    s.beginKill('s1', 'kill-1')
    await Promise.resolve()
    expect(s.killStates.s1?.phase).toBe('waiting')
    s.applyKillResult({ requestId: 'kill-1', sessionId: 's1', status: 'accepted' })
    expect(s.killStates.s1?.phase).toBe('waiting')
    await vi.advanceTimersByTimeAsync(30_000)
    expect(s.killStates.s1?.phase).toBe('unconfirmed')
    s.applyEvent({ type: 'session.done', payload: { sessionId: 's1', code: 'killed' } } as Frame)
    expect(s.killStates.s1?.phase).toBe('completed')
  })

  it('忽略其它标签页 requestId 的结果；匹配失败可重试', async () => {
    const s = useSessionStore()
    s.beginKill('s1', 'kill-own')
    await Promise.resolve()
    s.applyKillResult({ requestId: 'kill-other', sessionId: 's1', status: 'failed', message: 'other' })
    expect(s.killStates.s1?.phase).toBe('waiting')
    s.applyKillResult({ requestId: 'kill-own', sessionId: 's1', status: 'failed', message: '未送达' })
    expect(s.killStates.s1).toMatchObject({ phase: 'failed', message: '未送达' })
  })

  it('权威快照确认已结束时完成关闭状态', async () => {
    const s = useSessionStore()
    s.beginKill('s1', 'kill-1')
    await Promise.resolve()
    s.reconcileKillSessions([{ id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', workspace: '/w', running: false, endedAt: new Date().toISOString(), startedAt: '', updatedAt: '' }])
    expect(s.killStates.s1?.phase).toBe('completed')
  })
})

// 工具执行结果：把真实 stdout/diff/读取内容落成可展开行，默认折叠。
describe('session store tool.result', () => {
  it('maps tool.result with output to a collapsed toolResult row', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'tool.result',
      payload: { sessionId: 's1', kind: 'other', target: 'tu1', output: 'hello\nworld' },
    } as Frame)
    const row = s.rowsOf('s1')[0]
    expect(row.kind).toBe('toolResult')
    if (row.kind === 'toolResult') {
      expect(row.output).toBe('hello\nworld') // 原文不截断美化
      expect(row.expanded).toBe(false) // 默认折叠
    }
  })

  it('carries diff + truncation + dataRef through to the row', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'tool.result',
      payload: {
        sessionId: 's1',
        kind: 'other',
        target: 'tu1',
        diff: '@@ -1,1 +1,1 @@\n-a\n+b\n',
        truncated: true,
        fullBytes: 99999,
        dataRef: 'blob_x',
      },
    } as Frame)
    const row = s.rowsOf('s1')[0]
    if (row.kind === 'toolResult') {
      expect(row.diff).toContain('+b')
      expect(row.truncated).toBe(true)
      expect(row.fullBytes).toBe(99999)
      expect(row.dataRef).toBe('blob_x')
    } else {
      throw new Error('应为 toolResult 行')
    }
  })

  it('drops empty results (no output/diff, not error) to avoid blank rows', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'tool.result',
      payload: { sessionId: 's1', kind: 'other', target: 'tu1' },
    } as Frame)
    expect(s.rowsOf('s1')).toHaveLength(0)
  })

  it('keeps an error result even with empty output', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'tool.result',
      payload: { sessionId: 's1', kind: 'other', target: 'tu1', isError: true },
    } as Frame)
    const row = s.rowsOf('s1')[0]
    expect(row?.kind).toBe('toolResult')
    if (row.kind === 'toolResult') expect(row.isError).toBe(true)
  })
})

describe('session store Agent 动作展示阶段', () => {
  function activityPhaseOf(store: ReturnType<typeof useSessionStore>, sid: string) {
    return store.activityPhaseOf(sid)
  }

  it('权威 turn.started → running；匹配代次 turn.done → completed', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'turn.started', payload: { sessionId: 's-notice', generation: 'g1' },
    } as Frame)
    expect(activityPhaseOf(s, 's-notice')).toBe('running')

    s.applyEvent({
      type: 'turn.done', payload: { sessionId: 's-notice', generation: 'g1' },
    } as Frame)
    expect(activityPhaseOf(s, 's-notice')).toBe('completed')
  })

  it('旧 generation 的迟到 turn.done 不得把新一轮 running 覆盖为 completed', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'turn.started', payload: { sessionId: 's-race-notice', generation: 'g-old' },
    } as Frame)
    s.applyEvent({
      type: 'turn.started', payload: { sessionId: 's-race-notice', generation: 'g-new' },
    } as Frame)
    s.applyEvent({
      type: 'turn.done', payload: { sessionId: 's-race-notice', generation: 'g-old' },
    } as Frame)
    expect(activityPhaseOf(s, 's-race-notice')).toBe('running')

    s.applyEvent({
      type: 'turn.done', payload: { sessionId: 's-race-notice', generation: 'g-new' },
    } as Frame)
    expect(activityPhaseOf(s, 's-race-notice')).toBe('completed')
  })

  it('session.error 只收束失败，不冒充已完成；物理删除清展示阶段', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's-error-notice', generation: 'g1' } } as Frame)
    s.applyEvent({
      type: 'session.error', payload: { sessionId: 's-error-notice', message: '失败' },
    } as Frame)
    expect(activityPhaseOf(s, 's-error-notice')).toBeUndefined()

    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's-delete-notice', generation: 'g1' } } as Frame)
    s.forgetSession('s-delete-notice')
    expect(activityPhaseOf(s, 's-delete-notice')).toBeUndefined()
  })
})

// 任务清单（todo.update）。
describe('session store todo list', () => {
  it('todo.update 整张替换任务清单（每次全量当前态）', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'todo.update',
      payload: {
        sessionId: 's1',
        todos: [
          { content: 'read config', status: 'in_progress', activeForm: 'Reading config' },
          { content: 'extract parser', status: 'pending' },
        ],
      },
    } as Frame)
    expect(s.todosOf('s1')).toHaveLength(2)
    expect(s.todosOf('s1')[0]).toMatchObject({ content: 'read config', status: 'in_progress' })

    // 第二次 TodoWrite：整张替换（第一项标完成、新增一项），不累加。
    s.applyEvent({
      type: 'todo.update',
      payload: {
        sessionId: 's1',
        todos: [
          { content: 'read config', status: 'completed' },
          { content: 'extract parser', status: 'in_progress' },
          { content: 'add test', status: 'pending' },
        ],
      },
    } as Frame)
    expect(s.todosOf('s1')).toHaveLength(3)
    expect(s.todosOf('s1')[0].status).toBe('completed')
  })

  it('同 seq 的 turn.done live 重投只累计一次用量', () => {
    const s = useSessionStore()
    const done = {
      type: 'turn.done',
      seq: 9001,
      payload: {
        sessionId: 's-dedupe',
        code: 'completed',
        usage: { inputTokens: 11, outputTokens: 7 },
      },
    } as Frame
    s.applyEvent(done)
    s.applyEvent(done)
    expect(s.usageOf('s-dedupe')).toMatchObject({
      turns: 1,
      cumulativeInputTokens: 11,
      cumulativeOutputTokens: 7,
    })
  })

  it('live seq 会话缓存按 LRU 淘汰：热会话保留去重，冷会话可淘汰', () => {
    const s = useSessionStore()
    const done = (sessionId: string) => ({
      type: 'turn.done', seq: 1,
      payload: { sessionId, code: 'completed', usage: { inputTokens: 1, outputTokens: 1 } },
    }) as Frame
    s.applyEvent(done('hot'))
    for (let i = 0; i < 511; i++) s.applyEvent(done(`cold-${i}`))
    // Duplicate access is still an LRU touch even though its side effect is rejected.
    s.applyEvent(done('hot'))
    s.applyEvent(done('cold-511')) // capacity+1: evicts cold-0, not the touched hot session.

    s.applyEvent(done('hot'))
    expect(s.usageOf('hot').turns).toBe(1)
    s.applyEvent(done('cold-0'))
    expect(s.usageOf('cold-0').turns).toBe(2)
  })

  it('旧 generation 的迟到 turn.done 不会结束已开始的新一轮', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's-race', generation: 'g-old' } } as Frame)
    // 本地先乐观跨轮，relay 的权威 started 回声随后到达。
    s.noteUserTurnStart('s-race')
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's-race', generation: 'g-new' } } as Frame)
    expect(s.activityPhaseOf('s-race')).toBe('running')
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's-race', generation: 'g-old' } } as Frame)
    expect(s.activityPhaseOf('s-race')).toBe('running')
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's-race', generation: 'g-new' } } as Frame)
    expect(s.activityPhaseOf('s-race')).toBe('completed')
  })

  it('WS 断线清掉未回声的乐观跨轮，重连后带 generation 的完成仍能结束这一轮', () => {
    const s = useSessionStore()
    s.applyEvent({ type: 'turn.started', payload: { sessionId: 's-reset', generation: 'old' } } as Frame)
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's-reset', generation: 'old' } } as Frame)
    s.noteUserTurnStart('s-reset') // 已发送，但 turn.started 回声前断线
    s.resetTurnConnectionState()
    s.applyEvent({ type: 'turn.done', payload: { sessionId: 's-reset', generation: 'new' } } as Frame)
    expect(s.activityPhaseOf('s-reset')).toBe('completed')
  })

  it('fleet 里消失的会话清空本地投影，排队中的迟到帧不能让它复活；重新出现后恢复', () => {
    const s = useSessionStore()
    s.reconcileFleetSessions([{ id: 'gone', running: true }])
    s.applyEvent({ type: 'todo.update', payload: { sessionId: 'gone', todos: [{ content: 'a', status: 'pending' }] } } as Frame)
    expect(s.todosOf('gone')).toHaveLength(1)
    s.reconcileFleetSessions([])
    expect(s.todosOf('gone')).toEqual([])
    s.applyEvent({ type: 'todo.update', payload: { sessionId: 'gone', todos: [{ content: 'b', status: 'pending' }] } } as Frame)
    expect(s.todosOf('gone')).toEqual([])
    s.reconcileFleetSessions([{ id: 'gone', running: true }])
    s.applyEvent({ type: 'todo.update', payload: { sessionId: 'gone', todos: [{ content: 'c', status: 'pending' }] } } as Frame)
    expect(s.todosOf('gone')).toHaveLength(1)
  })

  it('fleet 已确认结束的会话，历史回放里的旧 session.started 不能把它重新标成运行中；fleet 确认恢复后可以', () => {
    const s = useSessionStore()
    s.reconcileFleetSessions([{ id: 'ended', running: false, endedAt: '2026-07-19T00:00:00Z' }])
    s.applyHistoryPage('ended', [{ type: 'session.started', payload: { sessionId: 'ended' } } as Frame], 1)
    expect(s.isRunning('ended')).toBe(false)
    s.reconcileFleetSessions([{ id: 'ended', running: true }])
    s.applyEvent({ type: 'session.started', payload: { sessionId: 'ended' } } as Frame)
    expect(s.isRunning('ended')).toBe(true)
  })

  it('todosOf 对未知会话回空快照、不抛', () => {
    const s = useSessionStore()
    expect(s.todosOf(null)).toEqual([])
  })
})

// 多终端舰桥：term.output 按 sessionId 各自独立路由（每格订阅自己的 sid，互不串台）。
// 这是栅格「N 格各渲染各自终端、不串」的前端订阅层依据（relay 已按 sessionId→machine 路由）。
describe('session store term.output 多会话订阅互不串（WS-3）', () => {
  // 把字节数组编成 term.output 的 dataB64（store 内部 b64ToBytes 解回字节喂订阅者）。
  function toB64(bytes: number[]): string {
    let bin = ''
    for (const b of bytes) bin += String.fromCharCode(b)
    return btoa(bin)
  }

  it('两个会话各自订阅，各只收到自己 sid 的字节（不串台）', () => {
    const s = useSessionStore()
    const a: number[] = []
    const b: number[] = []
    const offA = s.onTermOutput('s_a', (bytes) => a.push(...bytes))
    const offB = s.onTermOutput('s_b', (bytes) => b.push(...bytes))

    // s_a 来一帧 [65,66]、s_b 来一帧 [67]。
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's_a', dataB64: toB64([65, 66]), seq: 1 } } as never)
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's_b', dataB64: toB64([67]), seq: 1 } } as never)

    expect(a).toEqual([65, 66]) // s_a 订阅者只收 s_a 的字节
    expect(b).toEqual([67]) // s_b 订阅者只收 s_b 的字节，绝不串到对方
    offA()
    offB()
  })

  it('退订后不再收字节；多订阅者（同 sid 多格）都收到', () => {
    const s = useSessionStore()
    const seen1: number[] = []
    const seen2: number[] = []
    const off1 = s.onTermOutput('s_a', (bytes) => seen1.push(...bytes))
    s.onTermOutput('s_a', (bytes) => seen2.push(...bytes))
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's_a', dataB64: toB64([1]), seq: 1 } } as never)
    expect(seen1).toEqual([1])
    expect(seen2).toEqual([1]) // 同 sid 多订阅者都收（同一会话多处镜像）
    off1() // 退订其一
    s.applyEvent({ type: 'term.output', payload: { sessionId: 's_a', dataB64: toB64([2]), seq: 2 } } as never)
    expect(seen1).toEqual([1]) // 已退订，不再收
    expect(seen2).toEqual([1, 2]) // 未退订仍收
  })

  it('snapshot 回包同样按 sid 各自路由，带 lastSeq', () => {
    const s = useSessionStore()
    let gotA: { bytes: number[]; lastSeq: number } | null = null
    let gotB: { bytes: number[]; lastSeq: number } | null = null
    s.onTermSnapshot('s_a', (bytes, lastSeq) => (gotA = { bytes: [...bytes], lastSeq }))
    s.onTermSnapshot('s_b', (bytes, lastSeq) => (gotB = { bytes: [...bytes], lastSeq }))
    s.applyEvent({
      type: 'term.snapshot.response',
      payload: { sessionId: 's_a', dataB64: toB64([9, 9]), lastSeq: 42 },
    } as never)
    expect(gotA).toEqual({ bytes: [9, 9], lastSeq: 42 })
    expect(gotB).toBeNull() // s_b 不收 s_a 的补屏
  })
})

describe('session store PTY watch 集通知（watch 门控）', () => {
  it('首订阅进集 / 末退订出集才通知；watchedTermSids 反映当前集合', () => {
    const s = useSessionStore()
    const fired: string[][] = []
    s.setTermWatchNotify(() => fired.push(s.watchedTermSids().sort()))

    const off1 = s.onTermOutput('w_a', () => {})
    expect(fired).toEqual([['w_a']]) // 新 sid 首订阅 → 通知

    const off2 = s.onTermOutput('w_a', () => {})
    expect(fired).toHaveLength(1) // 同 sid 第二个订阅者（栅格多格）→ 集合未变，不通知

    const off3 = s.onTermOutput('w_b', () => {})
    expect(fired).toEqual([['w_a'], ['w_a', 'w_b']])

    off1()
    expect(fired).toHaveLength(2) // w_a 还有订阅者 → 不通知
    off2()
    expect(fired).toEqual([['w_a'], ['w_a', 'w_b'], ['w_b']]) // 末退订 → 出集通知
    off3()
    expect(fired[fired.length - 1]).toEqual([])
    s.setTermWatchNotify(null)
  })

  it('未注册通知回调时订阅/退订不抛（旧路径零回归）', () => {
    const s = useSessionStore()
    s.setTermWatchNotify(null)
    const off = s.onTermOutput('w_c', () => {})
    expect(s.watchedTermSids()).toContain('w_c')
    off()
    expect(s.watchedTermSids()).not.toContain('w_c')
  })
})

// 多端尺寸跟随的 store 侧语义：权威行列两来源（快照锚定 notePtySize / 他端 term.size）、
// 控制权归属（claim 认领 / applyTermSize 让位）、坏输入防御。
describe('session store PTY 权威尺寸与控制权', () => {
  it('applyTermSize：记权威行列 + 让位（他端在控制）；notePtySize 只记行列不动归属', () => {
    const s = useSessionStore()
    expect(s.ptySizeOf('s1')).toBeNull()
    expect(s.ownsTermSize('s1')).toBe(false)

    s.claimTermSize('s1')
    expect(s.ownsTermSize('s1')).toBe(true)

    // 快照锚定行列汇入：不夺走本端控制权。
    s.notePtySize('s1', 100, 30)
    expect(s.ptySizeOf('s1')).toEqual({ cols: 100, rows: 30 })
    expect(s.ownsTermSize('s1')).toBe(true)

    // 他端 resize 的通告（relay 已排除回声）：记新行列 + 本端让位。
    s.applyTermSize({ sessionId: 's1', cols: 60, rows: 20 })
    expect(s.ptySizeOf('s1')).toEqual({ cols: 60, rows: 20 })
    expect(s.ownsTermSize('s1')).toBe(false)
  })

  it('坏输入防御：空 sid / 非正行列一律忽略', () => {
    const s = useSessionStore()
    s.applyTermSize({ sessionId: '', cols: 80, rows: 24 })
    s.applyTermSize({ sessionId: 's1', cols: 0, rows: 24 })
    s.applyTermSize({ sessionId: 's1', cols: 80, rows: -1 })
    s.notePtySize('s1', 0, 0)
    s.notePtySize(null, 80, 24)
    expect(s.ptySizeOf('s1')).toBeNull()
    s.claimTermSize(null)
    expect(s.ownsTermSize(null)).toBe(false)
  })

  it('term.snapshot.response 分发时锚定行列同步汇入 ptySizes（无订阅者也汇入）', () => {
    const s = useSessionStore()
    s.applyEvent({
      type: 'term.snapshot.response',
      payload: { sessionId: 's1', dataB64: '', lastSeq: 5, cols: 120, rows: 40 },
    } as Frame)
    expect(s.ptySizeOf('s1')).toEqual({ cols: 120, rows: 40 })
    // 旧 daemon 无行列（0）→ 不污染缓存。
    s.applyEvent({
      type: 'term.snapshot.response',
      payload: { sessionId: 's2', dataB64: '', lastSeq: 5 },
    } as Frame)
    expect(s.ptySizeOf('s2')).toBeNull()
  })
})

it('terminal directories prefer OSC 7 across split byte frames and preserve the previous snapshot on invalid input', () => {
  const sessions = useSessionStore()
  const bytes = (text: string) => new TextEncoder().encode(text)
  const push = (text: string) => sessions.applyTermOutputBytes('term-dir', bytes(text), 0)
  push('\x1b]0;user@host: C:\\Windows\\Temp\x07')
  expect(sessions.terminalDirectory['term-dir']).toEqual({ name: 'Temp', path: 'C:\\Windows\\Temp' })
  push('\x1b]7;file://host/srv/build%20output\x1b')
  push('\\')
  expect(sessions.terminalDirectory['term-dir']).toEqual({ name: 'build output', path: '/srv/build output' })
  push('\x1b]2;user@host: ~/older\x07')
  push('\x1b]7;file://host/bad%ZZ\x07')
  expect(sessions.terminalDirectory['term-dir']?.name).toBe('build output')
  push('\x1b]7;file://host/\x07')
  expect(sessions.terminalDirectory['term-dir']).toEqual({ name: '/', path: '/' })
  sessions.forgetSession('term-dir')
  expect(sessions.terminalDirectory['term-dir']).toBeUndefined()
})
