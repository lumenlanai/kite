import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { KiteSocket } from './ws'
import { config } from './config'

// session.start 下行帧（机器级「各 agent 默认权限档」）：startSession 带 permissionMode 时进 payload；
// 不带 / 空串时字段缺省（daemon 回落原生默认，白名单权威在 daemon）。
describe('KiteSocket startSession 权限档下发', () => {
  let socket: KiteSocket
  let sent: string[]
  let originalMock: boolean

  beforeEach(() => {
    const pinia = createPinia()
    setActivePinia(pinia)
    socket = new KiteSocket()
    ;(socket as unknown as { pinia: typeof pinia }).pinia = pinia
    originalMock = config.mock
    config.mock = false
    sent = []
    // 打桩私有 ws：send() 只在 readyState=OPEN 时真发。
    ;(socket as unknown as { ws: unknown }).ws = {
      readyState: WebSocket.OPEN,
      send: (raw: string) => {
        sent.push(raw)
      },
    }
  })

  afterEach(() => {
    config.mock = originalMock
  })

  function lastStartFrame(): { type: string; payload: Record<string, unknown> } {
    expect(sent).toHaveLength(1)
    const f = JSON.parse(sent[0]) as { type: string; payload: Record<string, unknown> }
    expect(f.type).toBe('session.start')
    return f
  }

  it('带 permissionMode → payload 含该字段', () => {
    socket.startSession('m1', 'kimi', '/ws', undefined, undefined, 'yolo')
    const f = lastStartFrame()
    expect(f.payload.agent).toBe('kimi')
    expect(f.payload.permissionMode).toBe('yolo')
    expect(f.payload.requestId).toEqual(expect.any(String))
  })

  it('不带 permissionMode → payload 无该字段（缺省 = 原生默认）', () => {
    socket.startSession('m1', 'claude', '/ws')
    const f = lastStartFrame()
    expect('permissionMode' in f.payload).toBe(false)
  })

  it('initialPrompt 与 permissionMode 并存互不挤占', () => {
    socket.startSession('m1', 'codex', '/ws', undefined, '修登录 bug', 'auto')
    const f = lastStartFrame()
    expect(f.payload.initialPrompt).toBe('修登录 bug')
    expect(f.payload.permissionMode).toBe('auto')
  })

  it('带 effort → payload 含该字段；不带则没有（缺省 = 智能体默认）', () => {
    socket.startSession('m1', 'claude', '/ws', undefined, undefined, undefined, 'pty', 'req-1', undefined, 'high')
    expect(lastStartFrame().payload.effort).toBe('high')
  })

  it('不带 effort → payload 无该字段', () => {
    socket.startSession('m1', 'claude', '/ws')
    expect('effort' in lastStartFrame().payload).toBe(false)
  })

  it('显式 ACP transport 进入 session.start payload', () => {
    socket.startSession('m1', 'kimi', '/ws', undefined, undefined, undefined, 'acp')
    const f = lastStartFrame()
    expect(f.payload.transport).toBe('acp')
  })

  it('attended 收窄值可随 Attach 观察会话发送', () => {
    socket.startSession('m1', 'claude', '/ws', undefined, 'supervise', 'attended')
    const f = lastStartFrame()
    expect(f.payload.permissionMode).toBe('attended')
  })

  it('显式 requestId 原样进入 session.start，供同标签页精确匹配', () => {
    socket.startSession('m1', 'codex', '/ws', undefined, undefined, undefined, 'pty', 'start-tab-9')
    expect(lastStartFrame().payload.requestId).toBe('start-tab-9')
  })

  it('PowerShell profile 只作为 shell.start 白名单字段下发', () => {
    socket.openShell('m-win', 'C:\\work', undefined, 'shell-tab-1', 'powershell')
    const f = lastStartFrame()
    expect(f.payload.kind).toBe('shell')
    expect(f.payload.shellProfile).toBe('powershell')
    expect(f.payload.requestId).toBe('shell-tab-1')
  })
})
