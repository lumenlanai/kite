import { describe, expect, it } from 'vitest'
import { USAGE_SOURCE_DSH_PROJCACHE, USAGE_SOURCE_DSH_SEGMENT, decisionAllowed, decisionRemember, frame } from './events'
import type { ConvItem, SessionLastCommand, SessionResume, TermDeliver, TerminalTarget, ToolResult, UsageSegment } from './events'

import type { Session } from './view'

describe('decision semantics', () => {
  it('allowed', () => {
    expect(decisionAllowed('allow-once')).toBe(true)
    expect(decisionAllowed('allow-always')).toBe(true)
    expect(decisionAllowed('deny-once')).toBe(false)
    expect(decisionAllowed('deny-always')).toBe(false)
  })
  it('remember', () => {
    expect(decisionRemember('allow-always')).toBe(true)
    expect(decisionRemember('deny-always')).toBe(true)
    expect(decisionRemember('allow-once')).toBe(false)
  })
})

describe('frame helper', () => {
  it('wraps payload + type', () => {
    const f = frame('session.prompt', { sessionId: 's1', text: 'hi' })
    expect(f.type).toBe('session.prompt')
    expect(f.payload).toEqual({ sessionId: 's1', text: 'hi' })
  })
})

// ToolResult 不再是 ToolCall 别名：字段名与 Go 侧 wire.ToolResult 逐字段对齐
// （camelCase：output/diff/truncated/fullBytes/dataRef/isError）。此处只校 TS 形态可承载新字段。
describe('ToolResult schema (Go↔TS 对齐)', () => {
  it('carries output/diff/truncation/dataRef fields', () => {
    const tr: ToolResult = {
      sessionId: 's1',
      kind: 'other',
      target: 'tu1',
      summary: '完成',
      isError: false,
      output: 'hello\nworld',
      diff: '@@ -1,1 +1,1 @@\n-a\n+b\n',
      truncated: true,
      fullBytes: 123456,
      dataRef: 'blob_xyz',
    }
    const f = frame('tool.result', tr)
    const round = JSON.parse(JSON.stringify(f)) as { payload: ToolResult }
    expect(round.payload).toEqual(tr)
  })
})

// DSH 首发契约（P0）：新字段全部可选，旧格式 JSON 原样可解，新字段能无损往返。
describe('DSH contract fields (Go↔TS 对齐)', () => {
  it('decodes legacy payloads with the new fields absent', () => {
    const deliver = JSON.parse('{"sessionId":"s","deliveryId":"d","text":"hi","source":"web"}') as TermDeliver
    expect(deliver.deadlineInMs).toBeUndefined()
    const resume = JSON.parse('{"sessionId":"s"}') as SessionResume
    expect(resume.requestId).toBeUndefined()
    const item = JSON.parse('{"id":"i","seq":1,"kind":"waiting","state":"open"}') as ConvItem
    expect(item.waitQueued).toBeUndefined()
    expect(item.endReason).toBeUndefined()
  })

  it('keeps deadlineInMs=0 distinct from absent', () => {
    const expired = frame('term.deliver', { sessionId: 's', deliveryId: 'd', text: 'x', source: 'web', deadlineInMs: 0 } satisfies TermDeliver)
    const round = JSON.parse(JSON.stringify(expired)) as { payload: TermDeliver }
    expect(round.payload.deadlineInMs).toBe(0)
    const none = JSON.parse(JSON.stringify(frame('term.deliver', { sessionId: 's', deliveryId: 'd', text: 'x', source: 'web' } satisfies TermDeliver))) as { payload: TermDeliver }
    expect('deadlineInMs' in none.payload).toBe(false)
  })

  it('round-trips the new fields', () => {
    const item: ConvItem = { id: 'w', seq: 2, kind: 'waiting', waitQueued: true, endReason: 'max_tokens' }
    expect(JSON.parse(JSON.stringify(item))).toEqual(item)
    const resume: SessionResume = { sessionId: 's', requestId: 'r1' }
    expect(JSON.parse(JSON.stringify(resume))).toEqual(resume)
  })
})

