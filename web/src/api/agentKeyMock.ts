// DeepSeek 密钥接口的示例数据（仅 dev 的 mock 模式；prod 构建里 agentKey.ts 的 DEV 守门把整个模块摇掉）。
// 示例数据与 AgentKeySupport 的字段一致，覆盖四种账号态和四种设备态。
import { AgentKeyError, type AgentKeyErrorCode, type FillReceipt, type FillRequest, type StopReceipt, type StopTarget } from './agentKey'
import type { KeySupport } from '../wire/events'
import { config } from './config'

const CHECKED_AT = '2026-11-01T08:00:00Z'
const BINDING = 'rb_mock'

// 在页面里填写成功之后，?mockKey 指定的那种状态就算解决了，按「已保存」演示。
let issueCleared = false
/** 在「等你决定」的填写卡里保存成功过的卡（gatesMock 据此把卡翻成「已完成」）。 */
export const mockFilledDecisions = new Set<string>()

function build(active: boolean): KeySupport {
  const issue = issueCleared ? '' : config.mockKey
  // ?mockKey=vault_key_unavailable：保存的密钥解不开（A2），只能重新填写或停止使用。
  // ?mockKey=vault_locked：保存过密钥、这次启动缺数据加密配置（A2.vault_storage_unconfigured），只能停止使用。
  if (active && (issue === 'vault_key_unavailable' || issue === 'vault_locked')) {
    const canReplace = issue === 'vault_key_unavailable'
    return {
      account: { state: 'unavailable' },
      binding: { active: true, bindingId: BINDING, authSeq: 1 },
      actions: { canSetup: false, canReplace, canStop: true },
      machines: [],
      agentKey: { account: { state: 'A2', code: canReplace ? issue : 'vault_storage_unconfigured', checkedAt: CHECKED_AT, keyVersion: { bindingId: BINDING, vaultVersion: 7 } }, machines: [], actions: { canSetup: false, canReplace, canStop: true, canManage: false, canRetry: false } },
    }
  }
  // ?mockKey=none（_missing / _verified）/ vault_storage_unconfigured：还没有保存（A0）；后者部署还没配好保存的条件，不给「填写」。
  if (active && (issue.startsWith('none') || issue === 'vault_storage_unconfigured')) {
    const canSetup = issue !== 'vault_storage_unconfigured'
    const local = issue === 'none_missing' ? 'missing' : issue === 'none_verified' ? 'verified' : undefined
    return {
      account: { state: 'ready' },
      binding: { active: false },
      actions: { canSetup, canReplace: false, canStop: false },
      machines: [],
      agentKey: {
        account: canSetup ? { state: 'A0', checkedAt: CHECKED_AT } : { state: 'A0', code: issue, checkedAt: CHECKED_AT },
        machines: local ? [{ machineId: 'PC-A', state: 'M3', local }] : [],
        actions: { canSetup, canReplace: false, canStop: false, canManage: false, canRetry: false },
      },
    }
  }
  // ?mockKey=sync_pending：密钥保管应用里最近的改动还没同步完成（A3.version_conflict）；not_allowed：密钥保管应用不允许云鸢使用（A2.ai_access_none）。
  if (active && (issue === 'sync_pending' || issue === 'not_allowed')) {
    const syncPending = issue === 'sync_pending'
    const code = syncPending ? 'version_conflict' : 'ai_access_none'
    const actions = { canSetup: false, canReplace: false, canStop: true, canManage: true, canRetry: syncPending }
    return {
      account: { state: 'unavailable' },
      binding: { active: true, bindingId: BINDING, authSeq: 1 },
      actions: { canSetup: false, canReplace: false, canStop: true },
      machines: [],
      agentKey: { account: { state: syncPending ? 'A3' : 'A2', code, checkedAt: CHECKED_AT, keyVersion: { bindingId: BINDING, vaultVersion: 7 } }, machines: [], actions },
    }
  }
  return {
    account: { state: 'ready' },
    binding: active ? { active: true, bindingId: BINDING, authSeq: 1 } : { active: false },
    actions: { canSetup: !active, canReplace: active, canStop: active },
    machines: [],
    agentKey: {
      account: active ? { state: 'A1', checkedAt: CHECKED_AT, keyVersion: { bindingId: BINDING, vaultVersion: 7 } } : { state: 'A0', checkedAt: CHECKED_AT },
      machines: [],
      actions: { canSetup: !active, canReplace: active, canStop: active, canManage: false, canRetry: false },
    },
  }
}

let active = true

export function mockKeySupport(): KeySupport {
  return build(active)
}

export function mockStop(target: StopTarget): StopReceipt {
  if (target.bindingId === BINDING) active = false
  void pushToFleet()
  return { state: 'retired', keySupport: build(active) }
}

// 机群快照里带着密钥状态的那几行（见 mockFeed 的 ?mockKey=）跟着换成新状态，相当于 relay 推来的新快照。
async function pushToFleet() {
  const { useFleetStore } = await import('../stores/fleet')
  for (const m of useFleetStore().machines) {
    for (const a of m.supportedAgents ?? []) if (a.name === 'deepseek' && a.keySupport) a.keySupport = build(active)
  }
}

/** 填写：?mockKeyFill=<码> 按这个码失败，slow 停 2 秒再成功；其余直接保存成功（账号翻成「已保存」）。值本身不留。 */
export async function mockFill(req: FillRequest): Promise<FillReceipt> {
  const mode = config.mockKeyFill
  await new Promise((r) => setTimeout(r, mode === 'slow' ? 2000 : 300))
  if (mode && mode !== 'slow') throw new AgentKeyError(mode as AgentKeyErrorCode, 400)
  if (req.key.length < 8) throw new AgentKeyError('invalid_request', 400)
  active = true
  issueCleared = true
  if (req.decisionId) mockFilledDecisions.add(req.decisionId)
  void pushToFleet()
  return { keyVersion: { bindingId: BINDING, vaultVersion: 8 } }
}
