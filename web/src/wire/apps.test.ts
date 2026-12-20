import { describe, expect, it } from 'vitest'
import { APP_ERROR_CODES, APP_RPC_CODES, APP_RPC_METHODS } from './events'
import type { AddonPackedView, AppCallReply, AppCallRequest, AppNavPrefs, AppStateView, AppViewTicket, OpsNeedsConfirmation } from './apps'

describe('app wire contract', () => {
  it('keeps the fixed error codes and JSON-RPC codes', () => {
    expect(APP_ERROR_CODES.toolUndeclared).toBe('app_tool_undeclared')
    expect(APP_ERROR_CODES.callInProgress).toBe('app_call_in_progress')
    expect(APP_RPC_CODES.toolUndeclared).toBe(-32003)
    expect(APP_RPC_METHODS.initialize).toBe('ui/initialize')
    expect(APP_RPC_METHODS.port).toBe('kite/port')
  })

  it('round-trips the wire shapes', () => {
    const ticket: AppViewTicket = { url: '/v1/apps/views/t', expiresAt: '2026-01-01T00:00:00Z', sha256: 'a'.repeat(64), version: '1.0.0' }
    const request: AppCallRequest = { view: 'main', name: 'tool', arguments: {}, idempotencyKey: 'app:1' }
    const decision: OpsNeedsConfirmation = { status: 'needs_confirmation', callId: 'oc_1', decisionIds: [], preview: null }
    const reply: AppCallReply = { status: 'needs_confirmation', callId: 'oc_1', decision }
    const state: AppStateView = { state: null, maxBytes: 65536 }
    const view: AddonPackedView = { file: 'com.lumenlan.kite/ui/main.html', sha256: 'b'.repeat(64), bytes: 10 }
    const nav: AppNavPrefs = { order: ['ops'], hidden: [], home: 'ops' }
    expect(JSON.parse(JSON.stringify({ ticket, request, reply, state, view, nav }))).toEqual({ ticket, request, reply, state, view, nav })
  })
})