describe('UsageSegment (Go↔TS 对齐)', () => {
  it('round-trips and keeps the source names stable', () => {
    const seg: UsageSegment = { seq: 2, model: '', startAt: 1000, endAt: 2000, input: 1, cacheRead: 2, cacheCreation: 3, output: 4, certain: false, reason: 'watermark_timeout' }
    expect(JSON.parse(JSON.stringify(seg))).toEqual(seg)
    expect(USAGE_SOURCE_DSH_PROJCACHE).toBe('dsh.projcache')
    expect(USAGE_SOURCE_DSH_SEGMENT).toBe('dsh.segment')
  })
})

describe('TermDeliver shared Go/TS fixture', () => {
  it('keeps every field and value aligned', async () => {
    const expected = (await import('../../../wire/testdata/term_deliver.json')).default
    const actual = {
      sessionId: 's1', deliveryId: 'd1', text: 'hello', source: 'mcp', queuePolicy: 'wait', generation: 'g1',
      attachments: [{ path: '/work/.kite-uploads/a', name: 'a', mime: 'text/plain', size: 7 }],
      whenBusy: 'interject', onQuestion: 'dismiss', initial: true, deadlineInMs: 12345,
      join: true, kind: 'command',
      guard: { noWait: true, noInputAfter: '2026-10-30T06:41:39.543Z' },
    } satisfies Required<TermDeliver>
    expect(actual).toEqual(expected)
  })
})

describe('ConvSubtask shared Go/TS fixture', () => {
  it('keeps lifecycle, usage and summary fields intact', async () => {
    const fixture = (await import('../../../wire/testdata/conv_subtask.json')).default
    const items: ConvItem[] = [
      { id: 's1:agent1', seq: 1, kind: 'action', actionKind: 'agent', state: 'done', subtask: { title: '检查发布', role: 'reviewer', state: 'running', background: true, startedAt: 1000, rounds: 2, steps: 3, recent: [{kind: 'read', label: 'release.md'}] } },
      { id: 's1:agent2', seq: 2, kind: 'action', actionKind: 'agent', state: 'done', subtask: { title: '检查发布', role: 'reviewer', state: 'done', background: true, startedAt: 1000, endedAt: 2000, tokens: 263000, tokenBasis: 'claude', steps: 4, result: '检查完成', model: 'claude-opus-5-5', effort: 'high' } },
      { id: 's1:agent3', seq: 3, kind: 'action', actionKind: 'agent', state: 'done', subtask: { title: '检查发布', role: 'reviewer', state: 'failed', background: true, startedAt: 1000, endedAt: 2000, failure: 'thread_limit' } },
      { id: 's1:agent4', seq: 4, kind: 'action', actionKind: 'agent', state: 'done', subtask: { title: '检查发布', role: 'reviewer', state: 'stopped', background: true, startedAt: 1000, endedAt: 2000, failure: 'interrupted' } },
    ]
    expect(items).toEqual(fixture.items)
    expect(fixture.summary).toEqual({ sessionId: 's1', running: 1, done: 1, failed: 1, stopped: 1, longestRunningSince: 1000 })
  })
})

describe('Terminal session shared Go/TS fixture', () => {
  it('carries the address and command from update to session view', async () => {
    const expected = (await import('../../../wire/testdata/terminal_session.json')).default
    const target = {
      kind: 'server', name: 'Example SSH', user: 'operator', address: 'example.test:22',
    } satisfies Required<TerminalTarget>
    const update = {
      sessionId: 's1', lastCommand: { text: 'pwd', running: false, exitCode: 0, at: 1777636801050 },
    } satisfies SessionLastCommand
    const session: Pick<Session, 'target' | 'lastCommand'> = { target, lastCommand: update.lastCommand }
    expect(frame('session.last_command', update).payload).toEqual(expected.update)
    expect(session).toEqual({ target: expected.target, lastCommand: expected.update.lastCommand })
  })
})
